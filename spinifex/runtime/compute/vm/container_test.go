// unexported spx-guest-ctl seam and the package's own fakes.
//
//test:in-package — the container guest paths are driven through the
package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/guestctr"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeGuestCtl stands in for spx-guest-ctl. show answers from a queue whose
// last entry repeats; errs fails a verb.
type fakeGuestCtl struct {
	mu    sync.Mutex
	calls []string
	show  []string
	errs  map[string]error
}

func useGuestCtl(t *testing.T, show ...string) *fakeGuestCtl {
	t.Helper()
	f := &fakeGuestCtl{show: show, errs: map[string]error{}}
	prev := runGuestCtl
	runGuestCtl = f.run
	t.Cleanup(func() { runGuestCtl = prev })
	return f
}

func (f *fakeGuestCtl) run(_ context.Context, verb, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, verb+" "+id)
	if err := f.errs[verb]; err != nil {
		return "", err
	}
	if verb != "show" || len(f.show) == 0 {
		return "", nil
	}
	out := f.show[0]
	if len(f.show) > 1 {
		f.show = f.show[1:]
	}
	return out, nil
}

func (f *fakeGuestCtl) setShow(show ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.show = show
}

func (f *fakeGuestCtl) fail(verb string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[verb] = err
}

func (f *fakeGuestCtl) verbs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if verb, _, _ := strings.Cut(c, " "); verb != "show" {
			out = append(out, verb)
		}
	}
	return out
}

func activeUnit(pid int) string {
	return fmt.Sprintf("ActiveState=active\nExecMainStatus=0\nMainPID=%d\n", pid)
}

func stoppedUnit(status int) string {
	return fmt.Sprintf("ActiveState=inactive\nExecMainStatus=%d\nMainPID=0\n", status)
}

// fakeVethPlumber is a NetworkPlumber that can also make veth pairs.
type fakeVethPlumber struct {
	*fakeNetworkPlumber

	mu      sync.Mutex
	veths   []string
	vethErr error
}

var _ VethPlumber = (*fakeVethPlumber)(nil)

func (p *fakeVethPlumber) SetupVeth(spec TapSpec, peer string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.veths = append(p.veths, spec.Name+" "+spec.Bridge+" "+peer)
	return p.vethErr
}

func (p *fakeVethPlumber) SetupVethInNetns(spec TapSpec, peer, netnsPath, peerMAC string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.veths = append(p.veths, fmt.Sprintf("%s %s %s %s %s %d", spec.Name, spec.Bridge, peer, netnsPath, peerMAC, spec.MTU))
	return p.vethErr
}

const containerID = "i-0c0ffee000000001"

func containerVM() *VM {
	return &VM{
		ID:           containerID,
		InstanceType: "gb10.small",
		Status:       StatePending,
		ENIId:        "eni-0abc",
		ENIMac:       "02:00:00:AA:BB:CC",
		Instance:     &ec2.Instance{PrivateIpAddress: aws.String("172.31.0.6"), SubnetId: aws.String("subnet-1")},
		EBSRequests: EBSRequests{Requests: []EBSRequest{{
			Name: "vol-1", Boot: true,
			NBDURI: "nbd+unix:///?socket=" + filepath.Join(guestctr.NBDSocketDir, "vol-1.sock"),
		}}},
	}
}

type containerRig struct {
	m       *Manager
	mounter *fakeVolumeMounter
	plumber *fakeVethPlumber
	rt      *recordedTransitions
	crashes chan error
}

