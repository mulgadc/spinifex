package ebsdump

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/viperblock/viperblock"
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

// ErrNoMapHead is returned for a volume that has no format-2 map head.
var ErrNoMapHead = errors.New("no map head")

// errStale marks an object that was deleted, or a config that changed,
// after the dump read the head. The dump reads the head again.
var errStale = errors.New("deleted or changed after the head read")

// ErrPruneIncomplete means that the new backup is complete, but the delete of
// the blobs it does not name stopped. The previous backup is no longer whole.
var ErrPruneIncomplete = errors.New("the backup is complete, but the delete of the blobs it does not name stopped; the next dump deletes them")

// maxHeadReads is how many head reads one volume gets in a dump.
const maxHeadReads = 3

// ChainReader reads the map of a Viperblock volume and which prefixes a
// volume or snapshot reads.
type ChainReader interface {
	// NewestHead returns the key and bytes of the volume's newest map head.
	// It returns ErrNoMapHead when the volume has none.
	NewestHead(ctx context.Context, volumeID string) (string, []byte, error)
	// MapObjects returns the keys of the base and deltas that head names.
	MapObjects(volumeID, headKey string, head []byte) ([]string, error)
	// MapChunks returns the chunk keys of the map that head and the bytes of
	// its map objects give.
	MapChunks(volumeID, headKey string, head []byte, objects [][]byte) ([]string, error)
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
	// Unnamed counts the blobs that the new manifest does not name, which
	// the dump deleted.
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

// RefusedError names every selected volume that a dump cannot copy.
type RefusedError struct {
	Volumes []NotClosed
}

func (e *RefusedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d selected volumes cannot be dumped:", len(e.Volumes))
	for _, v := range e.Volumes {
		fmt.Fprintf(&b, "\n  %s/%s: %s", v.AccountID, v.VolumeID, strings.Join(v.Reasons, "; "))
	}
	b.WriteString("\nleave them out with --exclude")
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
// commits the new manifest only when every copy and check succeeds. With
// ErrPruneIncomplete it also returns the result of the committed backup.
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

	if err := checkSelected(ctx, c.Chain, selected); err != nil {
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
	shared, err := listShared(ctx, c, records, selected, m)
	if err != nil {
		return nil, err
	}

	if !opts.DryRun {
		if err := os.MkdirAll(filepath.Join(opts.Dir, BlobsDir), 0o700); err != nil {
			return nil, fmt.Errorf("create the blob directory: %w", err)
		}
	}
	res := &DumpResult{Volumes: len(selected)}
	d := &dumper{c: c, dir: opts.Dir, dryRun: opts.DryRun, reuse: reusable(opts.Dir, prev), res: res}
	for _, o := range shared {
		obj, err := d.copy(ctx, o)
		if errors.Is(err, errStale) {
			err = fmt.Errorf("%w: %w", ErrChanged, err)
		}
		if err != nil {
			return nil, err
		}
		m.Objects = append(m.Objects, obj)
	}
	for i, v := range selected {
		objs, err := d.volume(ctx, v, len(m.Volumes[i].Snapshots) > 0)
		if err != nil {
			return nil, err
		}
		m.Objects = append(m.Objects, objs...)
	}
	slices.SortFunc(m.Objects, func(a, b Object) int { return strings.Compare(a.Key, b.Key) })
	res.Objects = len(m.Objects)
	for _, o := range m.Objects {
		res.Bytes += o.Size
	}
	if opts.DryRun {
		return res, nil
	}
	if err := syncDir(filepath.Join(opts.Dir, BlobsDir)); err != nil {
		return nil, err
	}

	m.MaxEpoch = MaxEpoch(m.Objects)
	if err := writeManifest(opts.Dir, m); err != nil {
		return nil, err
	}
	res.Unnamed, res.UnnamedBytes, err = pruneBlobs(opts.Dir, m)
	if err != nil {
		return res, fmt.Errorf("%w: %w", ErrPruneIncomplete, err)
	}
	return res, nil
}

func now(opts DumpOptions) time.Time {
	if opts.Now != nil {
		return opts.Now()
	}
	return time.Now()
}

// checkSelected refuses when a selected volume is not available or in-use,
// or has no map head.
func checkSelected(ctx context.Context, chain ChainReader, selected []ebsmetadata.Volume) error {
	var failed []NotClosed
	for _, v := range selected {
		var reasons []string
		if !dumpable(v.State) {
			reasons = append(reasons, "state is "+v.State)
		}
		_, _, err := chain.NewestHead(ctx, v.VolumeID)
		if errors.Is(err, ErrNoMapHead) {
			reasons = append(reasons, "it has no map head, so it is not a format-2 volume")
		} else if err != nil {
			return fmt.Errorf("read the map head of %s: %w", v.VolumeID, err)
		}
		if len(reasons) > 0 {
			failed = append(failed, NotClosed{AccountID: v.TenantID, VolumeID: v.VolumeID, Reasons: reasons})
		}
	}
	if len(failed) > 0 {
		return &RefusedError{Volumes: failed}
	}
	return nil
}

func dumpable(state string) bool {
	return state == ebsmetadata.VolumeStateAvailable || state == ebsmetadata.VolumeStateInUse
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

// listShared finds the dependency prefixes of each selected volume, fills
// m.Volumes, and lists every object under a dependency prefix and every
// snapshot record that the backup holds.
func listShared(ctx context.Context, c Cluster, records *ebsmetadata.Store, selected []ebsmetadata.Volume, m *Manifest) ([]listed, error) {
	w := &walker{chain: c.Chain, volSnap: map[string]string{}, snapSrc: map[string][]string{}}
	isSelected := map[string]bool{}
	for _, v := range selected {
		isSelected[v.VolumeID] = true
	}
	deps := map[string]bool{}
	snapshots := map[string]bool{}
	for _, v := range selected {
		vdeps, snaps, err := w.walk(ctx, v.VolumeID)
		if err != nil {
			return nil, err
		}
		for _, p := range vdeps {
			if !isSelected[p] {
				deps[p] = true
			}
		}
		for _, s := range snaps {
			snapshots[s] = true
		}
		m.Volumes = append(m.Volumes, Volume{AccountID: v.TenantID, VolumeID: v.VolumeID, Encrypted: v.Encrypted, DependsOn: vdeps, Snapshots: []string{}})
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
	for prefix := range deps {
		objs, err := listPrefix(ctx, c, prefix, RoleDependency)
		if err != nil {
			return nil, err
		}
		out = append(out, objs...)
	}
	keys, err := snapshotRecordKeys(ctx, records, snapshots)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		head, err := c.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.Bucket), Key: aws.String(key)})
		if err != nil {
			return nil, fmt.Errorf("read record %s: %w", key, err)
		}
		out = append(out, listed{key: key, size: aws.Int64Value(head.ContentLength), etag: aws.StringValue(head.ETag), role: RoleRecord})
	}
	return out, nil
}

