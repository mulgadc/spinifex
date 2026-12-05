package daemon

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerProvider answers the unsealed-writes question from a fixed set, which
// stands in for the dirty markers that name this node.
type markerProvider struct {
	*ebsprovider.MemoryProvider

	held []string
	err  error
}

func (p *markerProvider) HoldsUnsealedWrites(_ context.Context, _ string, volumeIDs []string) ([]string, error) {
	if p.err != nil {
		return nil, p.err
	}
	var held []string
	for _, id := range volumeIDs {
		if slices.Contains(p.held, id) {
			held = append(held, id)
		}
	}
	return held, nil
}

// volumeFencedHere puts a running guest on this node, fences it the way a
// surrendered lease does, and waits for the fence teardown to finish.
func volumeFencedHere(t *testing.T, d *Daemon, id string, volumes ...string) *vm.VM {
	t.Helper()
	requests := make([]vm.EBSRequest, 0, len(volumes))
	for _, volume := range volumes {
		requests = append(requests, vm.EBSRequest{Name: volume})
	}
	instance := &vm.VM{
		ID: id, Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance:    &ec2.Instance{InstanceId: aws.String(id)},
		EBSRequests: vm.EBSRequests{Requests: requests},
	}
	d.vmMgr.Insert(instance)
	guestProcess(t, id)
	require.Equal(t, id, d.vmMgr.FenceVolume(t.Context(), volumes[0],
		"volume lease moved to unknown while this node had the volume open"))
	d.vmMgr.WaitForBackgroundWork()
	require.Equal(t, vm.StateError, d.vmMgr.Status(instance))
	return instance
}

// guestProcess starts a process the fence can kill and records it as id's QEMU.
func guestProcess(t *testing.T, id string) {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	require.NoError(t, hostprocess.WritePidFile(id, cmd.Process.Pid))
}

// heartbeatsConfirmedFor makes the rejoin state show an unbroken run of
// acknowledged heartbeats of length run, ending at now.
func heartbeatsConfirmedFor(d *Daemon, now time.Time, run time.Duration) {
	d.rejoin.confirmedSince.Store(now.Add(-run).UnixNano())
	d.rejoin.confirmedAt.Store(now.UnixNano())
}

// The F6 sequence: a lease surrenders with no new owner, the fence stops the
// guest, and the store answers again. The record still names this node, every
// marker still names this node, so the guest restarts here.
func TestAVolumeFencedGuestRestartsWhenItsVolumesAreStillHeldHere(t *testing.T) {
	s, d, _, _, id := fencedFixture(t)
	now := time.Now()
	heartbeatsConfirmedFor(d, now, time.Minute)

	_, relaunched := d.reconcileAssignments(now)

	assert.Equal(t, 1, relaunched, "a guest fenced with no new owner must run again once the store answers")
	assert.Equal(t, vm.StatePending, s.load(t, id).Status.Status, "the restart moves the record to pending under a CAS")
	d.vmMgr.WaitForBackgroundWork()
}

// fencedFixture is a daemon with one guest it fenced on volumes (its root
// volume when none are named), whose record names it, and whose every marker
// the provider reports held. Each test then breaks one condition.
func fencedFixture(t *testing.T, volumes ...string) (*recoveryStore, *Daemon, *markerProvider, *vm.VM, string) {
	t.Helper()
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	id := "i-fenced"
	s.put(t, id, d.node, "")
	if len(volumes) == 0 {
		volumes = []string{bootVolumeID(id)}
	}
	provider := &markerProvider{MemoryProvider: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}), held: slices.Clone(volumes)}
	d.ebsProvider = provider
	instance := volumeFencedHere(t, d, id, volumes...)
	return s, d, provider, instance, id
}

// updateRecord rewrites the stored record of id through fn.
func updateRecord(t *testing.T, s *recoveryStore, id string, fn func(*vm.InstanceRecord)) {
	t.Helper()
	record := s.load(t, id)
	fn(record)
	require.NoError(t, s.m.records.Set(t.Context(), instanceRecordKey(id), record))
}

