package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/incus"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

const (
	nativeGPULabDefaultOpTimeout = 60 * time.Second
	nativeGPULabProbeTimeout     = 10 * time.Second
	// nativeGPULabHostDriver is the only driver the lab GPU may be bound to.
	// A GPU on vfio-pci belongs to the passthrough path.
	nativeGPULabHostDriver = "nvidia"
	// nativeGPULabHostArch is the only Go host architecture the lab runs on,
	// and nativeGPULabImageArch is the Incus name for its image architecture.
	nativeGPULabHostArch  = "arm64"
	nativeGPULabImageArch = "aarch64"
)

var (
	labAMIPattern = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)
	labPCIPattern = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
)

// nativeGPULabEnv is what enabling the lab reads from the host. Tests replace it.
type nativeGPULabEnv struct {
	runner    incus.Runner // nil runs the incus CLI
	goarch    string
	pciDriver func(pciAddr string) (string, error)
	gpuName   func(ctx context.Context, pciAddr string) (string, error)
}

func defaultNativeGPULabEnv() nativeGPULabEnv {
	return nativeGPULabEnv{goarch: runtime.GOARCH, pciDriver: sysfsPCIDriver, gpuName: nvidiaSMIName}
}

// nativeGPULab is a validated, ready lab: the AMI mapping, the type it serves
// and the executor that runs it.
type nativeGPULab struct {
	mapping  ec2instance.NativeGPULabMapping
	typeInfo *ec2.InstanceTypeInfo
	executor *incusLabExecutor
}

// buildNativeGPULab validates the lab config and checks the host is ready. It
// returns nil, nil when the lab is not enabled.
func buildNativeGPULab(ctx context.Context, daemonCfg config.DaemonConfig, env nativeGPULabEnv) (*nativeGPULab, error) {
	cfg := daemonCfg.NativeGPULab
	if !cfg.Enabled {
		return nil, nil
	}
	if !cfg.Disposable {
		return nil, errors.New("native-GPU lab needs disposable = true")
	}
	if daemonCfg.GPUPassthrough {
		return nil, errors.New("native-GPU lab cannot run with GPU passthrough enabled")
	}
	if env.goarch != nativeGPULabHostArch {
		return nil, fmt.Errorf("native-GPU lab needs an %s host, not %q", nativeGPULabHostArch, env.goarch)
	}
	if !awsidentifiers.IsAccountID(cfg.AccountID) {
		return nil, fmt.Errorf("native-GPU lab account_id %q is not an account ID", cfg.AccountID)
	}
	if !labAMIPattern.MatchString(cfg.ImageID) {
		return nil, fmt.Errorf("native-GPU lab image_id %q is not an AMI ID", cfg.ImageID)
	}
	if !labPCIPattern.MatchString(cfg.GPUPCIAddress) {
		return nil, fmt.Errorf("native-GPU lab gpu_pci_address %q is not a full PCI address", cfg.GPUPCIAddress)
	}
	opTimeout := nativeGPULabDefaultOpTimeout
	if cfg.OpTimeoutSeconds < 0 {
		return nil, errors.New("native-GPU lab op_timeout_seconds must not be negative")
	}
	if cfg.OpTimeoutSeconds > 0 {
		opTimeout = time.Duration(cfg.OpTimeoutSeconds) * time.Second
	}

	client, err := incus.New(incus.Config{
		Socket:           cfg.IncusSocket,
		Project:          cfg.IncusProject,
		Pool:             cfg.IncusPool,
		ImageFingerprint: cfg.IncusImageFingerprint,
		ImageArch:        nativeGPULabImageArch,
		GPU:              "pci=" + cfg.GPUPCIAddress,
		NvidiaRuntime:    true,
		OpTimeout:        opTimeout,
	}, env.runner)
	if err != nil {
		return nil, fmt.Errorf("native-GPU lab: %w", err)
	}

	driver, err := env.pciDriver(cfg.GPUPCIAddress)
	if err != nil {
		return nil, fmt.Errorf("native-GPU lab GPU %s driver: %w", cfg.GPUPCIAddress, err)
	}
	if driver != nativeGPULabHostDriver {
		return nil, fmt.Errorf("native-GPU lab GPU %s is bound to %q, not %q", cfg.GPUPCIAddress, driver, nativeGPULabHostDriver)
	}
	name, err := env.gpuName(ctx, cfg.GPUPCIAddress)
	if err != nil {
		return nil, fmt.Errorf("native-GPU lab GPU %s name: %w", cfg.GPUPCIAddress, err)
	}
	if name != instancetypes.NativeGPULabGPUName {
		return nil, fmt.Errorf("native-GPU lab GPU %s is %q, not %q", cfg.GPUPCIAddress, name, instancetypes.NativeGPULabGPUName)
	}
	if err := client.Ready(ctx); err != nil {
		return nil, fmt.Errorf("native-GPU lab: %w", err)
	}

	it := instancetypes.NativeGPULabType()

	return &nativeGPULab{
		mapping: ec2instance.NativeGPULabMapping{
			ImageID:               cfg.ImageID,
			IncusImageFingerprint: cfg.IncusImageFingerprint,
			AccountID:             cfg.AccountID,
		},
		typeInfo: it,
		executor: &incusLabExecutor{
			client:    client,
			vcpus:     int(aws.Int64Value(it.VCpuInfo.DefaultVCpus)),
			memoryMiB: int(aws.Int64Value(it.MemoryInfo.SizeInMiB)),
		},
	}, nil
}

