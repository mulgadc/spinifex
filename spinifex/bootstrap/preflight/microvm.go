package preflight

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/hostos"
)

// directBootArch is the host architecture whose system guest machine preflight
// checks: microvm with qboot on x86_64, virt on arm64. Empty skips the check.
var directBootArch = hostDirectBootArch(runtime.GOARCH)

func hostDirectBootArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "arm64"
	}
	return ""
}

// resolveQEMU and machineHelp are variables so tests never run a real QEMU.
var (
	resolveQEMU = func() (string, error) { return hostos.QEMUBinary(directBootArch) }
	machineHelp = func(binary string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, binary, "-machine", "help").Output()
	}
)

// checkMicroVM checks the QEMU binary the daemon will run, and the firmware it
// passes, can boot a system guest. A QEMU build without the machine, such as
// Oracle Linux's AppStream qemu-kvm, otherwise surfaces only at the first ALB launch.
func checkMicroVM(root string) []Result {
	if directBootArch == "" {
		return nil
	}
	m := vm.DirectBootMachineFor(directBootArch)
	results := []Result{checkQEMUMachine(strings.SplitN(m.Type, ",", 2)[0])}
	if m.Firmware {
		results = append(results, checkMicroVMFirmware(root))
	}
	return results
}

func checkQEMUMachine(machine string) Result {
	binary, err := resolveQEMU()
	if err != nil {
		return Result{Path: "qemu", Kind: "qemu", Status: Missing, Detail: err.Error()}
	}
	out, err := machineHelp(binary)
	if err != nil {
		return Result{Path: binary, Kind: "qemu", Status: Missing, Detail: fmt.Sprintf("%s -machine help: %v", binary, err)}
	}
	if !listsMachine(out, machine) {
		detail := fmt.Sprintf("no %s machine type, so load balancers cannot boot; install a QEMU build that has it", machine)
		if machine == "microvm" {
			detail += " (on Oracle Linux, qemu-kvm from ol10_kvm_utils)"
		}
		return Result{Path: binary, Kind: "qemu", Status: Unsupported, Detail: detail}
	}
	return Result{Path: binary, Kind: "qemu", Status: OK}
}

// listsMachine reports whether `-machine help` output has a row for name. Rows
// are "<name> <description>", after a "Supported machines are:" header.
func listsMachine(help []byte, name string) bool {
	sc := bufio.NewScanner(bytes.NewReader(help))
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) > 0 && fields[0] == name {
			return true
		}
	}
	return false
}

func checkMicroVMFirmware(root string) Result {
	path := filepath.Join(vm.MicroVMDir, vm.MicroVMFirmware)
	if _, err := os.Stat(filepath.Join(root, path)); err != nil {
		return Result{Path: path, Kind: "firmware", Status: Missing, Detail: err.Error()}
	}
	return Result{Path: path, Kind: "firmware", Status: OK}
}
