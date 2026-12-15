package ebsdump

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// ErrChanged is returned when a selected volume or an object changed while
// the dump copied it. The dump writes no manifest then.
var ErrChanged = errors.New("changed during the dump")

// ChainReader reads which prefixes a Viperblock volume or snapshot reads.
type ChainReader interface {
	// VolumeSnapshot returns the snapshot that the volume was created from,
	// or "" when it was not created from a snapshot.
	VolumeSnapshot(ctx context.Context, volumeID string) (string, error)
	// SnapshotSources returns the snapshot's source volume and the source
	// volume of each inherited layer.
	SnapshotSources(ctx context.Context, snapshotID string) ([]string, error)
}

// OpenMarkers reads the cluster state that shows that a volume is open.
type OpenMarkers interface {
	// Leased reports whether a live lease entry exists for the volume.
	Leased(ctx context.Context, volumeID string) (bool, error)
	// Dirty reports whether a dirty marker exists for the volume.
	Dirty(ctx context.Context, volumeID string) (bool, error)
}

// AccountReader reads an IAM account record.
type AccountReader interface {
	GetAccount(accountID string) (*iamdomain.Account, error)
}

var _ AccountReader = (*iamdomain.IAMServiceImpl)(nil)

// Cluster is what a dump reads and a load reads and writes. Objects uses the
// bucket as the system account. Only a load uses JS and Hold.
type Cluster struct {
	Objects  objectstore.ObjectStore
	Bucket   string
	Chain    ChainReader
	Markers  OpenMarkers
	Accounts AccountReader
	JS       jetstream.JetStream
	// Hold takes a volume's lease, as HoldVolumeLease does.
	Hold func(ctx context.Context, volumeID string) (Hold, error)
}

// DumpOptions controls a dump.
type DumpOptions struct {
	Dir     string
	Config  *config.ClusterConfig
	Filters []s3dump.FilterRule
	Prune   bool
	DryRun  bool
	// KeyFingerprint is the local master-key fingerprint, or "" with no key.
	KeyFingerprint string
	ToolVersion    string
	// Now gives the creation time. Nil uses time.Now.
	Now func() time.Time
}

// DumpResult counts what a dump selected, copied and left.
type DumpResult struct {
	Volumes int
	Objects int
	Bytes   int64
	// Copied counts the objects read from the bucket, or to read on a dry run.
	Copied      int
	CopiedBytes int64
	// Unnamed counts the blobs that the new manifest does not name. With
	// Prune they were deleted.
	Unnamed      int
	UnnamedBytes int64
}

// NotClosed is a selected volume that is not closed, with the reasons.
type NotClosed struct {
	AccountID string
	VolumeID  string
	Reasons   []string
}

// NotClosedError names every selected volume that is not closed.
type NotClosedError struct {
	Volumes []NotClosed
}

func (e *NotClosedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d selected volumes are not closed:", len(e.Volumes))
	for _, v := range e.Volumes {
		fmt.Fprintf(&b, "\n  %s/%s: %s", v.AccountID, v.VolumeID, strings.Join(v.Reasons, "; "))
	}
	b.WriteString("\nstop the instance, detach the volume and wait for available, or leave it out with --exclude")
	return b.String()
}

// CheckProvider refuses unless every node of cfg uses the Viperblock provider.
func CheckProvider(cfg *config.ClusterConfig) error {
	if cfg == nil || len(cfg.Nodes) == 0 {
		return errors.New("the config names no nodes, so the EBS provider is unknown")
	}
	var other []string
	for name, node := range cfg.Nodes {
		if p := node.EBS.ResolvedProvider(); p != Provider {
			other = append(other, name+" ("+p+")")
		}
	}
	if len(other) > 0 {
		slices.Sort(other)
		return fmt.Errorf("EBS dump and load need provider %s on every node; these nodes use another: %s", Provider, strings.Join(other, ", "))
	}
	return nil
}

// listed is one object as the bucket listed it.
type listed struct {
	key  string
	size int64
	etag string
	role Role
}

