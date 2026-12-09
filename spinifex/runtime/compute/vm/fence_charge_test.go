package vm

//test:in-package — the charge a fence returns is unexported manager state
//(the VM's reservation binding and the resource controller it was taken from).

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// returnedCount is every return of a charge, to the general pool or to a reservation.
func (f *fakeResourceController) returnedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deallocated) + len(f.released)
}

// chargedFencedGuest is fencedGuest on a node that charged the guest's launch,
// from reservationID when it is set.
func chargedFencedGuest(t *testing.T, volumeID, reservationID string) (*Manager, *VM, *fakeResourceController) {
	t.Helper()
	m, instance, _, _, _ := fencedGuest(t, volumeID)
	res := newFakeResourceController()
	m.deps.Resources = res
	m.Inspect(instance, func(v *VM) {
		v.InstanceType = "t3.micro"
		v.CapacityReservationId = reservationID
	})
	return m, instance, res
}

// TestFenceVolume_ReturnsTheChargeOfAGuestShownGone is the leak: a fenced guest
// kept its vCPU and memory charge, so its own node refused to start it again.
func TestFenceVolume_ReturnsTheChargeOfAGuestShownGone(t *testing.T) {
	m, _, res := chargedFencedGuest(t, "vol-fencecharge", "")

	m.FenceVolume(t.Context(), "vol-fencecharge", "lease moved to node-b")
	waitFenceTeardown(t, m)

	assert.Equal(t, 1, res.deallocateCount("t3.micro"),
		"ADR-0015: a guest the fence killed holds no capacity, so its charge goes back")
}

// TestFenceVolume_ReturnsAReservationSlotAndDropsTheBinding follows the stop and
// crash rule: the slot goes back to its reservation, and a later start charges the
// general pool, so the binding must not survive to return that charge to the reservation.
func TestFenceVolume_ReturnsAReservationSlotAndDropsTheBinding(t *testing.T) {
	m, instance, res := chargedFencedGuest(t, "vol-fencecr", "cr-0123456789abcdef0")

	m.FenceVolume(t.Context(), "vol-fencecr", "lease moved to node-b")
	waitFenceTeardown(t, m)

	assert.Equal(t, []string{"cr-0123456789abcdef0/t3.micro"}, res.released)
	m.Inspect(instance, func(v *VM) {
		assert.Empty(t, v.CapacityReservationId, "the returned slot no longer belongs to this guest")
	})
}

// TestFenceVolume_ALaterTeardownReturnsNothingMore guards the opposite failure:
// a second return of one charge admits a guest the host has no room for.
func TestFenceVolume_ALaterTeardownReturnsNothingMore(t *testing.T) {
	m, instance, res := chargedFencedGuest(t, "vol-fenceonce", "")

	m.FenceVolume(t.Context(), "vol-fenceonce", "lease moved to node-b")
	waitFenceTeardown(t, m)
	m.ForgetSuperseded(instance)

	assert.Equal(t, 1, res.returnedCount(), "ADR-0015: one charge is returned once")
}

// TestClassifyRestoredInstances_AFencedRecordHoldsNoCharge covers a daemon
// restart after a fence: restore charges nothing for the fenced record, so a
// later teardown of it has nothing to return.
func TestClassifyRestoredInstances_AFencedRecordHoldsNoCharge(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	v := &VM{
		ID:           "i-fencedrestored",
		Status:       StateError,
		DesiredState: DesiredRunning,
		InstanceType: "t3.micro",
		Instance: &ec2.Instance{StateReason: &ec2.StateReason{
			Code: aws.String(fenceStateReasonCode), Message: aws.String("lease moved to node-b"),
		}},
	}
	m.Replace(map[string]*VM{v.ID: v})

	require.Empty(t, m.classifyRestoredInstances())
	require.Zero(t, rc.allocateCount("t3.micro"), "restore must leave a fenced record uncharged")
	m.deallocateResources(v)

	assert.Zero(t, rc.returnedCount(), "ADR-0015: a record that holds no charge has nothing to return")
}

func (f *fakeResourceController) takeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.takes
}

