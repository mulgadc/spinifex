package ebsdump

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	ebsviperblock "github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// Hold is a volume lease that a load holds while it writes the volume.
type Hold interface {
	// WriteContext bounds one write to the time the lease is proven held.
	WriteContext() (context.Context, context.CancelFunc)
	// Release gives the lease up, and returns an error if the hold was lost.
	Release(ctx context.Context) error
}

var _ Hold = (*ebsviperblock.VolumeHold)(nil)

// releaseTimeout bounds the release of each hold, also after a cancel.
const releaseTimeout = 10 * time.Second

// LoadOptions controls a load.
type LoadOptions struct {
	Dir     string
	Config  *config.ClusterConfig
	Filters []s3dump.FilterRule
	DryRun  bool
	// MasterKey is the local Viperblock master key, or nil with no key.
	MasterKey *masterkey.Key
}

// LoadedVolume is what a load did to one volume, or would do on a dry run.
type LoadedVolume struct {
	AccountID string
	VolumeID  string
	// Replaced is true when the target had a record of the volume.
	Replaced      bool
	Uploaded      int
	UploadedBytes int64
	Deleted       int
	// RecordChanged reports that the target record changed during the load,
	// so the load restored the data and left the record.
	RecordChanged bool
	// HoldLost is the error of a lease hold that was lost during the load.
	HoldLost error
}

// LoadResult reports a load.
type LoadResult struct {
	// AdvanceTo is the lease revision that the lease stream was advanced to,
	// or must advance to on a dry run. Zero means no advance.
	AdvanceTo        uint64
	Volumes          []LoadedVolume
	DepUploaded      int
	DepUploadedBytes int64
	// Orphans are dependency volume prefixes with no volume record on the
	// target. Nothing deletes them.
	Orphans []string
}

// loadTarget is one selected volume of a load.
type loadTarget struct {
	Volume

	recordKey string
	record    Object
	// etag is the target record's ETag in pass 1, or "" when it had none.
	etag string
	hold Hold
	// mergedConfig is the restored config.json with the target's counters
	// merged in, or nil when the load writes the backup's config.json.
	mergedConfig []byte
	result       *LoadedVolume
}

// snapshotRecord is a snapshot record in the backup that a load writes.
type snapshotRecord struct {
	object   Object
	volumeID string
	ownerID  string
	id       string
}

type loader struct {
	c         Cluster
	b         *Backup
	putter    objectstore.ConditionalPutter
	index     jetstream.KeyValue
	key       *masterkey.Key
	targets   []*loadTarget
	deps      []string
	prefixes  map[string][]Object
	snapshots []snapshotRecord
	res       *LoadResult
}