// listPrefix lists every object under prefix.
func listPrefix(ctx context.Context, c Cluster, prefix string, role Role) ([]listed, error) {
	objs, _, err := objectstore.ListAll(ctx, c.Objects, &s3.ListObjectsV2Input{Bucket: aws.String(c.Bucket), Prefix: aws.String(prefix + "/")})
	if err != nil {
		return nil, fmt.Errorf("list prefix %s: %w", prefix, err)
	}
	out := make([]listed, 0, len(objs))
	for _, o := range objs {
		l := listed{key: aws.StringValue(o.Key), size: aws.Int64Value(o.Size), etag: aws.StringValue(o.ETag), role: role}
		if l.etag == "" {
			return nil, fmt.Errorf("the listing of %s gives no ETag", l.key)
		}
		out = append(out, l)
	}
	return out, nil
}

// dumper copies objects into the backup directory, and reuses the blob of
// an object that the previous manifest or this run already holds.
type dumper struct {
	c      Cluster
	dir    string
	dryRun bool
	reuse  map[string]string
	res    *DumpResult
}

// volume copies the objects of the selected volume v at its newest head,
// and reads the head again when an object goes during the copy.
func (d *dumper) volume(ctx context.Context, v ebsmetadata.Volume, snapSource bool) ([]Object, error) {
	for attempt := 1; ; attempt++ {
		objs, err := d.volumeAtHead(ctx, v, snapSource)
		if !errors.Is(err, errStale) {
			return objs, err
		}
		if attempt == maxHeadReads {
			return nil, fmt.Errorf("volume %s: %d head reads each met a deleted or changed object, the last %w: %w", v.VolumeID, attempt, err, ErrChanged)
		}
	}
}

