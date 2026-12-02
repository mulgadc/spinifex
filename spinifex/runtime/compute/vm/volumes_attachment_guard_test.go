package vm

import (
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type guardRig struct {
	m        *Manager
	qmp      *qmpRecorder
	mounter  *fakeVolumeMounter
	attached *fakeVolumeStateUpdater
}

// newGuardRig runs i-1 with vol-1 mapped at /dev/sdf when mapped is set.
func newGuardRig(t *testing.T, attached *fakeVolumeStateUpdater, mapped bool) *guardRig {
	t.Helper()
	recorder := &qmpRecorder{}
	qmpClient, cancel := newMockQMPClient(t, func(cmd qmp.QMPCommand) map[string]any {
		recorder.record(cmd)
		return nil
	})
	t.Cleanup(cancel)
	mounter := &fakeVolumeMounter{mountOneURI: "nbd:unix:/tmp/test.sock"}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: attached})
	instance := &VM{ID: "i-1", Status: StateRunning, Instance: &ec2.Instance{}, QMPClient: qmpClient}
	if mapped {
		instance.EBSRequests.Requests = []EBSRequest{{Name: "vol-1", DeviceName: "/dev/sdf"}}
	}
	m.Insert(instance)
	return &guardRig{m: m, qmp: recorder, mounter: mounter, attached: attached}
}

func (r *guardRig) mapping(t *testing.T) (EBSRequest, bool) {
	t.Helper()
	instance, ok := r.m.Get("i-1")
	require.True(t, ok)
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()
	for _, req := range instance.EBSRequests.Requests {
		if req.Name == "vol-1" {
			return req, true
		}
	}
	return EBSRequest{}, false
}

func (r *guardRig) requireUntouched(t *testing.T) {
	t.Helper()
	assert.Empty(t, r.qmp.executes(), "no unplug step runs")
	assert.Empty(t, r.mounter.unmountedOne, "no unpublish runs")
	assert.Empty(t, r.attached.snapshot(), "no metadata write runs")
}

// A mapping left on i-1 while the document names i-2 is stale; the detach
// must not unplug a disk i-2 holds or clear i-2's attachment.
func TestDetachVolume_StaleMappingWithAnotherInstancesAttachment(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-2"), true)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.ErrorIs(t, err, ErrVolumeNotAttached)
	r.requireUntouched(t)
	assert.Equal(t, "i-2", r.attached.attachmentOf("vol-1").InstanceID)
}

func TestDetachVolume_UnreadableAttachmentUnplugsNothing(t *testing.T) {
	readErr := errors.New("predastore unavailable")
	r := newGuardRig(t, &fakeVolumeStateUpdater{readErr: readErr}, true)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.ErrorIs(t, err, readErr)
	r.requireUntouched(t)
	req, ok := r.mapping(t)
	require.True(t, ok, "the mapping stays")
	assert.False(t, req.Detaching)
}

func TestDetachVolume_MappingFreeRetryWithAnotherDeviceChangesNothing(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1"), false)
	before := r.attached.attachmentOf("vol-1")

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "/dev/sdg", false)

	require.ErrorIs(t, err, ErrVolumeDeviceMismatch)
	r.requireUntouched(t)
	assert.Equal(t, before, r.attached.attachmentOf("vol-1"))
}

// The disk is unplugged and the write fails: the request fails and the
// mapping goes. The retry has no disk to unplug and finishes the write.
func TestDetachVolume_RetryFinishesAFailedMetadataWrite(t *testing.T) {
	stateErr := errors.New("predastore unavailable")
	attached := (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1")
	attached.setErr(stateErr)
	r := newGuardRig(t, attached, true)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, stateErr)
	_, mapped := r.mapping(t)
	assert.False(t, mapped, "the disk is gone, so the mapping goes")
	assert.Equal(t, "i-1", attached.attachmentOf("vol-1").InstanceID, "the failed write cleared nothing")
	unplugSteps := len(r.qmp.executes())

	attached.setErr(nil)
	device, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)
	assert.Empty(t, attached.attachmentOf("vol-1").InstanceID, "the retry cleared the attachment")
	assert.Len(t, r.qmp.executes(), unplugSteps, "the retry unplugs nothing")
}