func newContainerRig(t *testing.T) *containerRig {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	r := &containerRig{
		mounter: &fakeVolumeMounter{},
		plumber: &fakeVethPlumber{fakeNetworkPlumber: &fakeNetworkPlumber{}},
		rt:      &recordedTransitions{},
		crashes: make(chan error, 4),
	}
	r.m = NewManager()
	r.rt.bind(r.m)
	r.m.SetDeps(Deps{
		NodeID:                "test-node",
		StateStore:            newFakeStateStore(),
		VolumeMounter:         r.mounter,
		VolumeStateUpdater:    &fakeVolumeStateUpdater{},
		InstanceCleaner:       &recordingInstanceCleaner{},
		NetworkPlumber:        r.plumber,
		InstanceTypes:         fakeInstanceTypeResolver{"gb10.small": {VCPUs: 2, MemoryMiB: 2048, Architecture: "arm64"}},
		TransitionState:       r.rt.apply,
		ShutdownSignal:        func() bool { return false },
		GuestMTU:              9000,
		ContainerPollInterval: time.Millisecond,
		CrashHandler:          func(_ *VM, err error) { r.crashes <- err },
	})
	// Every watcher must end before the seam is put back.
	t.Cleanup(r.m.goroutineWg.Wait)
	return r
}

// retire ends the watcher of instance and waits for it.
func (r *containerRig) retire(instance *VM) {
	instance.qemuPID.Store(0)
	r.m.goroutineWg.Wait()
}

func paramsExist(id string) bool {
	_, err := os.Stat(guestctr.ParamsPath(hostprocess.RuntimeDir(), id))
	return err == nil
}

func TestShowGuestUnit(t *testing.T) {
	t.Run("parses the unit", func(t *testing.T) {
		useGuestCtl(t, "ActiveState=failed\nExecMainStatus=130\nMainPID=0\nother line\n")
		u, err := showGuestUnit(t.Context(), containerID)
		require.NoError(t, err)
		assert.Equal(t, guestUnit{ActiveState: "failed", ExecMainStatus: 130}, u)
		assert.False(t, u.active())
	})
	t.Run("no ActiveState", func(t *testing.T) {
		useGuestCtl(t, "MainPID=7\n")
		_, err := showGuestUnit(t.Context(), containerID)
		assert.Error(t, err)
	})
	t.Run("helper fails", func(t *testing.T) {
		ctl := useGuestCtl(t)
		ctl.fail("show", errors.New("sudo: a password is required"))
		_, err := showGuestUnit(t.Context(), containerID)
		assert.Error(t, err)
	})
}

// A unit the daemon cannot read may still run a guest; calling it stopped
// would let a caller start a second guest on the same root volume.
func TestContainerActiveTreatsAnUnreadableUnitAsRunning(t *testing.T) {
	ctl := useGuestCtl(t, stoppedUnit(0))
	assert.False(t, containerActive(containerID))
	ctl.setShow("ActiveState=activating\n")
	assert.True(t, containerActive(containerID))
	ctl.fail("show", errors.New("timeout"))
	assert.True(t, containerActive(containerID))
}

func TestContainerShapeAllowed(t *testing.T) {
	cases := map[string]struct {
		change func(*VM)
		ok     bool
	}{
		"root volume and one ENI": {func(*VM) {}, true},
		"detaching data volume": {func(v *VM) {
			v.EBSRequests.Requests = append(v.EBSRequests.Requests, EBSRequest{Name: "vol-2", Detaching: true})
		}, true},
		"no ENI":      {func(v *VM) { v.ENIId = "" }, false},
		"second ENI":  {func(v *VM) { v.ExtraENIs = append(v.ExtraENIs, ExtraENI{}) }, false},
		"data volume": {func(v *VM) { v.EBSRequests.Requests = append(v.EBSRequests.Requests, EBSRequest{Name: "vol-2"}) }, false},
		"EFI is fine": {func(v *VM) {
			v.EBSRequests.Requests = append(v.EBSRequests.Requests, EBSRequest{Name: "efi", EFI: true})
		}, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			v := containerVM()
			c.change(v)
			err := containerShapeAllowed(v)
			assert.Equal(t, c.ok, err == nil, "err = %v", err)
		})
	}
}

