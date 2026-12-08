package vm

import (
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit/deadpid"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorStateVM is an instance in StateError holding a root and a data volume,
// with a QMP client that records whether anything was sent to it.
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
// No guest runs, so nothing is unplugged; the export goes through the same
// unpublish a terminate of a fenced instance uses.
func TestDetachVolume_FencedInstance_Detaches(t *testing.T) {
	v, qmpCalled := errorStateVM(t, fenceStateReasonCode)
	require.NoError(t, hostprocess.WritePidFile(v.ID, deadpid.PID))
	mounter := &fakeVolumeMounter{}
	updater := (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1")
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: updater})
	m.Insert(v)

	device, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)
	assert.False(t, qmpCalled.Load(), "no guest runs in a fenced instance, so nothing is unplugged")
	assert.Equal(t, []string{"vol-1"}, mounter.unmountedOne)
	assert.Empty(t, mounter.abandoned)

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

// The fence kills its guest after it records the state, so a guest whose
// process is still alive refuses the detach until the kill lands.
func TestDetachVolume_FencedInstance_LiveGuestRefused(t *testing.T) {
	v, qmpCalled := errorStateVM(t, fenceStateReasonCode)
	require.NoError(t, hostprocess.WritePidFile(v.ID, os.Getpid()))
	mounter := &fakeVolumeMounter{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, ErrInvalidTransition)
	assert.False(t, qmpCalled.Load())
	assert.Empty(t, mounter.unmountedOne)
}

// A failed release keeps the volume attached, as a failed seal does.
func TestDetachVolume_FencedInstance_ReleaseFailureKeepsAttachment(t *testing.T) {
	v, _ := errorStateVM(t, fenceStateReasonCode)
	require.NoError(t, hostprocess.WritePidFile(v.ID, deadpid.PID))
	mounter := &fakeVolumeMounter{unmountOneErr: assert.AnError}
	updater := (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1")
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: updater})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, assert.AnError)
	assert.Empty(t, updater.snapshot(), "the volume must stay attached when its export was not released")
	got, _ := m.Get("i-1")
	m.Inspect(got, func(v *VM) { assert.Len(t, v.EBSRequests.Requests, 2) })
}

// The boot volume stays undetachable on a fenced instance.
func TestDetachVolume_FencedInstance_RootStillRefused(t *testing.T) {
	v, _ := errorStateVM(t, fenceStateReasonCode)
	m := NewManagerWithDeps(Deps{VolumeMounter: &fakeVolumeMounter{}})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-root", "", false)
	require.ErrorIs(t, err, ErrVolumeNotDetachable)
}

// A StateError instance no fence stopped can be relaunched by the recovery
// retry, so its detach stays refused.
func TestDetachVolume_ErrorStateNotFenced_Refused(t *testing.T) {
	v, _ := errorStateVM(t, "Server.RecoveryFailed")
	mounter := &fakeVolumeMounter{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, ErrInvalidTransition)
	assert.Empty(t, mounter.unmountedOne)
}

// A fence stops the guest for one volume. A second data volume is still
// exported here and can hold the only current writes, so its detach goes
// through the sealing unpublish, never the unsealed abandon.
func TestDetachVolume_FencedInstance_SecondVolumeIsSealed(t *testing.T) {
	v, _ := errorStateVM(t, fenceStateReasonCode)
	v.EBSRequests.Requests = append(v.EBSRequests.Requests, EBSRequest{Name: "vol-2", DeviceName: "/dev/sdg"})
	require.NoError(t, hostprocess.WritePidFile(v.ID, deadpid.PID))
	mounter := &fakeVolumeMounter{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: (&fakeVolumeStateUpdater{}).holding("vol-2", "i-1")})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-2", "", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"vol-2"}, mounter.unmountedOne)
	assert.Empty(t, mounter.abandoned)
}

// The fence's QMP quit path leaves no PID file. A guest whose QMP still answers
// is alive, so the detach waits for it.
func TestDetachVolume_FencedInstance_NoPIDFileButQMPAnswersRefused(t *testing.T) {
	v, qmpCalled := errorStateVM(t, fenceStateReasonCode)
	mounter := &fakeVolumeMounter{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, ErrInvalidTransition)
	assert.True(t, qmpCalled.Load(), "with no PID file the guest is probed over QMP")
	assert.Empty(t, mounter.unmountedOne)
}

// With no PID file and a QMP socket that no longer answers, the guest is gone.
func TestDetachVolume_FencedInstance_NoPIDFileAndQMPGoneDetaches(t *testing.T) {
	v, _ := errorStateVM(t, fenceStateReasonCode)
	v.QMPClient = &qmp.QMPClient{}
	mounter := &fakeVolumeMounter{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1")})
	m.Insert(v)

	_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"vol-1"}, mounter.unmountedOne)
}
