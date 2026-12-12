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

// runningGuestWithSlots is a running gb10 guest with the slot pool a launch fills.
func runningGuestWithSlots(t *testing.T, r *containerRig, held map[string]int) *VM {
	t.Helper()
	v := containerVM()
	v.Status = StateRunning
	r.m.Insert(v)
	r.m.deps.AttachedENISlots = func(*VM) (map[string]int, error) { return held, nil }
	require.NoError(t, r.m.initContainerENISlots(v))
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

	res, err := r.m.HotPlugENI(t.Context(), v, guestENI, guestMAC)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Slot)
	assert.Equal(t, []string{TapDeviceName(guestENI) + " br-int ve10c0ffee00000"}, r.plumber.veths)
	assert.Equal(t, []string{"ve10c0ffee00000 spx-" + containerID + " eth1 " + guestMAC + " 9000"}, r.plumber.moves)
	assert.Equal(t, map[string]int{guestENI: 1}, v.ENIRequests.AttachedByENIID)

	again, err := r.m.HotPlugENI(t.Context(), v, guestENI, guestMAC)
	require.NoError(t, err)
	assert.Equal(t, 1, again.Slot)
	assert.Len(t, r.plumber.veths, 1, "a repeated attach plumbs nothing")
}

func TestContainerENIAttachRollsBackAFailedMove(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)
	r.plumber.moveErr = errors.New("no such netns")

	_, err := r.m.HotPlugENI(t.Context(), v, guestENI, guestMAC)
	require.Error(t, err)
	assert.Contains(t, r.plumber.cleanupCalls, TapDeviceName(guestENI))
	assert.Empty(t, v.ENIRequests.AttachedByENIID)
	assert.ElementsMatch(t, []int{1, 2, 3}, v.ENIRequests.AvailableSlots)
}

func TestContainerENIAttachOverTheLimit(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, map[string]int{"eni-1": 1, "eni-2": 2, "eni-3": 3})

	_, err := r.m.HotPlugENI(t.Context(), v, guestENI, guestMAC)
	assert.ErrorIs(t, err, ErrAttachmentLimitExceeded)
	assert.Empty(t, r.plumber.veths)
}

// After a stop the slot map is empty; the launch reserves the recorded slots
// so a new attach cannot take a slot an existing attachment reports.
func TestContainerLaunchReservesRecordedSlots(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, map[string]int{guestENI: 1})

	res, err := r.m.HotPlugENI(t.Context(), v, guestENI2, guestMAC)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Slot)
	assert.Equal(t, map[string]int{guestENI: 1, guestENI2: 2}, v.ENIRequests.AttachedByENIID)
}

func TestContainerLaunchFailsWhenTheAttachmentsCannotBeRead(t *testing.T) {
	r := newContainerRig(t)
	v := containerVM()
	r.m.deps.AttachedENISlots = func(*VM) (map[string]int, error) { return nil, errors.New("kv down") }
	assert.Error(t, r.m.initContainerENISlots(v))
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
		require.NoError(t, r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, 2, holds))
		assert.Equal(t, []string{"ve20c0ffee00000 spx-" + containerID + " eth2 " + guestMAC + " 9000"}, r.plumber.moves)
		assert.Equal(t, map[string]int{guestENI: 2}, v.ENIRequests.AttachedByENIID)
		assert.ElementsMatch(t, []int{1, 3}, v.ENIRequests.AvailableSlots)
	})
	t.Run("leaves a link that is there", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, map[string]int{guestENI: 2})
		useHostLinks(t, map[string]bool{TapDeviceName(guestENI): true})
		require.NoError(t, r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, 2, holds))
		assert.Empty(t, r.plumber.veths)
	})
	t.Run("does nothing when the attachment changed", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, nil)
		useHostLinks(t, nil)
		err := r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, 2, func() bool { return false })
		assert.ErrorIs(t, err, ErrENIAttachmentChanged)
		assert.Empty(t, r.plumber.veths)
		assert.Empty(t, v.ENIRequests.AttachedByENIID)
	})
	t.Run("does nothing when another ENI holds the slot", func(t *testing.T) {
		r := newContainerRig(t)
		v := runningGuestWithSlots(t, r, map[string]int{guestENI2: 2})
		useHostLinks(t, nil)
		err := r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, 2, holds)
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