func TestBootNBDSocket(t *testing.T) {
	cases := map[string]struct {
		uri, want string
	}{
		"socket in the NBD directory": {"nbd+unix:///?socket=" + guestctr.NBDSocketDir + "/vol-1.sock", "vol-1.sock"},
		"TCP export":                  {"nbd://127.0.0.1:10809/vol-1", ""},
		"socket elsewhere":            {"nbd+unix:///?socket=/tmp/vol-1.sock", ""},
		"socket escapes the dir":      {"nbd+unix:///?socket=" + guestctr.NBDSocketDir + "/../x.sock", ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			v := containerVM()
			v.EBSRequests.Requests[0].NBDURI = c.uri
			got, err := bootNBDSocket(v)
			if c.want == "" {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
	v := containerVM()
	v.EBSRequests.Requests[0].Boot = false
	_, err := bootNBDSocket(v)
	assert.Error(t, err, "an instance with no root volume")
}

func TestContainerHostnameIsTheEC2ResourceName(t *testing.T) {
	v := containerVM()
	assert.Equal(t, "ip-172-31-0-6", containerHostname(v))
	v.Instance = nil
	assert.Equal(t, "0c0ffee000000001", containerHostname(v))
}

func TestPickContainerCPUs(t *testing.T) {
	host := runtime.NumCPU()
	if host < 4 {
		t.Skipf("needs 4 CPUs, host has %d", host)
	}
	r := newContainerRig(t)
	other := &VM{ID: "i-0000000000000002", InstanceType: "gb10.small"}
	qemu := &VM{ID: "i-0000000000000003", InstanceType: "t4g.small"}
	r.m.Insert(other)
	r.m.Insert(qemu)
	held := guestctr.Params{
		InstanceID: other.ID, CPUs: []int{host - 2, host - 1}, MemoryBytes: 1 << 30,
		UIDBase: guestctr.UIDBaseFor(other.ID), Hostname: "a", NBDSocket: "v.sock",
		VethPeer: guestctr.VethPeerName(other.ID), MAC: "02:00:00:00:00:01", MTU: 1500,
		SMBIOSUUID: "ec2a1b2c-0000-1111-2222-333344445555",
	}
	require.NoError(t, guestctr.WriteParams(hostprocess.RuntimeDir(), held))

	assert.Equal(t, []int{host - 4, host - 3}, r.m.pickContainerCPUs(containerID, 2),
		"the highest CPUs that no other guest holds")
	assert.Equal(t, []int{host - 1}, r.m.pickContainerCPUs(other.ID, 1),
		"a guest does not avoid its own CPUs")
	all := r.m.pickContainerCPUs(containerID, host+8)
	assert.Len(t, all, host, "a request past the host is capped at the host")
	assert.Equal(t, []int{host - 3}, r.m.pickContainerCPUs(containerID, 0), "a guest gets at least one CPU")
}

func TestPickContainerCPUsSharesWhenTooFewAreFree(t *testing.T) {
	host := runtime.NumCPU()
	r := newContainerRig(t)
	other := &VM{ID: "i-0000000000000002", InstanceType: "gb10.small"}
	r.m.Insert(other)
	cpus := make([]int, 0, host)
	for c := 1; c < host; c++ {
		cpus = append(cpus, c)
	}
	if len(cpus) == 0 {
		t.Skip("needs 2 CPUs")
	}
	held := guestctr.Params{
		InstanceID: other.ID, CPUs: cpus, MemoryBytes: 1 << 30,
		UIDBase: guestctr.UIDBaseFor(other.ID), Hostname: "a", NBDSocket: "v.sock",
		VethPeer: guestctr.VethPeerName(other.ID), MAC: "02:00:00:00:00:01", MTU: 1500,
		SMBIOSUUID: "ec2a1b2c-0000-1111-2222-333344445555",
	}
	require.NoError(t, guestctr.WriteParams(hostprocess.RuntimeDir(), held))
	assert.Equal(t, []int{0, host - 1}, r.m.pickContainerCPUs(containerID, 2),
		"the one free CPU, then the highest shared one")
}

func TestLaunchStartsTheContainerUnitAndReportsRunning(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t, stoppedUnit(0), activeUnit(4321))
	instance := containerVM()
	r.m.Insert(instance)

	require.NoError(t, r.m.launch(t.Context(), instance, nil))
	t.Cleanup(func() { r.retire(instance) })

	assert.Equal(t, []string{"start"}, ctl.verbs())
	assert.Equal(t, []InstanceState{StateRunning}, r.rt.targets(containerID))
	assert.Equal(t, []string{containerID}, r.mounter.mounted)
	assert.Equal(t, int64(4321), instance.qemuPID.Load(), "the watcher follows the unit's main PID")
	pid, err := hostprocess.ReadGuestPid(containerID)
	require.NoError(t, err)
	assert.Equal(t, 4321, pid)

	p, err := guestctr.ReadParams(guestctr.ParamsPath(hostprocess.RuntimeDir(), containerID), containerID, runtime.NumCPU())
	require.NoError(t, err)
	assert.Equal(t, "vol-1.sock", p.NBDSocket)
	assert.Equal(t, "ip-172-31-0-6", p.Hostname)
	assert.Equal(t, "02:00:00:aa:bb:cc", p.MAC, "the MAC is passed in lower case")
	assert.Equal(t, 9000, p.MTU)
	assert.Equal(t, int64(2048)<<20, p.MemoryBytes)
	assert.Len(t, p.CPUs, min(2, runtime.NumCPU()))

	spec := IMDSTapSpec(instance.ENIId, 1, 9000)
	assert.Equal(t, []string{spec.Name + " " + spec.Bridge + " " + guestctr.VethPeerName(containerID)}, r.plumber.veths)
	assert.Equal(t, 1, r.plumber.ensureBridgeCalls)
	assert.Len(t, r.plumber.imdsAttachCalls, 1)
	assert.Equal(t, filepath.Join(hostprocess.RuntimeDir(), "console-"+containerID+".log"), instance.Config.ConsoleLogPath)
}

// A start after a stop keeps the slot the persisted map holds for an
// attachment, so the next attach takes another slot.
func TestLaunchContainerKeepsTheHeldENISlots(t *testing.T) {
	r := newContainerRig(t)
	useGuestCtl(t, stoppedUnit(0), activeUnit(4321))
	instance := containerVM()
	instance.ENIRequests.AttachedByENIID = map[string]int{"eni-0held": 1}
	r.m.Insert(instance)

	require.NoError(t, r.m.launch(t.Context(), instance, nil))
	t.Cleanup(func() { r.retire(instance) })
	assert.ElementsMatch(t, []int{2, 3}, instance.ENIRequests.AvailableSlots)

	res, err := r.m.HotPlugENIAt(t.Context(), instance, "eni-0new", "02:00:00:00:00:0b", testSubnetID, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Slot)
	assert.Equal(t, map[string]int{"eni-0held": 1, "eni-0new": 2}, instance.ENIRequests.AttachedByENIID)
}

func TestLaunchContainerRefusesBeforeMounting(t *testing.T) {
	cases := map[string]struct {
		show   string
		change func(*containerRig, *VM)
	}{
		"guest already running": {activeUnit(1), func(*containerRig, *VM) {}},
		"second ENI":            {stoppedUnit(0), func(_ *containerRig, v *VM) { v.ExtraENIs = []ExtraENI{{}} }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newContainerRig(t)
			ctl := useGuestCtl(t, c.show)
			instance := containerVM()
			c.change(r, instance)
			r.m.Insert(instance)
			require.Error(t, r.m.launchContainer(t.Context(), instance))
			assert.Empty(t, r.mounter.mounted)
			assert.Empty(t, ctl.verbs())
		})
	}
}

func TestLaunchContainerMountFailureStartsNothing(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t, stoppedUnit(0))
	r.mounter.mountErr = errors.New("viperblock down")
	instance := containerVM()
	r.m.Insert(instance)
	require.ErrorIs(t, r.m.launchContainer(t.Context(), instance), r.mounter.mountErr)
	assert.Empty(t, ctl.verbs())
}

