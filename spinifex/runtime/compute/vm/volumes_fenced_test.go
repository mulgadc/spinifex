package vm

import (
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorStateVM is an instance in StateError holding one data volume, with a
// QMP client that records whether anything was sent to it.
func errorStateVM(t *testing.T, reason string) (*VM, *atomic.Bool) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var qmpCalled atomic.Bool
	qmpClient, cancel := newMockQMPClientWithEvents(t, func(qmp.QMPCommand, *mockQMPServer) map[string]any {
		qmpCalled.Store(true)
		return nil
	})
	t.Cleanup(cancel)
	inst := &ec2.Instance{
		BlockDeviceMappings: []*ec2.InstanceBlockDeviceMapping{
			{DeviceName: aws.String("/dev/sda1"), Ebs: &ec2.EbsInstanceBlockDevice{VolumeId: aws.String("vol-root")}},
			{DeviceName: aws.String("/dev/sdf"), Ebs: &ec2.EbsInstanceBlockDevice{VolumeId: aws.String("vol-1")}},
		},
	}
	if reason != "" {
		inst.StateReason = &ec2.StateReason{Code: aws.String(reason)}
	}
	return &VM{
		ID:        "i-1",
		Status:    StateError,
		Instance:  inst,
		QMPClient: qmpClient,
		EBSRequests: EBSRequests{Requests: []EBSRequest{
			{Name: "vol-root", Boot: true, DeviceName: "/dev/sda1"},
			{Name: "vol-1", DeviceName: "/dev/sdf"},
		}},
	}, &qmpCalled
}

// A fenced instance shows stopped, and AWS detaches from a stopped instance.
// This node's copy is stale, so the export goes without a seal.
func TestDetachVolume_FencedInstance_AbandonsWithoutSeal(t *testing.T) {
	v, qmpCalled := errorStateVM(t, fenceStateReasonCode)
	mounter := &fakeVolumeMounter{}
	updater := &fakeVolumeStateUpdater{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: updater})
	m.Insert(v)

	device, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)
	assert.False(t, qmpCalled.Load(), "no guest runs in StateError, so nothing is unplugged")
	assert.Empty(t, mounter.unmountedOne, "a seal would publish the stale copy over the lease winner's")
	assert.Equal(t, []string{"vol-1"}, mounter.abandonedOne)

	calls := updater.snapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "available", calls[0].State)

	got, _ := m.Get("i-1")
	m.Inspect(got, func(v *VM) {
		require.Len(t, v.EBSRequests.Requests, 1)
		assert.Equal(t, "vol-root", v.EBSRequests.Requests[0].Name)
		require.Len(t, v.Instance.BlockDeviceMappings, 1)
		assert.Equal(t, "vol-root", aws.StringValue(v.Instance.BlockDeviceMappings[0].Ebs.VolumeId))
		assert.Equal(t, StateError, v.Status, "a detach must not change the instance state")
		assert.True(t, VolumeFenced(v.Instance), "a detach must keep the fence reason")
	})
}

// An instance in StateError that no fence stopped was last written by this
// node, so its export is sealed as a running detach seals it.
func TestDetachVolume_ErrorStateNotFenced_Seals(t *testing.T) {
	v, qmpCalled := errorStateVM(t, "Server.RecoveryFailed")
	mounter := &fakeVolumeMounter{}
	updater := &fakeVolumeStateUpdater{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: updater})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.NoError(t, err)
	assert.False(t, qmpCalled.Load())
	assert.Equal(t, []string{"vol-1"}, mounter.unmountedOne)
	assert.Empty(t, mounter.abandonedOne)
}

// A failed release keeps the volume attached, as a failed seal does.
func TestDetachVolume_FencedInstance_ReleaseFailureKeepsAttachment(t *testing.T) {
	v, _ := errorStateVM(t, fenceStateReasonCode)
	mounter := &fakeVolumeMounter{abandonErr: assert.AnError}
	updater := &fakeVolumeStateUpdater{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: updater})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, assert.AnError)
	assert.Empty(t, updater.snapshot(), "the volume must stay attached when its export was not released")
	got, _ := m.Get("i-1")
	m.Inspect(got, func(v *VM) { assert.Len(t, v.EBSRequests.Requests, 2) })
}

// The boot volume stays undetachable whatever the state.
func TestDetachVolume_FencedInstance_RootStillRefused(t *testing.T) {
	v, _ := errorStateVM(t, fenceStateReasonCode)
	m := NewManagerWithDeps(Deps{VolumeMounter: &fakeVolumeMounter{}})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-root", "", false)
	require.ErrorIs(t, err, ErrVolumeNotDetachable)
}
