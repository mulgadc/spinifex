package run

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	ebstypes "github.com/aws/aws-sdk-go-v2/service/ebs/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	awsv1 "github.com/aws/aws-sdk-go/aws"
	ec2v1 "github.com/aws/aws-sdk-go/service/ec2"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/datacopy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	testAccount = "000000000001"
	testMigID   = "mig-1"
	testBlock   = 512
	testZone    = "az1"
)

// clock is the injected time of the lease tests.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeVolumes is the Spinifex volume service.
type fakeVolumes struct {
	mu      sync.Mutex
	vols    map[string]*fakeVol
	created int
}

type fakeVol struct {
	state string
	tags  map[string]string
}

func (f *fakeVolumes) CreateVolumeForPreparation(_ context.Context, in *ec2v1.CreateVolumeInput, _ string) (*ec2v1.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created++
	id := fmt.Sprintf("vol-t%d", f.created)
	tags := map[string]string{}
	for _, spec := range in.TagSpecifications {
		for _, tg := range spec.Tags {
			tags[awsv1.StringValue(tg.Key)] = awsv1.StringValue(tg.Value)
		}
	}
	f.vols[id] = &fakeVol{state: "creating", tags: tags}
	return &ec2v1.Volume{VolumeId: awsv1.String(id), State: awsv1.String("creating")}, nil
}

func (f *fakeVolumes) CompleteVolumePreparation(_ context.Context, _, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vols[id].state = "available"
	return nil
}

func (f *fakeVolumes) DescribeVolumes(_ context.Context, in *ec2v1.DescribeVolumesInput, _ string) (*ec2v1.DescribeVolumesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ec2v1.DescribeVolumesOutput{}
	for _, id := range in.VolumeIds {
		v, ok := f.vols[awsv1.StringValue(id)]
		if !ok {
			continue
		}
		vol := &ec2v1.Volume{VolumeId: id, State: awsv1.String(v.state)}
		for k, val := range v.tags {
			vol.Tags = append(vol.Tags, &ec2v1.Tag{Key: awsv1.String(k), Value: awsv1.String(val)})
		}
		out.Volumes = append(out.Volumes, vol)
	}
	return out, nil
}

func (f *fakeVolumes) state(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vols[id].state
}

func (f *fakeVolumes) createdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created
}

// add seeds a volume that an earlier holder made.
func (f *fakeVolumes) add(id, state string, tags map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vols[id] = &fakeVol{state: state, tags: tags}
}

// memTarget is the content of an exported volume.
type memTarget struct {
	mu      sync.Mutex
	data    []byte
	writes  int
	onWrite func(n int)
}

func (m *memTarget) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	m.writes++
	n := m.writes
	copy(m.data[off:], p)
	hook := m.onWrite
	m.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return len(p), nil
}

func (m *memTarget) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copy(p, m.data[off:int64(len(p))+off]), nil
}

func (m *memTarget) Flush() error { return nil }
func (m *memTarget) Close() error { return nil }

func (m *memTarget) writeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

// fakeExports holds the exports of every node.
type fakeExports struct {
	mu       sync.Mutex
	log      []string
	failNode map[string]error
	targets  map[string]*memTarget
	// onWrite is set on each target when it is first made.
	onWrite func(volumeID string, n int)
}

func (f *fakeExports) target(volumeID string) *memTarget {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.targets[volumeID] == nil {
		t := &memTarget{data: make([]byte, 16*testBlock)}
		if f.onWrite != nil {
			t.onWrite = func(n int) { f.onWrite(volumeID, n) }
		}
		f.targets[volumeID] = t
	}
	return f.targets[volumeID]
}

func (f *fakeExports) logged(entry string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.log, entry)
}

// writes counts the block writes to every target.
func (f *fakeExports) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, t := range f.targets {
		n += t.writeCount()
	}
	return n
}

func (f *fakeExports) publishes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.log {
		if strings.HasPrefix(e, "publish:") {
			n++
		}
	}
	return n
}

// nodeExports is the Exports of one node.
type nodeExports struct {
	f    *fakeExports
	node string
}

var _ Exports = nodeExports{}

func (n nodeExports) Publish(_ context.Context, _, volumeID string) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()
	n.f.log = append(n.f.log, "publish:"+volumeID+"@"+n.node)
	return "mem://" + volumeID, nil
}

func (n nodeExports) Unpublish(_ context.Context, _, volumeID, node string) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()
	n.f.log = append(n.f.log, "unpublish:"+volumeID+"@"+node)
	return n.f.failNode[node]
}