// Each start failure rolls back what the launch did: the unit is stopped, the
// tap removed and the volumes unmounted, so a retry starts clean.
func TestLaunchContainerRollsBackAFailedStart(t *testing.T) {
	cases := map[string]func(*containerRig, *fakeGuestCtl){
		"unit not active after start": func(_ *containerRig, ctl *fakeGuestCtl) { ctl.setShow(stoppedUnit(0), stoppedUnit(1)) },
		"start fails":                 func(_ *containerRig, ctl *fakeGuestCtl) { ctl.fail("start", errors.New("prepare failed")) },
		"veth fails":                  func(r *containerRig, _ *fakeGuestCtl) { r.plumber.vethErr = errors.New("RTNETLINK") },
		"no IMDS bridge":              func(r *containerRig, _ *fakeGuestCtl) { r.plumber.ensureBridgeErr = errors.New("ovs down") },
		"unknown instance type": func(r *containerRig, _ *fakeGuestCtl) {
			r.m.deps.InstanceTypes = fakeInstanceTypeResolver{}
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			r := newContainerRig(t)
			ctl := useGuestCtl(t, stoppedUnit(0))
			breakIt(r, ctl)
			instance := containerVM()
			r.m.Insert(instance)

			require.Error(t, r.m.launchContainer(t.Context(), instance))
			assert.Equal(t, []string{containerID}, r.mounter.unmounted)
			assert.Contains(t, ctl.verbs(), "stop")
			assert.False(t, paramsExist(containerID), "params of a failed start are removed")
			assert.Empty(t, r.rt.targets(containerID))
			assert.Zero(t, instance.qemuPID.Load())
		})
	}
}