// Load restores the selected volumes of the backup in opts.Dir. Pass 1 only
// reads; pass 2 advances the lease stream, holds each existing target, and
// writes objects and records.
func Load(ctx context.Context, c Cluster, opts LoadOptions) (*LoadResult, error) {
	if err := CheckProvider(opts.Config); err != nil {
		return nil, err
	}
	filter, err := s3dump.NewFilter(s3dump.Source{}, opts.Filters)
	if err != nil {
		return nil, err
	}
	unlock, err := LockDir(opts.Dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := ReadBackup(opts.Dir)
	if err != nil {
		return nil, err
	}
	if b.Manifest.Provider != Provider {
		return nil, fmt.Errorf("the backup is from provider %q; load restores only %s", b.Manifest.Provider, Provider)
	}
	putter, ok := c.Objects.(objectstore.ConditionalPutter)
	if !ok {
		return nil, errors.New("the object store cannot write conditionally")
	}
	l := &loader{c: c, b: b, putter: putter, key: opts.MasterKey, res: &LoadResult{}}
	if err := l.pass1(ctx, filter); err != nil {
		return nil, err
	}
	if opts.DryRun {
		if err := l.diffAll(ctx); err != nil {
			return nil, err
		}
		return l.result(), nil
	}
	if err := l.pass2(ctx); err != nil {
		return l.result(), err
	}
	return l.result(), nil
}

func (l *loader) result() *LoadResult {
	for _, t := range l.targets {
		l.res.Volumes = append(l.res.Volumes, *t.result)
	}
	return l.res
}

func (l *loader) pass1(ctx context.Context, filter *s3dump.Filter) error {
	if err := l.selectVolumes(filter); err != nil {
		return err
	}
	if err := l.verifyBlobs(); err != nil {
		return err
	}
	if err := l.checkRecords(); err != nil {
		return err
	}
	if err := l.checkKey(); err != nil {
		return err
	}
	if err := l.checkAccounts(); err != nil {
		return err
	}
	if err := l.checkLeaseStream(ctx); err != nil {
		return err
	}
	index, err := l.c.JS.KeyValue(ctx, snapshot.KVBucketVolumeSnapshots)
	if err != nil {
		return fmt.Errorf("open the snapshot index %s: %w", snapshot.KVBucketVolumeSnapshots, err)
	}
	l.index = index
	if err := l.checkTargets(ctx); err != nil {
		return err
	}
	return l.findOrphans(ctx)
}

// selectVolumes applies the filters and groups the objects that the load
// writes by prefix.
func (l *loader) selectVolumes(filter *s3dump.Filter) error {
	m := l.b.Manifest
	selected := map[string]bool{}
	depSet := map[string]bool{}
	for _, v := range m.Volumes {
		if !filter.Match(v.AccountID, v.VolumeID) {
			continue
		}
		key, err := ebsmetadata.VolumeKey(v.AccountID, v.VolumeID)
		if err != nil {
			return err
		}
		selected[v.VolumeID] = true
		for _, d := range v.DependsOn {
			depSet[d] = true
		}
		l.targets = append(l.targets, &loadTarget{Volume: v, recordKey: key,
			result: &LoadedVolume{AccountID: v.AccountID, VolumeID: v.VolumeID}})
	}
	if len(l.targets) == 0 {
		return errors.New("no volume in the backup matches the filters")
	}
	for d := range depSet {
		if !selected[d] {
			l.deps = append(l.deps, d)
		}
	}
	slices.Sort(l.deps)

	volumeRecords := map[string]bool{}
	for _, v := range m.Volumes {
		if key, err := ebsmetadata.VolumeKey(v.AccountID, v.VolumeID); err == nil {
			volumeRecords[key] = true
		}
	}
	records := map[string]Object{}
	l.prefixes = map[string][]Object{}
	for _, o := range m.Objects {
		if o.Role == RoleRecord {
			records[o.Key] = o
			continue
		}
		prefix, _, _ := strings.Cut(o.Key, "/")
		if selected[prefix] || depSet[prefix] {
			l.prefixes[prefix] = append(l.prefixes[prefix], o)
		}
	}
	for _, t := range l.targets {
		o, ok := records[t.recordKey]
		if !ok {
			return fmt.Errorf("the backup holds no record of volume %s", t.VolumeID)
		}
		t.record = o
	}
	for key, o := range records {
		if volumeRecords[key] || !depSet[strings.TrimSuffix(path.Base(key), ".json")] {
			continue
		}
		s, err := l.readSnapshotRecord(o)
		if err != nil {
			return err
		}
		l.snapshots = append(l.snapshots, s)
	}
	slices.SortFunc(l.snapshots, func(a, b snapshotRecord) int { return strings.Compare(a.id, b.id) })
	return nil
}

func (l *loader) readSnapshotRecord(o Object) (snapshotRecord, error) {
	if err := l.b.VerifyBlob(o); err != nil {
		return snapshotRecord{}, err
	}
	data, err := os.ReadFile(l.b.BlobPath(o.SHA256))
	if err != nil {
		return snapshotRecord{}, err
	}
	s, err := ebsmetadata.UnmarshalSnapshot(data)
	if err != nil {
		return snapshotRecord{}, fmt.Errorf("record %s: %w", o.Key, err)
	}
	if key, err := ebsmetadata.SnapshotKey(s.OwnerID, s.SnapshotID); err != nil || key != o.Key {
		return snapshotRecord{}, fmt.Errorf("record %s is not a snapshot record of the backup", o.Key)
	}
	return snapshotRecord{object: o, volumeID: s.VolumeID, ownerID: s.OwnerID, id: s.SnapshotID}, nil
}

func (l *loader) verifyBlobs() error {
	for _, objs := range l.prefixes {
		for _, o := range objs {
			if err := l.b.VerifyBlob(o); err != nil {
				return err
			}
		}
	}
	for _, t := range l.targets {
		if err := l.b.VerifyBlob(t.record); err != nil {
			return err
		}
	}
	return nil
}

// checkRecords refuses a backed-up volume record that does not show a
// closed volume, so a load never publishes an attachment.
func (l *loader) checkRecords() error {
	for _, t := range l.targets {
		v, err := readVolumeBlob(l.b.Dir, t.record)
		if err != nil {
			return err
		}
		if v.VolumeID != t.VolumeID {
			return fmt.Errorf("the backup record of volume %s names volume %s", t.VolumeID, v.VolumeID)
		}
		if reasons := recordReasons(v); len(reasons) > 0 {
			return fmt.Errorf("the backup record of volume %s does not show a closed volume: %s; load restores only an available volume with no attachment",
				t.VolumeID, strings.Join(reasons, "; "))
		}
	}
	return nil
}

func (l *loader) checkKey() error {
	for _, t := range l.targets {
		if !t.Encrypted {
			continue
		}
		if l.key == nil {
			return fmt.Errorf("volume %s is encrypted and this node has no master key", t.VolumeID)
		}
		if l.key.Fingerprint != l.b.Manifest.KeyFingerprint {
			return fmt.Errorf("volume %s is encrypted with master key %s; this node has key %s",
				t.VolumeID, l.b.Manifest.KeyFingerprint, l.key.Fingerprint)
		}
	}
	return nil
}

// checkAccounts refuses unless each owning account is on the target, is
// active and has the name that the backup records.
func (l *loader) checkAccounts() error {
	names := map[string]string{}
	for _, a := range l.b.Manifest.Accounts {
		names[a.AccountID] = a.AccountName
	}
	seen := map[string]bool{}
	for _, t := range l.targets {
		if seen[t.AccountID] {
			continue
		}
		seen[t.AccountID] = true
		want, ok := names[t.AccountID]
		if !ok {
			return fmt.Errorf("the backup records no account %s", t.AccountID)
		}
		a, err := l.c.Accounts.GetAccount(t.AccountID)
		if err != nil {
			return fmt.Errorf("account %s (%s) is not on this cluster; create it before the load: %w", t.AccountID, want, err)
		}
		if a.Status != iamdomain.AccountStatusActive {
			return fmt.Errorf("account %s has status %s; load needs %s", t.AccountID, a.Status, iamdomain.AccountStatusActive)
		}
		if a.AccountName != want {
			return fmt.Errorf("account %s has the name %q on this cluster and %q in the backup", t.AccountID, a.AccountName, want)
		}
	}
	return nil
}

// checkLeaseStream sets AdvanceTo when the lease revisions are not above
// every epoch of the backup, and refuses then when a lease entry exists.
func (l *loader) checkLeaseStream(ctx context.Context) error {
	maxEpoch := l.b.Manifest.MaxEpoch
	if maxEpoch == 0 {
		return nil
	}
	stream, err := l.c.JS.Stream(ctx, "KV_"+LeaseBucket)
	if err != nil {
		return fmt.Errorf("open the lease bucket %s: %w", LeaseBucket, err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("read the lease bucket %s: %w", LeaseBucket, err)
	}
	if info.State.LastSeq >= maxEpoch {
		return nil
	}
	kv, err := l.c.JS.KeyValue(ctx, LeaseBucket)
	if err != nil {
		return fmt.Errorf("open the lease bucket %s: %w", LeaseBucket, err)
	}
	keys, err := kv.Keys(ctx)
	switch {
	case err == nil:
		return fmt.Errorf("the lease revisions (%d) are below the backup's highest epoch (%d), and %d volumes are open; "+
			"load advances the revisions only on a cluster with no open volume", info.State.LastSeq, maxEpoch, len(keys))
	case !errors.Is(err, jetstream.ErrNoKeysFound):
		return fmt.Errorf("list the lease bucket %s: %w", LeaseBucket, err)
	}
	l.res.AdvanceTo = maxEpoch + 1
	return nil
}

// checkTargets reads each selected volume's target record. A volume with a
// record must be closed, and the snapshot index must allow its replace.
func (l *loader) checkTargets(ctx context.Context) error {
	var failed []NotClosed
	for _, t := range l.targets {
		v, etag, err := l.readRecord(ctx, t.recordKey)
		if objectstore.IsNoSuchKeyError(err) {
			continue
		}
		if err != nil {
			return err
		}
		t.etag = etag
		t.result.Replaced = true
		reasons, err := openReasons(ctx, l.c.Markers, v)
		if err != nil {
			return err
		}
		if len(reasons) > 0 {
			failed = append(failed, NotClosed{AccountID: t.AccountID, VolumeID: t.VolumeID, Reasons: reasons})
		}
	}
	if len(failed) > 0 {
		return &NotClosedError{Volumes: failed}
	}
	for _, t := range l.targets {
		if t.etag != "" {
			if err := l.checkSnapshotIndex(ctx, t); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *loader) readRecord(ctx context.Context, key string) (ebsmetadata.Volume, string, error) {
	resp, err := l.c.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(l.c.Bucket), Key: aws.String(key)})
	if err != nil {
		return ebsmetadata.Volume{}, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return ebsmetadata.Volume{}, "", fmt.Errorf("read %s: %w", key, err)
	}
	etag := aws.StringValue(resp.ETag)
	if etag == "" {
		return ebsmetadata.Volume{}, "", fmt.Errorf("record %s was read with no ETag", key)
	}
	v, err := ebsmetadata.UnmarshalVolume(data)
	if err != nil {
		return ebsmetadata.Volume{}, "", fmt.Errorf("record %s: %w", key, err)
	}
	return v, etag, nil
}

// checkSnapshotIndex refuses a replace that would delete the data of a
// snapshot that the backup does not hold.
func (l *loader) checkSnapshotIndex(ctx context.Context, t *loadTarget) error {
	entry, err := l.index.Get(ctx, t.VolumeID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("volume %s: read the snapshot index: %w", t.VolumeID, err)
	}
	var list []string
	if err := json.Unmarshal(entry.Value(), &list); err != nil {
		return fmt.Errorf("volume %s: the snapshot index entry cannot be read: %w", t.VolumeID, err)
	}
	ids, _ := ebsmetadata.SnapshotIDsOf(list)
	for _, id := range ids {
		if !slices.Contains(t.Snapshots, id) {
			return fmt.Errorf("volume %s has snapshot %s, which the backup does not hold; a replace would delete the data that it reads", t.VolumeID, id)
		}
	}
	return nil
}

func (l *loader) findOrphans(ctx context.Context) error {
	all, err := ebsmetadata.NewStore(l.c.Objects, l.c.Bucket).ListAllVolumes(ctx)
	if err != nil {
		return fmt.Errorf("list volume records: %w", err)
	}
	have := map[string]bool{}
	for _, v := range all {
		have[v.VolumeID] = true
	}
	for _, d := range l.deps {
		if strings.HasPrefix(d, "vol-") && !have[d] {
			l.res.Orphans = append(l.res.Orphans, d)
		}
	}
	return nil
}

// prefixChange is what a load writes under one prefix.
type prefixChange struct {
	uploads []Object
	deletes []string
	bytes   int64
}

// diff lists prefix on the target. With addOnly it uploads only absent
// objects; otherwise it also replaces changed objects and deletes the rest.
func (l *loader) diff(ctx context.Context, prefix string, addOnly bool) (prefixChange, error) {
	listed, _, err := objectstore.ListAll(ctx, l.c.Objects, &s3.ListObjectsV2Input{Bucket: aws.String(l.c.Bucket), Prefix: aws.String(prefix + "/")})
	if err != nil {
		return prefixChange{}, fmt.Errorf("list prefix %s: %w", prefix, err)
	}
	have := map[string]*s3.Object{}
	for _, o := range listed {
		have[aws.StringValue(o.Key)] = o
	}
	var ch prefixChange
	named := map[string]bool{}
	for _, o := range l.prefixes[prefix] {
		named[o.Key] = true
		t, ok := have[o.Key]
		if ok && (addOnly || (aws.Int64Value(t.Size) == o.Size && aws.StringValue(t.ETag) == o.ETag)) {
			continue
		}
		ch.uploads = append(ch.uploads, o)
		ch.bytes += o.Size
	}
	if !addOnly {
		for key := range have {
			if !named[key] {
				ch.deletes = append(ch.deletes, key)
			}
		}
		slices.Sort(ch.deletes)
	}
	return ch, nil
}

// diffAll fills the counts of a dry run.
func (l *loader) diffAll(ctx context.Context) error {
	for _, d := range l.deps {
		ch, err := l.diff(ctx, d, true)
		if err != nil {
			return err
		}
		l.res.DepUploaded += len(ch.uploads)
		l.res.DepUploadedBytes += ch.bytes
	}
	for _, t := range l.targets {
		ch, err := l.diff(ctx, t.VolumeID, false)
		if err != nil {
			return err
		}
		t.result.Uploaded, t.result.UploadedBytes, t.result.Deleted = len(ch.uploads), ch.bytes, len(ch.deletes)
	}
	return nil
}

func (l *loader) pass2(ctx context.Context) (err error) {
	if l.res.AdvanceTo > 0 {
		if err := ebsviperblock.AdvanceLeaseRevisions(ctx, l.c.JS, l.res.AdvanceTo); err != nil {
			return err
		}
	}
	defer func() {
		if rerr := l.releaseAll(ctx); err == nil {
			err = rerr
		}
	}()
	if err := l.holdTargets(ctx); err != nil {
		return err
	}
	if err := l.mergeConfigs(ctx); err != nil {
		return err
	}
	for _, d := range l.deps {
		if err := l.loadDependency(ctx, d); err != nil {
			return err
		}
	}
	for _, t := range l.targets {
		if err := l.loadPrefix(ctx, t); err != nil {
			return err
		}
	}
	if err := l.indexSnapshots(ctx); err != nil {
		return err
	}
	for _, t := range l.targets {
		if err := l.writeVolumeRecord(ctx, t); err != nil {
			return err
		}
	}
	return l.writeSnapshotRecords(ctx)
}

// mergeConfigs merges the counters of each encrypted volume whose target
// has a config.json, before any object write. A state that does not
// authenticate stops the load.
func (l *loader) mergeConfigs(ctx context.Context) error {
	for _, t := range l.targets {
		if !t.Encrypted {
			continue
		}
		configKey := t.VolumeID + "/config.json"
		i := slices.IndexFunc(l.prefixes[t.VolumeID], func(o Object) bool { return o.Key == configKey })
		if i < 0 {
			continue
		}
		resp, err := l.c.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(l.c.Bucket), Key: aws.String(configKey)})
		if objectstore.IsNoSuchKeyError(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("get %s: %w", configKey, err)
		}
		existing, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("get %s: %w", configKey, err)
		}
		restored, err := os.ReadFile(l.b.BlobPath(l.prefixes[t.VolumeID][i].SHA256))
		if err != nil {
			return fmt.Errorf("object %s: %w", configKey, err)
		}
		merged, err := viperblock.MergeRestoredState(t.VolumeID, l.key, restored, existing)
		if err != nil {
			return fmt.Errorf("volume %s: merge config.json: %w", t.VolumeID, err)
		}
		t.mergedConfig = merged
	}
	return nil
}

