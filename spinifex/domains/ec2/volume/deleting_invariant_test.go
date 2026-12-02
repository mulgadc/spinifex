package volume_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	ec2snapshot "github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	ec2volume "github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	invAccount  = "123456789012"
	invBucket   = "inv-bucket"
	invVolume   = "vol-invariant0001"
	invAttacher = "i-attacher0000001"
	invOther    = "i-otherowner00001"
)

// nthReadStore runs hook once, after the nth read of key returns and before
// the reader sees it, so the reader acts on a document already replaced.
type nthReadStore struct {
	*objectstore.MemoryObjectStore

	mu    sync.Mutex
	key   string
	n     int
	reads int
	hook  func()
}

func (s *nthReadStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := s.MemoryObjectStore.GetObject(ctx, input)
	s.mu.Lock()
	var hook func()
	if aws.StringValue(input.Key) == s.key {
		s.reads++
		if s.reads == s.n {
			hook, s.hook = s.hook, nil
		}
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, err
}

// recordingProvider records every volume the provider is asked to delete.
type recordingProvider struct {
	*ebsprovider.MemoryProvider

	mu      sync.Mutex
	deleted []string
}

func (p *recordingProvider) DeleteVolume(ctx context.Context, req ebsprovider.DeleteVolumeRequest) error {
	p.mu.Lock()
	p.deleted = append(p.deleted, req.VolumeID)
	p.mu.Unlock()
	return p.MemoryProvider.DeleteVolume(ctx, req)
}

type invariantCluster struct {
	deleter  *ec2volume.VolumeServiceImpl
	attacher *ec2volume.VolumeServiceImpl
	stopped  *ec2instance.InstanceServiceImpl
	reads    *nthReadStore
	provider *recordingProvider
	metadata *ebsmetadata.Store
	refs     jetstream.KeyValue
}

func newInvariantCluster(t *testing.T, seed ebsmetadata.Volume) *invariantCluster {
	t.Helper()
	ctx := context.Background()
	_, nc, js := testutil.StartTestJetStream(t)
	refs, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: ec2snapshot.KVBucketVolumeSnapshots})
	require.NoError(t, err)

	mem := objectstore.NewMemoryObjectStore()
	key, err := ebsmetadata.VolumeKey(invAccount, invVolume)
	require.NoError(t, err)
	c := &invariantCluster{
		reads:    &nthReadStore{MemoryObjectStore: mem, key: key},
		provider: &recordingProvider{MemoryProvider: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})},
		metadata: ebsmetadata.NewStore(mem, invBucket),
		refs:     refs,
	}
	cfg := &config.Config{WalDir: t.TempDir(), Predastore: config.PredastoreConfig{Bucket: invBucket}}
	c.deleter = ec2volume.NewVolumeServiceImplWithStore(cfg, c.reads, nc, refs)
	c.deleter.SetEBSProvider(c.provider)
	c.attacher = ec2volume.NewVolumeServiceImplWithStore(cfg, mem, nc, refs)
	c.attacher.SetEBSProvider(c.provider)

	stoppedVM := &vm.VM{
		ID: invAttacher, AccountID: invAccount, Status: vm.StateStopped,
		Instance: &ec2.Instance{InstanceId: aws.String(invAttacher), RootDeviceName: aws.String("/dev/sda1")},
	}
	stoppedVM.EBSRequests.Requests = []vm.EBSRequest{{Name: "vol-root", Boot: true, DeviceName: "/dev/sda1"}}
	c.stopped = ec2instance.NewInstanceServiceImpl(cfg, nil, nil, mem, vm.NewManager(), nil,
		&vmmock.StateStore{Stopped: map[string]*vm.VM{invAttacher: stoppedVM}})

	created, err := c.provider.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: invVolume,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 1 << 30},
	})
	require.NoError(t, err)
	seed.VolumeID, seed.TenantID, seed.CapacityGiB, seed.ProviderHandle = invVolume, invAccount, 1, created.Handle
	require.NoError(t, c.metadata.CreateVolume(ctx, seed))
	return c
}

func (c *invariantCluster) providerDeleted() bool {
	c.provider.mu.Lock()
	defer c.provider.mu.Unlock()
	for _, id := range c.provider.deleted {
		if id == invVolume {
			return true
		}
	}
	return false
}

