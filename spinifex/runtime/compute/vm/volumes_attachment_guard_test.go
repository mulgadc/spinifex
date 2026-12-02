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

// A force detach cleared i-1's attachment and i-2 then claimed the volume.
// i-1's guest still holds the disk, so the detach unplugs it there but
// leaves i-2's export and attachment alone.
func TestDetachVolume_StaleMappingWithAnotherInstancesAttachment(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-2"), true)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.NoError(t, err)
	assert.Contains(t, r.qmp.executes(), "device_del")
	assert.Empty(t, r.mounter.unmountedOne, "the export is i-2's")
	assert.Empty(t, r.attached.snapshot(), "no metadata write runs")
	_, mapped := r.mapping(t)
	assert.False(t, mapped)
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

// The disk is unplugged and the write fails: the mapping stays, marked, and
// the retry runs the whole detach again before it clears the attachment.
func TestDetachVolume_FailedWriteKeepsTheMappingForTheRetry(t *testing.T) {
	stateErr := errors.New("predastore unavailable")
	attached := (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1")
	attached.setErr(stateErr)
	r := newGuardRig(t, attached, true)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.ErrorIs(t, err, stateErr)
	req, mapped := r.mapping(t)
	require.True(t, mapped, "the mapping stays for the retry")
	assert.True(t, req.Detaching)
	assert.Equal(t, "i-1", attached.attachmentOf("vol-1").InstanceID, "the failed write cleared nothing")

	attached.setErr(nil)
	device, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)
	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)
	assert.Empty(t, attached.attachmentOf("vol-1").InstanceID, "the retry cleared the attachment")
	assert.Equal(t, 2, countOf(r.qmp.executes(), "device_del"), "the retry unplugs again")
	assert.Equal(t, []string{"vol-1", "vol-1"}, r.mounter.unmountedOne)
	_, mapped = r.mapping(t)
	assert.False(t, mapped)
}

// The earlier clear landed and lost its reply, and i-2 then claimed the
// volume. The retry must not unplug or unpublish i-2's disk.
func TestDetachVolume_RetryAfterALandedClearLeavesTheNewHolder(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-2"), true)
	markForDetach(t, r.m, "vol-1")

	device, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)
	r.requireUntouched(t)
	_, mapped := r.mapping(t)
	assert.False(t, mapped)
	assert.Equal(t, "i-2", r.attached.attachmentOf("vol-1").InstanceID)
}

// A document that names no attachment owns no export here: the disk is
// unplugged and nothing is unpublished or written.
func TestDetachVolume_UnattachedDocumentUnplugsOnly(t *testing.T) {
	r := newGuardRig(t, &fakeVolumeStateUpdater{}, true)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.NoError(t, err)
	assert.Contains(t, r.qmp.executes(), "device_del")
	assert.Empty(t, r.mounter.unmountedOne)
	assert.Empty(t, r.attached.snapshot())
	_, mapped := r.mapping(t)
	assert.False(t, mapped)
}

func TestDetachVolume_NoMappingWritesNothing(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1"), false)

	_, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.ErrorIs(t, err, ErrVolumeNotAttached)
	r.requireUntouched(t)
	assert.Equal(t, "i-1", r.attached.attachmentOf("vol-1").InstanceID)
}

// The mark is kept in memory, so a failing state save neither blocks nor
// fails the detach.
func TestDetachVolume_FailingStateSaveDoesNotBlockTheDetach(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1"), true)
	store := newFakeStateStore()
	store.saveErr = errors.New("disk full")
	r.m.deps.StateStore = store

	device, err := r.m.DetachVolume(t.Context(), "i-1", "vol-1", "", false)

	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)
	assert.Contains(t, r.qmp.executes(), "device_del")
	assert.Equal(t, []string{"vol-1"}, r.mounter.unmountedOne)
	assert.Empty(t, r.attached.attachmentOf("vol-1").InstanceID)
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

// i-2 holds the volume: the attach to i-1 is refused before it publishes, so
// it has nothing to roll back over i-2's export.
func TestAttachVolume_AnotherHolderRefusesBeforeThePublish(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-2"), false)

	_, err := r.m.AttachVolume(t.Context(), "i-1", "vol-1", "/dev/sdf")

	require.ErrorIs(t, err, errVolumeHeldElsewhere)
	require.Len(t, r.attached.snapshot(), 1, "a refused claim makes no release")
	assert.Empty(t, r.qmp.executes())
	assert.Empty(t, r.mounter.mountedOne)
	assert.Empty(t, r.mounter.unmountedOne)
	assert.Equal(t, "i-2", r.attached.attachmentOf("vol-1").InstanceID)
}

