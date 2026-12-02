package volume

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errStoreDown = errors.New("store unavailable")

// putScriptStore answers the nth conditional write with script[n]: commit
// writes and then answers err, and a nil step writes and answers success.
type putScriptStore struct {
	*objectstore.MemoryObjectStore

	mu      sync.Mutex
	script  []putStep
	puts    int
	lastKey string
}

type putStep struct {
	commit bool
	err    error
}

func (s *putScriptStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	s.mu.Lock()
	step := putStep{commit: true}
	if s.puts < len(s.script) {
		step = s.script[s.puts]
	}
	s.puts++
	s.lastKey = aws.StringValue(input.Key)
	s.mu.Unlock()
	if !step.commit {
		return nil, step.err
	}
	out, err := s.MemoryObjectStore.PutObjectIf(ctx, input, cond)
	if err == nil && step.err != nil {
		return nil, step.err
	}
	return out, err
}

// arm starts a new script and a new count, so seed writes are not counted.
func (s *putScriptStore) arm(script ...putStep) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script, s.puts = script, 0
}

func scriptedService(t *testing.T) (*VolumeServiceImpl, *putScriptStore) {
	t.Helper()
	mem := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", mem)
	svc.snapshotKV = setupTestVolumeKV(t)
	store := &putScriptStore{MemoryObjectStore: mem}
	svc.metadata = ebsmetadata.NewStore(store, svc.bucketName)
	return svc, store
}

func deleteVol(svc *VolumeServiceImpl, volumeID string) error {
	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String(volumeID)}, testVolAccountID)
	return err
}

func isCode(err error, code string) bool { return awserrors.IsErrorCode(err, code) }

// A delete whose write landed but answered 500 is retried; the retry finds
// deleting and must confirm it by a write before it answers success.
func TestDeleteVolume_RetryConfirmsByAWrite(t *testing.T) {
	svc, store := scriptedService(t)
	seedVolume(t, svc, "vol-confirm00001", "available", "")
	store.arm(putStep{commit: true, err: errStoreDown}, putStep{commit: false, err: errStoreDown})

	require.True(t, isCode(deleteVol(svc, "vol-confirm00001"), awserrors.ErrorServerInternal), "an ambiguous write is not a success")
	assert.Equal(t, volumeStateDeleting, readVolume(t, svc, "vol-confirm00001").State, "the write did land")

	err := deleteVol(svc, "vol-confirm00001")
	assert.Truef(t, isCode(err, awserrors.ErrorServerInternal), "the retry answers success only when its confirming write lands: %v", err)

	require.NoError(t, deleteVol(svc, "vol-confirm00001"), "a confirming write that lands answers success")
}

func TestMarkVolumeAttached_RepeatConfirmsByAWrite(t *testing.T) {
	svc, store := scriptedService(t)
	seedVolume(t, svc, "vol-confirm00002", "available", "")
	attachment := vm.VolumeAttachment{InstanceID: "i-confirm", AttachedAt: time.Unix(1_700_000_000, 0).UTC()}
	store.arm(putStep{commit: true, err: errStoreDown}, putStep{commit: false, err: errStoreDown})

	_, err := svc.MarkVolumeAttached(testVolAccountID, "vol-confirm00002", "/dev/sdf", attachment)
	require.True(t, isCode(err, awserrors.ErrorServerInternal), "got %v", err)
	_, err = svc.MarkVolumeAttached(testVolAccountID, "vol-confirm00002", "/dev/sdf", attachment)
	assert.Truef(t, isCode(err, awserrors.ErrorServerInternal), "a repeated attach whose confirming write fails is not a success: %v", err)

	held, err := svc.MarkVolumeAttached(testVolAccountID, "vol-confirm00002", "/dev/sdf", attachment)
	require.NoError(t, err)
	assert.True(t, held.AttachedAt.Equal(attachment.AttachedAt), "the repeat keeps the attachment that landed")
}

