package daemon

import (
	"context"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func putRecord(t *testing.T, m *JetStreamManager, id, owner string, status vm.InstanceState) {
	t.Helper()
	record := runningOn(id, owner)
	record.Status.Status = status
	require.NoError(t, m.records.Set(context.Background(), instanceRecordKey(id), record))
}

func recordOwner(t *testing.T, m *JetStreamManager, id string) string {
	t.Helper()
	record, err := m.LoadInstanceRecord(id)
	require.NoError(t, err)
	require.NotNil(t, record, id)
	return record.Status.LastNode
}

// A node writes only records that name it or do not exist yet. A record that
// names another node, stopped or not, refuses the write and is reported.
func TestWriteRunningSetRefusesARecordAnotherNodeHolds(t *testing.T) {
	t.Parallel()
	m, _ := newFaultInjectedJSM(t)
	putRecord(t, m, "i-moved", "node-2", vm.StateRunning)
	putRecord(t, m, "i-drained", "node-2", vm.StateStopped)
	putRecord(t, m, "i-mine", "node-1", vm.StateRunning)

	got := m.WriteRunningSetOf("node-1", "", runningSetOf("i-moved", "i-drained", "i-mine", "i-new"))

	assert.ElementsMatch(t, []string{"i-moved", "i-drained"}, got.Superseded)
	assert.Equal(t, 2, got.Written, "its own record and an absent one are still written")
	assert.Zero(t, got.Failed)
	assert.Equal(t, "node-2", recordOwner(t, m, "i-moved"))
	assert.Equal(t, "node-2", recordOwner(t, m, "i-drained"))
	assert.Equal(t, "node-1", recordOwner(t, m, "i-new"))

	again := m.WriteRunningSetOf("node-1", "", runningSetOf("i-moved", "i-drained", "i-mine", "i-new"))
	assert.ElementsMatch(t, []string{"i-moved", "i-drained"}, again.Superseded,
		"a refused write keeps no digest, so every pass reports it until the copy is gone")
}

// The R1-2 sequence: the node fences its guest while cut off, cannot write it,
// a survivor claims the record, and the retried write must not land over it.
func TestAWriteRetriedAfterAClaimDoesNotReplaceIt(t *testing.T) {
	t.Parallel()
	m, f := newFaultInjectedJSM(t)
	set := runningSetOf("i-1")
	set["i-1"].DesiredState = vm.DesiredRunning
	require.Equal(t, 1, m.WriteRunningSetOf("node-1", "", set).Written)

	f.setFail("Update", true)
	set["i-1"].Status = vm.StateError
	set["i-1"].Instance = &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String("Server.VolumeFenced")}}
	require.Equal(t, 1, m.WriteRunningSetOf("node-1", "", set).Failed, "the fence cannot be written while cut off")
	f.setFail("Update", false)

	_, err := m.ClaimRecoverableInstance("i-1", "node-1", "node-2", nil)
	require.NoError(t, err)

	got := m.WriteRunningSetOf("node-1", "", set)
	assert.Equal(t, []string{"i-1"}, got.Superseded)
	record, err := m.LoadInstanceRecord("i-1")
	require.NoError(t, err)
	assert.Equal(t, "node-2", record.Status.LastNode)
	assert.Equal(t, vm.StateRunning, record.Status.Status, "the survivor's record keeps its state")
}

// A start on another node claims the record for that node, so its own write
// lands and the previous owner's is refused.
func TestAStartClaimAssignsTheRecordToTheClaimant(t *testing.T) {
	t.Parallel()
	m, _ := newFaultInjectedJSM(t)
	record := runningOn("i-1", "node-1")
	record.Status.Status = vm.StateStopped
	record.Spec.DesiredState = vm.DesiredStopped
	require.NoError(t, m.records.Set(context.Background(), instanceRecordKey("i-1"), record))

	m.SetClaimant("node-2")
	claimed, err := m.ClaimStoppedInstance("i-1")
	require.NoError(t, err)
	assert.Equal(t, "node-1", claimed.LastNode, "the VM keeps the node that may hold unsealed writes")
	assert.Equal(t, "node-2", recordOwner(t, m, "i-1"))

	assert.Equal(t, 1, m.WriteRunningSetOf("node-2", "", runningSetOf("i-1")).Written)
	assert.Equal(t, []string{"i-1"}, m.WriteRunningSetOf("node-1", "", runningSetOf("i-1")).Superseded)
}

