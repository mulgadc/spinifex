package vm

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
)

// newHotPlugTestVM returns a VM in StateRunning with a non-nil QMPClient
// and a pre-populated ENIRequests allocator. The stub controller is
// substituted via the newDeviceController seam for the duration of the
// test (cleanup restores the production factory).
func newHotPlugTestVM(t *testing.T, slots int) (*Manager, *VM, *StubDeviceController) {
	t.Helper()
	mgr, v, stub, _ := newHotPlugTestVMWithPlumber(t, slots)
	return mgr, v, stub
}

// newHotPlugTestVMWithPlumber is the variant that exposes the fake
// NetworkPlumber so 3c tests can assert tap/OVS SetupTap / CleanupTap calls.
func newHotPlugTestVMWithPlumber(t *testing.T, slots int) (*Manager, *VM, *StubDeviceController, *fakeNetworkPlumber) {
	t.Helper()
	plumber := &fakeNetworkPlumber{}
	mgr := NewManagerWithDeps(Deps{NetworkPlumber: plumber})
	stub := NewStubDeviceController()
	available := make([]int, 0, slots)
	for i := 1; i <= slots; i++ {
		available = append(available, i)
	}
	v := &VM{
		ID:        "i-test",
		Status:    StateRunning,
		QMPClient: &qmp.QMPClient{},
		ENIRequests: ENIRequests{
			AvailableSlots:  available,
			AttachedByENIID: make(map[string]int),
		},
	}
	mgr.Insert(v)

	origFactory := newDeviceController
	newDeviceController = func(*VM) DeviceController { return stub }
	origSleep := eniPipelineSleep
	eniPipelineSleep = func(time.Duration) {}
	t.Cleanup(func() {
		newDeviceController = origFactory
		eniPipelineSleep = origSleep
	})
	return mgr, v, stub, plumber
}

// TestHotPlugENI_OffloadPolicySuppression pins the hot-plug half of the
// offload contract through the real pipeline: with the policy off, the
// device_add map carries the probed PCI suppression set as false; with the
// default policy — nil deps — it carries none of it.
func TestHotPlugENI_OffloadPolicySuppression(t *testing.T) {
	suppression, _ := suppressionFor(t, fullHelp(), fullHelp())
	for _, tc := range []struct {
		name      string
		suppress  *OffloadSuppression
		runningQ  []string // what the running QEMU's device-list-properties reports; nil exercises the fallback
		wantFalse []string
		absent    []string
	}{
		// A running process that accepts everything gets the full canonical set.
		{"off policy, running QEMU accepts all", suppression,
			append(append([]string{}, wantSuppression...), "mac", "netdev"), wantSuppression, nil},
		// A rollback: the running process only knows the stable core, so the
		// filter derives exactly what it can honor from the full contract.
		{"off policy, running QEMU predates a property", suppression, []string{"csum", "ctrl_guest_offloads", "mac", "netdev"},
			[]string{"csum", "ctrl_guest_offloads"},
			[]string{"guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn", "guest_ufo", "guest_uso4", "guest_uso6", "host_tso4", "host_tso6", "host_ecn", "host_ufo", "host_uso"}},
		// A capability list naming none of the canonical properties cannot
		// describe the device: the full suppression set stays.
		{"off policy, capability list has no canonical properties", suppression, []string{"mac", "netdev"}, wantSuppression, nil},
		// A capability query that cannot run keeps the full canonical set:
		// if the running process rejects a property, device_add fails loudly
		// and the pipeline rolls back, which beats silent offloads.
		{"off policy, capability query fails", suppression, nil, wantSuppression, nil},
		{"default policy", nil, nil, nil, []string{"csum", "guest_csum", "ctrl_guest_offloads"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManagerWithDeps(Deps{NetworkPlumber: &fakeNetworkPlumber{}, GuestOffloadSuppression: tc.suppress})
			stub := NewStubDeviceController()
			if tc.runningQ != nil {
				stub.SetDeviceListProperties(tc.runningQ)
			}
			v := &VM{
				ID:        "i-test",
				Status:    StateRunning,
				QMPClient: &qmp.QMPClient{},
				Config:    Config{Architecture: "x86_64"},
				ENIRequests: ENIRequests{
					AvailableSlots:  []int{1},
					AttachedByENIID: map[string]int{},
				},
			}
			mgr.Insert(v)
			origFactory := newDeviceController
			newDeviceController = func(*VM) DeviceController { return stub }
			origSleep := eniPipelineSleep
			eniPipelineSleep = func(time.Duration) {}
			t.Cleanup(func() {
				newDeviceController = origFactory
				eniPipelineSleep = origSleep
			})

			if _, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01"); err != nil {
				t.Fatalf("HotPlugENI: %v", err)
			}
			var deviceArgs map[string]any
			for _, c := range stub.Calls() {
				if c.Execute == "device_add" {
					deviceArgs = c.Args
				}
			}
			if deviceArgs == nil {
				t.Fatalf("no device_add call; calls=%+v", stub.Calls())
			}
			for _, prop := range tc.wantFalse {
				if got, ok := deviceArgs[prop]; !ok || got != false {
					t.Errorf("deviceArgs[%s] = %v ok=%v, want false: %s must be suppressed on the hot-plugged NIC", prop, got, ok, prop)
				}
			}
			for _, prop := range tc.absent {
				if _, ok := deviceArgs[prop]; ok {
					t.Errorf("deviceArgs[%s] present: %s must not be touched under this policy", prop, prop)
				}
			}
		})
	}
}