type fakeQuota struct{ err error }

func (q fakeQuota) EnforceVolumeCreate(context.Context, string, int) error { return q.err }

// fakeAWS is the customer's AWS account.
type fakeAWS struct {
	mu        sync.Mutex
	snaps     map[string]bool
	snapCalls int
	blocks    map[int32][]byte
	buckets   map[string]map[string][]byte
	gate      *blockGate
	// opened lists the connection of each client that the copy opened.
	opened []connect.Record
}

// blockGate lets a number of block reads pass, then holds every later read
// until the copy is cancelled.
type blockGate struct {
	mu      sync.Mutex
	pass    int
	blocked chan struct{}
}

func (g *blockGate) wait(ctx context.Context) error {
	g.mu.Lock()
	if g.pass > 0 {
		g.pass--
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()
	select {
	case g.blocked <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return context.Cause(ctx)
}

func (f *fakeAWS) CreateSnapshot(_ context.Context, _ *ec2.CreateSnapshotInput, _ ...func(*ec2.Options)) (*ec2.CreateSnapshotOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapCalls++
	id := fmt.Sprintf("snap-aws%d", f.snapCalls)
	f.snaps[id] = true
	return &ec2.CreateSnapshotOutput{SnapshotId: aws.String(id)}, nil
}

func (f *fakeAWS) DescribeSnapshots(_ context.Context, in *ec2.DescribeSnapshotsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ec2.DescribeSnapshotsOutput{}
	for _, id := range in.SnapshotIds {
		if !f.snaps[id] {
			return nil, &smithy.GenericAPIError{Code: "InvalidSnapshot.NotFound"}
		}
		out.Snapshots = append(out.Snapshots, ec2types.Snapshot{SnapshotId: aws.String(id), State: ec2types.SnapshotStateCompleted})
	}
	return out, nil
}

func (f *fakeAWS) snapshotCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapCalls
}

func (f *fakeAWS) ListSnapshotBlocks(context.Context, *ebs.ListSnapshotBlocksInput, ...func(*ebs.Options)) (*ebs.ListSnapshotBlocksOutput, error) {
	out := &ebs.ListSnapshotBlocksOutput{BlockSize: aws.Int32(testBlock), VolumeSize: aws.Int64(1)}
	idx := make([]int32, 0, len(f.blocks))
	for i := range f.blocks {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	for _, i := range idx {
		out.Blocks = append(out.Blocks, ebstypes.Block{BlockIndex: aws.Int32(i), BlockToken: aws.String("t")})
	}
	return out, nil
}

func (f *fakeAWS) GetSnapshotBlock(ctx context.Context, in *ebs.GetSnapshotBlockInput, _ ...func(*ebs.Options)) (*ebs.GetSnapshotBlockOutput, error) {
	f.mu.Lock()
	g := f.gate
	f.mu.Unlock()
	if g != nil {
		if err := g.wait(ctx); err != nil {
			return nil, err
		}
	}
	b := f.blocks[aws.ToInt32(in.BlockIndex)]
	sum := sha256.Sum256(b)
	return &ebs.GetSnapshotBlockOutput{BlockData: io.NopCloser(bytes.NewReader(b)), DataLength: aws.Int32(int32(len(b))),
		Checksum: aws.String(base64.StdEncoding.EncodeToString(sum[:])), ChecksumAlgorithm: ebstypes.ChecksumAlgorithmChecksumAlgorithmSha256}, nil
}

func (f *fakeAWS) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	for k, b := range f.buckets[aws.ToString(in.Bucket)] {
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k), Size: aws.Int64(int64(len(b)))})
	}
	return out, nil
}

func (f *fakeAWS) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b := f.buckets[aws.ToString(in.Bucket)][aws.ToString(in.Key)]
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b)), ContentLength: aws.Int64(int64(len(b)))}, nil
}

func (f *fakeAWS) GetObjectTagging(context.Context, *s3.GetObjectTaggingInput, ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error) {
	return &s3.GetObjectTaggingOutput{}, nil
}

// fakeLocal is the Spinifex gateway and S3 endpoint as the caller.
type fakeLocal struct {
	mu         sync.Mutex
	dryRunErr  error
	snapCount  int
	images     map[string]fakeImage
	registered int
	lastImage  *ec2.RegisterImageInput
	bucketErr  error
	objects    map[string]map[string][]byte
	// signers lists the access key of each signed target call.
	signers []string
}