// No restart while any volume's marker does not name this node, or while the
// markers cannot be read: another node may have mounted the volume since.
func TestAVolumeFencedGuestIsNotRestartedUnlessEveryMarkerIsHeldHere(t *testing.T) {
	cases := map[string]func(*markerProvider){
		"one of two volumes not held": func(p *markerProvider) { p.held = p.held[:1] },
		"markers unreadable":          func(p *markerProvider) { p.err = errors.New("dirty bucket unavailable") },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			s, d, provider, instance, id := fencedFixture(t, "vol-root-i-fenced", "vol-data-i-fenced")
			change(provider)
			now := time.Now()
			heartbeatsConfirmedFor(d, now, time.Minute)

			_, relaunched := d.reconcileAssignments(now)

			assert.Zero(t, relaunched)
			assert.Equal(t, vm.StateRunning, s.load(t, id).Status.Status, "the record is not touched")
			assert.Equal(t, vm.StateError, d.vmMgr.Status(instance))
		})
	}
}

// Another node won: its record names that node, so the local copy is dropped
// and never restarted.
func TestAVolumeFencedGuestThatMovedIsDropped(t *testing.T) {
	s, d, _, _, id := fencedFixture(t)
	updateRecord(t, s, id, func(r *vm.InstanceRecord) { r.Status.LastNode = "node-3" })
	now := time.Now()
	heartbeatsConfirmedFor(d, now, time.Minute)

	forgotten, relaunched := d.reconcileAssignments(now)

	assert.Equal(t, 1, forgotten)
	assert.Zero(t, relaunched)
	assertVMNotPresent(t, d, id)
	assert.Equal(t, "node-3", s.load(t, id).Status.LastNode)
}

// A customer stop wins over the restart, whether it reached the record or only
// this node's memory.
func TestAVolumeFencedGuestTheCustomerStoppedIsNotRestarted(t *testing.T) {
	t.Run("stop in the record", func(t *testing.T) {
		s, d, _, instance, id := fencedFixture(t)
		updateRecord(t, s, id, func(r *vm.InstanceRecord) { r.Spec.DesiredState = vm.DesiredStopped })
		now := time.Now()
		heartbeatsConfirmedFor(d, now, time.Minute)

		_, relaunched := d.reconcileAssignments(now)

		assert.Zero(t, relaunched)
		assert.Equal(t, vm.StateError, d.vmMgr.Status(instance))
	})
	t.Run("stop only in memory", func(t *testing.T) {
		s, d, _, instance, id := fencedFixture(t)
		d.vmMgr.UpdateState(id, func(v *vm.VM) { v.DesiredState = vm.DesiredStopped })
		now := time.Now()
		heartbeatsConfirmedFor(d, now, time.Minute)

		_, relaunched := d.reconcileAssignments(now)

		assert.Zero(t, relaunched)
		assert.Equal(t, vm.StateRunning, s.load(t, id).Status.Status, "the record is not moved to pending")
		assert.Equal(t, vm.StateError, d.vmMgr.Status(instance))
	})
}

// A terminate that reached the record is never undone by a restart.
func TestAVolumeFencedGuestBeingTerminatedIsNotRestarted(t *testing.T) {
	s, d, _, instance, id := fencedFixture(t)
	deleted := time.Now()
	updateRecord(t, s, id, func(r *vm.InstanceRecord) { r.Metadata.DeletionTimestamp = &deleted })
	now := time.Now()
	heartbeatsConfirmedFor(d, now, time.Minute)

	_, relaunched := d.reconcileAssignments(now)

	assert.Zero(t, relaunched)
	assert.Equal(t, vm.StateError, d.vmMgr.Status(instance))
}

// A guest fenced before this daemon started carries the reason but not the
// mark this process sets, so it stays for the operator.
func TestAGuestFencedBeforeADaemonRestartIsNotRestarted(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	id := "i-restored"
	s.put(t, id, d.node, "")
	root := bootVolumeID(id)
	d.ebsProvider = &markerProvider{MemoryProvider: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}), held: []string{root}}
	d.vmMgr.Insert(&vm.VM{
		ID: id, Status: vm.StateError, DesiredState: vm.DesiredRunning,
		Instance: &ec2.Instance{InstanceId: aws.String(id), StateReason: &ec2.StateReason{
			Code: aws.String("Server.VolumeFenced"), Message: aws.String("volume lease moved to unknown"),
		}},
		EBSRequests: vm.EBSRequests{Requests: []vm.EBSRequest{{Name: root}}},
	})
	now := time.Now()
	heartbeatsConfirmedFor(d, now, time.Minute)

	_, relaunched := d.reconcileAssignments(now)

	assert.Zero(t, relaunched)
	assert.Equal(t, vm.StateRunning, s.load(t, id).Status.Status, "the record is not moved to pending")
}

