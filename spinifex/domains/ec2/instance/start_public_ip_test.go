// Builds an InstanceServiceImpl field by field so the allocator, the releaser
// and the ENI creator are all fakes, which is the only way to see what a start
// did to the address before the launch it then fails.
//
//test:in-package — every dependency it substitutes is an unexported field.
package instance

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingMounter fails the launch at its first real step, which is the
// earliest point past the address work these tests are about. Standing up a
// launchable guest would prove nothing extra and would need QEMU.
type refusingMounter struct{}

func (refusingMounter) Mount(context.Context, *vm.VM) error   { return errors.New("no volumes here") }
func (refusingMounter) Unmount(context.Context, *vm.VM) error { return nil }
func (refusingMounter) MountOne(context.Context, string, *vm.EBSRequest) error {
	return nil
}
func (refusingMounter) Abandon(context.Context, *vm.VM, string) error { return nil }
func (refusingMounter) UnmountOne(context.Context, string, vm.EBSRequest) error {
	return nil
}

// associatingMounter is an AssociateAddress that lands during the launch: the
// VM and its ENI take an Elastic IP, then the launch fails.
type associatingMounter struct {
	refusingMounter

	eni *ENIInfo
	eip string
}

func (m associatingMounter) Mount(_ context.Context, v *vm.VM) error {
	v.PublicIP = m.eip
	v.AutoAssignPublicIP = false
	m.eni.PublicIpAddress = m.eip
	return errors.New("no volumes here")
}

// startFixture builds a stopped instance whose address went back to the pool,
// wired to fakes for everything the re-assignment touches. vmMgr.Run always
// fails in this harness, so every case asserts what the start did to the
// address before the launch, plus whatever the failure hands back.
type startFixture struct {
	svc   *InstanceServiceImpl
	store *vmmock.StateStore
	ipam  *fakeIPAllocator
	rel   *fakePublicIPReleaser
	eni   *fakeENICreator
}