// volumeAtHead copies the head, its map objects, config.json, the chunks of
// the map and the closed record of v. When v is the source of a snapshot in
// the backup, it also copies each listed chunk that still exists.
func (d *dumper) volumeAtHead(ctx context.Context, v ebsmetadata.Volume, snapSource bool) ([]Object, error) {
	headKey, head, err := d.c.Chain.NewestHead(ctx, v.VolumeID)
	if errors.Is(err, ErrNoMapHead) {
		return nil, fmt.Errorf("%w: %w", errStale, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read the map head of %s: %w", v.VolumeID, err)
	}
	mapKeys, err := d.c.Chain.MapObjects(v.VolumeID, headKey, head)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", headKey, err)
	}
	listing, err := listPrefix(ctx, d.c, v.VolumeID, RoleSelected)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]listed, len(listing))
	for _, o := range listing {
		byKey[o.key] = o
	}

	obj, err := d.copyKey(ctx, byKey, headKey)
	if err != nil {
		return nil, err
	}
	out := []Object{obj}
	maps := make([][]byte, len(mapKeys))
	for i, key := range mapKeys {
		data, etag, err := d.fetch(ctx, key)
		if err != nil {
			return nil, err
		}
		maps[i] = data
		obj, err := d.store(key, data, etag, RoleSelected)
		if err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	cfgKey := v.VolumeID + "/config.json"
	cfg, cfgETag, err := d.fetch(ctx, cfgKey)
	if err != nil {
		return nil, err
	}
	if obj, err = d.store(cfgKey, cfg, cfgETag, RoleSelected); err != nil {
		return nil, err
	}
	out = append(out, obj)
	chunks, err := d.c.Chain.MapChunks(v.VolumeID, headKey, head, maps)
	if err != nil {
		return nil, fmt.Errorf("decode the map of %s: %w", headKey, err)
	}
	for _, key := range chunks {
		obj, err := d.copyKey(ctx, byKey, key)
		if err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	if snapSource {
		named := make(map[string]bool, len(chunks))
		for _, key := range chunks {
			named[key] = true
		}
		for _, o := range listing {
			if named[o.key] || !strings.HasPrefix(o.key, v.VolumeID+"/chunks/") {
				continue
			}
			obj, err := d.copy(ctx, o)
			if errors.Is(err, errStale) {
				continue // GC deletes only a chunk that no snapshot names.
			}
			if err != nil {
				return nil, err
			}
			out = append(out, obj)
		}
	}
	if obj, err = d.record(ctx, v, cfg); err != nil {
		return nil, err
	}
	return append(out, obj), nil
}

// record copies the volume record of v as an available volume with no
// attachment.
func (d *dumper) record(ctx context.Context, v ebsmetadata.Volume, cfg []byte) (Object, error) {
	key, err := ebsmetadata.VolumeKey(v.TenantID, v.VolumeID)
	if err != nil {
		return Object{}, err
	}
	data, etag, err := d.fetch(ctx, key)
	if err != nil {
		return Object{}, err
	}
	rec, err := ebsmetadata.UnmarshalVolume(data)
	if err != nil {
		return Object{}, fmt.Errorf("record %s: %w", key, err)
	}
	if rec.VolumeID != v.VolumeID {
		return Object{}, fmt.Errorf("record %s names volume %s: %w", key, rec.VolumeID, ErrChanged)
	}
	if !dumpable(rec.State) {
		return Object{}, fmt.Errorf("volume %s: state is %s: %w", v.VolumeID, rec.State, ErrChanged)
	}
	var state struct {
		VolumeSize uint64 `json:"VolumeSize"`
	}
	if err := json.Unmarshal(viperblock.StateBody(cfg), &state); err != nil {
		return Object{}, fmt.Errorf("decode %s/config.json: %w", v.VolumeID, err)
	}
	if gib := (state.VolumeSize + 1<<30 - 1) >> 30; gib != rec.CapacityGiB {
		return Object{}, fmt.Errorf("volume %s: config.json gives %d bytes, the record %d GiB: %w", v.VolumeID, state.VolumeSize, rec.CapacityGiB, errStale)
	}
	rec.State = ebsmetadata.VolumeStateAvailable
	rec.AttachedInstance, rec.DeviceName = "", ""
	rec.AttachedAt = time.Time{}
	rec.DeleteOnTermination = false
	closed, err := ebsmetadata.MarshalVolume(rec)
	if err != nil {
		return Object{}, fmt.Errorf("record %s: %w", key, err)
	}
	return d.store(key, closed, etag, RoleRecord)
}

// copyKey copies key with the size and ETag of the listing or, for a key
// that the listing missed, of a HEAD request.
func (d *dumper) copyKey(ctx context.Context, byKey map[string]listed, key string) (Object, error) {
	o, ok := byKey[key]
	if !ok {
		head, err := d.c.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(d.c.Bucket), Key: aws.String(key)})
		if objectstore.IsNoSuchKeyError(err) {
			return Object{}, fmt.Errorf("%s: %w", key, errStale)
		}
		if err != nil {
			return Object{}, fmt.Errorf("read %s: %w", key, err)
		}
		o = listed{key: key, size: aws.Int64Value(head.ContentLength), etag: aws.StringValue(head.ETag), role: RoleSelected}
	}
	return d.copy(ctx, o)
}

