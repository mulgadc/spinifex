//test:in-package — drives native-GPU lab enablement, dispatch and recovery gates
package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/resource"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/incus"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	labTestFP      = "0439c638f4bbdef7bff28ed73f9b7c4600dd909827e4852e5620b74c1b5fe608"
	labTestAMI     = "ami-7cfa40168dac98ba0"
	labTestPCI     = "000f:01:00.0"
	labTestAccount = "111122223333"
)

// labRunner answers the incus CLI; fail names subcommands that exit non-zero
// and image replaces the image list entry.
type labRunner struct {
	mu    sync.Mutex
	calls [][]string
	fail  map[string]bool
	image string
}

func (r *labRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, args)
	if r.fail[args[2]] {
		return nil, []byte("Error: not found"), errors.New("exit status 1")
	}
	if args[2] == "image" {
		image := r.image
		if image == "" {
			image = `{"fingerprint":"` + labTestFP + `","architecture":"aarch64","type":"container"}`
		}
		return []byte("[" + image + "]"), nil, nil
	}
	return []byte("ok"), nil, nil
}

var _ incus.Runner = (*labRunner)(nil)

func labTestConfig() config.DaemonConfig {
	return config.DaemonConfig{NativeGPULab: config.NativeGPULabConfig{
		Enabled:               true,
		Disposable:            true,
		ImageID:               labTestAMI,
		AccountID:             labTestAccount,
		IncusImageFingerprint: labTestFP,
		IncusProject:          "default",
		IncusPool:             "default",
		GPUPCIAddress:         labTestPCI,
	}}
}

func labTestEnv(r *labRunner) nativeGPULabEnv {
	return nativeGPULabEnv{
		runner:    r,
		goarch:    "arm64",
		pciDriver: func(string) (string, error) { return "nvidia", nil },
		gpuName:   func(context.Context, string) (string, error) { return "NVIDIA GB10", nil },
	}
}

func TestBuildNativeGPULab_ReadyLabPublishesGB10Profile(t *testing.T) {
	r := &labRunner{}
	lab, err := buildNativeGPULab(context.Background(), labTestConfig(), labTestEnv(r))
	require.NoError(t, err)
	require.NotNil(t, lab)

	assert.Equal(t, labTestAMI, lab.mapping.ImageID)
	assert.Equal(t, labTestFP, lab.mapping.IncusImageFingerprint)
	assert.Equal(t, labTestAccount, lab.mapping.AccountID)
	assert.Equal(t, "gb10.large", aws.StringValue(lab.typeInfo.InstanceType))
	assert.Equal(t, "arm64", aws.StringValue(lab.typeInfo.ProcessorInfo.SupportedArchitectures[0]))
	assert.Equal(t, "GB10", aws.StringValue(lab.typeInfo.GpuInfo.Gpus[0].Name))
	assert.Nil(t, lab.typeInfo.GpuInfo.TotalGpuMemoryInMiB, "the GB10 shares system memory")
	assert.Nil(t, lab.typeInfo.GpuInfo.Gpus[0].MemoryInfo)
	assert.Equal(t, 2, lab.executor.vcpus)
	assert.Equal(t, 8192, lab.executor.memoryMiB)

	var kinds []string
	for _, c := range r.calls {
		kinds = append(kinds, c[2])
	}
	assert.Equal(t, []string{"project", "storage", "image"}, kinds)
	assert.Equal(t, []string{"image", "list", "local:" + labTestFP, "--format", "json"}, r.calls[2][2:])
}