// fakeImage is an AMI of the fake gateway.
type fakeImage struct {
	id       string
	snapshot string
	owner    string
	device   string
}

func (f *fakeLocal) CreateSnapshot(context.Context, *ec2.CreateSnapshotInput, ...func(*ec2.Options)) (*ec2.CreateSnapshotOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapCount++
	return &ec2.CreateSnapshotOutput{SnapshotId: aws.String(fmt.Sprintf("snap-loc%d", f.snapCount))}, nil
}

func (f *fakeLocal) DescribeSnapshots(_ context.Context, in *ec2.DescribeSnapshotsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error) {
	out := &ec2.DescribeSnapshotsOutput{}
	for _, id := range in.SnapshotIds {
		out.Snapshots = append(out.Snapshots, ec2types.Snapshot{SnapshotId: aws.String(id), State: ec2types.SnapshotStateCompleted})
	}
	return out, nil
}

func (f *fakeLocal) CreateVolume(context.Context, *ec2.CreateVolumeInput, ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
	return nil, f.dryRunErr
}

func (f *fakeLocal) RegisterImage(_ context.Context, in *ec2.RegisterImageInput, _ ...func(*ec2.Options)) (*ec2.RegisterImageOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registered++
	f.lastImage = in
	id := fmt.Sprintf("ami-t%d", f.registered)
	snap, dev := "", ""
	for _, bd := range in.BlockDeviceMappings {
		if bd.Ebs != nil {
			snap, dev = aws.ToString(bd.Ebs.SnapshotId), aws.ToString(bd.DeviceName)
		}
	}
	f.images[aws.ToString(in.Name)] = fakeImage{id: id, snapshot: snap, owner: "self", device: dev}
	return &ec2.RegisterImageOutput{ImageId: aws.String(id)}, nil
}

func (f *fakeLocal) DescribeImages(_ context.Context, in *ec2.DescribeImagesInput, _ ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ec2.DescribeImagesOutput{}
	for name, im := range f.images {
		if len(in.Owners) > 0 && !slices.Contains(in.Owners, im.owner) {
			continue
		}
		if len(in.Filters) == 1 && slices.Contains(in.Filters[0].Values, name) {
			dev := im.device
			if dev == "" {
				dev = "/dev/sda1"
			}
			out.Images = append(out.Images, ec2types.Image{Name: aws.String(name), ImageId: aws.String(im.id), RootDeviceName: aws.String("/dev/sda1"),
				BlockDeviceMappings: []ec2types.BlockDeviceMapping{{DeviceName: aws.String(dev), Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String(im.snapshot)}}}})
		}
	}
	return out, nil
}

func (f *fakeLocal) CreateBucket(_ context.Context, in *s3.CreateBucketInput, _ ...func(*s3.Options)) (*s3.CreateBucketOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bucketErr != nil {
		return nil, f.bucketErr
	}
	f.objects[aws.ToString(in.Bucket)] = map[string][]byte{}
	return &s3.CreateBucketOutput{}, nil
}

func (f *fakeLocal) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[aws.ToString(in.Bucket)][aws.ToString(in.Key)] = b
	sum := md5.Sum(b)
	return &s3.PutObjectOutput{ETag: aws.String(fmt.Sprintf(`"%x"`, sum))}, nil
}

func (f *fakeLocal) PutObjectTagging(context.Context, *s3.PutObjectTaggingInput, ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error) {
	return &s3.PutObjectTaggingOutput{}, nil
}

func (f *fakeLocal) objectCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, b := range f.objects {
		n += len(b)
	}
	return n
}

func (f *fakeLocal) registeredCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registered
}

type fakeClients struct {
	aws   *fakeAWS
	loc   *fakeLocal
	roles *fakeRoles
}

func (c fakeClients) AWS(rec connect.Record) AWSClients {
	c.aws.mu.Lock()
	c.aws.opened = append(c.aws.opened, rec)
	c.aws.mu.Unlock()
	return AWSClients{EC2: c.aws, EBS: c.aws, S3: func(string) datacopy.ObjectSource { return c.aws }}
}

func (c fakeClients) Local(lc localCredentials) LocalClients {
	s := signedLocal{fakeLocal: c.loc, lc: lc, roles: c.roles}
	return LocalClients{EC2: s, S3: s}
}

// signedLocal is the fake gateway called with one set of credentials. Each
// target call reads them as a signing client does, and the fake STS decides.
type signedLocal struct {
	*fakeLocal

	lc    localCredentials
	roles *fakeRoles
}