func TestLaunchContainerNeedsAVethPlumber(t *testing.T) {
	r := newContainerRig(t)
	useGuestCtl(t, stoppedUnit(0))
	r.m.deps.NetworkPlumber = &fakeNetworkPlumber{}
	instance := containerVM()
	r.m.Insert(instance)
	err := r.m.launchContainer(t.Context(), instance)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "veth")
}

func runningContainer(t *testing.T, r *containerRig, pid int) *VM {
	t.Helper()
	instance := containerVM()
	instance.Status = StateRunning
	instance.qemuPID.Store(int64(pid))
	r.m.Insert(instance)
	require.NoError(t, writeGuestPid(containerID, pid))
	return instance
}

func TestHandleContainerExit(t *testing.T) {
	t.Run("power-off stops the instance", func(t *testing.T) {
		r := newContainerRig(t)
		ctl := useGuestCtl(t)
		instance := runningContainer(t, r, 10)
		r.m.handleContainerExit(instance, 10, containerExitPoweroff)
		assert.Equal(t, []InstanceState{StateStopping, StateStopped}, r.rt.targets(containerID))
		assert.Equal(t, DesiredStopped, instance.DesiredState)
		assert.Contains(t, ctl.verbs(), "stop")
		assert.Empty(t, r.crashes)
	})
	t.Run("reboot starts a new unit", func(t *testing.T) {
		r := newContainerRig(t)
		ctl := useGuestCtl(t, activeUnit(11))
		instance := runningContainer(t, r, 10)
		r.m.handleContainerExit(instance, 10, containerExitReboot)
		t.Cleanup(func() { r.retire(instance) })
		assert.Equal(t, []string{"stop", "start"}, ctl.verbs())
		assert.Equal(t, int64(11), instance.qemuPID.Load())
		assert.Empty(t, r.rt.targets(containerID), "a reboot keeps the instance running")
		assert.Empty(t, r.crashes)
	})
	t.Run("failed reboot is a crash", func(t *testing.T) {
		r := newContainerRig(t)
		scheduled := countScheduledRestarts(t)
		ctl := useGuestCtl(t, stoppedUnit(1))
		instance := runningContainer(t, r, 10)
		r.m.handleContainerExit(instance, 10, containerExitReboot)
		assert.Equal(t, int32(1), scheduled.Load(), "the crash policy decides the restart")
		assert.Equal(t, []string{"stop", "start"}, ctl.verbs())
		assert.Equal(t, []InstanceState{StateError}, r.rt.targets(containerID))
	})
	t.Run("other exit goes to the crash handler", func(t *testing.T) {
		r := newContainerRig(t)
		useGuestCtl(t)
		instance := runningContainer(t, r, 10)
		r.m.handleContainerExit(instance, 10, 137)
		require.Len(t, r.crashes, 1)
		assert.Contains(t, (<-r.crashes).Error(), "137")
		_, err := hostprocess.ReadGuestPid(containerID)
		assert.Error(t, err, "the PID file of an exited guest is removed")
	})
	t.Run("stale exit is ignored", func(t *testing.T) {
		r := newContainerRig(t)
		ctl := useGuestCtl(t)
		instance := runningContainer(t, r, 12)
		r.m.handleContainerExit(instance, 10, containerExitPoweroff)
		assert.Empty(t, ctl.verbs())
		assert.Empty(t, r.rt.targets(containerID))
		assert.Equal(t, int64(12), instance.qemuPID.Load())
	})
}

