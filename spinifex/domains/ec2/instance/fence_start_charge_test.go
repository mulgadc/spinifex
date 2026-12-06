package instance

import (
	"context"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vmLedger is the VM manager's side of one node's capacity: the returns that
// stop, terminate, crash and fence make through the manager.
type vmLedger struct {
	mu          sync.Mutex
	allocations int
	returned    []string
}

func (l *vmLedger) Allocate(string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.allocations++
	return nil
}
func (l *vmLedger) AllocateAdopted(t string) error { return l.Allocate(t) }
func (l *vmLedger) BindExport(string)              {}
func (l *vmLedger) ExportOpened(string)            {}
func (l *vmLedger) CanAllocate(_ string, n int) int {
	return n
}
func (l *vmLedger) Deallocate(t string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.returned = append(l.returned, "general/"+t)
}
func (l *vmLedger) ReleaseToReservation(cr, t string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.returned = append(l.returned, cr+"/"+t)
}

func (l *vmLedger) returns() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.returned...)
}

var _ vm.ResourceController = (*vmLedger)(nil)

// heldCharges is the node's charge for one guest after its launch charge, the
// charges taken since, and every return on both sides.
func heldCharges(prov *fakeResourceCapacityProvider, l *vmLedger) int {
	prov.mu.Lock()
	taken := len(prov.allocated)
	given := len(prov.deallocated) + len(prov.reservationReleased)
	prov.mu.Unlock()
	return 1 + taken - given - len(l.returns())
}

// holdingPlumber holds the first tap removal until release is closed, so a test
// can act while a fence teardown is still running.
type holdingPlumber struct {
	once    sync.Once
	held    chan struct{}
	release chan struct{}
}

func newHoldingPlumber() *holdingPlumber {
	return &holdingPlumber{held: make(chan struct{}), release: make(chan struct{})}
}

func (p *holdingPlumber) CleanupTap(string) error {
	p.once.Do(func() { close(p.held); <-p.release })
	return nil
}
func (p *holdingPlumber) SetupTap(vm.TapSpec) error                       { return nil }
func (p *holdingPlumber) EnsureIMDSDatapathBridge() error                 { return nil }
func (p *holdingPlumber) AttachIMDSDatapath(string, string, string) error { return nil }
func (p *holdingPlumber) DetachIMDSDatapath(string) error                 { return nil }
func (p *holdingPlumber) EnsureVPCHostPort(string, string, string) error  { return nil }
func (p *holdingPlumber) RemoveVPCHostPort(string) error                  { return nil }
func (p *holdingPlumber) RepairIMDSDatapath(context.Context, string, string, string) error {
	return nil
}
func (p *holdingPlumber) IMDSDatapathStates(context.Context, []string) (map[string]vm.IMDSDatapathState, error) {
	return nil, nil
}

var _ vm.NetworkPlumber = (*holdingPlumber)(nil)

// liveProcess starts a stand-in QEMU and returns its PID.
func liveProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	var reaped sync.WaitGroup
	reaped.Go(func() { _ = cmd.Wait() })
	t.Cleanup(func() { _ = cmd.Process.Kill(); reaped.Wait() })
	return cmd.Process.Pid
}

type fencedStart struct {
	svc    *InstanceServiceImpl
	mgr    *vm.Manager
	guest  *vm.VM
	prov   *fakeResourceCapacityProvider
	ledger *vmLedger
}

// newFencedStart builds a running guest charged from reservationID (the general
// pool when empty), behind a live stand-in QEMU when liveQEMU is set.
func newFencedStart(t *testing.T, reservationID string, liveQEMU bool, plumber vm.NetworkPlumber) *fencedStart {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	const id = "i-0fe0ced5ea7c4a9e1"
	if liveQEMU {
		require.NoError(t, hostprocess.WritePidFile(id, liveProcess(t)))
	}
	ledger := &vmLedger{}
	mgr := vm.NewManager()
	mgr.SetDeps(vm.Deps{
		NodeID:         "node-a",
		Resources:      ledger,
		VolumeMounter:  raceVolumeMounter{},
		NetworkPlumber: plumber,
		TransitionState: func(v *vm.VM, to vm.InstanceState) error {
			mgr.Inspect(v, func(v *vm.VM) { v.Status = to })
			return nil
		},
	})
	guest := &vm.VM{
		ID:                    id,
		Status:                vm.StateRunning,
		DesiredState:          vm.DesiredRunning,
		InstanceType:          "t3.micro",
		AccountID:             "acc",
		CapacityReservationId: reservationID,
		Instance:              &ec2.Instance{InstanceId: aws.String(id)},
		EBSRequests:           vm.EBSRequests{Requests: []vm.EBSRequest{{Name: "vol-0fe0ced5ea7c4a9e1"}}},
	}
	if plumber != nil {
		guest.ENIId = "eni-0fe0ced5ea7c4a9e1"
	}
	mgr.Insert(guest)
	prov := &fakeResourceCapacityProvider{instanceTypes: map[string]*ec2.InstanceTypeInfo{
		"t3.micro": {InstanceType: aws.String("t3.micro")},
	}}
	return &fencedStart{svc: &InstanceServiceImpl{vmMgr: mgr, resourceMgr: prov}, mgr: mgr, guest: guest, prov: prov, ledger: ledger}
}

func (f *fencedStart) fence(t *testing.T) {
	t.Helper()
	require.Equal(t, f.guest.ID, f.mgr.FenceVolume(context.Background(), "vol-0fe0ced5ea7c4a9e1", "lease moved to node-b"))
}

func (f *fencedStart) start() error {
	return f.svc.StartInstance(context.Background(), f.guest, ec2v1.EC2InstanceCommand{ID: f.guest.ID})
}