type attachFunc func(c *invariantCluster) error

var invariantAttachers = map[string]attachFunc{
	"hot attach": func(c *invariantCluster) error {
		_, err := c.attacher.MarkVolumeAttached(invAccount, invVolume, "/dev/sdf",
			vm.VolumeAttachment{InstanceID: invAttacher, AttachedAt: time.Now().UTC()})
		return err
	},
	"stopped attach": func(c *invariantCluster) error {
		_, err := c.stopped.AttachVolumeToStopped(context.Background(), &ec2.AttachVolumeInput{
			InstanceId: aws.String(invAttacher), VolumeId: aws.String(invVolume), Device: aws.String("/dev/sdf"),
		}, invAccount)
		return err
	},
}

// Verifies: ADR-0003:S7. DeleteVolume and an attach race at every read of the
// volume document DeleteVolume makes, and after it returns; then the reclaim
// reaper sweeps. A provider delete never names a volume an attach holds.
func TestS7_DeletingIsEnteredOnlyFromAnUnattachedVolume(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	starts := map[string]ebsmetadata.Volume{
		"available":                      {State: "available"},
		"empty state":                    {},
		"available naming an attachment": {State: "available", AttachedInstance: invOther, DeviceName: "/dev/sdg", AttachedAt: at},
		"in-use":                         {State: "in-use", AttachedInstance: invOther, DeviceName: "/dev/sdg", AttachedAt: at},
		"creating":                       {State: "creating"},
		"deleting":                       {State: "deleting"},
	}
	// 0 runs the attach after DeleteVolume returns; n runs it after read n.
	positions := []int{1, 2, 3, 0}

	for startName, start := range starts {
		for attachName, attach := range invariantAttachers {
			for _, pos := range positions {
				t.Run(fmt.Sprintf("%s/%s/read %d", startName, attachName, pos), func(t *testing.T) {
					c := newInvariantCluster(t, start)
					var attachErr error
					attached := false
					runAttach := func() {
						attached = true
						attachErr = attach(c)
					}
					if pos > 0 {
						c.reads.n, c.reads.hook = pos, runAttach
					}

					_, deleteErr := c.deleter.DeleteVolume(context.Background(),
						&ec2.DeleteVolumeInput{VolumeId: aws.String(invVolume)}, invAccount)
					if !attached {
						runAttach()
					}
					_, err := c.deleter.NewVolumeReclaimReaper().Sweep(context.Background())
					require.NoError(t, err)

					if attachErr == nil {
						assert.Falsef(t, c.providerDeleted(),
							"ADR-0003:S7: the reclaim reaper deleted a volume an acknowledged attach holds; the delete's write won at service_impl.go DeleteVolume (fix: the deleting write must be the compare-and-set that checks the attachment)")
						v, err := c.metadata.GetVolume(context.Background(), invAccount, invVolume)
						require.NoError(t, err)
						assert.Equal(t, invAttacher, v.AttachedInstance)
						assert.Equal(t, "in-use", v.State)
					}
					if deleteErr != nil {
						entry, err := c.refs.Get(context.Background(), invVolume)
						if err == nil {
							assert.NotContains(t, string(entry.Value()), ebsmetadata.SnapshotIndexDeleteFence,
								"a refused delete fences nothing, so a snapshot of the attached volume is not refused")
						}
					}
					if deleteErr == nil {
						assert.Errorf(t, attachErr, "ADR-0003:S7: an attach was acknowledged on a volume whose delete was acknowledged")
						assert.True(t, c.providerDeleted(), "an acknowledged delete with no snapshot is reclaimed")
					}
					// An unattached volume: an attach inside the delete's reads
					// wins, and one after the delete returns is refused.
					if start.AttachedInstance == "" && (start.State == "available" || start.State == "") {
						if pos == 1 || pos == 2 {
							assert.NoError(t, attachErr, "the attach inside the delete's reads wins")
							assert.Error(t, deleteErr, "the delete is refused")
						} else {
							assert.NoError(t, deleteErr, "the delete wins")
							assert.Error(t, attachErr, "the attach after it is refused")
						}
					}
				})
			}
		}
	}
}