func TestHotPlugENI_SuccessPath(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 2)

	res, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if err != nil {
		t.Fatalf("HotPlugENI: %v", err)
	}
	if res.Slot != 1 {
		t.Errorf("slot = %d, want 1", res.Slot)
	}
	if !stub.HasDevice("net-eni-1") {
		t.Errorf("device net-eni-1 not attached in stub")
	}
	if !stub.HasNetdev("hostnet-eni-1") {
		t.Errorf("netdev hostnet-eni-1 not attached in stub")
	}
	if got, ok := v.ENIRequests.AttachedByENIID["eni-aaaa"]; !ok || got != 1 {
		t.Errorf("AttachedByENIID[eni-aaaa] = %v ok=%v, want 1 true", got, ok)
	}
	if len(v.ENIRequests.AvailableSlots) != 1 || v.ENIRequests.AvailableSlots[0] != 2 {
		t.Errorf("AvailableSlots = %v, want [2]", v.ENIRequests.AvailableSlots)
	}
}

func TestHotPlugENI_CallOrder(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 1)

	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01"); err != nil {
		t.Fatalf("HotPlugENI: %v", err)
	}
	calls := stub.Calls()
	want := []string{"netdev_add", "device_add", "query-pci"}
	if len(calls) < len(want) {
		t.Fatalf("call count = %d, want >= %d (%v)", len(calls), len(want), calls)
	}
	for i, w := range want {
		if calls[i].Execute != w {
			t.Errorf("call[%d] = %s, want %s", i, calls[i].Execute, w)
		}
	}
}

func TestHotPlugENI_DeviceAddFailureRollsBack(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 2)
	wantErr := errors.New("device_add boom")
	stub.SetFailNext("device_add", wantErr)

	_, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if err == nil || !strings.Contains(err.Error(), "device_add") {
		t.Fatalf("HotPlugENI err = %v, want device_add failure", err)
	}
	if stub.HasDevice("net-eni-1") {
		t.Errorf("device net-eni-1 left attached after rollback")
	}
	if stub.HasNetdev("hostnet-eni-1") {
		t.Errorf("netdev hostnet-eni-1 left attached after rollback")
	}
	if _, ok := v.ENIRequests.AttachedByENIID["eni-aaaa"]; ok {
		t.Errorf("AttachedByENIID still tracks eni-aaaa after rollback")
	}
	if !containsSlot(v.ENIRequests.AvailableSlots, 1) {
		t.Errorf("slot 1 not returned to free-list: %v", v.ENIRequests.AvailableSlots)
	}
}

func TestHotPlugENI_NetdevAddFailureRollsBack(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 1)
	stub.SetFailNext("netdev_add", errors.New("netdev boom"))

	_, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if err == nil {
		t.Fatalf("HotPlugENI: want error, got nil")
	}
	if stub.HasNetdev("hostnet-eni-1") {
		t.Errorf("netdev should not exist after netdev_add failure")
	}
	if !containsSlot(v.ENIRequests.AvailableSlots, 1) {
		t.Errorf("slot 1 not returned to free-list")
	}
}