func TestConfirmVolumeAttached(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	t.Run("the holder at its device is confirmed", func(t *testing.T) {
		svc, store := scriptedService(t)
		putAttachment(t, svc, "vol-confirm00003", "in-use", "i-holder", at)
		store.arm()
		require.NoError(t, svc.ConfirmVolumeAttached(testVolAccountID, "vol-confirm00003", "i-holder", "/dev/sdf"))
		assert.Equal(t, 1, store.puts, "the confirmation is a write")
	})
	for name, tc := range map[string]struct{ state, holder, instance, device string }{
		"another instance": {"in-use", "i-holder", "i-other", "/dev/sdf"},
		"another device":   {"in-use", "i-holder", "i-holder", "/dev/sdg"},
		"unattached":       {"available", "", "i-holder", ""},
	} {
		t.Run(name+" is VolumeInUse and never attaches", func(t *testing.T) {
			svc, store := scriptedService(t)
			putAttachment(t, svc, "vol-confirm00004", tc.state, tc.holder, at)
			store.arm()
			err := svc.ConfirmVolumeAttached(testVolAccountID, "vol-confirm00004", tc.instance, tc.device)
			assert.Truef(t, isCode(err, awserrors.ErrorVolumeInUse), "got %v", err)
			assert.Zero(t, store.puts)
			assert.Equal(t, tc.holder, readVolume(t, svc, "vol-confirm00004").AttachedInstance)
		})
	}
	t.Run("a failed confirming write is ServerInternal", func(t *testing.T) {
		svc, store := scriptedService(t)
		putAttachment(t, svc, "vol-confirm00005", "in-use", "i-holder", at)
		store.arm(putStep{commit: false, err: errStoreDown})
		err := svc.ConfirmVolumeAttached(testVolAccountID, "vol-confirm00005", "i-holder", "/dev/sdf")
		assert.Truef(t, isCode(err, awserrors.ErrorServerInternal), "got %v", err)
	})
}

// A detach that names an older attachment of the same instance leaves the
// newer one in place.
func TestMarkVolumeDetached_StaleAttachmentOfTheSameInstanceChangesNothing(t *testing.T) {
	svc, _ := scriptedService(t)
	seedVolume(t, svc, "vol-stale0000001", "available", "")
	first := vm.VolumeAttachment{InstanceID: "i-same", AttachedAt: time.Unix(1_700_000_000, 0).UTC()}
	second := vm.VolumeAttachment{InstanceID: "i-same", AttachedAt: first.AttachedAt.Add(time.Minute)}

	_, err := svc.MarkVolumeAttached(testVolAccountID, "vol-stale0000001", "/dev/sdf", first)
	require.NoError(t, err)
	require.NoError(t, svc.MarkVolumeDetached(testVolAccountID, "vol-stale0000001", first))
	_, err = svc.MarkVolumeAttached(testVolAccountID, "vol-stale0000001", "/dev/sdf", second)
	require.NoError(t, err)

	require.NoError(t, svc.MarkVolumeDetached(testVolAccountID, "vol-stale0000001", first), "a stale detach is idempotent")
	v := readVolume(t, svc, "vol-stale0000001")
	assert.Equal(t, "in-use", v.State)
	assert.True(t, v.AttachedAt.Equal(second.AttachedAt), "the second attachment is kept")
}

func TestModifyVolume_RefusesADeletingVolume(t *testing.T) {
	svc, store := scriptedService(t)
	seedVolume(t, svc, "vol-modify000001", volumeStateDeleting, "")
	store.arm()
	_, err := svc.ModifyVolume(context.Background(), &ec2.ModifyVolumeInput{VolumeId: aws.String("vol-modify000001"), Size: aws.Int64(16)}, testVolAccountID)
	assert.Truef(t, isCode(err, awserrors.ErrorIncorrectState), "got %v", err)
	assert.Zero(t, store.puts)
}

// The leak reaper reads a volume attached to a leaked instance; before its
// write the volume moves to another instance. The reaper leaves it alone.
func TestVolumeLeakReaper_SkipsAVolumeAttachedElsewhereSinceItsRead(t *testing.T) {
	svc, store := newRaceVolumeService(t)
	putAttachment(t, svc, "vol-leakrace0001", "in-use", "i-leaked", time.Unix(1_700_000_000, 0).UTC())
	other := ebsmetadata.NewStore(store.ObjectStore, svc.bucketName)
	store.armAfterRead(metadataKey(t, "vol-leakrace0001"), func() {
		_, err := other.UpdateVolume(context.Background(), testVolAccountID, "vol-leakrace0001", func(v *ebsmetadata.Volume) error {
			clearAttachment(v)
			return nil
		})
		require.NoError(t, err)
		_, err = other.UpdateVolume(context.Background(), testVolAccountID, "vol-leakrace0001", func(v *ebsmetadata.Volume) error {
			v.State, v.AttachedInstance, v.DeviceName, v.AttachedAt = "in-use", "i-newowner", "/dev/sdg", time.Now().UTC()
			return nil
		})
		require.NoError(t, err)
	})

	marked, err := svc.NewVolumeLeakReaper(func() (map[string]bool, error) {
		return map[string]bool{"i-leaked": true}, nil
	}).Sweep(context.Background())
	require.NoError(t, err)

	assert.Zero(t, marked)
	v := readVolume(t, svc, "vol-leakrace0001")
	assert.Equal(t, "i-newowner", v.AttachedInstance)
	assert.Empty(t, v.Tags[orphanTagKey], "the new owner's volume is not tagged orphaned")
}