func TestWatchContainerHandsAnExitToTheHandler(t *testing.T) {
	r := newContainerRig(t)
	useGuestCtl(t, activeUnit(10), activeUnit(10), stoppedUnit(1))
	instance := runningContainer(t, r, 10)
	r.m.watchContainer(instance, 10)
	r.m.goroutineWg.Wait()
	require.Len(t, r.crashes, 1)
	assert.Zero(t, instance.qemuPID.Load())
}

func TestWatchContainerLeavesARetiredUnitAlone(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t, activeUnit(10))
	instance := runningContainer(t, r, 10)
	r.m.watchContainer(instance, 10)
	ctl.fail("show", errors.New("unreadable"))
	r.retire(instance)
	assert.Empty(t, r.crashes)
	assert.Empty(t, ctl.verbs())
}

func TestRelaunchContainerNeedsARunningInstance(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t)
	instance := runningContainer(t, r, 10)
	instance.Status = StateStopping
	err := r.m.relaunchContainer(t.Context(), instance)
	require.ErrorIs(t, err, ErrInvalidTransition)
	assert.Empty(t, ctl.verbs())
}

func TestRebootRelaunchesAContainerGuest(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t, activeUnit(11))
	instance := runningContainer(t, r, 10)
	require.NoError(t, r.m.rebootNow(t.Context(), instance))
	t.Cleanup(func() { r.retire(instance) })
	assert.Equal(t, []string{"stop", "start"}, ctl.verbs())

	ctl.setShow(stoppedUnit(1))
	r.retire(instance)
	require.ErrorIs(t, r.m.rebootNow(t.Context(), instance), errRelaunchFailed)
}

func TestStopContainerUnit(t *testing.T) {
	t.Run("stop failure falls back to kill", func(t *testing.T) {
		r := newContainerRig(t)
		ctl := useGuestCtl(t)
		ctl.fail("stop", errors.New("timed out"))
		instance := runningContainer(t, r, 10)
		require.NoError(t, guestctr.WriteParams(hostprocess.RuntimeDir(), mustParams(t, r, instance)))
		r.m.stopContainerUnit(instance)
		assert.Equal(t, []string{"stop", "kill"}, ctl.verbs())
		assert.False(t, paramsExist(containerID))
		assert.Zero(t, instance.qemuPID.Load())
	})
	t.Run("unkillable guest keeps its params", func(t *testing.T) {
		r := newContainerRig(t)
		ctl := useGuestCtl(t)
		ctl.fail("stop", errors.New("timed out"))
		ctl.fail("kill", errors.New("timed out"))
		instance := runningContainer(t, r, 10)
		require.NoError(t, guestctr.WriteParams(hostprocess.RuntimeDir(), mustParams(t, r, instance)))
		r.m.stopContainerUnit(instance)
		assert.True(t, paramsExist(containerID), "the console log reaper must still see a live guest")
		_, err := hostprocess.ReadGuestPid(containerID)
		assert.NoError(t, err)
	})
}

func mustParams(t *testing.T, r *containerRig, instance *VM) guestctr.Params {
	t.Helper()
	p, err := r.m.containerParams(instance, "vol-1.sock")
	require.NoError(t, err)
	return p
}

func TestContainerParamsNeedsTheTypeResolver(t *testing.T) {
	r := newContainerRig(t)
	r.m.deps.InstanceTypes = nil
	_, err := r.m.containerParams(containerVM(), "vol-1.sock")
	assert.Error(t, err)

	r.m.deps.InstanceTypes = fakeInstanceTypeResolver{"gb10.small": {VCPUs: 2, MemoryMiB: 2048}}
	r.m.deps.GuestMTU = 0
	p, err := r.m.containerParams(containerVM(), "vol-1.sock")
	require.NoError(t, err)
	assert.Equal(t, 1500, p.MTU, "no overlay MTU means the Ethernet default")
}