// Dump copies the selected volumes and what they read to opts.Dir, and
// commits the new manifest only when every copy and check succeeds.
func Dump(ctx context.Context, c Cluster, opts DumpOptions) (*DumpResult, error) {
	if err := CheckProvider(opts.Config); err != nil {
		return nil, err
	}
	filter, err := s3dump.NewFilter(s3dump.Source{}, opts.Filters)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("create the backup directory: %w", err)
	}
	unlock, err := LockDir(opts.Dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	prev, err := readManifest(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("previous backup: %w", err)
	}

	records := ebsmetadata.NewStore(c.Objects, c.Bucket)
	all, err := records.ListAllVolumesStrict(ctx)
	if err != nil {
		return nil, fmt.Errorf("list volume records: %w", err)
	}
	var selected []ebsmetadata.Volume
	for _, v := range all {
		if filter.Match(v.TenantID, v.VolumeID) {
			selected = append(selected, v)
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("no volume matches the filters")
	}
	slices.SortFunc(selected, func(a, b ebsmetadata.Volume) int {
		return strings.Compare(a.TenantID+"/"+a.VolumeID, b.TenantID+"/"+b.VolumeID)
	})

	if err := checkClosed(ctx, c.Markers, selected); err != nil {
		return nil, err
	}
	m := &Manifest{
		FormatVersion: FormatVersion,
		Provider:      Provider,
		CreatedAt:     now(opts).UTC(),
		ToolVersion:   opts.ToolVersion,
		Filters:       slices.Clone(opts.Filters),
	}
	if err := fillAccountsAndKey(c.Accounts, selected, opts.KeyFingerprint, m); err != nil {
		return nil, err
	}

	objects, err := listBackup(ctx, c, records, selected, m)
	if err != nil {
		return nil, err
	}

	reuse := reusable(opts.Dir, prev)
	res := &DumpResult{Volumes: len(selected), Objects: len(objects)}
	for _, o := range objects {
		res.Bytes += o.size
		if _, ok := reuse[reuseKey(o.key, o.size, o.etag)]; !ok {
			res.Copied++
			res.CopiedBytes += o.size
		}
	}
	if opts.DryRun {
		return res, nil
	}

	if err := os.MkdirAll(filepath.Join(opts.Dir, BlobsDir), 0o700); err != nil {
		return nil, fmt.Errorf("create the blob directory: %w", err)
	}
	for _, o := range objects {
		sum, ok := reuse[reuseKey(o.key, o.size, o.etag)]
		if !ok {
			if sum, err = copyObject(ctx, c, opts.Dir, o); err != nil {
				return nil, err
			}
		}
		m.Objects = append(m.Objects, Object{Key: o.key, Size: o.size, ETag: o.etag, SHA256: sum, Role: o.role})
	}
	if err := syncDir(filepath.Join(opts.Dir, BlobsDir)); err != nil {
		return nil, err
	}
	if err := recheck(ctx, c, opts.Dir, selected, m.Objects); err != nil {
		return nil, err
	}

	m.MaxEpoch = MaxEpoch(m.Objects)
	if err := writeManifest(opts.Dir, m); err != nil {
		return nil, err
	}
	res.Unnamed, res.UnnamedBytes, err = unnamedBlobs(opts.Dir, m, opts.Prune)
	return res, err
}

func now(opts DumpOptions) time.Time {
	if opts.Now != nil {
		return opts.Now()
	}
	return time.Now()
}

// checkClosed refuses when any selected volume is not available, is
// attached, has a live lease entry or has a dirty marker.
func checkClosed(ctx context.Context, markers OpenMarkers, selected []ebsmetadata.Volume) error {
	var failed []NotClosed
	for _, v := range selected {
		reasons, err := openReasons(ctx, markers, v)
		if err != nil {
			return err
		}
		if len(reasons) > 0 {
			failed = append(failed, NotClosed{AccountID: v.TenantID, VolumeID: v.VolumeID, Reasons: reasons})
		}
	}
	if len(failed) > 0 {
		return &NotClosedError{Volumes: failed}
	}
	return nil
}

// recordReasons is why the volume record v does not show a closed volume.
func recordReasons(v ebsmetadata.Volume) []string {
	var reasons []string
	if v.State != ebsmetadata.VolumeStateAvailable {
		reasons = append(reasons, "state is "+v.State)
	}
	if v.AttachedInstance != "" {
		reasons = append(reasons, "attached to "+v.AttachedInstance)
	}
	return reasons
}

func openReasons(ctx context.Context, markers OpenMarkers, v ebsmetadata.Volume) ([]string, error) {
	reasons := recordReasons(v)
	leased, err := markers.Leased(ctx, v.VolumeID)
	if err != nil {
		return nil, fmt.Errorf("read the lease of %s: %w", v.VolumeID, err)
	}
	if leased {
		reasons = append(reasons, "a node holds its lease")
	}
	dirty, err := markers.Dirty(ctx, v.VolumeID)
	if err != nil {
		return nil, fmt.Errorf("read the dirty marker of %s: %w", v.VolumeID, err)
	}
	if dirty {
		reasons = append(reasons, "it has a dirty marker")
	}
	return reasons, nil
}

// fillAccountsAndKey records each owning account and, when a selected
// volume is encrypted, the master-key fingerprint.
func fillAccountsAndKey(accounts AccountReader, selected []ebsmetadata.Volume, fingerprint string, m *Manifest) error {
	seen := map[string]bool{}
	for _, v := range selected {
		if v.Encrypted {
			if fingerprint == "" {
				return fmt.Errorf("volume %s is encrypted and this node has no master key", v.VolumeID)
			}
			m.KeyFingerprint = fingerprint
		}
		if seen[v.TenantID] {
			continue
		}
		seen[v.TenantID] = true
		a, err := accounts.GetAccount(v.TenantID)
		if err != nil {
			return fmt.Errorf("read account %s: %w", v.TenantID, err)
		}
		m.Accounts = append(m.Accounts, Account{AccountID: a.AccountID, AccountName: a.AccountName})
	}
	return nil
}

// listBackup finds the dependency prefixes of each selected volume, fills
// m.Volumes, and lists every object that the backup holds, sorted by key.
func listBackup(ctx context.Context, c Cluster, records *ebsmetadata.Store, selected []ebsmetadata.Volume, m *Manifest) ([]listed, error) {
	w := &walker{chain: c.Chain, volSnap: map[string]string{}, snapSrc: map[string][]string{}}
	roles := map[string]Role{}
	for _, v := range selected {
		roles[v.VolumeID] = RoleSelected
	}
	snapshots := map[string]bool{}
	for _, v := range selected {
		deps, snaps, err := w.walk(ctx, v.VolumeID)
		if err != nil {
			return nil, err
		}
		for _, p := range deps {
			if _, ok := roles[p]; !ok {
				roles[p] = RoleDependency
			}
		}
		for _, s := range snaps {
			snapshots[s] = true
		}
		m.Volumes = append(m.Volumes, Volume{AccountID: v.TenantID, VolumeID: v.VolumeID, Encrypted: v.Encrypted, DependsOn: deps, Snapshots: []string{}})
	}
	for i := range m.Volumes {
		for s := range snapshots {
			if slices.Contains(w.snapSrc[s], m.Volumes[i].VolumeID) {
				m.Volumes[i].Snapshots = append(m.Volumes[i].Snapshots, s)
			}
		}
		slices.Sort(m.Volumes[i].Snapshots)
	}

	var out []listed
	for prefix, role := range roles {
		objs, _, err := objectstore.ListAll(ctx, c.Objects, &s3.ListObjectsV2Input{Bucket: aws.String(c.Bucket), Prefix: aws.String(prefix + "/")})
		if err != nil {
			return nil, fmt.Errorf("list prefix %s: %w", prefix, err)
		}
		for _, o := range objs {
			l := listed{key: aws.StringValue(o.Key), size: aws.Int64Value(o.Size), etag: aws.StringValue(o.ETag), role: role}
			if l.etag == "" {
				return nil, fmt.Errorf("the listing of %s gives no ETag", l.key)
			}
			out = append(out, l)
		}
	}

	recordKeys, err := recordKeys(ctx, records, selected, snapshots)
	if err != nil {
		return nil, err
	}
	for _, key := range recordKeys {
		head, err := c.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.Bucket), Key: aws.String(key)})
		if err != nil {
			return nil, fmt.Errorf("read record %s: %w", key, err)
		}
		out = append(out, listed{key: key, size: aws.Int64Value(head.ContentLength), etag: aws.StringValue(head.ETag), role: RoleRecord})
	}
	slices.SortFunc(out, func(a, b listed) int { return strings.Compare(a.key, b.key) })
	return out, nil
}