// A terminate releases a document that reads available but still names the
// terminated instance's attachment, with an explicit or an empty State.
func TestTerminate_ClearsAnAttachmentOnAnAvailableDocument(t *testing.T) {
	for _, state := range []string{"available", ""} {
		for name, terminate := range map[string]func(*VolumeServiceImpl, string) error{
			"detach": func(svc *VolumeServiceImpl, id string) error {
				return svc.DetachVolumeOnTerminate(context.Background(), id, testVolAccountID, "i-stopped", ec2instance.OwedUnpublish{})
			},
			"delete": func(svc *VolumeServiceImpl, id string) error {
				return svc.DeleteVolumeOnTerminate(context.Background(), id, testVolAccountID, "i-stopped", ec2instance.OwedUnpublish{})
			},
		} {
			t.Run(name+"/state "+state, func(t *testing.T) {
				svc, _ := scriptedService(t)
				seedTestProviderVolume(t, svc, "vol-staleavail01", 1)
				putAttachment(t, svc, "vol-staleavail01", state, "i-stopped", time.Unix(1_700_000_000, 0).UTC())

				require.NoError(t, terminate(svc, "vol-staleavail01"))

				v := readVolume(t, svc, "vol-staleavail01")
				assert.Empty(t, v.AttachedInstance)
				assert.Empty(t, v.DeviceName)
				assert.True(t, v.AttachedAt.IsZero())
				if name == "delete" {
					assert.Equal(t, volumeStateDeleting, v.State)
				} else {
					assert.Equal(t, "available", v.State)
				}
			})
		}
	}
}

// restartedService is a new service on the same object store, index and
// provider as prev.
func restartedService(prev *VolumeServiceImpl, mem *objectstore.MemoryObjectStore, kv jetstream.KeyValue) *VolumeServiceImpl {
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", mem)
	svc.snapshotKV = kv
	svc.SetEBSProvider(prev.provider)
	return svc
}

// Verifies: ADR-0003:S7. DeleteVolume stops after each of its writes; a new
// service retries it and sweeps. The volume never returns to available.
func TestDeleteVolume_RestartAtEachWriteBoundary(t *testing.T) {
	setup := func(t *testing.T) (*VolumeServiceImpl, *objectstore.MemoryObjectStore, jetstream.KeyValue) {
		mem := objectstore.NewMemoryObjectStore()
		svc := newTestVolumeServiceWithStore("ap-southeast-2a", mem)
		kv := setupTestVolumeKV(t)
		svc.snapshotKV = kv
		seedVolume(t, svc, "vol-restart00001", "available", "")
		return svc, mem, kv
	}
	stopAfterCAS := func(t *testing.T, svc *VolumeServiceImpl, kv jetstream.KeyValue) {
		// The index check passes, then the index fails before the fence.
		reads := 0
		svc.snapshotKV = &checkThenFailKV{KeyValue: kv, reads: &reads}
		require.Error(t, deleteVol(svc, "vol-restart00001"))
		assert.Equal(t, volumeStateDeleting, readVolume(t, svc, "vol-restart00001").State)
	}

	t.Run("after the compare-and-set, retry then sweep", func(t *testing.T) {
		svc, mem, kv := setup(t)
		stopAfterCAS(t, svc, kv)
		next := restartedService(svc, mem, kv)
		require.NoError(t, deleteVol(next, "vol-restart00001"))
		reclaimed, err := next.NewVolumeReclaimReaper().Sweep(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, reclaimed)
	})
	t.Run("after the compare-and-set, sweep then retry", func(t *testing.T) {
		svc, mem, kv := setup(t)
		stopAfterCAS(t, svc, kv)
		next := restartedService(svc, mem, kv)
		reclaimed, err := next.NewVolumeReclaimReaper().Sweep(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, reclaimed)
		assert.Truef(t, isCode(deleteVol(next, "vol-restart00001"), awserrors.ErrorInvalidVolumeNotFound),
			"a delete of a deleted volume is InvalidVolume.NotFound, as AWS answers")
	})
	t.Run("after the fence, retry then sweep", func(t *testing.T) {
		svc, mem, kv := setup(t)
		require.NoError(t, deleteVol(svc, "vol-restart00001"))
		next := restartedService(svc, mem, kv)
		require.NoError(t, deleteVol(next, "vol-restart00001"))
		reclaimed, err := next.NewVolumeReclaimReaper().Sweep(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, reclaimed)
	})
	t.Run("before the compare-and-set", func(t *testing.T) {
		svc, mem, kv := setup(t)
		svc.metadata = ebsmetadata.NewStore(&putScriptStore{MemoryObjectStore: mem, script: []putStep{{commit: false, err: errStoreDown}}}, svc.bucketName)
		require.Error(t, deleteVol(svc, "vol-restart00001"))
		next := restartedService(svc, mem, kv)
		assert.Equal(t, "available", readVolume(t, next, "vol-restart00001").State)
		reclaimed, err := next.NewVolumeReclaimReaper().Sweep(context.Background())
		require.NoError(t, err)
		assert.Zero(t, reclaimed)
		assert.True(t, providerHolds(t, next, "vol-restart00001"))
	})
}

