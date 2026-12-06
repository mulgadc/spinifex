package vm

//test:in-package — the charge a fence returns is unexported manager state
//(the VM's reservation binding and the resource controller it was taken from).

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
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