// A detach marks the mapping before its first unplug step, so a repeated
// attach no longer reads the disk as held by the guest.
func TestDetachVolume_MarksTheMappingDetachingBeforeTheUnplug(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1"), true)
	require.True(t, holds(t, r.m, "i-1", "vol-1", "/dev/sdf"))
	r.mounter.unmountOneErr = errors.New("seal failed")

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.Error(t, err)

	req, ok := r.mapping(t)
	require.True(t, ok, "a failed seal keeps the mapping")
	assert.True(t, req.Detaching)
	assert.False(t, holds(t, r.m, "i-1", "vol-1", "/dev/sdf"))
}

// holds reports whether ConfirmHeldVolume ran its confirm.
func holds(t *testing.T, m *Manager, id, volumeID, device string) bool {
	t.Helper()
	ran := false
	held, err := m.ConfirmHeldVolume(id, volumeID, device, func() error {
		ran = true
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, held, ran, "confirm runs exactly when the volume is held")
	return held
}

func TestConfirmHeldVolume(t *testing.T) {
	r := newGuardRig(t, &fakeVolumeStateUpdater{}, true)
	assert.True(t, holds(t, r.m, "i-1", "vol-1", "/dev/sdf"))
	assert.True(t, holds(t, r.m, "i-1", "vol-1", ""))
	assert.False(t, holds(t, r.m, "i-1", "vol-1", "/dev/sdg"), "another device")
	assert.False(t, holds(t, r.m, "i-1", "vol-2", ""), "another volume")
	assert.False(t, holds(t, r.m, "i-9", "vol-1", ""), "another instance")

	confirmErr := errors.New("confirming write failed")
	held, err := r.m.ConfirmHeldVolume("i-1", "vol-1", "/dev/sdf", func() error { return confirmErr })
	assert.True(t, held)
	assert.ErrorIs(t, err, confirmErr)
}

// A detach that starts while a confirmation runs waits for it, so the
// confirmation never writes after the detach's first unplug step.
func TestConfirmHeldVolume_ADetachWaitsForTheConfirmation(t *testing.T) {
	deviceDel := make(chan struct{}, 1)
	qmpClient, cancel := newMockQMPClient(t, func(cmd qmp.QMPCommand) map[string]any {
		if cmd.Execute == "device_del" {
			deviceDel <- struct{}{}
		}
		return nil
	})
	t.Cleanup(cancel)
	mounter := &fakeVolumeMounter{unmountOneErr: errors.New("seal failed")}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1")})
	instance := &VM{ID: "i-1", Status: StateRunning, Instance: &ec2.Instance{}, QMPClient: qmpClient}
	instance.EBSRequests.Requests = []EBSRequest{{Name: "vol-1", DeviceName: "/dev/sdf"}}
	m.Insert(instance)

	detached := make(chan error, 1)
	held, err := m.ConfirmHeldVolume("i-1", "vol-1", "/dev/sdf", func() error {
		go func() {
			_, err := m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
			detached <- err
		}()
		select {
		case <-deviceDel:
			t.Error("the detach unplugged while the confirmation held the volume")
		case <-time.After(200 * time.Millisecond):
		}
		return nil
	})
	require.True(t, held)
	require.NoError(t, err)

	require.Error(t, <-detached, "the detach runs after the confirmation, and its seal fails")
	assert.False(t, holds(t, m, "i-1", "vol-1", "/dev/sdf"), "the failed detach left the mapping marked")
}

// The attach write is ambiguous; meanwhile the volume holds a later
// attachment of the same instance. The rollback releases only its own.
func TestAttachVolume_AmbiguousWriteRollbackKeepsALaterAttachment(t *testing.T) {
	stateErr := errors.New("volume document write outcome unknown")
	attached := &fakeVolumeStateUpdater{err: stateErr}
	later := VolumeAttachment{InstanceID: "i-1", AttachedAt: time.Now().UTC().Add(time.Hour), Device: "/dev/sdf"}
	attached.onUpdate = func(u volumeStateUpdate) {
		if u.State != "in-use" {
			return
		}
		attached.mu.Lock()
		attached.held = map[string]VolumeAttachment{"vol-1": later}
		attached.err = nil
		attached.mu.Unlock()
	}
	r := newGuardRig(t, attached, false)

	_, err := r.m.AttachVolume(t.Context(), "i-1", "vol-1", "/dev/sdf")

	require.ErrorIs(t, err, stateErr)
	calls := attached.snapshot()
	require.Len(t, calls, 2)
	assert.Equal(t, "available", calls[1].State, "the rollback ran")
	assert.Equal(t, later, attached.attachmentOf("vol-1"), "the later attachment stays")
}
