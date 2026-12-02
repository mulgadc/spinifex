package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capacityStartFixture is a stopped instance in the real instance-record bucket,
// started through a service whose launch stops at the volume mount.
type capacityStartFixture struct {
	d       *Daemon
	svc     *ec2instance.InstanceServiceImpl
	id      string
	mounted atomic.Int32
}

func newCapacityStartFixture(t *testing.T, id string) *capacityStartFixture {
	t.Helper()
	d := createFullTestDaemonWithJetStream(t, privateJSNATSURL(t))
	itype := getTestInstanceType(t)
	v := stoppedVMFixture(id, testAccountID)
	v.InstanceType = itype
	v.Instance.InstanceType = aws.String(itype)
	require.NoError(t, d.jsManager.WriteStoppedInstance(id, v))

	f := &capacityStartFixture{d: d, id: id}
	objects := objectstore.NewMemoryObjectStore()
	seedBootVolume(t, objects, d.config.Predastore.Bucket, testAccountID, id)
	mgr := vm.NewManager()
	mgr.SetDeps(vm.Deps{VolumeMounter: &hookVolumeMounter{
		onMount:  func(*vm.VM) { f.mounted.Add(1) },
		mountErr: errors.New("launch stops at the mount"),
	}})
	f.svc = ec2instance.NewInstanceServiceImpl(d.config, d.resourceMgr.instanceTypes, d.natsConn,
		objects, mgr, d.resourceMgr, d.jsManager)
	return f
}

// setViperblockFull makes the viperblock gate report full on every read for
// which full returns true.
func (f *capacityStartFixture) setViperblockFull(full func() bool) {
	rm := f.d.resourceMgr
	rm.mu.Lock()
	defer rm.mu.Unlock()
	const limit = 10 * 768
	rm.readViperblockMem = func() (int64, int64, bool) {
		if full() {
			return limit, limit, true
		}
		return limit, 0, true
	}
}

func (f *capacityStartFixture) start(t *testing.T) error {
	t.Helper()
	_, err := f.svc.StartStoppedInstance(context.Background(),
		&ec2instance.StartStoppedInstanceInput{InstanceID: f.id}, testAccountID)
	return err
}

func (f *capacityStartFixture) revision(t *testing.T) uint64 {
	t.Helper()
	_, rev, err := f.d.jsManager.records.Get(context.Background(), instanceRecordKey(f.id))
	require.NoError(t, err)
	return rev
}

// A start this node has no room for is refused before the claim, so the
// stopped record is never rewritten.
func TestStartStoppedInstance_CapacityRefusalLeavesTheRecordUntouched(t *testing.T) {
	t.Parallel()
	f := newCapacityStartFixture(t, "i-cap-before-claim")
	f.setViperblockFull(func() bool { return true })
	before := f.revision(t)

	err := f.start(t)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, err.Error())
	assert.Equal(t, before, f.revision(t), "the refusal must not change the stopped record")
}

// Verifies: ADR-0003:S7
// Capacity that goes between the claim and the allocation refuses the start,
// and the instance stays stopped and is claimed by the next StartInstances.
func TestStartStoppedInstance_CapacityLostAfterTheClaimStaysStartable(t *testing.T) {
	t.Parallel()
	f := newCapacityStartFixture(t, "i-cap-after-claim")
	var reads atomic.Int32
	f.setViperblockFull(func() bool { return reads.Add(1) > 1 }) // admission sees room, allocate does not

	err := f.start(t)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, err.Error())
	assert.Zero(t, f.mounted.Load(), "the refused start must not reach the launch")
	stopped, err := f.d.jsManager.LoadStoppedInstance(f.id)
	require.NoError(t, err)
	require.NotNil(t, stopped, "the instance must stay in the stopped set")
	assert.Equal(t, vm.StateStopped, stopped.Status)

	f.setViperblockFull(func() bool { return false })
	err = f.start(t)
	require.Error(t, err, "the harness stops the launch at the mount")
	assert.NotEqual(t, awserrors.ErrorIncorrectInstanceState, err.Error(), "the retry must win the claim")
	assert.Equal(t, int32(1), f.mounted.Load(), "the retry claims the instance and launches it")
}