func TestHotPlugENI_AttachmentLimitExceeded(t *testing.T) {
	mgr, v, _ := newHotPlugTestVM(t, 0)
	_, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if !errors.Is(err, ErrAttachmentLimitExceeded) {
		t.Fatalf("err = %v, want ErrAttachmentLimitExceeded", err)
	}
}

func TestHotPlugENI_IdempotentReattach(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 2)

	res1, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if err != nil {
		t.Fatalf("first attach: %v", err)
	}
	callsBefore := len(stub.Calls())
	res2, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if err != nil {
		t.Fatalf("idempotent reattach: %v", err)
	}
	if res1.Slot != res2.Slot {
		t.Errorf("idempotent slot drift: %d vs %d", res1.Slot, res2.Slot)
	}
	if got := len(stub.Calls()); got != callsBefore {
		t.Errorf("second attach issued %d new calls, want 0", got-callsBefore)
	}
}

func TestHotPlugENI_RejectsNonRunning(t *testing.T) {
	mgr, v, _ := newHotPlugTestVM(t, 1)
	v.Status = StateStopped
	_, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("err = %v, want ErrInvalidTransition", err)
	}
}

func TestHotPlugENI_RejectsNilQMP(t *testing.T) {
	mgr, v, _ := newHotPlugTestVM(t, 1)
	v.QMPClient = nil
	_, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01")
	if !errors.Is(err, ErrQMPUnavailable) {
		t.Fatalf("err = %v, want ErrQMPUnavailable", err)
	}
}

func TestHotUnplugENI_SuccessFreesSlot(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 2)
	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := mgr.HotUnplugENI(t.Context(), v, "eni-aaaa", false); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if stub.HasDevice("net-eni-1") {
		t.Errorf("device should be gone after detach")
	}
	if stub.HasNetdev("hostnet-eni-1") {
		t.Errorf("netdev should be gone after detach")
	}
	if _, ok := v.ENIRequests.AttachedByENIID["eni-aaaa"]; ok {
		t.Errorf("AttachedByENIID still tracks eni-aaaa")
	}
	if !containsSlot(v.ENIRequests.AvailableSlots, 1) {
		t.Errorf("slot 1 not returned to free-list: %v", v.ENIRequests.AvailableSlots)
	}
}

func TestHotUnplugENI_NotAttached(t *testing.T) {
	mgr, v, _ := newHotPlugTestVM(t, 1)
	err := mgr.HotUnplugENI(t.Context(), v, "eni-missing", false)
	if !errors.Is(err, ErrENINotAttached) {
		t.Fatalf("err = %v, want ErrENINotAttached", err)
	}
}

func TestHotUnplugENI_DeviceDelFailureWithoutForce(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 1)
	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	stub.SetFailNext("device_del", errors.New("device_del boom"))

	err := mgr.HotUnplugENI(t.Context(), v, "eni-aaaa", false)
	if err == nil {
		t.Fatalf("want error, got nil")
	}
	if !stub.HasDevice("net-eni-1") {
		t.Errorf("device should still be present after device_del failure (no force)")
	}
}

func TestHotUnplugENI_ForceContinuesPastFailure(t *testing.T) {
	mgr, v, stub := newHotPlugTestVM(t, 1)
	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-aaaa", "02:00:00:00:00:01"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	stub.SetFailNext("device_del", errors.New("device_del boom"))

	// query-pci poll will see device still present until we manually nuke it.
	// Pre-clear so the wait-for-absence loop exits quickly under force.
	stub.mu.Lock()
	delete(stub.devices, "net-eni-1")
	stub.mu.Unlock()

	if err := mgr.HotUnplugENI(t.Context(), v, "eni-aaaa", true); err != nil {
		t.Fatalf("force detach: %v", err)
	}
	if _, ok := v.ENIRequests.AttachedByENIID["eni-aaaa"]; ok {
		t.Errorf("AttachedByENIID still tracks eni-aaaa after force detach")
	}
}

func TestWaitForPCIDevice_TimeoutOnAttach(t *testing.T) {
	stub := NewStubDeviceController()
	origSleep := eniPipelineSleep
	origMax := eniPipeline.AttachPollMax
	eniPipelineSleep = func(time.Duration) {}
	eniPipeline.AttachPollMax = 3
	t.Cleanup(func() {
		eniPipelineSleep = origSleep
		eniPipeline.AttachPollMax = origMax
	})

	err := waitForPCIDevice(stub, "net-eni-99", true)
	if !errors.Is(err, ErrENIPipelineTimeout) {
		t.Fatalf("err = %v, want ErrENIPipelineTimeout", err)
	}
}