// checkThenFailKV answers the delete's index check and fails every later
// index operation.
type checkThenFailKV struct {
	jetstream.KeyValue

	reads *int
}

func (k *checkThenFailKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	*k.reads++
	if *k.reads == 1 {
		return k.KeyValue.Get(ctx, key)
	}
	return nil, errStoreDown
}

func (k *checkThenFailKV) Create(context.Context, string, []byte, ...jetstream.KVCreateOpt) (uint64, error) {
	return 0, errStoreDown
}

func (k *checkThenFailKV) Update(context.Context, string, []byte, uint64) (uint64, error) {
	return 0, errStoreDown
}

// Verifies: ADR-0003:S2. Two deletes record deleting and stop before their
// fences; a snapshot is recorded and deleted; then each fences, in both
// orders. The volume stays deleting and is reclaimed once no snapshot names it.
func TestDeleteVolume_DelayedFencesOfTwoDeletes(t *testing.T) {
	for name, order := range map[string][]int{"A then B": {0, 1}, "B then A": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			mem := objectstore.NewMemoryObjectStore()
			kv := setupTestVolumeKV(t)
			a := newTestVolumeServiceWithStore("ap-southeast-2a", mem)
			a.snapshotKV = kv
			seedVolume(t, a, "vol-twofence0001", "available", "")
			b := restartedService(a, mem, kv)

			for _, svc := range []*VolumeServiceImpl{a, b} {
				reads := 0
				svc.snapshotKV = &checkThenFailKV{KeyValue: kv, reads: &reads}
				require.Error(t, deleteVol(svc, "vol-twofence0001"))
				svc.snapshotKV = kv
				assert.Equal(t, volumeStateDeleting, readVolume(t, svc, "vol-twofence0001").State)
			}

			_, err := kv.Put(context.Background(), "vol-twofence0001", []byte(`["snap-between"]`))
			require.NoError(t, err)
			_, err = kv.Put(context.Background(), "vol-twofence0001", []byte(`[]`))
			require.NoError(t, err)

			for _, i := range order {
				svc := []*VolumeServiceImpl{a, b}[i]
				err := svc.fenceVolumeForDelete(context.Background(), testVolAccountID, "vol-twofence0001")
				assert.Truef(t, err == nil || isCode(err, awserrors.ErrorServerInternal), "got %v", err)
				assert.Equal(t, volumeStateDeleting, readVolume(t, svc, "vol-twofence0001").State)
			}

			reclaimed, err := a.NewVolumeReclaimReaper().Sweep(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 1, reclaimed)
		})
	}
}

