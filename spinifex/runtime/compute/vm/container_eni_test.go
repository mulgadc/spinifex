package vm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	guestENI  = "eni-0aaa"
	guestENI2 = "eni-0bbb"
	guestMAC  = "02:00:00:00:00:0a"
)

// runningGuestWithSlots is a running gb10 guest whose persisted slot map holds
// held, with the slot pool a launch fills.
func runningGuestWithSlots(t *testing.T, r *containerRig, held map[string]int) *VM {
	t.Helper()
	v := containerVM()
	v.Status = StateRunning
	v.ENIRequests.AttachedByENIID = held
	r.m.Insert(v)
	r.m.initContainerENISlots(v)
	return v
}

func useHostLinks(t *testing.T, present map[string]bool) {
	t.Helper()
	orig := hostLinkExists
	hostLinkExists = func(name string) bool { return present[name] }
	t.Cleanup(func() { hostLinkExists = orig })
}

func TestContainerENIAttachPlumbsAVethIntoTheGuest(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)

	res, err := r.m.HotPlugENIAt(t.Context(), v, guestENI, guestMAC, testSubnetID, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Slot)
	assert.Equal(t, []string{TapDeviceName(guestENI) + " br-imds eth1 /proc/1/root/run/netns/spx-" + containerID + " " + guestMAC + " 9000"}, r.plumber.veths)
	assert.Equal(t, map[string]int{guestENI: 1}, v.ENIRequests.AttachedByENIID)

	again, err := r.m.HotPlugENIAt(t.Context(), v, guestENI, guestMAC, testSubnetID, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, again.Slot)
	assert.Len(t, r.plumber.veths, 1, "a repeated attach plumbs nothing")
}

func TestContainerENIAttachReturnsTheSlotOnFailure(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)
	r.plumber.vethErr = errors.New("no such netns")

	_, err := r.m.HotPlugENIAt(t.Context(), v, guestENI, guestMAC, testSubnetID, 0)
	require.Error(t, err)
	assert.Empty(t, v.ENIRequests.AttachedByENIID)
	assert.ElementsMatch(t, []int{1, 2, 3}, v.ENIRequests.AvailableSlots)
}

func TestContainerENIAttachOverTheLimit(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, map[string]int{"eni-1": 1, "eni-2": 2, "eni-3": 3})

	_, err := r.m.HotPlugENIAt(t.Context(), v, guestENI, guestMAC, testSubnetID, 0)
	assert.ErrorIs(t, err, ErrAttachmentLimitExceeded)
	assert.Empty(t, r.plumber.veths)
}

// The persisted map outlives a stop, so the launch keeps its slots out of the
// pool and a new attach cannot take a slot an attachment reports.
func TestContainerLaunchReservesHeldSlots(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, map[string]int{guestENI: 1})
	assert.ElementsMatch(t, []int{2, 3}, v.ENIRequests.AvailableSlots)

	res, err := r.m.HotPlugENIAt(t.Context(), v, guestENI2, guestMAC, testSubnetID, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Slot)
	assert.Equal(t, map[string]int{guestENI: 1, guestENI2: 2}, v.ENIRequests.AttachedByENIID)
}

func TestContainerENIAttachAtTheRequestedIndex(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)

	res, err := r.m.HotPlugENIAt(t.Context(), v, guestENI, guestMAC, testSubnetID, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, res.Slot)
	assert.Equal(t, []string{TapDeviceName(guestENI) + " br-imds eth3 /proc/1/root/run/netns/spx-" + containerID + " " + guestMAC + " 9000"}, r.plumber.veths)
	assert.ElementsMatch(t, []int{1, 2}, v.ENIRequests.AvailableSlots)

	for _, want := range []int{3, 4} {
		_, err = r.m.HotPlugENIAt(t.Context(), v, guestENI2, guestMAC, testSubnetID, want)
		assert.ErrorIs(t, err, ErrAttachmentLimitExceeded, "index %d", want)
	}
	assert.Len(t, r.plumber.veths, 1)
}