func (s signedLocal) sign(ctx context.Context, action string) error {
	c, err := s.lc.provider().Retrieve(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.signers = append(s.signers, c.AccessKeyID)
	s.mu.Unlock()
	if s.roles == nil {
		return nil
	}
	return s.roles.authorize(c.AccessKeyID, action)
}

func (s signedLocal) CreateSnapshot(ctx context.Context, in *ec2.CreateSnapshotInput, o ...func(*ec2.Options)) (*ec2.CreateSnapshotOutput, error) {
	if err := s.sign(ctx, "ec2:CreateSnapshot"); err != nil {
		return nil, err
	}
	return s.fakeLocal.CreateSnapshot(ctx, in, o...)
}

func (s signedLocal) CreateVolume(ctx context.Context, in *ec2.CreateVolumeInput, o ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
	if err := s.sign(ctx, "ec2:CreateVolume"); err != nil {
		return nil, err
	}
	return s.fakeLocal.CreateVolume(ctx, in, o...)
}

func (s signedLocal) RegisterImage(ctx context.Context, in *ec2.RegisterImageInput, o ...func(*ec2.Options)) (*ec2.RegisterImageOutput, error) {
	if err := s.sign(ctx, "ec2:RegisterImage"); err != nil {
		return nil, err
	}
	return s.fakeLocal.RegisterImage(ctx, in, o...)
}

func (s signedLocal) CreateBucket(ctx context.Context, in *s3.CreateBucketInput, o ...func(*s3.Options)) (*s3.CreateBucketOutput, error) {
	if err := s.sign(ctx, "s3:CreateBucket"); err != nil {
		return nil, err
	}
	return s.fakeLocal.CreateBucket(ctx, in, o...)
}

func (s signedLocal) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if err := s.sign(ctx, "s3:PutObject"); err != nil {
		return nil, err
	}
	return s.fakeLocal.PutObject(ctx, in, o...)
}

// fakeSessions continues the caller's identity and counts the calls.
type fakeSessions struct{ n *atomic.Int64 }

func (f fakeSessions) ContinueSession(string, string, string, string) (*v1sts.Credentials, error) {
	if f.n != nil {
		f.n.Add(1)
	}
	return &v1sts.Credentials{AccessKeyId: awsv1.String("AKIA"), SecretAccessKey: awsv1.String("s"), SessionToken: awsv1.String("t"),
		Expiration: awsv1.Time(time.Now().Add(time.Hour))}, nil
}

type fakeConnections struct{}

func (fakeConnections) Get(context.Context, string, string) (connect.Record, error) {
	return connect.Record{ConnectionID: "conn-1", AccountID: testAccount, Status: connect.StatusActive, DataRoleARN: "arn:aws:iam::1:role/data"}, nil
}

// harness is one cluster of fakes with the migration bucket.
type harness struct {
	t     *testing.T
	nc    *nats.Conn
	js    jetstream.JetStream
	kv    jetstream.KeyValue
	store *Store
	clock *clock
	vols  *fakeVolumes
	exp   *fakeExports
	aws   *fakeAWS
	loc   *fakeLocal
	quota fakeQuota
	plan  generate.Project
	// roles is the passed-role issuer; nil leaves the executor without one.
	roles *fakeRoles
	// continued counts the caller sessions that the executor opened.
	continued atomic.Int64
	// generated counts the calls of the project generator.
	generated atomic.Int64
	// placed counts the calls of the placement check.
	placed atomic.Int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	h := &harness{t: t, nc: nc, js: js, kv: kv, store: testStore(kv), clock: &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		vols: &fakeVolumes{vols: map[string]*fakeVol{}},
		exp:  &fakeExports{failNode: map[string]error{}, targets: map[string]*memTarget{}},
		aws:  &fakeAWS{snaps: map[string]bool{}, blocks: map[int32][]byte{}, buckets: map[string]map[string][]byte{}},
		loc:  &fakeLocal{dryRunErr: &smithy.GenericAPIError{Code: "DryRunOperation"}, images: map[string]fakeImage{}, objects: map[string]map[string][]byte{}}}
	for i := range 4 {
		h.aws.blocks[int32(i*2)] = bytes.Repeat([]byte{byte(i + 1)}, testBlock)
	}
	h.plan = generate.Project{Files: map[string][]byte{"main.tf": []byte("x")}, Resources: make([]generate.Planned, 3),
		CopyPlan: []generate.CopyItem{
			{Address: "aws_instance.web", SourceVolumeID: "vol-src1", SizeGiB: 1, Root: true, InstanceName: "web", AZ: testZone},
			{Address: "aws_ebs_volume.data", SourceVolumeID: "vol-src2", SizeGiB: 1, AZ: testZone},
		}}
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-1", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{}}))
	return h
}