// recordKeys are the selected volumes' records and the records of the
// snapshots in the backup that have one.
func recordKeys(ctx context.Context, records *ebsmetadata.Store, selected []ebsmetadata.Volume, snapshots map[string]bool) ([]string, error) {
	var keys []string
	for _, v := range selected {
		key, err := ebsmetadata.VolumeKey(v.TenantID, v.VolumeID)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if len(snapshots) == 0 {
		return keys, nil
	}
	all, err := records.ListAllSnapshotsStrict(ctx)
	if err != nil {
		return nil, fmt.Errorf("list snapshot records: %w", err)
	}
	for _, s := range all {
		if !snapshots[s.SnapshotID] {
			continue
		}
		key, err := ebsmetadata.SnapshotKey(s.OwnerID, s.SnapshotID)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// walker follows the dependency chain with cached reads.
type walker struct {
	chain   ChainReader
	volSnap map[string]string
	snapSrc map[string][]string
}

// walk returns the prefixes that volumeID reads, sorted, and the snapshot
// IDs among them: its snapshot, that snapshot's sources, and so on until no
// new prefix appears.
func (w *walker) walk(ctx context.Context, volumeID string) ([]string, []string, error) {
	seen := map[string]bool{volumeID: true}
	var deps, snaps []string
	queue := []string{volumeID}
	for len(queue) > 0 {
		vol := queue[0]
		queue = queue[1:]
		snap, ok := w.volSnap[vol]
		if !ok {
			var err error
			if snap, err = w.chain.VolumeSnapshot(ctx, vol); err != nil {
				return nil, nil, fmt.Errorf("read the state of %s: %w", vol, err)
			}
			w.volSnap[vol] = snap
		}
		if snap == "" || seen[snap] {
			continue
		}
		seen[snap] = true
		deps = append(deps, snap)
		snaps = append(snaps, snap)
		sources, ok := w.snapSrc[snap]
		if !ok {
			var err error
			if sources, err = w.chain.SnapshotSources(ctx, snap); err != nil {
				return nil, nil, fmt.Errorf("read snapshot %s: %w", snap, err)
			}
			w.snapSrc[snap] = sources
		}
		for _, src := range sources {
			if src == "" || seen[src] {
				continue
			}
			seen[src] = true
			deps = append(deps, src)
			queue = append(queue, src)
		}
	}
	slices.Sort(deps)
	if deps == nil {
		deps = []string{}
	}
	return deps, snaps, nil
}

func reuseKey(key string, size int64, etag string) string {
	return fmt.Sprintf("%s\x00%d\x00%s", key, size, etag)
}

// reusable maps the objects of the previous manifest whose blob is present,
// with the size it names, to their sums.
func reusable(dir string, prev *Manifest) map[string]string {
	out := map[string]string{}
	if prev == nil {
		return out
	}
	for _, o := range prev.Objects {
		if fi, err := os.Stat(blobPath(dir, o.SHA256)); err == nil && fi.Mode().IsRegular() && fi.Size() == o.Size {
			out[reuseKey(o.Key, o.Size, o.ETag)] = o.SHA256
		}
	}
	return out
}

// copyObject downloads o to its blob and checks that it is the object that
// the listing named.
func copyObject(ctx context.Context, c Cluster, dir string, o listed) (string, error) {
	resp, err := c.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.Bucket), Key: aws.String(o.key)})
	if objectstore.IsNoSuchKeyError(err) {
		return "", fmt.Errorf("%s was deleted: %w", o.key, ErrChanged)
	}
	if err != nil {
		return "", fmt.Errorf("get %s: %w", o.key, err)
	}
	defer resp.Body.Close()
	if etag := aws.StringValue(resp.ETag); etag != o.etag {
		return "", fmt.Errorf("%s has ETag %s, the listing gave %s: %w", o.key, etag, o.etag, ErrChanged)
	}
	sum, n, err := writeBlob(dir, resp.Body)
	if err != nil {
		return "", fmt.Errorf("copy %s: %w", o.key, err)
	}
	if n != o.size {
		return "", fmt.Errorf("%s has %d bytes, the listing gave %d: %w", o.key, n, o.size, ErrChanged)
	}
	return sum, nil
}