// holdTargets holds each existing target and checks again that its record,
// dirty marker and snapshot index did not change since pass 1.
func (l *loader) holdTargets(ctx context.Context) error {
	for _, t := range l.targets {
		if t.etag == "" {
			continue
		}
		h, err := l.c.Hold(ctx, t.VolumeID)
		if err != nil {
			return fmt.Errorf("volume %s: hold the lease: %w", t.VolumeID, err)
		}
		t.hold = h
	}
	for _, t := range l.targets {
		if t.etag == "" {
			continue
		}
		_, etag, err := l.readRecord(ctx, t.recordKey)
		if err != nil && !objectstore.IsNoSuchKeyError(err) {
			return err
		}
		if etag != t.etag {
			return fmt.Errorf("volume %s: the record changed after the checks: %w", t.VolumeID, ErrChanged)
		}
		dirty, err := l.c.Markers.Dirty(ctx, t.VolumeID)
		if err != nil {
			return fmt.Errorf("read the dirty marker of %s: %w", t.VolumeID, err)
		}
		if dirty {
			return fmt.Errorf("volume %s: a dirty marker was written after the checks: %w", t.VolumeID, ErrChanged)
		}
		if err := l.checkSnapshotIndex(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// releaseAll releases every hold, also after a cancel, and records each lost
// hold on its volume.
func (l *loader) releaseAll(ctx context.Context) error {
	var lost []string
	for _, t := range l.targets {
		if t.hold == nil {
			continue
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		err := t.hold.Release(rctx)
		cancel()
		t.hold = nil
		if err != nil {
			t.result.HoldLost = err
			lost = append(lost, t.VolumeID)
		}
	}
	if len(lost) > 0 {
		return fmt.Errorf("the lease hold was lost for %s; load these volumes again", strings.Join(lost, ", "))
	}
	return nil
}

// write runs fn with the write context of t's hold, or with ctx when t is
// not held. A lost hold fails the write before it starts.
func (l *loader) write(ctx context.Context, t *loadTarget, fn func(context.Context) error) error {
	if t != nil && t.hold != nil {
		var cancel context.CancelFunc
		ctx, cancel = t.hold.WriteContext()
		defer cancel()
	}
	if ctx.Err() != nil {
		return fmt.Errorf("stopped before the write: %w", context.Cause(ctx))
	}
	return fn(ctx)
}

func (l *loader) putBlob(ctx context.Context, o Object, cond *objectstore.WriteCondition) error {
	f, err := l.b.OpenBlob(o)
	if err != nil {
		return fmt.Errorf("object %s: %w", o.Key, err)
	}
	defer f.Close()
	return l.put(ctx, o.Key, f, o.Size, cond)
}

func (l *loader) put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond *objectstore.WriteCondition) error {
	in := &s3.PutObjectInput{Bucket: aws.String(l.c.Bucket), Key: aws.String(key), Body: body, ContentLength: aws.Int64(size)}
	var err error
	if cond != nil {
		_, err = l.putter.PutObjectIf(ctx, in, *cond)
	} else {
		_, err = l.c.Objects.PutObject(ctx, in)
	}
	if err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}
	return nil
}

// loadDependency adds the objects that are absent under a dependency
// prefix. It never replaces or deletes one.
func (l *loader) loadDependency(ctx context.Context, prefix string) error {
	ch, err := l.diff(ctx, prefix, true)
	if err != nil {
		return err
	}
	for _, o := range ch.uploads {
		err := l.write(ctx, nil, func(ctx context.Context) error {
			return l.putBlob(ctx, o, &objectstore.WriteCondition{IfNoneMatch: true})
		})
		if errors.Is(err, objectstore.ErrPreconditionFailed) {
			continue
		}
		if err != nil {
			return err
		}
		l.res.DepUploaded++
		l.res.DepUploadedBytes += o.Size
	}
	return nil
}

// loadPrefix makes the selected volume's prefix equal to the backup, and
// writes config.json last.
func (l *loader) loadPrefix(ctx context.Context, t *loadTarget) error {
	ch, err := l.diff(ctx, t.VolumeID, false)
	if err != nil {
		return err
	}
	configKey := t.VolumeID + "/config.json"
	var config *Object
	for _, o := range ch.uploads {
		if o.Key == configKey {
			config = &o
			continue
		}
		if err := l.write(ctx, t, func(ctx context.Context) error { return l.putBlob(ctx, o, nil) }); err != nil {
			return fmt.Errorf("volume %s: %w", t.VolumeID, err)
		}
		t.result.Uploaded++
		t.result.UploadedBytes += o.Size
	}
	for _, key := range ch.deletes {
		err := l.write(ctx, t, func(ctx context.Context) error {
			_, err := l.c.Objects.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(l.c.Bucket), Key: aws.String(key)})
			return err
		})
		if err != nil {
			return fmt.Errorf("volume %s: delete %s: %w", t.VolumeID, key, err)
		}
		t.result.Deleted++
	}
	if config == nil {
		return nil
	}
	if err := l.write(ctx, t, func(ctx context.Context) error { return l.putConfig(ctx, t, *config) }); err != nil {
		return fmt.Errorf("volume %s: %w", t.VolumeID, err)
	}
	t.result.Uploaded++
	t.result.UploadedBytes += config.Size
	return nil
}