func newStartFixture(t *testing.T, stopped *vm.VM) *startFixture {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	store := &vmmock.StateStore{Stopped: map[string]*vm.VM{stopped.ID: stopped}}
	prov := &fakeResourceCapacityProvider{
		instanceTypes: map[string]*ec2.InstanceTypeInfo{
			"t3.micro": {InstanceType: aws.String("t3.micro")},
		},
	}
	eniCreator := &fakeENICreator{getENIByID: map[string]*ENIInfo{
		"eni-1": {
			NetworkInterfaceID: "eni-1",
			VpcID:              "vpc-1",
			PrivateIpAddress:   "10.0.0.5",
			MacAddress:         "02:00:00:00:00:01",
		},
	}}
	f := &startFixture{
		store: store,
		ipam:  &fakeIPAllocator{publicIP: "203.0.113.20", poolName: "wan"},
		rel:   &fakePublicIPReleaser{},
		eni:   eniCreator,
	}
	vmMgr := vm.NewManager()
	vmMgr.SetDeps(vm.Deps{VolumeMounter: refusingMounter{}})
	f.svc = &InstanceServiceImpl{
		stoppedStore: store,
		resourceMgr:  prov,
		vmMgr:        vmMgr,
		ipAllocator:  f.ipam,
		ipReleaser:   f.rel,
		eniCreator:   eniCreator,
		natsConn:     embeddedNATS(t),
	}

	for _, topic := range []string{"vpc.add-nat", "vpc.delete-nat"} {
		sub, err := f.svc.natsConn.Subscribe(topic, func(msg *nats.Msg) {
			_ = msg.Respond([]byte(`{"success":true}`))
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	return f
}

func (f *startFixture) start(t *testing.T, id string) error {
	t.Helper()
	_, err := f.svc.StartStoppedInstance(context.Background(), &StartStoppedInstanceInput{InstanceID: id}, "acc")
	return err
}

// releasedOnStop is the shape the stop path leaves behind: no address, and the
// marker saying one is owed.
func releasedOnStop(id string) *vm.VM {
	return &vm.VM{
		ID:                 id,
		Status:             vm.StateStopped,
		AccountID:          "acc",
		InstanceType:       "t3.micro",
		ENIId:              "eni-1",
		AutoAssignPublicIP: true,
		Instance:           &ec2.Instance{VpcId: aws.String("vpc-1"), PrivateIpAddress: aws.String("10.0.0.5")},
	}
}

// AWS gives a restarted instance a different address than the one it stopped
// with, so a start has to take a new one rather than assume the old one is
// still there.
func TestAStartTakesANewAddressForAnInstanceThatReleasedOneOnStop(t *testing.T) {
	f := newStartFixture(t, releasedOnStop("i-restart"))

	require.Error(t, f.start(t, "i-restart"), "the harness has no runnable VM")

	assert.Equal(t, 1, f.ipam.calls, "start did not allocate a replacement address")
	assert.Equal(t, 1, f.eni.updateCalls-f.eni.clearCalls,
		"the ENI record never learned the new address, so the reconciler would build no NAT rule")
}

// An instance that never had a public address must not be handed one by a
// start: a private-subnet guest is private on purpose.
func TestAStartLeavesAnInstanceThatNeverHadAnAddressAlone(t *testing.T) {
	stopped := releasedOnStop("i-private")
	stopped.AutoAssignPublicIP = false
	f := newStartFixture(t, stopped)

	require.Error(t, f.start(t, "i-private"))

	assert.Zero(t, f.ipam.calls, "start assigned a public address to an instance that had none")
}

// An Elastic IP associated while the instance was stopped is what it comes back
// on. Auto-assigning here would hand the customer a second address they never
// asked for and, on OCI, would bill them for it.
func TestAStartAdoptsAnElasticIPRatherThanAssigningBesideIt(t *testing.T) {
	f := newStartFixture(t, releasedOnStop("i-eip"))
	f.eni.eniHasEIP = true
	f.eni.getENIByID["eni-1"].PublicIpAddress = "198.51.100.7"
	f.eni.getENIByID["eni-1"].PublicIpPool = "wan"

	require.Error(t, f.start(t, "i-eip"))

	assert.Zero(t, f.ipam.calls, "start assigned a second address beside an Elastic IP")
	restored := f.store.WroteStopped["i-eip"]
	require.NotNil(t, restored)
	assert.Equal(t, "198.51.100.7", restored.PublicIP,
		"the instance does not report the Elastic IP it is reachable on")
}

// An exhausted pool is the AWS answer to a start that cannot be given an
// address, and the instance has to stay stopped and startable rather than be
// lost by the claim that already removed it.
func TestAStartAgainstAnExhaustedPoolIsRefusedAndTheInstanceSurvives(t *testing.T) {
	f := newStartFixture(t, releasedOnStop("i-exhausted"))
	f.ipam.err = errors.New(awserrors.ErrorInsufficientAddressCapacity)

	err := f.start(t, "i-exhausted")

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientAddressCapacity, err.Error())
	restored := f.store.WroteStopped["i-exhausted"]
	require.NotNil(t, restored, "the claim removed the instance and nothing put it back")
	assert.Equal(t, vm.StateStopped, restored.Status)
	assert.True(t, restored.AutoAssignPublicIP,
		"a retry would start the instance with no address at all")
}

// A launch that fails after the address was taken must hand it back, or every
// refused start costs the pool a slot.
func TestAFailedLaunchReturnsTheAddressTheStartTook(t *testing.T) {
	f := newStartFixture(t, releasedOnStop("i-launch-fail"))

	require.Error(t, f.start(t, "i-launch-fail"))

	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released,
		"the address the start took was not returned when the launch failed")
	restored := f.store.WroteStopped["i-launch-fail"]
	require.NotNil(t, restored)
	assert.Empty(t, restored.PublicIP, "the restored record holds an address the pool has back")
	assert.True(t, restored.AutoAssignPublicIP, "the next start would bring the instance up with no address")
}

// An adopted Elastic IP is not the start's to give back, so a failed launch
// must leave it exactly where it is.
func TestAFailedLaunchDoesNotReturnAnAdoptedElasticIP(t *testing.T) {
	f := newStartFixture(t, releasedOnStop("i-eip-fail"))
	f.eni.eniHasEIP = true
	f.eni.getENIByID["eni-1"].PublicIpAddress = "198.51.100.7"
	f.eni.getENIByID["eni-1"].PublicIpPool = "wan"

	require.Error(t, f.start(t, "i-eip-fail"))

	assert.Empty(t, f.rel.released,
		"a failed launch gave a customer's Elastic IP back to the pool")
}

// A start that reaches the owner node before the stop has handed the record
// to the stopped store takes the owner path. AWS gives the instance a new
// address on every start, so that path must take one too.
func TestAnOwnerNodeStartTakesANewAddressForAnInstanceThatReleasedOneOnStop(t *testing.T) {
	stopped := releasedOnStop("i-ownerstart")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)

	err := f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID})
	require.Error(t, err, "the harness has no runnable VM")

	assert.Equal(t, 1, f.ipam.calls, "an owner-node start did not allocate a replacement address")
	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released, "the failed launch kept the address it took")
	assert.True(t, stopped.AutoAssignPublicIP, "a refused start must leave the instance owed an address")
}