// recheck checks the closed state on each selected volume's copied record,
// reads its lease entry and dirty marker again, and fails when its record or
// config.json changed since the copy.
func recheck(ctx context.Context, c Cluster, dir string, selected []ebsmetadata.Volume, objects []Object) error {
	copied := map[string]Object{}
	for _, o := range objects {
		copied[o.Key] = o
	}
	for _, v := range selected {
		recordKey, err := ebsmetadata.VolumeKey(v.TenantID, v.VolumeID)
		if err != nil {
			return err
		}
		record, err := readVolumeBlob(dir, copied[recordKey])
		if err != nil {
			return err
		}
		if record.VolumeID != v.VolumeID {
			return fmt.Errorf("record %s names volume %s: %w", recordKey, record.VolumeID, ErrChanged)
		}
		reasons, err := openReasons(ctx, c.Markers, record)
		if err != nil {
			return err
		}
		if len(reasons) > 0 {
			return fmt.Errorf("volume %s: %s: %w", v.VolumeID, strings.Join(reasons, "; "), ErrChanged)
		}
		for _, key := range []string{recordKey, v.VolumeID + "/config.json"} {
			etag, err := headETag(ctx, c, key)
			if err != nil {
				return err
			}
			if etag != copied[key].ETag {
				return fmt.Errorf("volume %s: %s: %w", v.VolumeID, key, ErrChanged)
			}
		}
	}
	return nil
}