// putConfig writes config.json, or the merged state when there is one.
func (l *loader) putConfig(ctx context.Context, t *loadTarget, o Object) error {
	if t.mergedConfig == nil {
		return l.putBlob(ctx, o, nil)
	}
	return l.put(ctx, o.Key, bytes.NewReader(t.mergedConfig), int64(len(t.mergedConfig)), nil)
}

// writeVolumeRecord writes a new record only when none exists, and an
// existing one only when it is the record of pass 1.
func (l *loader) writeVolumeRecord(ctx context.Context, t *loadTarget) error {
	cond := objectstore.WriteCondition{IfNoneMatch: true}
	if t.etag != "" {
		cond = objectstore.WriteCondition{IfMatch: t.etag}
	}
	err := l.write(ctx, t, func(ctx context.Context) error {
		r := t.record
		r.Key = t.recordKey
		return l.putBlob(ctx, r, &cond)
	})
	if errors.Is(err, objectstore.ErrPreconditionFailed) || objectstore.IsNoSuchKeyError(err) {
		t.result.RecordChanged = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("volume %s: %w", t.VolumeID, err)
	}
	return nil
}

// indexSnapshots adds the index entry of each backup snapshot whose source
// volume is a selected volume or has a record on the target, and of each
// target snapshot of a selected volume. It runs before any record write.
func (l *loader) indexSnapshots(ctx context.Context) error {
	selected := map[string]bool{}
	for _, t := range l.targets {
		selected[t.AccountID+"/"+t.VolumeID] = true
	}
	for _, s := range l.snapshots {
		if !selected[s.ownerID+"/"+s.volumeID] {
			key, err := ebsmetadata.VolumeKey(s.ownerID, s.volumeID)
			if err != nil {
				return err
			}
			_, err = l.c.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(l.c.Bucket), Key: aws.String(key)})
			if objectstore.IsNoSuchKeyError(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read %s: %w", key, err)
			}
		}
		if err := snapshot.EnsureSnapshotRef(ctx, l.index, s.volumeID, s.id); err != nil {
			return fmt.Errorf("volume %s: add snapshot %s to the snapshot index: %w", s.volumeID, s.id, err)
		}
	}
	return l.indexRestoredSources(ctx)
}