// Another attach of i-1 holds the volume at the device. The guest holds the
// disk only while the mapping is not marked for detach.
func TestAttachVolume_RepeatedAttachOfTheSameInstance(t *testing.T) {
	r := newGuardRig(t, (&fakeVolumeStateUpdater{}).holding("vol-1", "i-1"), true)
	held := r.attached.attachmentOf("vol-1")

	device, err := r.m.AttachVolume(t.Context(), "i-1", "vol-1", "/dev/sdf")
	require.NoError(t, err)
	assert.Equal(t, "/dev/sdf", device)

	markForDetach(t, r.m, "vol-1")
	_, err = r.m.AttachVolume(t.Context(), "i-1", "vol-1", "/dev/sdf")
	require.ErrorIs(t, err, ErrVolumeInUse)

	assert.Empty(t, r.qmp.executes())
	assert.Empty(t, r.mounter.mountedOne)
	assert.Empty(t, r.mounter.unmountedOne)
	assert.Equal(t, held, r.attached.attachmentOf("vol-1"))
}

// An unpublish that fails while unwinding leaves the export, so the claim
// stays to keep the volume from a second writer.
func TestAttachVolume_FailedUnwindKeepsTheClaim(t *testing.T) {
	recorder := &qmpRecorder{}
	qmpClient, cancel := newMockQMPClient(t, func(cmd qmp.QMPCommand) map[string]any {
		recorder.record(cmd)
		if cmd.Execute == "blockdev-add" {
			return map[string]any{"error": map[string]any{"class": "GenericError", "desc": "nbd connect failed"}}
		}
		return nil
	})
	t.Cleanup(cancel)
	mounter := &fakeVolumeMounter{mountOneURI: "nbd:unix:/tmp/test.sock", unmountOneErr: errors.New("seal failed")}
	attached := &fakeVolumeStateUpdater{}
	m := NewManagerWithDeps(Deps{VolumeMounter: mounter, VolumeStateUpdater: attached})
	m.Insert(&VM{ID: "i-1", Status: StateRunning, Instance: &ec2.Instance{}, QMPClient: qmpClient})

	_, err := m.AttachVolume(t.Context(), "i-1", "vol-1", "/dev/sdf")

	require.Error(t, err)
	assert.Equal(t, []string{"vol-1"}, mounter.unmountedOne)
	assert.Equal(t, "i-1", attached.attachmentOf("vol-1").InstanceID)
	for _, call := range attached.snapshot() {
		assert.NotEqual(t, "available", call.State, "the claim is not released")
	}
}

// A mapping marked for detach gets no disk at launch and no in-use write
// at launch or reconnect.
func TestLaunch_DropsAMappingMarkedDetaching(t *testing.T) {
	m, mounter, _ := launchTestManager(t)
	attached := &fakeVolumeStateUpdater{}
	m.deps.VolumeStateUpdater = attached
	instance := &VM{ID: "i-1", Status: StatePending, Instance: &ec2.Instance{}}
	instance.EBSRequests.Requests = []EBSRequest{{Name: "vol-1", DeviceName: "/dev/sdf", Detaching: true}, {Name: "vol-2", DeviceName: "/dev/sdg"}}
	m.Insert(instance)

	require.NoError(t, m.markAttachedVolumesInUse(instance))
	calls := attached.snapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "vol-2", calls[0].VolumeID)

	var published []string
	mounter.onMount = func(v *VM) {
		for _, req := range v.EBSRequests.Requests {
			published = append(published, req.Name)
		}
	}
	mounter.mountErr = errors.New("stop after the mount")
	require.Error(t, m.Run(t.Context(), instance))
	assert.Equal(t, []string{"vol-2"}, published)
}

func markForDetach(t *testing.T, m *Manager, volumeID string) {
	t.Helper()
	instance, ok := m.Get("i-1")
	require.True(t, ok)
	markDetaching(instance, volumeID)
}

func countOf(items []string, want string) int {
	n := 0
	for _, item := range items {
		if item == want {
			n++
		}
	}
	return n
}