// TestFenceVolume_ATerminateAfterTheFenceReturnsNothingMore: the terminate of a
// fenced instance is the usual next request, and must not return the charge again.
func TestFenceVolume_ATerminateAfterTheFenceReturnsNothingMore(t *testing.T) {
	m, instance, res := chargedFencedGuest(t, "vol-fenceterm", "")

	m.FenceVolume(t.Context(), "vol-fenceterm", "lease moved to node-b")
	waitFenceTeardown(t, m)
	require.NoError(t, m.Terminate(instance.ID))

	assert.Equal(t, 1, res.returnedCount(), "ADR-0015: one charge is returned once")
}

// TestFenceVolume_KeepsTheChargeWithoutProofOfExit: QEMU answered quit, but with
// no PID file nothing shows it exited, so its capacity is not offered to another guest.
func TestFenceVolume_KeepsTheChargeWithoutProofOfExit(t *testing.T) {
	m, instance, res := chargedFencedGuest(t, "vol-fencenoproof", "")
	require.NoError(t, hostprocess.RemovePidFile(instance.ID))

	m.FenceVolume(t.Context(), "vol-fencenoproof", "lease moved to node-b")
	waitFenceTeardown(t, m)

	assert.Zero(t, res.returnedCount(), "ADR-0015: a process that may still run keeps its charge")
}

// TestRestartCrashedInstance_EachChargeIsReturnedOnce: a crash returns the
// charge, the restart takes one and its failed launch returns it, so a later
// teardown has nothing left to return.
func TestRestartCrashedInstance_EachChargeIsReturnedOnce(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)
	m.deps.VolumeMounter = &fakeVolumeMounter{mountErr: errors.New("no volume service")}
	require.NoError(t, rc.Allocate("t3.micro"))
	instance := &VM{ID: "i-crashonce", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	m.Insert(instance)

	m.HandleCrash(instance, errors.New("test crash"))
	m.RestartCrashedInstance(instance)
	require.Equal(t, StateError, m.Status(instance), "the restart cannot mount its volume")
	m.ForgetSuperseded(instance)

	assert.Equal(t, rc.takeCount(), rc.returnedCount(), "ADR-0015: each charge taken is returned once")
}

// TestStartCharge_ARestoredBindingIsNotUsedForTheNewCharge: a fenced record
// restored with its old reservation binding starts on the general pool, so the
// charge goes back to the general pool, not to that reservation.
func TestStartCharge_ARestoredBindingIsNotUsedForTheNewCharge(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	v := &VM{
		ID:                    "i-fencedrestoredcr",
		Status:                StateError,
		DesiredState:          DesiredRunning,
		InstanceType:          "t3.micro",
		CapacityReservationId: "cr-0123456789abcdef0",
		Instance:              &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(fenceStateReasonCode)}},
	}
	m.Replace(map[string]*VM{v.ID: v})
	require.Empty(t, m.classifyRestoredInstances())

	need, err := m.StartCharge(v)
	require.NoError(t, err)
	require.True(t, need, "a restored fenced record holds no charge, so a start takes one")
	require.NoError(t, rc.Allocate("t3.micro"))
	require.True(t, m.ChargeTaken(v))
	m.ReleaseCharge(v)

	assert.Equal(t, 1, rc.deallocateCount("t3.micro"), "the general-pool charge goes back to the general pool")
	assert.Empty(t, rc.released, "nothing goes to a reservation this charge never came from")
}

// TestChargeTaken_RefusesAnInstanceATerminateTook: the terminate has returned
// or will return what the guest held, so a charge given to it now would be lost.
func TestChargeTaken_RefusesAnInstanceATerminateTook(t *testing.T) {
	for _, state := range []InstanceState{StateShuttingDown, StateTerminated} {
		t.Run(string(state), func(t *testing.T) {
			m := NewManagerWithDeps(Deps{NodeID: "node-a"})
			v := &VM{ID: "i-terminating", Status: state, InstanceType: "t3.micro"}
			v.chargeReturned.Store(true)
			m.Insert(v)

			assert.False(t, m.ChargeTaken(v))
			assert.True(t, v.chargeReturned.Load(), "the guest still holds no charge")
		})
	}
}