// writeSnapshotRecords writes each snapshot record that is absent on the
// target.
func (l *loader) writeSnapshotRecords(ctx context.Context) error {
	for _, s := range l.snapshots {
		err := l.putBlob(ctx, s.object, &objectstore.WriteCondition{IfNoneMatch: true})
		if err != nil && !errors.Is(err, objectstore.ErrPreconditionFailed) {
			return err
		}
	}
	return nil
}

// indexRestoredSources indexes each snapshot record on the target whose
// source is a selected volume, also a snapshot that an earlier load wrote.
func (l *loader) indexRestoredSources(ctx context.Context) error {
	restored := map[string]bool{}
	var accounts []string
	for _, t := range l.targets {
		restored[t.VolumeID] = true
		if !slices.Contains(accounts, t.AccountID) {
			accounts = append(accounts, t.AccountID)
		}
	}
	store := ebsmetadata.NewStore(l.c.Objects, l.c.Bucket)
	for _, account := range accounts {
		snaps, err := store.ListSnapshotsStrict(ctx, account)
		if err != nil {
			return fmt.Errorf("list the snapshot records of account %s: %w", account, err)
		}
		for _, s := range snaps {
			if !restored[s.VolumeID] {
				continue
			}
			if err := snapshot.EnsureSnapshotRef(ctx, l.index, s.VolumeID, s.SnapshotID); err != nil {
				return err
			}
		}
	}
	return nil
}