// The stop intent lands only on a record that names this node.
func TestRecordStopIntent(t *testing.T) {
	t.Parallel()
	m, _ := newFaultInjectedJSM(t)
	putRecord(t, m, "i-mine", "node-1", vm.StateError)
	putRecord(t, m, "i-moved", "node-2", vm.StateRunning)

	require.NoError(t, m.RecordStopIntent(t.Context(), "i-mine", "node-1"))
	mine, err := m.LoadInstanceRecord("i-mine")
	require.NoError(t, err)
	assert.Equal(t, vm.DesiredStopped, mine.Spec.DesiredState)

	assert.ErrorIs(t, m.RecordStopIntent(t.Context(), "i-moved", "node-1"), errRecordHeldElsewhere)
	moved, err := m.LoadInstanceRecord("i-moved")
	require.NoError(t, err)
	assert.Equal(t, vm.DesiredRunning, moved.Spec.DesiredState, "another node's record is not changed")

	assert.NoError(t, m.RecordStopIntent(t.Context(), "i-absent", "node-1"), "an absent record has nothing to override")
}

// rollbackProvider refuses the first publish of refuseOnce and records each
// unpublish, so a test can tell a sealed release from an unsealed one.
type rollbackProvider struct {
	mu         sync.Mutex
	refuseOnce string
	published  []string
	unpublish  []ebsprovider.UnpublishVolumeRequest
}

func (p *rollbackProvider) PublishVolume(_ context.Context, req ebsprovider.PublishVolumeRequest) (*ebsprovider.PublishedVolume, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.VolumeID == p.refuseOnce {
		p.refuseOnce = ""
		return nil, fmt.Errorf("%w: lease held by node-2", ebsprovider.ErrVolumeInUse)
	}
	p.published = append(p.published, req.VolumeID)
	return &ebsprovider.PublishedVolume{VolumeID: req.VolumeID, NodeID: req.NodeID,
		Export: ebsprovider.NewNBDExport("nbd://127.0.0.1:10809")}, nil
}

func (p *rollbackProvider) UnpublishVolume(_ context.Context, req ebsprovider.UnpublishVolumeRequest) (*ebsprovider.UnpublishedVolume, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unpublish = append(p.unpublish, req)
	return &ebsprovider.UnpublishedVolume{TornDown: true}, nil
}

// A restart whose second mount is refused gives the first volume up without a
// seal, so its marker survives, and the next restart mounts both again.
func TestAFencedRestartRollbackDoesNotSeal(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	provider := &rollbackProvider{refuseOnce: "vol-data"}
	m := vm.NewManager()
	m.SetDeps(vm.Deps{NodeID: "node-1", VolumeMounter: newVolumeMounterAdapter(provider, "node-1", m)})
	instance := &vm.VM{
		ID: "i-fenced", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance:    &ec2.Instance{InstanceId: aws.String("i-fenced")},
		EBSRequests: vm.EBSRequests{Requests: []vm.EBSRequest{{Name: "vol-root"}, {Name: "vol-data"}}},
	}
	m.Insert(instance)
	guestProcess(t, instance.ID)
	m.FenceVolume(t.Context(), "vol-root", "volume lease moved to unknown")
	m.WaitForBackgroundWork()

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.WaitForBackgroundWork()

	provider.mu.Lock()
	require.NotEmpty(t, provider.unpublish, "the volume published before the refusal is rolled back")
	rolledBack := provider.unpublish[0]
	for _, req := range provider.unpublish {
		assert.True(t, req.NoSeal, "a seal would clear the marker the next restart needs: %s", req.VolumeID)
	}
	provider.mu.Unlock()
	assert.Equal(t, "vol-root", rolledBack.VolumeID)
	assert.Equal(t, vm.StateError, m.Status(instance))
	m.Inspect(instance, func(v *vm.VM) { assert.True(t, vm.VolumeFenced(v.Instance), "a failed restart keeps the fence reason") })

	require.True(t, m.CanRelaunchVolumeFenced(instance), "the next pass may try again")
	require.True(t, m.RelaunchVolumeFenced(instance))
	m.WaitForBackgroundWork()
	provider.mu.Lock()
	defer provider.mu.Unlock()
	assert.Equal(t, []string{"vol-root", "vol-root", "vol-data"}, provider.published, "the second restart mounts both volumes")
	// This fixture cannot record the volumes in use, so the launch releases them
	// again; that release must not seal either.
	for _, req := range provider.unpublish {
		assert.True(t, req.NoSeal, "every release during a fenced restart keeps the marker: %s", req.VolumeID)
	}
}