// The reconcile drops a settled local copy whose record names another node and
// keeps everything else: its own, an unreadable record, no record, and a copy
// in a transition.
func TestReconcileAssignmentsDropsOnlyCopiesHeldElsewhere(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)

	s.put(t, "i-moved", "node-3", "")
	s.put(t, "i-fenced", "node-3", "")
	s.put(t, "i-booting", "node-3", "")
	s.put(t, "i-mine", d.node, "")
	kv, err := s.m.stateB.KV(t.Context())
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), instanceRecordKey("i-corrupt"), []byte("{"))
	require.NoError(t, err)

	d.vmMgr.Insert(&vm.VM{ID: "i-moved", Status: vm.StateRunning})
	d.vmMgr.Insert(&vm.VM{ID: "i-fenced", Status: vm.StateError})
	d.vmMgr.Insert(&vm.VM{ID: "i-booting", Status: vm.StatePending})
	d.vmMgr.Insert(&vm.VM{ID: "i-mine", Status: vm.StateRunning})
	d.vmMgr.Insert(&vm.VM{ID: "i-corrupt", Status: vm.StateRunning})
	d.vmMgr.Insert(&vm.VM{ID: "i-unrecorded", Status: vm.StateRunning})

	forgotten, relaunched := d.reconcileAssignments(time.Now())

	assert.Equal(t, 2, forgotten)
	assert.Zero(t, relaunched)
	assertVMNotPresent(t, d, "i-moved", "another node holds it")
	assertVMNotPresent(t, d, "i-fenced", "a fenced copy of a moved instance goes too")
	assertVMPresent(t, d, "i-booting", "a copy in a transition is left to the next pass")
	assertVMPresent(t, d, "i-mine")
	assertVMPresent(t, d, "i-corrupt", "an unreadable record is not evidence the instance moved")
	assertVMPresent(t, d, "i-unrecorded")
	assert.Equal(t, "node-3", s.load(t, "i-moved").Status.LastNode, "the reconcile never writes the owner's record")
}

func isolationFencedVM(id string) *vm.VM {
	return &vm.VM{
		ID: id, Status: vm.StateError, DesiredState: vm.DesiredRunning,
		Instance: &ec2.Instance{InstanceId: aws.String(id), StateReason: &ec2.StateReason{
			Code: aws.String("Server.IsolationFenced"), Message: aws.String("cut off"),
		}},
	}
}

// A guest the isolation fence stopped restarts here only after heartbeats are
// confirmed for a while and only through a CAS that names this node; a claim
// that read the record before that CAS then fails.
func TestAnIsolationFencedGuestRestartsOnlyUnderItsOwnAssignment(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	s.put(t, "i-lb", d.node, "")
	instance := isolationFencedVM("i-lb")
	d.vmMgr.Insert(instance)
	now := time.Now()

	d.rejoin.confirmed(now.Add(-5 * time.Second))
	_, relaunched := d.reconcileAssignments(now)
	assert.Zero(t, relaunched, "five seconds of heartbeats is not long enough to restart")
	assert.Equal(t, vm.StateRunning, s.load(t, "i-lb").Status.Status)

	_, survivorRev, err := s.m.records.Get(t.Context(), instanceRecordKey("i-lb"))
	require.NoError(t, err)

	d.rejoin.confirmedSince.Store(now.Add(-time.Minute).UnixNano())
	d.rejoin.confirmedAt.Store(now.UnixNano())
	_, relaunched = d.reconcileAssignments(now)
	assert.Equal(t, 1, relaunched)
	assert.Equal(t, vm.StatePending, s.load(t, "i-lb").Status.Status)

	claimed := s.load(t, "i-lb")
	claimed.Status.LastNode = "node-3"
	_, err = s.m.records.CompareAndSet(t.Context(), instanceRecordKey("i-lb"), claimed, survivorRev)
	assert.ErrorIs(t, err, kvstore.ErrConflict, "a claim on the revision read before the restart must fail")
	d.vmMgr.WaitForBackgroundWork()
}

