package host_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostcommand "github.com/mulgadc/spinifex/spinifex/runtime/host/command"
)

func TestSetupVethCreatesThePairThenAttachesTheHostEnd(t *testing.T) {
	var calls []string
	t.Cleanup(hostcommand.SetSudoCommandForTest(func(name string, args ...string) *exec.Cmd {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		return exec.Command("/bin/true")
	}))

	spec := vm.TapSpec{Name: "tapveth-test", Bridge: "br-imds", MTU: 1500}
	if err := host.NewOVSPlumber().SetupVeth(spec, "spxvveth-test"); err != nil {
		t.Fatalf("SetupVeth: %v", err)
	}
	create := slices.Index(calls, "ip link add tapveth-test type veth peer name spxvveth-test")
	attach := slices.IndexFunc(calls, func(c string) bool {
		return strings.HasPrefix(c, "ovs-vsctl") && strings.Contains(c, "add-port br-imds tapveth-test")
	})
	if create < 0 || attach < create {
		t.Fatalf("calls out of order or missing:\n%s", strings.Join(calls, "\n"))
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "tuntap") }) {
		t.Fatalf("SetupVeth made a tap:\n%s", strings.Join(calls, "\n"))
	}
}

func TestSetupVethReportsACreateFailureAndAttachesNothing(t *testing.T) {
	var calls []string
	t.Cleanup(hostcommand.SetSudoCommandForTest(func(name string, args ...string) *exec.Cmd {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		if name == "ip" && slices.Contains(args, "veth") {
			return exec.Command("sh", "-c", "echo RTNETLINK answers: File exists >&2; exit 2")
		}
		return exec.Command("/bin/true")
	}))

	err := host.NewOVSPlumber().SetupVeth(vm.TapSpec{Name: "tapveth-test", Bridge: "br-imds"}, "spxvveth-test")
	if err == nil || !strings.Contains(err.Error(), "File exists") {
		t.Fatalf("err = %v", err)
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "add-port") }) {
		t.Fatalf("attached after a failed create:\n%s", strings.Join(calls, "\n"))
	}
}

func TestSetupVethInNetnsMakesThePeerInTheNamespace(t *testing.T) {
	var calls []string
	t.Cleanup(hostcommand.SetSudoCommandForTest(func(name string, args ...string) *exec.Cmd {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		return exec.Command("/bin/true")
	}))

	spec := vm.TapSpec{Name: "tapeni-test", Bridge: "br-int", MTU: 1442}
	if err := host.NewOVSPlumber().SetupVethInNetns(spec, "eth2", "/proc/1/root/run/netns/spx-i-1", "02:00:00:00:00:0a"); err != nil {
		t.Fatalf("SetupVethInNetns: %v", err)
	}
	want := "ip link add tapeni-test type veth peer name eth2 address 02:00:00:00:00:0a mtu 1442 netns /proc/1/root/run/netns/spx-i-1"
	create := slices.Index(calls, want)
	attach := slices.IndexFunc(calls, func(c string) bool {
		return strings.HasPrefix(c, "ovs-vsctl") && strings.Contains(c, "add-port br-int tapeni-test")
	})
	if create < 0 || attach < create {
		t.Fatalf("want %q then the OVS port, got:\n%s", want, strings.Join(calls, "\n"))
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, " -n ") || strings.Contains(c, "netns exec") }) {
		t.Fatalf("entered the namespace, which the daemon's seccomp filter refuses:\n%s", strings.Join(calls, "\n"))
	}
}

// Deleting the host end also removes the peer in the guest.
func TestSetupVethInNetnsRemovesThePairWhenOVSFails(t *testing.T) {
	var calls []string
	t.Cleanup(hostcommand.SetSudoCommandForTest(func(name string, args ...string) *exec.Cmd {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		if name == "ovs-vsctl" && slices.Contains(args, "add-port") {
			return exec.Command("sh", "-c", "echo ovs down >&2; exit 1")
		}
		return exec.Command("/bin/true")
	}))

	err := host.NewOVSPlumber().SetupVethInNetns(vm.TapSpec{Name: "tapeni-test", Bridge: "br-int"}, "eth1", "/proc/1/root/run/netns/spx-i-1", "02:00:00:00:00:0a")
	if err == nil || !strings.Contains(err.Error(), "ovs down") {
		t.Fatalf("err = %v", err)
	}
	attach := slices.IndexFunc(calls, func(c string) bool { return strings.Contains(c, "add-port") })
	del := slices.Index(calls, "ip link del dev tapeni-test")
	if attach < 0 || del < attach {
		t.Fatalf("want the pair deleted after the failed OVS step, got:\n%s", strings.Join(calls, "\n"))
	}
}
