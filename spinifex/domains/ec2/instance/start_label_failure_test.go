//test:in-package — it swaps the manager's volume mounter and SELinux allocator, unexported dependencies.
package instance

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exportHost is an enforcing host. When providerLabels is false, no export
// carries the guest's pair, as when the EBS provider does not label exports.
// QEMU never runs: a start is counted and refused.
type exportHost struct {
	mu             sync.Mutex
	providerLabels bool
	sets           map[string]string
	guestImage     string
	starts         int
}

var _ selinux.Labeler = (*exportHost)(nil)

func (h *exportHost) Active() bool { return true }

func (h *exportHost) FileLabel(path string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if l, ok := h.sets[path]; ok {
		return l, nil
	}
	if h.providerLabels && strings.HasPrefix(filepath.Base(path), "nbd-") {
		return h.guestImage, nil
	}
	return "system_u:object_r:var_run_t:s0", nil
}

// SetFileLabel records the guest's image label, which a labelling provider
// would put on the guest's exports.
func (h *exportHost) SetFileLabel(path, label string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sets[path] = label
	if typ, _, ok := selinux.ParseLabel(label); ok && typ == selinux.ImageType {
		h.guestImage = label
	}
	return nil
}

func (h *exportHost) StartLabelled(*exec.Cmd, string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.starts++
	return errors.New("this harness runs no QEMU")
}

// labelled reports whether a guest file other than its directory got a label.
func (h *exportHost) labelled(suffix string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for path := range h.sets {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

// exportingMounter mounts each volume at a listening socket export and records
// the mounts and unmounts.
type exportingMounter struct {
	refusingMounter

	t        *testing.T
	dir      string
	mu       sync.Mutex
	mounted  []string
	unmounts int
}

func (m *exportingMounter) Mount(_ context.Context, v *vm.VM) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v.EBSRequests.Mu.Lock()
	defer v.EBSRequests.Mu.Unlock()
	for i := range v.EBSRequests.Requests {
		req := &v.EBSRequests.Requests[i]
		sock := filepath.Join(m.dir, "nbd-"+req.Name+".sock")
		if _, err := net.Dial("unix", sock); err != nil {
			l, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			m.t.Cleanup(func() { _ = l.Close() })
		}
		req.NBDURI = nbd.FormatNBDSocketURI(sock)
		m.mounted = append(m.mounted, req.Name)
	}
	return nil
}

func (m *exportingMounter) Unmount(context.Context, *vm.VM) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unmounts++
	return nil
}

// volumeStates accepts every volume attachment write.
type volumeStates struct{}

func (volumeStates) MarkVolumeAttached(_, _, _ string, a vm.VolumeAttachment) (vm.VolumeAttachment, error) {
	return a, nil
}

func (volumeStates) MarkVolumeDetached(_, _ string, _ vm.VolumeAttachment) error { return nil }

func (volumeStates) VolumeAttachment(_, _ string) (vm.VolumeAttachment, error) {
	return vm.VolumeAttachment{}, nil
}

// A start of a stopped instance whose volume exports do not carry the guest's
// pair never starts QEMU, and the instance stays stopped with its volumes.
func TestStartStoppedInstance_LabelFailureKeepsTheInstanceStopped(t *testing.T) {
	id := "i-label-fails"
	stopped := stoppedWithVolumes("acc", id)
	stopped.InstanceType = "t3.micro"
	f := newStartFixture(t, stopped)
	dir, err := os.MkdirTemp("", "lbl") //nolint:usetesting // t.TempDir() yields a path too long for the unix socket
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mounter := &exportingMounter{t: t, dir: dir}
	host := &exportHost{sets: map[string]string{}}
	labels := selinux.NewAllocator(host, filepath.Join(t.TempDir(), "pairs.lock"), t.TempDir(), nil)
	states := volumeStates{}
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "qemu-system-x86_64"), nil, 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.svc.vmMgr.SetDeps(vm.Deps{
		VolumeMounter: mounter, GuestLabels: labels, VolumeStateUpdater: states,
		InstanceTypes: seedInstanceTypes{"t3.micro": {Architecture: "x86_64", VCPUs: 1, MemoryMiB: 512}},
	})

	require.Error(t, f.start(t, id))
	assert.True(t, host.labelled(".log"), "the launch reached the label stage")
	assert.Zero(t, host.starts, "QEMU is never started for an unlabelled export")
	assertStoppedWithVolumes(t, f, id)

	// Once the provider labels its exports, the same start passes the label
	// check and reaches the QEMU exec, which this harness refuses.
	host.mu.Lock()
	host.providerLabels = true
	host.mu.Unlock()
	f.store.Stopped[id] = f.store.WroteStopped[id]
	require.Error(t, f.start(t, id))
	assert.Equal(t, 1, host.starts, "the retry starts QEMU")
	assertStoppedWithVolumes(t, f, id)
}

// assertStoppedWithVolumes checks the instance went back to the stopped store
// with every volume it had.
func assertStoppedWithVolumes(t *testing.T, f *startFixture, id string) {
	t.Helper()
	kept, ok := f.store.WroteStopped[id]
	require.True(t, ok, "the stopped record is restored")
	assert.Equal(t, vm.StateStopped, kept.Status)
	var attached []string
	for _, m := range kept.Instance.BlockDeviceMappings {
		attached = append(attached, aws.StringValue(m.Ebs.VolumeId))
	}
	assert.Equal(t, []string{"vol-root", "vol-data", "vol-other"}, attached)
	assert.Equal(t, []string{"vol-root", "vol-data", "vol-other"}, volumeNames(kept))
}