// A fenced guest whose record names another node is dropped, never restarted.
func TestAnIsolationFencedGuestThatMovedIsDropped(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	s.put(t, "i-lb", "node-3", "")
	d.vmMgr.Insert(isolationFencedVM("i-lb"))
	d.rejoin.confirmedSince.Store(time.Now().Add(-time.Minute).UnixNano())
	d.rejoin.confirmedAt.Store(time.Now().UnixNano())

	forgotten, relaunched := d.reconcileAssignments(time.Now())

	assert.Equal(t, 1, forgotten)
	assert.Zero(t, relaunched)
	assertVMNotPresent(t, d, "i-lb")
	assert.Equal(t, "node-3", s.load(t, "i-lb").Status.LastNode)
}

func TestReassertAssignmentRefusesAnotherNodesRecord(t *testing.T) {
	t.Parallel()
	m, _ := newFaultInjectedJSM(t)
	putRecord(t, m, "i-1", "node-2", vm.StateRunning)
	err := m.ReassertAssignment("i-1", "node-1")
	assert.ErrorIs(t, err, errRecordHeldElsewhere)
	assert.Equal(t, "node-2", recordOwner(t, m, "i-1"))
}

// The isolation fence stops only a running guest without a volume that a
// survivor could relaunch, and only once heartbeats have gone unconfirmed long
// enough.
func TestCheckIsolationStopsOnlyRecoverableGuestsWithoutAVolume(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)

	lb := &vm.VM{ID: "i-lb", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance: &ec2.Instance{InstanceId: aws.String("i-lb")}}
	withVolume := &vm.VM{ID: "i-vol", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance: &ec2.Instance{InstanceId: aws.String("i-vol")}}
	withVolume.EBSRequests.Requests = []vm.EBSRequest{{Name: "vol-1"}}
	sqs := &vm.VM{ID: "i-sqs", Status: vm.StateRunning, DesiredState: vm.DesiredRunning, ManagedBy: tags.ManagedBySQS,
		Instance: &ec2.Instance{InstanceId: aws.String("i-sqs")}}
	stopped := &vm.VM{ID: "i-stopped", Status: vm.StateStopped, DesiredState: vm.DesiredStopped,
		Instance: &ec2.Instance{InstanceId: aws.String("i-stopped")}}
	for _, v := range []*vm.VM{lb, withVolume, sqs, stopped} {
		d.vmMgr.Insert(v)
	}
	guest := exec.Command("sleep", "300")
	require.NoError(t, guest.Start())
	t.Cleanup(func() { _ = guest.Process.Kill() })
	go func() { _ = guest.Wait() }()
	require.NoError(t, hostprocess.WritePidFile("i-lb", guest.Process.Pid))

	now := time.Now()
	assert.Zero(t, d.checkIsolation(t.Context(), now), "no heartbeat confirmed yet is startup, not isolation")

	d.rejoin.confirmed(now.Add(-isolationFenceAfter + time.Second))
	assert.Zero(t, d.checkIsolation(t.Context(), now))

	d.rejoin.confirmedAt.Store(now.Add(-isolationFenceAfter).UnixNano())
	assert.Equal(t, 1, d.checkIsolation(t.Context(), now))
	assert.True(t, hostprocess.ProcessExited(guest.Process.Pid), "the guest is killed before the check returns")
	d.vmMgr.WaitForBackgroundWork()

	assert.Equal(t, vm.StateError, d.vmMgr.Status(lb))
	assert.True(t, vm.IsolationFenced(lb.Instance))
	assert.Equal(t, vm.StateRunning, d.vmMgr.Status(withVolume), "its volume lease fences it")
	assert.Equal(t, vm.StateRunning, d.vmMgr.Status(sqs), "no survivor relaunches it")
	assert.Equal(t, vm.StateStopped, d.vmMgr.Status(stopped))
}