func TestContainerAdoptENISlotIf(t *testing.T) {
	yes := func() bool { return true }

	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)
	assert.False(t, r.m.AdoptENISlotIf(v, guestENI, 2, func() bool { return false }), "an ended attachment is not adopted")
	assert.Empty(t, v.ENIRequests.AttachedByENIID)

	assert.True(t, r.m.AdoptENISlotIf(v, guestENI, 2, yes))
	assert.Equal(t, map[string]int{guestENI: 2}, v.ENIRequests.AttachedByENIID)
	assert.False(t, r.m.AdoptENISlotIf(v, guestENI, 3, yes), "a mapped ENI keeps its slot")
	assert.ElementsMatch(t, []int{1, 3}, v.ENIRequests.AvailableSlots)
}

func TestContainerENIDetach(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, map[string]int{guestENI: 2})

	err := r.m.HotUnplugENIIf(t.Context(), v, guestENI, false, func() bool { return false })
	assert.ErrorIs(t, err, ErrENIAttachmentChanged)
	assert.Empty(t, r.plumber.cleanupCalls)

	require.NoError(t, r.m.HotUnplugENI(t.Context(), v, guestENI, false))
	assert.Equal(t, []string{TapDeviceName(guestENI)}, r.plumber.cleanupCalls)
	assert.Empty(t, v.ENIRequests.AttachedByENIID)
	assert.ElementsMatch(t, []int{1, 2, 3}, v.ENIRequests.AvailableSlots)
}

func TestContainerENIReplug(t *testing.T) {
	holds := func() bool { return true }

	t.Run("restores the link in the recorded slot", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, nil)
		useHostLinks(t, nil)
		require.NoError(t, r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, testSubnetID, 2, holds))
		assert.Equal(t, []string{TapDeviceName(guestENI) + " br-imds eth2 /proc/1/root/run/netns/spx-" + containerID + " " + guestMAC + " 9000"}, r.plumber.veths)
		assert.Equal(t, map[string]int{guestENI: 2}, v.ENIRequests.AttachedByENIID)
		assert.ElementsMatch(t, []int{1, 3}, v.ENIRequests.AvailableSlots)
	})
	t.Run("leaves a link that is there", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, map[string]int{guestENI: 2})
		useHostLinks(t, map[string]bool{TapDeviceName(guestENI): true})
		require.NoError(t, r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, testSubnetID, 2, holds))
		assert.Empty(t, r.plumber.veths)
	})
	t.Run("does nothing when the attachment changed", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, nil)
		useHostLinks(t, nil)
		err := r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, testSubnetID, 2, func() bool { return false })
		assert.ErrorIs(t, err, ErrENIAttachmentChanged)
		assert.Empty(t, r.plumber.veths)
		assert.Empty(t, v.ENIRequests.AttachedByENIID)
	})
	t.Run("does nothing when another ENI holds the slot", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, map[string]int{guestENI2: 2})
		useHostLinks(t, nil)
		err := r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, testSubnetID, 2, holds)
		assert.ErrorIs(t, err, ErrENISlotTaken)
		assert.Empty(t, r.plumber.veths)
		assert.Equal(t, map[string]int{guestENI2: 2}, v.ENIRequests.AttachedByENIID)
	})
}

func TestContainerLiveENILinks(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, map[string]int{guestENI: 1, guestENI2: 2})
	useHostLinks(t, map[string]bool{TapDeviceName(guestENI2): true})

	live, err := r.m.ListLiveENIDevices(v)
	require.NoError(t, err)
	assert.Equal(t, map[int]string{2: TapDeviceName(guestENI2)}, live)
}

// TestContainerStaleSnapshotKeepsTheLiveSlot starts from a saved map without
// an interrupted attach whose link is still in the guest: a second attach to
// that slot fails on the link name, and the reconciler then adopts the slot.
func TestContainerStaleSnapshotKeepsTheLiveSlot(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)
	r.plumber.vethErr = errors.New("RTNETLINK answers: File exists")

	_, err := r.m.HotPlugENIAt(t.Context(), v, guestENI2, guestMAC, testSubnetID, 1)
	require.Error(t, err)
	assert.Empty(t, v.ENIRequests.AttachedByENIID)

	r.m.AdoptENISlot(v, guestENI, 1)
	assert.Equal(t, map[string]int{guestENI: 1}, v.ENIRequests.AttachedByENIID)
	assert.ElementsMatch(t, []int{2, 3}, v.ENIRequests.AvailableSlots)
}