// A fenced or orphaned container guest is proven gone only when its unit
// reads back inactive after the kill.
func TestKillContainerProvesTheExit(t *testing.T) {
	cases := map[string]struct {
		show    string
		killErr error
		want    bool
	}{
		"killed and inactive": {stoppedUnit(137), nil, true},
		"still active":        {activeUnit(10), nil, false},
		"kill fails":          {stoppedUnit(0), errors.New("sudo"), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newContainerRig(t)
			ctl := useGuestCtl(t, c.show)
			if c.killErr != nil {
				ctl.fail("kill", c.killErr)
			}
			instance := runningContainer(t, r, 10)
			require.NoError(t, guestctr.WriteParams(hostprocess.RuntimeDir(), mustParams(t, r, instance)))

			stopped, exited := r.m.stopFencedQEMU(t.Context(), instance)
			assert.Equal(t, c.want, stopped)
			assert.Equal(t, c.want, exited)
			assert.Equal(t, !c.want, paramsExist(containerID))
			assert.Zero(t, instance.qemuPID.Load())
		})
	}
	r := newContainerRig(t)
	useGuestCtl(t, stoppedUnit(0))
	assert.True(t, killOrphanedQEMU(runningContainer(t, r, 10)))
}

func TestAdoptContainerWatchesTheRunningUnit(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t, activeUnit(77))
	instance := runningContainer(t, r, 0)
	require.NoError(t, r.m.adoptContainer(instance))
	t.Cleanup(func() { r.retire(instance) })
	assert.Equal(t, int64(77), instance.qemuPID.Load())
	pid, err := hostprocess.ReadGuestPid(containerID)
	require.NoError(t, err)
	assert.Equal(t, 77, pid)
	assert.True(t, isInstanceProcessRunning(instance))

	r.retire(instance)
	ctl.setShow(stoppedUnit(0))
	assert.Error(t, r.m.adoptContainer(instance))
	assert.False(t, isInstanceProcessRunning(instance))
	ctl.fail("show", errors.New("unreadable"))
	assert.Error(t, r.m.adoptContainer(instance))
}

func TestShutdownStopsTheContainerUnit(t *testing.T) {
	r := newContainerRig(t)
	ctl := useGuestCtl(t)
	instance := runningContainer(t, r, 10)
	r.m.shutdownQEMU(instance)
	assert.Equal(t, []string{"stop"}, ctl.verbs())
	_, err := hostprocess.ReadGuestPid(containerID)
	assert.Error(t, err)
}

func TestContainerGuestHasNoUEFIVarStore(t *testing.T) {
	v := containerVM()
	v.BootMode = "uefi"
	assert.False(t, usesUEFIVarStore(v))
	assert.True(t, IsContainer(v))
	assert.False(t, IsContainer(&VM{InstanceType: "t4g.small"}))
}

// The console of a container guest is held by its root-owned spx guest run,
// which the daemon cannot see, so the reaper must count it as held and not
// take the guest's PID file for a hidden QEMU.
func TestConsoleReaperCountsAContainerConsoleAsHeld(t *testing.T) {
	r := newContainerRig(t)
	runtimeDir := hostprocess.RuntimeDir()
	instance := runningContainer(t, r, os.Getpid())
	require.NoError(t, guestctr.WriteParams(runtimeDir, mustParams(t, r, instance)))

	held, err := qemuOpenFiles(t.TempDir(), runtimeDir)
	require.NoError(t, err)
	assert.True(t, held[filepath.Join(runtimeDir, "console-"+containerID+".log")])

	removeGuestParams(containerID)
	_, err = qemuOpenFiles(t.TempDir(), runtimeDir)
	assert.Error(t, err, "a live pid in a QEMU pidfile that the scan missed")
	assert.NotContains(t, containerGuestIDs(runtimeDir), containerID)
}