// copy copies the listed object o unless its blob is already held.
func (d *dumper) copy(ctx context.Context, o listed) (Object, error) {
	rk := reuseKey(o.key, o.size, o.etag)
	obj := Object{Key: o.key, Size: o.size, ETag: o.etag, Role: o.role}
	if sum, ok := d.reuse[rk]; ok {
		obj.SHA256 = sum
		return obj, nil
	}
	d.res.Copied++
	d.res.CopiedBytes += o.size
	if d.dryRun {
		return obj, nil
	}
	sum, err := copyObject(ctx, d.c, d.dir, o)
	if err != nil {
		return Object{}, err
	}
	d.reuse[rk] = sum
	obj.SHA256 = sum
	return obj, nil
}

// fetch reads the whole object at key, and its ETag.
func (d *dumper) fetch(ctx context.Context, key string) ([]byte, string, error) {
	resp, err := d.c.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(d.c.Bucket), Key: aws.String(key)})
	if objectstore.IsNoSuchKeyError(err) {
		return nil, "", fmt.Errorf("%s: %w", key, errStale)
	}
	if err != nil {
		return nil, "", fmt.Errorf("get %s: %w", key, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("get %s: %w", key, err)
	}
	return data, aws.StringValue(resp.ETag), nil
}

// store writes data as the blob of key unless that blob is already held.
func (d *dumper) store(key string, data []byte, etag string, role Role) (Object, error) {
	size := int64(len(data))
	rk := reuseKey(key, size, etag)
	obj := Object{Key: key, Size: size, ETag: etag, Role: role}
	if sum, ok := d.reuse[rk]; ok {
		obj.SHA256 = sum
		return obj, nil
	}
	d.res.Copied++
	d.res.CopiedBytes += size
	if d.dryRun {
		return obj, nil
	}
	sum, _, err := writeBlob(d.dir, bytes.NewReader(data))
	if err != nil {
		return Object{}, fmt.Errorf("copy %s: %w", key, err)
	}
	d.reuse[rk] = sum
	obj.SHA256 = sum
	return obj, nil
}

// snapshotRecordKeys are the records of the snapshots in the backup that
// have one.
func snapshotRecordKeys(ctx context.Context, records *ebsmetadata.Store, snapshots map[string]bool) ([]string, error) {
	if len(snapshots) == 0 {
		return nil, nil
	}
	all, err := records.ListAllSnapshotsStrict(ctx)
	if err != nil {
		return nil, fmt.Errorf("list snapshot records: %w", err)
	}
	var keys []string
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
		return "", fmt.Errorf("%s: %w", o.key, errStale)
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

// pruneBlobs deletes the files in blobs/ that m does not name, and counts
// them.
func pruneBlobs(dir string, m *Manifest) (int, int64, error) {
	named := map[string]bool{}
	for _, o := range m.Objects {
		named[o.SHA256] = true
	}
	entries, err := os.ReadDir(filepath.Join(dir, BlobsDir))
	if err != nil {
		return 0, 0, fmt.Errorf("list blobs: %w", err)
	}
	var count int
	var size int64
	for _, e := range entries {
		if named[e.Name()] || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return count, size, err
		}
		if err := os.Remove(filepath.Join(dir, BlobsDir, e.Name())); err != nil {
			return count, size, fmt.Errorf("prune: %w", err)
		}
		count++
		size += fi.Size()
	}
	return count, size, nil
}