// enableNativeGPULab turns the lab on when its config is valid and the host is
// ready. Any failure leaves it off, so the default catalogue is unchanged. It
// must run before the manager deps are built and before restore.
func (d *Daemon) enableNativeGPULab(env nativeGPULabEnv) {
	lab, err := buildNativeGPULab(d.ctx, d.config.Daemon, env)
	if err != nil {
		slog.Error("Native-GPU lab not enabled", "err", err)
		return
	}
	if lab == nil {
		return
	}
	d.nativeGPUExecutor = lab.executor
	d.instanceService.SetNativeGPULab(&lab.mapping)
	// Last, so the type is never advertised before its executor exists.
	d.resourceMgr.enableNativeGPU(lab.typeInfo)
	slog.Warn("Native-GPU lab enabled on this disposable node",
		"instanceType", instancetypes.NativeGPULabTypeName, "imageId", lab.mapping.ImageID,
		"accountId", lab.mapping.AccountID)
}

// enableNativeGPU adds the lab type and its single slot.
func (rm *ResourceManager) enableNativeGPU(it *ec2.InstanceTypeInfo) {
	name := aws.StringValue(it.InstanceType)
	rm.mu.Lock()
	rm.instanceTypes[name] = it
	rm.nativeGPU = &nativeGPUSlot{typeName: name}
	rm.mu.Unlock()
	rm.updateInstanceSubscriptions()
}

// incusLabExecutor runs native-GPU lab instances as Incus containers.
type incusLabExecutor struct {
	client    *incus.Client
	vcpus     int
	memoryMiB int
}

var _ vm.NativeGPUExecutor = (*incusLabExecutor)(nil)

func (e *incusLabExecutor) Launch(ctx context.Context, instanceID string) error {
	obs, err := e.client.Create(ctx, incus.Spec{InstanceID: instanceID, VCPUs: e.vcpus, MemoryMiB: e.memoryMiB})
	if err != nil {
		return labExecutorError(err)
	}
	if !obs.Running() {
		return fmt.Errorf("incus: %s is %s %q after create", incus.Name(instanceID), obs.Presence, obs.Status)
	}
	return nil
}

func (e *incusLabExecutor) Remove(ctx context.Context, instanceID string) error {
	return labExecutorError(e.client.Delete(ctx, instanceID))
}

// labExecutorError marks a timed-out mutating call as uncertain. A timed-out
// listing changes nothing, so it stays an ordinary error.
func labExecutorError(err error) error {
	var uncertain *incus.UncertainError
	if errors.As(err, &uncertain) && uncertain.Op != "list" {
		return fmt.Errorf("%w: %w", vm.ErrNativeGPUUncertain, err)
	}
	return err
}

func sysfsPCIDriver(pciAddr string) (string, error) {
	target, err := filepath.EvalSymlinks(filepath.Join("/sys/bus/pci/devices", pciAddr, "driver"))
	if err != nil {
		return "", err
	}
	return filepath.Base(target), nil
}

// nvidiaSMIName reads the driver-reported name of the GPU at pciAddr.
func nvidiaSMIName(ctx context.Context, pciAddr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, nativeGPULabProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=pci.bus_id,name", "--format=csv,noheader")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("nvidia-smi: %w", err)
	}
	return parseNvidiaSMIName(string(out), pciAddr)
}

// parseNvidiaSMIName finds pciAddr in nvidia-smi CSV output. nvidia-smi pads
// the PCI domain to eight digits, so the domain is compared as a number.
func parseNvidiaSMIName(out, pciAddr string) (string, error) {
	for line := range strings.Lines(out) {
		busID, name, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok || !samePCIAddress(strings.TrimSpace(busID), pciAddr) {
			continue
		}
		return strings.TrimSpace(name), nil
	}
	return "", fmt.Errorf("GPU %s not listed by nvidia-smi", pciAddr)
}

func samePCIAddress(a, b string) bool {
	domA, restA, okA := strings.Cut(strings.ToLower(a), ":")
	domB, restB, okB := strings.Cut(strings.ToLower(b), ":")
	if !okA || !okB || restA != restB {
		return false
	}
	na, errA := strconv.ParseUint(domA, 16, 32)
	nb, errB := strconv.ParseUint(domB, 16, 32)
	return errA == nil && errB == nil && na == nb
}

// nativeGPULabCommandAllowed reports whether a lab instance serves command.
// It has no EBS, ENI, IMDS, IAM profile or stop and start, so only
// terminate, tags and the termination-protection attribute apply.
func nativeGPULabCommandAllowed(attrs ec2v1.EC2CommandAttributes) bool {
	return attrs.TerminateInstance || attrs.SetInstanceTags || attrs.RemoveInstanceTags || attrs.SetDisableApiTermination
}