// An owner-node start that cannot get an address is refused as the
// stopped-store start is, gives back the compute it took, and leaves the
// instance stopped and still owed an address for the retry.
func TestAnOwnerNodeStartAgainstAnExhaustedPoolIsRefusedAndTheInstanceSurvives(t *testing.T) {
	stopped := releasedOnStop("i-ownerexhausted")
	f := newStartFixture(t, stopped)
	f.ipam.err = errors.New(awserrors.ErrorInsufficientAddressCapacity)
	prov := f.svc.resourceMgr.(*fakeResourceCapacityProvider)

	// A stopped guest has given its charge back, so the start takes a new one.
	ledger := &vmLedger{}
	mgr := vm.NewManager()
	mgr.SetDeps(vm.Deps{VolumeMounter: refusingMounter{}})
	mgr.Insert(stopped)
	mgr.ReleaseCharge(stopped)
	mgr.SetDeps(vm.Deps{VolumeMounter: refusingMounter{}, Resources: ledger})
	f.svc.vmMgr = mgr

	err := f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID})

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientAddressCapacity, err.Error())
	require.Len(t, prov.allocated, 1, "the start took no compute charge, so the case proves nothing about giving it back")
	ledger.mu.Lock()
	assert.Len(t, ledger.returned, 1, "the refused start kept the compute it took")
	ledger.mu.Unlock()
	assert.Equal(t, vm.StateStopped, mgr.Status(stopped))
	assert.True(t, stopped.AutoAssignPublicIP, "a retry would start the instance with no address at all")
}

// The stop clears the ENI's address, so a usual start has no Elastic IP to
// find and must not pay for the association scan.
func TestAStartWithNoAddressOnTheInterfaceDoesNotScanForAnElasticIP(t *testing.T) {
	stopped := releasedOnStop("i-noscan")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)

	require.Error(t, f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID}))

	assert.Equal(t, 1, f.ipam.calls)
	assert.Zero(t, f.eni.eniHasEIPCalls, "a start scanned the Elastic IPs for an interface with no address")
}

// The NAT reconciler builds from the ENI record, so an address the record did
// not take is one nothing routes: the start is refused and the lease returned.
func TestAStartWhoseInterfaceRefusesTheAddressIsRefused(t *testing.T) {
	stopped := releasedOnStop("i-enirefused")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)
	f.eni.swapErr = errors.New("update ENI record: wrong last sequence")

	err := f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID})

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released, "the refused start kept the address it took")
	assert.Equal(t, []string{"203.0.113.20"}, f.eni.clears, "the lease went back before the ENI was checked")
	assert.Empty(t, stopped.PublicIP)
	assert.True(t, stopped.AutoAssignPublicIP, "a retry would start the instance with no address at all")
	assert.Equal(t, vm.StateStopped, f.svc.vmMgr.Status(stopped))
}

// An Elastic IP stamped on the interface after the start read it, but before
// the start's write, stays: the start gives its address back and is refused.
func TestAStartDoesNotWriteOverAnElasticIPStampedBeforeItsWrite(t *testing.T) {
	stopped := releasedOnStop("i-stampedfirst")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)
	eni := f.eni.getENIByID["eni-1"]
	f.eni.beforeSwap = func() { eni.PublicIpAddress = "198.51.100.9" }

	err := f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID})

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, err.Error())
	assert.Equal(t, "198.51.100.9", eni.PublicIpAddress, "the start wrote over the Elastic IP on the ENI")
	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released, "the refused start kept the address it took")
	assert.True(t, stopped.AutoAssignPublicIP)
}

// An AssociateAddress that lands on the VM while the start is taking an address
// wins: the instance keeps the Elastic IP and the start gives back what it took.
func TestAStartKeepsAnAddressAssociatedWhileItAllocated(t *testing.T) {
	stopped := releasedOnStop("i-assocfirst")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)
	eni := f.eni.getENIByID["eni-1"]
	f.eni.onSwap = func() {
		f.svc.vmMgr.UpdateState(stopped.ID, func(v *vm.VM) { v.PublicIP = "198.51.100.9" })
		eni.PublicIpAddress = "198.51.100.9"
	}

	require.Error(t, f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID}))

	assert.Equal(t, "198.51.100.9", stopped.PublicIP, "the start wrote over the address the customer associated")
	assert.Equal(t, "198.51.100.9", eni.PublicIpAddress, "the start cleared the associated address from the ENI")
	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released, "the start kept an address the instance does not use")
}

