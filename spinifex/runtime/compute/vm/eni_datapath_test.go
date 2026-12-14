package vm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHotPlugENI_DatapathFailureFailsAndRemovesTheTap(t *testing.T) {
	mgr, v, stub, plumber := newHotPlugTestVMWithPlumber(t, 1)
	plumber.imdsAttachErr = errors.New("ovs-ofctl boom")

	_, err := mgr.HotPlugENIAt(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc", testSubnetID, 0)
	require.Error(t, err)
	assert.Empty(t, stub.Calls(), "no QMP call after a failed datapath install")
	assert.Equal(t, []string{"detach:eni-abc123", "cleanup:" + TapDeviceName("eni-abc123")}, plumber.order)
	assert.Contains(t, v.ENIRequests.AvailableSlots, 1)
	_, known := mgr.hotENIs.get("eni-abc123")
	assert.False(t, known)
}

func TestHotPlugENI_NoSubnetFailsBeforeTheTap(t *testing.T) {
	mgr, v, _, plumber := newHotPlugTestVMWithPlumber(t, 1)

	_, err := mgr.HotPlugENIAt(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc", "", 0)
	require.ErrorIs(t, err, errNoENISubnet)
	assert.Empty(t, plumber.setupCalls)
}

func TestHotUnplugENI_DetachesTheDatapathBeforeTheTap(t *testing.T) {
	mgr, v, _, plumber := newHotPlugTestVMWithPlumber(t, 1)
	_, err := mgr.HotPlugENIAt(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc", testSubnetID, 0)
	require.NoError(t, err)

	require.NoError(t, mgr.HotUnplugENI(t.Context(), v, "eni-abc123", true))
	assert.Equal(t, []string{"detach:eni-abc123", "cleanup:" + TapDeviceName("eni-abc123")}, plumber.order)
	_, known := mgr.hotENIs.get("eni-abc123")
	assert.False(t, known, "a detached ENI is no repair target")
}

func TestContainerENI_AttachInstallsAndDetachRemovesTheDatapath(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)

	_, err := r.m.HotPlugENIAt(t.Context(), v, guestENI, guestMAC, testSubnetID, 0)
	require.NoError(t, err)
	assert.Equal(t, []imdsAttachCall{{eniID: guestENI, mac: guestMAC, subnetID: testSubnetID}}, r.plumber.imdsAttachCalls)

	require.NoError(t, r.m.HotUnplugENI(t.Context(), v, guestENI, false))
	assert.Equal(t, []string{"detach:" + guestENI, "cleanup:" + TapDeviceName(guestENI)}, r.plumber.order)
}

func TestContainerENI_ReplugInstallsTheDatapath(t *testing.T) {
	r := newContainerRig(t)
	v := runningGuestWithSlots(t, r, nil)
	useHostLinks(t, nil)

	require.NoError(t, r.m.ReplugENIIf(t.Context(), v, guestENI, guestMAC, testSubnetID, 2, func() bool { return true }))
	assert.Equal(t, []imdsAttachCall{{eniID: guestENI, mac: guestMAC, subnetID: testSubnetID}}, r.plumber.imdsAttachCalls)
}

func TestCleanupVPCTaps_DetachesHotPluggedENIs(t *testing.T) {
	for _, container := range []bool{false, true} {
		plumber := &fakeNetworkPlumber{}
		m := NewManagerWithDeps(Deps{NetworkPlumber: plumber})
		v := &VM{ID: "i-term", ENIId: "eni-primary", ENIRequests: ENIRequests{AttachedByENIID: map[string]int{"eni-hot": 1}}}
		if container {
			v.InstanceType = "gb10.small"
		}
		m.hotENIs.set("eni-hot", hotENIFact{instanceID: "i-term", mac: "02:00:00:00:00:01", subnetID: testSubnetID})

		m.cleanupVPCTaps(v)
		assert.Contains(t, plumber.imdsDetachCalls, "eni-hot", "container=%v", container)
		assert.Contains(t, plumber.cleanupCalls, TapDeviceName("eni-hot"), "container=%v", container)
		_, known := m.hotENIs.get("eni-hot")
		assert.False(t, known, "container=%v", container)
	}
}

func TestIMDSDatapathTargets_IncludesHotPluggedENIsWithFacts(t *testing.T) {
	m := NewManagerWithDeps(Deps{NetworkPlumber: &fakeNetworkPlumber{}})
	running := imdsTestVM("i-run", "eni-primary", StateRunning)
	stopped := imdsTestVM("i-stop", "eni-stopped", StateStopped)
	m.Insert(running)
	m.Insert(stopped)
	m.hotENIs.set("eni-hot", hotENIFact{instanceID: "i-run", mac: "02:00:00:00:00:01", subnetID: "subnet-hot"})
	m.hotENIs.set("eni-hot-stopped", hotENIFact{instanceID: "i-stop", mac: "02:00:00:00:00:02", subnetID: "subnet-hot"})

	got := map[string]imdsDatapathTarget{}
	for _, tg := range m.imdsDatapathTargets() {
		got[tg.eniID] = tg
	}
	assert.Contains(t, got, "eni-primary")
	assert.Equal(t, imdsDatapathTarget{instanceID: "i-run", eniID: "eni-hot", mac: "02:00:00:00:00:01", subnetID: "subnet-hot", hot: true}, got["eni-hot"])
	assert.NotContains(t, got, "eni-hot-stopped")
	assert.True(t, m.stillIMDSTarget(got["eni-hot"]))

	m.hotENIs.drop("eni-hot")
	assert.False(t, m.stillIMDSTarget(got["eni-hot"]), "a torn-down ENI is not repaired")
}

func TestNoteHotENI_MakesARepairTarget(t *testing.T) {
	plumber := &fakeNetworkPlumber{}
	m := NewManagerWithDeps(Deps{NetworkPlumber: plumber})
	v := imdsTestVM("i-run", "eni-primary", StateRunning)
	m.Insert(v)

	m.NoteHotENI(v, "eni-hot", "02:00:00:00:00:01", "")
	_, known := m.hotENIs.get("eni-hot")
	assert.False(t, known, "no subnet, no target")

	m.NoteHotENI(v, "eni-hot", "02:00:00:00:00:01", "subnet-hot")
	plumber.imdsStates = map[string]IMDSDatapathState{"eni-primary": imdsIntact, "eni-hot": imdsFlushed}
	m.reconcileIMDSDatapaths(t.Context())
	assert.Equal(t, []imdsAttachCall{{eniID: "eni-hot", mac: "02:00:00:00:00:01", subnetID: "subnet-hot"}}, plumber.imdsRepairCalls)
}