// gate is the real admission gate of one gateway process of node on the
// harness bus; daemonGate is the same for a daemon process.
func (h *harness) gate(node string) *accounttermination.Gate {
	return &accounttermination.Gate{NC: h.nc, JS: h.js, KV: h.kv, Bucket: connect.Bucket, Node: node, Instance: "inst-" + node,
		Role: migrationv1.RoleGateway, Now: h.clock.Now}
}

func (h *harness) daemonGate(node string) *accounttermination.Gate {
	return &accounttermination.Gate{NC: h.nc, JS: h.js, KV: h.kv, Bucket: connect.Bucket, Node: node, Instance: "inst-" + node,
		Role: migrationv1.RoleDaemon, Now: h.clock.Now}
}

// executor builds the executor of one node.
func (h *harness) executor(node string) *Executor {
	var roles RoleSessions
	if h.roles != nil {
		roles = h.roles
	}
	return &Executor{Store: h.store, Connections: fakeConnections{}, Local: fakeSessions{n: &h.continued}, Roles: roles,
		Clients: fakeClients{aws: h.aws, loc: h.loc, roles: h.roles},
		Volumes: h.vols, Exports: nodeExports{f: h.exp, node: node}, Quota: h.quota,
		Dial: func(_ context.Context, uri string) (BlockConn, error) {
			return h.exp.target(strings.TrimPrefix(uri, "mem://")), nil
		},
		Generate: func(*Assessment, string, string) (*generate.Project, error) {
			h.generated.Add(1)
			p := h.plan
			return &p, nil
		},
		Placement: func(*Assessment) []string {
			h.placed.Add(1)
			var zones []string
			for _, it := range h.plan.CopyPlan {
				if it.AZ != "" && !slices.Contains(zones, it.AZ) {
					zones = append(zones, it.AZ)
				}
			}
			return zones
		},
		NodeID: node, Region: "ap-southeast-2", Zone: testZone, Now: h.clock.Now, FlushEvery: 20 * time.Millisecond,
		Admissions: h.daemonGate(node)}
}

// request records a migration that waits for an executor.
func (h *harness) request(mutate ...func(*Migration)) {
	h.t.Helper()
	m := &Migration{MigrationID: testMigID, AccountID: testAccount, AssessmentID: "asmt-1", ConnectionID: "conn-1",
		Status: StatusRunning, Phase: PhaseCopy, CopyState: CopyRequested, ApplyNode: "gw-1",
		Principal: &Principal{AccountID: testAccount, PrincipalType: "user", UserName: "u"}, Applied: []AppliedResource{}}
	for _, fn := range mutate {
		fn(m)
	}
	require.NoError(h.t, h.store.CreateMigration(h.t.Context(), m))
}

func (h *harness) record() *Migration {
	h.t.Helper()
	m, err := h.store.GetMigration(h.t.Context(), testAccount, testMigID)
	require.NoError(h.t, err)
	return m
}

// expire moves the clock past the lease and the takeover grace.
func (h *harness) expire() { h.clock.Advance(leaseDuration + takeoverGrace + time.Second) }

// resumed records a migration that a holder left with its plan stored: the
// holder claimed it and its lease ended.
func (h *harness) resumed(vols ...VolumeCopy) {
	h.t.Helper()
	h.request(func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch, m.PlanStored = CopyCopying, "node-old", 1, true
		m.LeaseExpiresAt = h.clock.Now().Add(leaseDuration).UnixMilli()
		m.Volumes = vols
	})
	h.expire()
}

func (h *harness) wantSourceContent(volumeID string) {
	h.t.Helper()
	got := h.exp.target(volumeID)
	got.mu.Lock()
	defer got.mu.Unlock()
	for i, b := range h.aws.blocks {
		require.Equal(h.t, b, got.data[int(i)*testBlock:int(i+1)*testBlock], "block %d of %s", i, volumeID)
	}
}

// testStore is a store on kv with an object store in memory.
func testStore(kv jetstream.KeyValue) *Store {
	return &Store{KV: kv, Objects: objectstore.NewMemoryObjectStore(), Bucket: "spinifex-platform"}
}