// A failed create deletes the provider volume only when no document can
// name it.
// A failed write may land later, so every failed create keeps the provider
// volume; the orphan listing shows one that no document names.
func TestCreateVolume_KeepsTheProviderVolumeAfterAFailedWrite(t *testing.T) {
	for name, step := range map[string]putStep{
		"ambiguous, document present": {commit: true, err: errStoreDown},
		"ambiguous, document absent":  {commit: false, err: errStoreDown},
		"refused":                     {commit: false, err: objectstore.ErrPreconditionFailed},
	} {
		t.Run(name, func(t *testing.T) {
			svc, store := scriptedService(t)
			store.arm(step)
			_, err := svc.CreateVolume(context.Background(), &ec2.CreateVolumeInput{
				Size: aws.Int64(1), AvailabilityZone: aws.String("ap-southeast-2a"),
			}, testVolAccountID)
			require.Truef(t, isCode(err, awserrors.ErrorServerInternal), "got %v", err)
			require.NotEmpty(t, store.lastKey)
			volumeID := strings.TrimSuffix(path.Base(store.lastKey), ".json")
			assert.True(t, providerHolds(t, svc, volumeID))
		})
	}
}

type countingCreateProvider struct {
	ebsprovider.EBSProvider

	creates int
}

func (p *countingCreateProvider) CreateVolume(ctx context.Context, req ebsprovider.CreateVolumeRequest) (*ebsprovider.Volume, error) {
	p.creates++
	return p.EBSProvider.CreateVolume(ctx, req)
}

// plainStore hides the memory store's conditional write.
type plainStore struct{ objectstore.ObjectStore }

func TestCreateVolume_NoConditionalWritesFailsBeforeAllocation(t *testing.T) {
	svc, _ := scriptedService(t)
	counting := &countingCreateProvider{EBSProvider: svc.provider}
	svc.SetEBSProvider(counting)
	svc.metadata = ebsmetadata.NewStore(plainStore{objectstore.NewMemoryObjectStore()}, svc.bucketName)

	_, err := svc.CreateVolume(context.Background(), &ec2.CreateVolumeInput{
		Size: aws.Int64(1), AvailabilityZone: aws.String("ap-southeast-2a"),
	}, testVolAccountID)

	require.Truef(t, isCode(err, awserrors.ErrorServerInternal), "got %v", err)
	assert.Zero(t, counting.creates)
}

// expandHookProvider runs hook inside the first ExpandVolume, after the
// provider grew the volume and before the caller writes the document.
type expandHookProvider struct {
	ebsprovider.EBSProvider

	hook func()
}

func (p *expandHookProvider) ExpandVolume(ctx context.Context, req ebsprovider.ExpandVolumeRequest) (*ebsprovider.Volume, error) {
	out, err := p.EBSProvider.ExpandVolume(ctx, req)
	if hook := p.hook; hook != nil {
		p.hook = nil
		hook()
	}
	return out, err
}

func modifySize(svc *VolumeServiceImpl, volumeID string, size int64) error {
	_, err := svc.ModifyVolume(context.Background(), &ec2.ModifyVolumeInput{VolumeId: aws.String(volumeID), Size: aws.Int64(size)}, testVolAccountID)
	return err
}

// A 12 GiB expansion pauses after the provider call while a 16 GiB one
// finishes. The document keeps 16 GiB.
func TestModifyVolume_ASmallerExpansionDoesNotShrinkALargerOne(t *testing.T) {
	svc, _ := scriptedService(t)
	seedVolume(t, svc, "vol-grow00000001", "available", "")
	hooked := &expandHookProvider{EBSProvider: svc.provider}
	hooked.hook = func() { require.NoError(t, modifySize(svc, "vol-grow00000001", 16)) }
	svc.SetEBSProvider(hooked)

	require.NoError(t, modifySize(svc, "vol-grow00000001", 12))

	assert.Equal(t, uint64(16), readVolume(t, svc, "vol-grow00000001").CapacityGiB)
}

// A volume deleted after the expansion's check is not written back.
func TestModifyVolume_RefusesAVolumeDeletedAfterItsCheck(t *testing.T) {
	svc, _ := scriptedService(t)
	seedVolume(t, svc, "vol-grow00000002", "available", "")
	hooked := &expandHookProvider{EBSProvider: svc.provider}
	hooked.hook = func() { require.NoError(t, deleteVol(svc, "vol-grow00000002")) }
	svc.SetEBSProvider(hooked)

	err := modifySize(svc, "vol-grow00000002", 12)

	assert.Truef(t, isCode(err, awserrors.ErrorIncorrectState), "got %v", err)
	v := readVolume(t, svc, "vol-grow00000002")
	assert.Equal(t, volumeStateDeleting, v.State)
	assert.Equal(t, uint64(8), v.CapacityGiB)
}