func TestBuildNativeGPULab_RefusesUnsafeOrUnreadyLab(t *testing.T) {
	cases := map[string]struct {
		mutate func(*config.DaemonConfig, *nativeGPULabEnv, *labRunner)
		want   string
	}{
		"not disposable": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.Disposable = false
		}, "disposable"},
		"passthrough on": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.GPUPassthrough = true
		}, "passthrough"},
		"bad AMI": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.ImageID = "ubuntu"
		}, "image_id"},
		"short PCI address": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.GPUPCIAddress = "00:12.0"
		}, "gpu_pci_address"},
		"image alias": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.IncusImageFingerprint = "ubuntu/24.04"
		}, "fingerprint"},
		"negative timeout": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.OpTimeoutSeconds = -1
		}, "op_timeout_seconds"},
		"GPU on vfio-pci": {func(_ *config.DaemonConfig, e *nativeGPULabEnv, _ *labRunner) {
			e.pciDriver = func(string) (string, error) { return "vfio-pci", nil }
		}, "vfio-pci"},
		"GPU driver unreadable": {func(_ *config.DaemonConfig, e *nativeGPULabEnv, _ *labRunner) {
			e.pciDriver = func(string) (string, error) { return "", errors.New("no such file") }
		}, "driver"},
		"x86_64 host": {func(_ *config.DaemonConfig, e *nativeGPULabEnv, _ *labRunner) {
			e.goarch = "amd64"
		}, "arm64 host"},
		"missing account": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.AccountID = ""
		}, "account_id"},
		"bad account": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.AccountID = "lab"
		}, "account_id"},
		"missing AMI": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.ImageID = ""
		}, "image_id"},
		"missing PCI address": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.GPUPCIAddress = ""
		}, "gpu_pci_address"},
		"missing fingerprint": {func(c *config.DaemonConfig, _ *nativeGPULabEnv, _ *labRunner) {
			c.NativeGPULab.IncusImageFingerprint = ""
		}, "fingerprint"},
		"other GPU model": {func(_ *config.DaemonConfig, e *nativeGPULabEnv, _ *labRunner) {
			e.gpuName = func(context.Context, string) (string, error) { return "NVIDIA RTX A1000", nil }
		}, "NVIDIA GB10"},
		"GPU name unreadable": {func(_ *config.DaemonConfig, e *nativeGPULabEnv, _ *labRunner) {
			e.gpuName = func(context.Context, string) (string, error) { return "", errors.New("nvidia-smi failed") }
		}, "name"},
		"x86_64 image": {func(_ *config.DaemonConfig, _ *nativeGPULabEnv, r *labRunner) {
			r.image = `{"fingerprint":"` + labTestFP + `","architecture":"x86_64","type":"container"}`
		}, "aarch64"},
		"virtual-machine image": {func(_ *config.DaemonConfig, _ *nativeGPULabEnv, r *labRunner) {
			r.image = `{"fingerprint":"` + labTestFP + `","architecture":"aarch64","type":"virtual-machine"}`
		}, "container"},
		"image missing": {func(_ *config.DaemonConfig, _ *nativeGPULabEnv, r *labRunner) {
			r.fail = map[string]bool{"image": true}
		}, "image"},
		"pool missing": {func(_ *config.DaemonConfig, _ *nativeGPULabEnv, r *labRunner) {
			r.fail = map[string]bool{"storage": true}
		}, "storage"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, r := labTestConfig(), &labRunner{}
			env := labTestEnv(r)
			tc.mutate(&cfg, &env, r)
			lab, err := buildNativeGPULab(context.Background(), cfg, env)
			require.Error(t, err)
			assert.Nil(t, lab)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestBuildNativeGPULab_DisabledByDefault(t *testing.T) {
	lab, err := buildNativeGPULab(context.Background(), config.DaemonConfig{}, nativeGPULabEnv{})
	require.NoError(t, err)
	assert.Nil(t, lab)
}

func TestEnableNativeGPULab(t *testing.T) {
	newDaemon := func(t *testing.T, cfg config.DaemonConfig) *Daemon {
		d := createTestDaemon(t, sharedNATSURL)
		d.config.Daemon = cfg
		d.instanceService = ec2instance.NewInstanceServiceImpl(
			d.config, d.resourceMgr.instanceTypes, d.natsConn,
			objectstore.NewMemoryObjectStore(), d.vmMgr, d.resourceMgr, vmmock.New())
		return d
	}

	t.Run("ready lab adds the type, its slot and the executor", func(t *testing.T) {
		d := newDaemon(t, labTestConfig())
		d.enableNativeGPULab(labTestEnv(&labRunner{}))

		it := d.resourceMgr.instanceTypes[instancetypes.NativeGPULabTypeName]
		require.NotNil(t, it)
		assert.Equal(t, "arm64", aws.StringValue(it.ProcessorInfo.SupportedArchitectures[0]))
		require.NotNil(t, d.resourceMgr.nativeGPU)
		assert.NotNil(t, d.nativeGPUExecutor)
		assert.NotNil(t, d.buildVMManagerDeps().NativeGPU)
	})

	for name, cfg := range map[string]config.DaemonConfig{
		"default config": {},
		"unready lab":    func() config.DaemonConfig { c := labTestConfig(); c.NativeGPULab.Disposable = false; return c }(),
	} {
		t.Run(name+" leaves the catalogue unchanged", func(t *testing.T) {
			d := newDaemon(t, cfg)
			before := len(d.resourceMgr.instanceTypes)
			d.enableNativeGPULab(labTestEnv(&labRunner{}))

			assert.Len(t, d.resourceMgr.instanceTypes, before)
			assert.NotContains(t, d.resourceMgr.instanceTypes, instancetypes.NativeGPULabTypeName)
			assert.Nil(t, d.resourceMgr.nativeGPU)
			assert.Nil(t, d.nativeGPUExecutor)
			assert.Nil(t, d.buildVMManagerDeps().NativeGPU, "no typed-nil executor reaches the manager")
		})
	}
}

func TestApplyGPUConfig_RefusesPassthroughWhileLabOwnsGPU(t *testing.T) {
	d := createTestDaemon(t, sharedNATSURL)
	d.nativeGPUExecutor = &incusLabExecutor{}
	d.applyGPUConfig(true)
	assert.Nil(t, d.gpuManager)
}

func TestNativeGPULab_UnsupportedCommandsAreRefused(t *testing.T) {
	const id = "i-0123456789abcdef0"
	d := tagTestDaemon(t, id, nil)
	d.vmMgr.UpdateState(id, func(v *vm.VM) {
		v.InstanceType = instancetypes.NativeGPULabTypeName
		v.NativeGPU = &vm.NativeGPURuntime{Executor: "incus", ImageFingerprint: labTestFP, Name: id}
	})

	for name, attrs := range map[string]ec2v1.EC2CommandAttributes{
		"stop":             {StopInstance: true},
		"start":            {StartInstance: true},
		"reboot":           {RebootInstance: true},
		"attach volume":    {AttachVolume: true},
		"detach volume":    {DetachVolume: true},
		"attach ENI":       {AttachENI: true},
		"detach ENI":       {DetachENI: true},
		"IAM profile":      {AssociateIamInstanceProfile: true},
		"metadata options": {ModifyInstanceMetadataOptions: true},
		"monitoring":       {SetInstanceMonitoring: true},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := ec2v1.EC2InstanceCommand{ID: id, Attributes: attrs}
			reply := requestHandler(t, d.natsConn, "ec2.cmd."+id, d.handleEC2Events, testAccountID, mustMarshal(t, cmd))
			assert.Equal(t, awserrors.ErrorUnsupportedOperation, decodeError(t, reply.Data)["Code"])
		})
	}

	t.Run("tags still apply", func(t *testing.T) {
		reply := requestHandler(t, d.natsConn, "ec2.cmd."+id, d.handleEC2Events, testAccountID, mustMarshal(t, setTagsCommand(id)))
		assert.NotContains(t, string(reply.Data), awserrors.ErrorUnsupportedOperation)
	})
}