// TestStartInstance_AFencedReservationGuestIsChargedOnceFromTheGeneralPool: the
// fence gives the slot back to the reservation, so the start charges the general
// pool, a failed launch returns it there, and a terminate returns nothing more.
func TestStartInstance_AFencedReservationGuestIsChargedOnceFromTheGeneralPool(t *testing.T) {
	f := newFencedStart(t, "cr-0123456789abcdef0", true, nil)
	f.fence(t)
	f.mgr.WaitForBackgroundWork()

	require.Equal(t, []string{"cr-0123456789abcdef0/t3.micro"}, f.ledger.returns(),
		"the fence returns the guest's slot to its reservation")
	require.Error(t, f.start(), "the launch has no hypervisor behind it")
	f.prov.mu.Lock()
	assert.Len(t, f.prov.allocated, 1, "the start charges the general pool once")
	assert.Empty(t, f.prov.reservationReleased, "a general-pool charge never goes back to the reservation")
	f.prov.mu.Unlock()
	assert.Zero(t, heldCharges(f.prov, f.ledger), "a guest that is not running holds no charge")

	require.NoError(t, f.mgr.Terminate(f.guest.ID))
	assert.Zero(t, heldCharges(f.prov, f.ledger), "ADR-0015: a terminate returns no charge the guest no longer holds")
}

// TestStartInstance_UsesTheChargeAFenceKept: a fence that cannot show the exit
// keeps the charge, so the start allocates nothing; when the old process is still
// there the launch fails, and the charge stays with that process.
func TestStartInstance_UsesTheChargeAFenceKept(t *testing.T) {
	f := newFencedStart(t, "", false, nil)
	f.fence(t)
	f.mgr.WaitForBackgroundWork()
	require.Empty(t, f.ledger.returns(), "a fence without proof of exit returns nothing")

	require.NoError(t, hostprocess.WritePidFile(f.guest.ID, liveProcess(t)))
	require.Error(t, f.start(), "the old process still runs, so the launch must refuse")

	f.prov.mu.Lock()
	assert.Empty(t, f.prov.allocated, "the guest still holds its charge, so a start takes no second one")
	f.prov.mu.Unlock()
	assert.Equal(t, 1, heldCharges(f.prov, f.ledger), "the charge stays with the process that may still run")
}

// TestStartInstance_IsRefusedWhileTheFenceTearsDown: a start that overlaps the
// fence teardown would launch over the old taps and charge.
func TestStartInstance_IsRefusedWhileTheFenceTearsDown(t *testing.T) {
	plumber := newHoldingPlumber()
	f := newFencedStart(t, "", true, plumber)
	f.fence(t)
	<-plumber.held

	result := make(chan error, 1)
	go func() { result <- f.start() }()
	var err error
	select {
	case err = <-result:
	case <-time.After(2 * time.Second):
		close(plumber.release)
		<-result
		t.Fatal("the start ran into the fence teardown instead of being refused")
	}
	close(plumber.release)
	f.mgr.WaitForBackgroundWork()

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, err.Error())
	f.prov.mu.Lock()
	assert.Empty(t, f.prov.allocated, "a refused start takes no charge")
	f.prov.mu.Unlock()
}

// TestStartInstance_ARestoredFencedReservationRecordUsesTheGeneralPool: after a
// daemon restart the fenced record keeps its old reservation binding, but no
// charge; its start and a later terminate stay on the general pool.
func TestStartInstance_ARestoredFencedReservationRecordUsesTheGeneralPool(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	const id = "i-0fe0ced5ea7c4a9e2"
	store := vmmock.New()
	store.Saved["node-a"] = map[string]*vm.VM{id: {
		ID:                    id,
		Status:                vm.StateError,
		DesiredState:          vm.DesiredRunning,
		InstanceType:          "t3.micro",
		AccountID:             "acc",
		CapacityReservationId: "cr-0123456789abcdef0",
		Instance: &ec2.Instance{InstanceId: aws.String(id), StateReason: &ec2.StateReason{
			Code: aws.String("Server.VolumeFenced"), Message: aws.String("lease moved to node-b"),
		}},
		EBSRequests: vm.EBSRequests{Requests: []vm.EBSRequest{{Name: "vol-0fe0ced5ea7c4a9e2"}}},
	}}
	ledger := &vmLedger{}
	mgr := vm.NewManager()
	mgr.SetDeps(vm.Deps{
		NodeID:                     "node-a",
		StateStore:                 store,
		Resources:                  ledger,
		VolumeMounter:              raceVolumeMounter{},
		ConsumeCleanShutdownMarker: func() bool { return true },
		TransitionState: func(v *vm.VM, to vm.InstanceState) error {
			mgr.Inspect(v, func(v *vm.VM) { v.Status = to })
			return nil
		},
	})
	mgr.Restore()
	guest, ok := mgr.Get(id)
	require.True(t, ok)
	prov := &fakeResourceCapacityProvider{instanceTypes: map[string]*ec2.InstanceTypeInfo{
		"t3.micro": {InstanceType: aws.String("t3.micro")},
	}}
	svc := &InstanceServiceImpl{vmMgr: mgr, resourceMgr: prov}

	require.Error(t, svc.StartInstance(context.Background(), guest, ec2v1.EC2InstanceCommand{ID: id}),
		"the launch has no hypervisor behind it")
	require.NoError(t, mgr.Terminate(id))

	prov.mu.Lock()
	assert.Len(t, prov.allocated, 1, "the start charges the general pool once")
	assert.Empty(t, prov.reservationReleased)
	prov.mu.Unlock()
	assert.Equal(t, []string{"general/t3.micro"}, ledger.returns(),
		"ADR-0015: the one charge goes back to the general pool, never to the old reservation")
}