// A start whose record a terminate or a relaunch replaced must not write an
// address to a record it no longer holds.
func TestAStartWhoseRecordWasReplacedIsRefused(t *testing.T) {
	stopped := releasedOnStop("i-replaced")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)
	replacement := releasedOnStop("i-replaced")
	f.eni.onSwap = func() { f.svc.vmMgr.Insert(replacement) }

	err := f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID})

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, err.Error())
	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released)
	assert.Equal(t, []string{"203.0.113.20"}, f.eni.clears)
	assert.Empty(t, f.eni.getENIByID["eni-1"].PublicIpAddress, "the ENI still names an address the pool has back")
	assert.Empty(t, replacement.PublicIP, "the start wrote an address to a record it does not hold")
	assert.Empty(t, stopped.PublicIP)
}

// A launch that fails after an AssociateAddress replaced the start's address
// keeps the Elastic IP on the VM and ENI.
func TestAFailedLaunchKeepsAnElasticIPAssociatedDuringIt(t *testing.T) {
	stopped := releasedOnStop("i-assocduring")
	f := newStartFixture(t, stopped)
	eni := f.eni.getENIByID["eni-1"]
	mgr := vm.NewManager()
	mgr.SetDeps(vm.Deps{VolumeMounter: associatingMounter{eni: eni, eip: "198.51.100.9"}})
	mgr.Insert(stopped)
	f.svc.vmMgr = mgr

	require.Error(t, f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID}))

	assert.Equal(t, []string{"203.0.113.20"}, f.eni.clears, "the ENI clear was not conditional on the start's address")
	assert.Equal(t, "198.51.100.9", eni.PublicIpAddress, "the rollback cleared the Elastic IP from the ENI")
	assert.Equal(t, "198.51.100.9", stopped.PublicIP, "the rollback cleared the Elastic IP from the VM")
	assert.False(t, stopped.AutoAssignPublicIP, "the rollback marked an instance holding an Elastic IP as owed an address")
}

// A rollback that cannot clear the start's address from the ENI keeps the
// lease, so the pool cannot hand out an address the ENI still names.
func TestAFailedLaunchWhoseInterfaceClearFailsKeepsTheLease(t *testing.T) {
	stopped := releasedOnStop("i-clearfails")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)
	f.eni.clearErr = errors.New("update ENI record: wrong last sequence")

	require.Error(t, f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID}))

	assert.Equal(t, "203.0.113.20", f.eni.getENIByID["eni-1"].PublicIpAddress)
	assert.Empty(t, f.rel.released, "the pool has back an address the ENI still names")
	assert.Equal(t, "203.0.113.20", stopped.PublicIP, "the instance lost the address it still holds")
	assert.False(t, stopped.AutoAssignPublicIP)

	// The pool is now full. The retry starts on the address it kept.
	f.eni.clearErr = nil
	f.ipam.err = errors.New(awserrors.ErrorInsufficientAddressCapacity)
	err := f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID})
	require.Error(t, err)
	assert.NotEqual(t, awserrors.ErrorInsufficientAddressCapacity, err.Error(), "the retry asked a full pool for another address")
	assert.Equal(t, 1, f.ipam.calls)
	assert.Equal(t, "203.0.113.20", stopped.PublicIP)
}

// A write whose reply was lost may have landed, so the start clears the ENI
// before the lease goes back to the pool.
func TestAStartWhoseAddressWriteReplyIsLostClearsTheInterfaceFirst(t *testing.T) {
	stopped := releasedOnStop("i-lostreply")
	f := newStartFixture(t, stopped)
	f.svc.vmMgr.Insert(stopped)
	f.eni.swapErr = errors.New("nats: timeout")
	f.eni.swapLands = true

	require.Error(t, f.svc.StartInstance(context.Background(), stopped, ec2v1.EC2InstanceCommand{ID: stopped.ID}))

	assert.Empty(t, f.eni.getENIByID["eni-1"].PublicIpAddress, "the pool has back an address the ENI still names")
	assert.Equal(t, []string{"203.0.113.20"}, f.rel.released)
	assert.True(t, stopped.AutoAssignPublicIP)
}