func TestRecoverable_NeverMovesALabInstance(t *testing.T) {
	record := &vm.InstanceRecord{
		Metadata: resource.Metadata{Name: "i-1", AccountID: testAccountID},
		Spec:     vm.InstanceSpec{InstanceType: "t3.micro", DesiredState: vm.DesiredRunning},
		Status:   vm.InstanceStatus{Status: vm.StateRunning, LastNode: "node-1"},
	}
	require.True(t, recoverable(record))
	record.Spec.NativeGPU = &vm.NativeGPURuntime{Executor: "incus"}
	assert.False(t, recoverable(record))
}

func TestLabExecutorError_OnlyMutatingTimeoutsAreUncertain(t *testing.T) {
	listTimeout := &incus.UncertainError{Op: "list", Err: context.DeadlineExceeded}
	initTimeout := &incus.UncertainError{Op: "init", Err: context.DeadlineExceeded}
	deleteTimeout := &incus.UncertainError{Op: "delete", Err: context.DeadlineExceeded}

	assert.NotErrorIs(t, labExecutorError(listTimeout), vm.ErrNativeGPUUncertain)
	assert.ErrorIs(t, labExecutorError(initTimeout), vm.ErrNativeGPUUncertain)
	assert.ErrorIs(t, labExecutorError(deleteTimeout), vm.ErrNativeGPUUncertain)
	assert.NotErrorIs(t, labExecutorError(incus.ErrForeign), vm.ErrNativeGPUUncertain)
	assert.NoError(t, labExecutorError(nil))
}

func TestParseNvidiaSMIName(t *testing.T) {
	out := "00000000:00:11.0, NVIDIA RTX A1000\n0000000F:01:00.0, NVIDIA GB10\n"
	name, err := parseNvidiaSMIName(out, labTestPCI)
	require.NoError(t, err)
	assert.Equal(t, "NVIDIA GB10", name)

	_, err = parseNvidiaSMIName(out, "000f:02:00.0")
	require.Error(t, err)
	_, err = parseNvidiaSMIName(strings.Repeat(" ", 3), labTestPCI)
	require.Error(t, err)
}

// The lab type is never registered on a node built from the default
// catalogue, and an ordinary type still passes admission untouched.
func TestNativeGPULab_OrdinaryTypesUnaffected(t *testing.T) {
	rm := newNativeGPUTestRM()
	assert.NotContains(t, rm.instanceTypes, instancetypes.NativeGPULabTypeName)
	rm.enableNativeGPU(instancetypes.NativeGPULabType())
	require.NoError(t, rm.allocate(rm.instanceTypes["t3.micro"]))
	assert.False(t, rm.nativeGPU.inUse, "an ordinary type takes no native slot")
}