// readVolumeBlob decodes the volume record that the blob of o holds.
func readVolumeBlob(dir string, o Object) (ebsmetadata.Volume, error) {
	data, err := os.ReadFile(blobPath(dir, o.SHA256))
	if err != nil {
		return ebsmetadata.Volume{}, fmt.Errorf("record %s: %w", o.Key, err)
	}
	v, err := ebsmetadata.UnmarshalVolume(data)
	if err != nil {
		return ebsmetadata.Volume{}, fmt.Errorf("record %s: %w", o.Key, err)
	}
	return v, nil
}

// headETag returns "" for an absent object.
func headETag(ctx context.Context, c Cluster, key string) (string, error) {
	head, err := c.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.Bucket), Key: aws.String(key)})
	if objectstore.IsNoSuchKeyError(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", key, err)
	}
	return aws.StringValue(head.ETag), nil
}

// unnamedBlobs counts the files in blobs/ that m does not name, and deletes
// them when prune is set.
func unnamedBlobs(dir string, m *Manifest, prune bool) (int, int64, error) {
	named := map[string]bool{}
	for _, o := range m.Objects {
		named[o.SHA256] = true
	}
	entries, err := os.ReadDir(filepath.Join(dir, BlobsDir))
	if err != nil {
		return 0, 0, fmt.Errorf("list blobs: %w", err)
	}
	var count int
	var bytes int64
	for _, e := range entries {
		if named[e.Name()] || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return count, bytes, err
		}
		if prune {
			if err := os.Remove(filepath.Join(dir, BlobsDir, e.Name())); err != nil {
				return count, bytes, fmt.Errorf("prune: %w", err)
			}
		}
		count++
		bytes += fi.Size()
	}
	return count, bytes, nil
}