// stallingKV holds every Get once stalled, as a cluster this node cannot reach
// would, until release is closed.
type stallingKV struct {
	jetstream.KeyValue

	stalled atomic.Bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *stallingKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if s.stalled.Load() {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.KeyValue.Get(ctx, key)
}

// A state write held on the cluster must not delay the isolation fence: the
// guest is killed within isolationKillBound whatever the writer is doing.
func TestIsolationFenceKillsWhileAStateWriteWaitsOnTheCluster(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	js, f := faultBucket(t)
	kv := &stallingKV{KeyValue: f, entered: make(chan struct{}), release: make(chan struct{})}
	m := &JetStreamManager{js: js, clusterKV: f}
	m.setInstanceStateBucket(kvstore.NewOpenBucket(nil, kv, instanceStateConfig()))
	d := createTestDaemon(t, sharedNATSURL)
	d.jsManager = m

	lb := &vm.VM{ID: "i-lb", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance: &ec2.Instance{InstanceId: aws.String("i-lb")}}
	d.vmMgr.Insert(lb)
	guest := exec.Command("sleep", "300")
	require.NoError(t, guest.Start())
	t.Cleanup(func() { _ = guest.Process.Kill() })
	go func() { _ = guest.Wait() }()
	require.NoError(t, hostprocess.WritePidFile("i-lb", guest.Process.Pid))

	release := sync.OnceFunc(func() { close(kv.release) })
	t.Cleanup(release)
	kv.stalled.Store(true)
	written := make(chan error, 1)
	go func() { written <- d.WriteState() }()
	select {
	case <-kv.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the state write never reached the cluster")
	}

	now := time.Now()
	d.rejoin.confirmedAt.Store(now.Add(-isolationFenceAfter).UnixNano())
	fenced := make(chan int, 1)
	go func() { fenced <- d.checkIsolation(t.Context(), now) }()
	select {
	case n := <-fenced:
		assert.Equal(t, 1, n)
		assert.True(t, hostprocess.ProcessExited(guest.Process.Pid), "the guest is killed before the check returns")
	case <-time.After(isolationKillBound):
		t.Fatalf("the fence did not kill the guest within %s while a state write waited on the cluster", isolationKillBound)
	}

	release()
	require.NoError(t, <-written)
	d.vmMgr.WaitForBackgroundWork()
}

// The isolated node's latest stop must come well before a survivor's earliest
// claim of the same guest, both measured from the last heartbeat.
func TestIsolationFenceStopsBeforeASurvivorMayClaim(t *testing.T) {
	t.Parallel()
	latestStop := isolationFenceAfter + isolationCheckInterval + isolationKillBound
	earliestClaim := recoveryVolumelessDelay
	assert.LessOrEqualf(t, latestStop+isolationSkewMargin, earliestClaim,
		"stop by %s, claim from %s: the margin for skew is under %s", latestStop, earliestClaim, isolationSkewMargin)
	// A survivor of the previous release claims at 95 s, and runs beside this one.
	const previousReleaseClaim = 95 * time.Second
	assert.LessOrEqualf(t, latestStop+isolationSkewMargin, previousReleaseClaim,
		"stop by %s, a previous-release survivor claims from %s", latestStop, previousReleaseClaim)
}

// A candidate without a volume needs more stale passes than one a lease fences.
func TestAVolumelessCandidateWaitsLonger(t *testing.T) {
	t.Parallel()
	r := recoveryFixture("node-2")
	record := runningOn("i-lb", "node-1")
	record.Status.EBSRequests = nil
	records := []*vm.InstanceRecord{record}

	for pass := 1; pass < recoveryVolumelessPasses; pass++ {
		assert.Emptyf(t, r.selectCandidates(records, stale), "pass %d", pass)
	}
	assert.Len(t, r.selectCandidates(records, stale), 1)
}

// A claim reads the owner's liveness again, so a pass that took long does not
// take an instance from a node that has come back.
func TestAClaimStopsWhenTheOwnerIsLiveAgain(t *testing.T) {
	s := newRecoveryStore(t)
	d, r := recoveryDaemon(t, s)
	s.put(t, "i-1", "node-dead", schedulableType(t, d))
	candidate := recoveryCandidate{record: s.load(t, "i-1"), from: "node-dead"}

	s.beat(t, "node-dead", time.Now())
	r.attempt(t.Context(), candidate)

	assert.Equal(t, "node-dead", s.load(t, "i-1").Status.LastNode)
	assertVMNotPresent(t, d, "i-1")
}

// A survivor's claim reads liveness after the record, so an owner that comes
// back between the two loses nothing; and a rejoin that reasserts between the
// read and the CAS makes the claim's CAS fail.
func TestAClaimIsBoundToTheRevisionItRead(t *testing.T) {
	t.Parallel()
	m, _ := newFaultInjectedJSM(t)
	putRecord(t, m, "i-1", "node-1", vm.StateError)

	_, err := m.ClaimRecoverableInstance("i-1", "node-1", "node-2", func() bool { return false })
	require.ErrorIs(t, err, vm.ErrRecoveryClaimLost)
	assert.Equal(t, "node-1", recordOwner(t, m, "i-1"))

	_, err = m.ClaimRecoverableInstance("i-1", "node-1", "node-2", func() bool {
		require.NoError(t, m.ReassertAssignment("i-1", "node-1"))
		return true
	})
	require.ErrorIs(t, err, vm.ErrRecoveryClaimLost, "the rejoined node's reassert must win")
	assert.Equal(t, "node-1", recordOwner(t, m, "i-1"))
}

func TestReassertAssignmentRefusesAnInstanceNobodyWantsRunning(t *testing.T) {
	t.Parallel()
	m, _ := newFaultInjectedJSM(t)
	record := runningOn("i-1", "node-1")
	record.Spec.DesiredState = vm.DesiredStopped
	require.NoError(t, m.records.Set(context.Background(), instanceRecordKey("i-1"), record))

	assert.ErrorIs(t, m.ReassertAssignment("i-1", "node-1"), errAssignmentNotRunnable)
}

// A survivor that hands the instance back while this node gives up its copy
// must not see the record deleted by this node's next running-set write.
func TestAHandbackDuringTheTeardownKeepsTheRecord(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	local := &vm.VM{ID: "i-1", Status: vm.StateRunning, DesiredState: vm.DesiredRunning}
	require.Equal(t, 1, s.m.WriteRunningSetOf(d.node, "", map[string]*vm.VM{"i-1": local}).Written)
	d.vmMgr.Insert(local)

	_, err := s.m.ClaimRecoverableInstance("i-1", d.node, "node-3", nil)
	require.NoError(t, err)
	forgotten, _ := d.reconcileAssignments(time.Now())
	require.Equal(t, 1, forgotten)

	require.NoError(t, s.m.ReleaseRecoveredInstance("i-1", "node-3", d.node))
	s.m.WriteRunningSetOf(d.node, "", map[string]*vm.VM{})

	record, err := s.m.LoadInstanceRecord("i-1")
	require.NoError(t, err)
	require.NotNil(t, record, "the canonical record must survive a handback")
	assert.Equal(t, d.node, record.Status.LastNode)
}

// A write that lands while the copy is claimed but still in the map must
// neither publish it nor, once it is gone, retire a record a handback returned.
func TestAWriteDuringTheTeardownSkipsTheClaimedCopy(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	local := &vm.VM{ID: "i-1", Status: vm.StateRunning, DesiredState: vm.DesiredRunning}
	require.Equal(t, 1, s.m.WriteRunningSetOf(d.node, "", map[string]*vm.VM{"i-1": local}).Written)
	d.vmMgr.Insert(local)
	_, err := s.m.ClaimRecoverableInstance("i-1", d.node, "node-3", nil)
	require.NoError(t, err)

	require.True(t, d.vmMgr.ClaimSuperseded(local))
	require.NoError(t, s.m.ReleaseRecoveredInstance("i-1", "node-3", d.node))
	s.m.ForgetPublished("i-1")
	got := s.m.WriteRunningSetOf(d.node, "", map[string]*vm.VM{"i-1": local})
	assert.Zero(t, got.Written, "a claimed copy is not published")

	assert.Zero(t, s.m.WriteRunningSetOf(d.node, "", map[string]*vm.VM{}).Retired)
	assert.Equal(t, d.node, s.load(t, "i-1").Status.LastNode, "the record a handback returned survives")
}

// After the rejoin teardown the former node no longer answers ec2.cmd.<id>, so
// a Start or Stop reaches the node that holds the instance, or the stopped path.
func TestReconcileReleasesTheCommandSubscription(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	d.vmMgr.SetDeps(vm.Deps{NodeID: d.node, Hooks: vm.ManagerHooks{OnInstanceDown: d.onInstanceDownHook()}})
	s.put(t, "i-moved", "node-3", "")
	d.vmMgr.Insert(&vm.VM{ID: "i-moved", Status: vm.StateError})

	sub, err := d.natsConn.Subscribe(ec2v1.InstanceCommandSubject("i-moved"), func(*nats.Msg) {})
	require.NoError(t, err)
	d.mu.Lock()
	d.natsSubscriptions["i-moved"] = sub
	d.mu.Unlock()

	forgotten, _ := d.reconcileAssignments(time.Now())
	require.Equal(t, 1, forgotten)
	assert.False(t, sub.IsValid(), "the former node must stop answering the instance's command topic")
}

// Stale passes count for one owner. An instance that moved to another node
// that is also stale starts its count again.
func TestStalePassesRestartWhenTheOwnerChanges(t *testing.T) {
	t.Parallel()
	r := recoveryFixture("node-3")
	records := []*vm.InstanceRecord{runningOn("i-1", "node-1")}
	assert.Empty(t, r.selectCandidates(records, stale), "one stale pass on node-1")

	records = []*vm.InstanceRecord{runningOn("i-1", "node-2")}
	assert.Empty(t, r.selectCandidates(records, stale), "the first stale pass on the new owner")
	assert.Len(t, r.selectCandidates(records, stale), 1, "the second stale pass on the new owner")
}

// The claim reads the owner's heartbeat itself, not the pass's memoised view:
// an owner that beat again after that view was read keeps its instance.
func TestAClaimReadsTheHeartbeatPastTheMemo(t *testing.T) {
	s := newRecoveryStore(t)
	d, r := recoveryDaemon(t, s)
	s.put(t, "i-1", "node-dead", schedulableType(t, d))
	candidate := recoveryCandidate{record: s.load(t, "i-1"), from: "node-dead"}
	require.Equal(t, instancecache.NodeStale, r.liveness.State(t.Context(), "node-dead"))

	s.beat(t, "node-dead", time.Now())
	r.attempt(t.Context(), candidate)

	assert.NotContains(t, r.backoff, "i-1", "no claim, so no launch was attempted")
	assert.Equal(t, "node-dead", s.load(t, "i-1").Status.LastNode)
	assertVMNotPresent(t, d, "i-1")
}

// A guest without a volume is claimed only when the owner's current heartbeat
// is as old as the planned delay, however many stale passes were counted.
func TestAVolumelessClaimWaitsForTheHeartbeatToAge(t *testing.T) {
	s := newRecoveryStore(t)
	d, r := recoveryDaemon(t, s)
	s.put(t, "i-lb", "node-dead", schedulableType(t, d))
	record := s.load(t, "i-lb")
	record.Status.EBSRequests = nil
	require.NoError(t, s.m.records.Set(t.Context(), instanceRecordKey("i-lb"), record))

	s.beat(t, "node-dead", time.Now().Add(-instancecache.NodeStaleAfter-10*time.Second))
	r.attempt(t.Context(), recoveryCandidate{record: s.load(t, "i-lb"), from: "node-dead"})

	assert.NotContains(t, r.backoff, "i-lb", "no claim, so no launch was attempted")
	assert.Equal(t, "node-dead", s.load(t, "i-lb").Status.LastNode,
		"stale for less than the planned delay, so no survivor may claim it")
	assertVMNotPresent(t, d, "i-lb")
}

// A new heartbeat between two stale passes is a rejoin, so the passes counted
// before it do not carry into the next partition.
func TestStalePassesRestartWhenTheHeartbeatChanges(t *testing.T) {
	t.Parallel()
	r := recoveryFixture("node-3")
	records := []*vm.InstanceRecord{runningOn("i-1", "node-1")}
	staleAt := func(at time.Time) peerView {
		return func(string) (instancecache.NodeState, time.Time) { return instancecache.NodeStale, at }
	}
	before := time.Now().Add(-time.Hour)
	after := before.Add(time.Minute)

	assert.Empty(t, r.selectCandidates(records, staleAt(before)))
	assert.Empty(t, r.selectCandidates(records, staleAt(after)), "the first stale pass after the new heartbeat")
	assert.Len(t, r.selectCandidates(records, staleAt(after)), 1)
}