func TestHotPlugENI_ConcurrentAttachesSerialize(t *testing.T) {
	mgr, v, _ := newHotPlugTestVM(t, 3)

	var wg sync.WaitGroup
	results := make(chan int, 3)
	errs := make(chan error, 3)
	for i := range 3 {
		wg.Add(1)
		eniID := fmt.Sprintf("eni-%04d", i)
		mac := fmt.Sprintf("02:00:00:00:00:%02d", i+1)
		go func() {
			defer wg.Done()
			res, err := mgr.HotPlugENI(t.Context(), v, eniID, mac)
			if err != nil {
				errs <- err
				return
			}
			results <- res.Slot
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		t.Errorf("concurrent attach failed: %v", e)
	}
	seen := map[int]bool{}
	for s := range results {
		if seen[s] {
			t.Errorf("slot %d returned twice", s)
		}
		seen[s] = true
	}
	if len(seen) != 3 {
		t.Errorf("got %d distinct slots, want 3", len(seen))
	}
}

// A hot-plugged ENI must come up on the same vhost and multiqueue settings as
// a cold-booted one, or an instance's network performance depends on how its
// NIC happened to arrive — a divergence that surfaces as an irreproducible
// customer report rather than a test failure.
func TestHotPlugENI_MatchesColdBootNICOptions(t *testing.T) {
	mgr, v, stub, _ := newHotPlugTestVMWithPlumber(t, 2)
	v.Config.CPUCount = 4
	v.Config.MachineType = "q35"
	queues := NICQueues(v.Config.CPUCount)

	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc"); err != nil {
		t.Fatalf("HotPlugENI: %v", err)
	}

	var netdevArgs, deviceArgs map[string]any
	for _, c := range stub.Calls() {
		switch c.Execute {
		case "netdev_add":
			netdevArgs = c.Args
		case "device_add":
			deviceArgs = c.Args
		}
	}
	if netdevArgs == nil || deviceArgs == nil {
		t.Fatalf("missing netdev_add/device_add; calls=%+v", stub.Calls())
	}

	// The cold-boot path renders the same NIC as command-line strings. Compare
	// against those so the two paths cannot drift independently.
	coldNetDev := TapNetDev("hostnet-eni-1", TapDeviceName("eni-abc123"), queues).Value
	coldDevice := NetDevice(v.Config.MachineType, "hostnet-eni-1", "02:00:00:aa:bb:cc", queues, 0, "x86_64", nil).Value

	if got := netdevArgs["vhost"]; got != true {
		t.Errorf("netdev_add vhost = %v, want true (cold boot renders %q)", got, coldNetDev)
	}
	if got := netdevArgs["queues"]; got != queues {
		t.Errorf("netdev_add queues = %v, want %d (cold boot renders %q)", got, queues, coldNetDev)
	}
	if got := deviceArgs["mq"]; got != true {
		t.Errorf("device_add mq = %v, want true (cold boot renders %q)", got, coldDevice)
	}
	if got, want := deviceArgs["vectors"], 2*queues+2; got != want {
		t.Errorf("device_add vectors = %v, want %d (cold boot renders %q)", got, want, coldDevice)
	}
}

// A single-queue instance must not ask for mq/vectors at all: an mq=on NIC
// with one queue pair is a different device model to the guest.
func TestHotPlugENI_SingleQueueOmitsMultiqueue(t *testing.T) {
	mgr, v, stub, _ := newHotPlugTestVMWithPlumber(t, 2)
	v.Config.CPUCount = 1

	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc"); err != nil {
		t.Fatalf("HotPlugENI: %v", err)
	}

	for _, c := range stub.Calls() {
		switch c.Execute {
		case "netdev_add":
			if c.Args["vhost"] != true {
				t.Errorf("netdev_add vhost = %v, want true even at one queue", c.Args["vhost"])
			}
			if _, ok := c.Args["queues"]; ok {
				t.Errorf("netdev_add carries queues at one queue: %+v", c.Args)
			}
		case "device_add":
			if _, ok := c.Args["mq"]; ok {
				t.Errorf("device_add carries mq at one queue: %+v", c.Args)
			}
			if _, ok := c.Args["vectors"]; ok {
				t.Errorf("device_add carries vectors at one queue: %+v", c.Args)
			}
		}
	}
}

