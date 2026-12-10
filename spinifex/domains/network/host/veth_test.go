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