func TestHotPlugENI_WiresTapOnBrInt(t *testing.T) {
	mgr, v, _, plumber := newHotPlugTestVMWithPlumber(t, 2)

	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc"); err != nil {
		t.Fatalf("HotPlugENI: %v", err)
	}
	if len(plumber.setupCalls) != 1 {
		t.Fatalf("SetupTap calls = %d, want 1", len(plumber.setupCalls))
	}
	got := plumber.setupCalls[0]
	want := VPCTapSpec("eni-abc123", "02:00:00:aa:bb:cc", NICQueues(v.Config.CPUCount), mgr.deps.GuestMTU)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SetupTap spec = %+v, want %+v", got, want)
	}
	if len(plumber.cleanupCalls) != 0 {
		t.Errorf("CleanupTap called %d times on success, want 0", len(plumber.cleanupCalls))
	}
}

func TestHotPlugENI_TapSetupFailureAbortsBeforeQMP(t *testing.T) {
	mgr, v, stub, plumber := newHotPlugTestVMWithPlumber(t, 1)
	plumber.setupErr = errors.New("ovs add-port boom")

	_, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc")
	if err == nil || !strings.Contains(err.Error(), "tap/ovs setup") {
		t.Fatalf("err = %v, want tap/ovs setup failure", err)
	}
	if len(stub.Calls()) != 0 {
		t.Errorf("QMP calls issued after tap setup failure: %v", stub.Calls())
	}
	if !containsSlot(v.ENIRequests.AvailableSlots, 1) {
		t.Errorf("slot 1 not returned to free-list: %v", v.ENIRequests.AvailableSlots)
	}
}

func TestHotPlugENI_QMPFailureCleansUpTap(t *testing.T) {
	mgr, v, stub, plumber := newHotPlugTestVMWithPlumber(t, 1)
	stub.SetFailNext("netdev_add", errors.New("netdev boom"))

	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc"); err == nil {
		t.Fatalf("HotPlugENI: want error, got nil")
	}
	wantTap := TapDeviceName("eni-abc123")
	if len(plumber.cleanupCalls) != 1 || plumber.cleanupCalls[0] != wantTap {
		t.Errorf("CleanupTap calls = %v, want [%s]", plumber.cleanupCalls, wantTap)
	}
}

func TestHotUnplugENI_CleansUpTap(t *testing.T) {
	mgr, v, _, plumber := newHotPlugTestVMWithPlumber(t, 1)
	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := mgr.HotUnplugENI(t.Context(), v, "eni-abc123", false); err != nil {
		t.Fatalf("detach: %v", err)
	}
	wantTap := TapDeviceName("eni-abc123")
	if len(plumber.cleanupCalls) != 1 || plumber.cleanupCalls[0] != wantTap {
		t.Errorf("CleanupTap calls = %v, want [%s]", plumber.cleanupCalls, wantTap)
	}
}

func containsSlot(slots []int, s int) bool {
	return slices.Contains(slots, s)
}

// A hot-plugged ENI gets one queue pair per vCPU from the manager's default
// deps, which is what a cluster running IPsec builds. ENA sizes queues by
// instance whatever the encryption on the wire.
func TestHotPlugENI_QueuesFollowVCPUsWithIPsecOn(t *testing.T) {
	mgr, v, stub, plumber := newHotPlugTestVMWithPlumber(t, 2)
	v.Config.CPUCount = 4
	v.Config.MachineType = "q35"

	if _, err := mgr.HotPlugENI(t.Context(), v, "eni-abc123", "02:00:00:aa:bb:cc"); err != nil {
		t.Fatalf("HotPlugENI: %v", err)
	}

	for _, c := range stub.Calls() {
		switch c.Execute {
		case "netdev_add":
			if got := c.Args["queues"]; got != 4 {
				t.Errorf("netdev_add queues = %v, want 4", got)
			}
		case "device_add":
			if got := c.Args["mq"]; got != true {
				t.Errorf("device_add mq = %v, want true", got)
			}
			if got := c.Args["vectors"]; got != 10 {
				t.Errorf("device_add vectors = %v, want 10", got)
			}
		}
	}
	if len(plumber.setupCalls) != 1 || plumber.setupCalls[0].Queues != 4 {
		t.Errorf("SetupTap specs = %+v, want one tap with 4 queues", plumber.setupCalls)
	}
}
