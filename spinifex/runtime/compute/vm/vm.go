// Package vm manages the QEMU virtual machines on a node: their lifecycle,
// devices, volumes and ENIs, plus the crash recovery and reapers that clean
// up after them.
package vm

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/hostos"
)

// InstanceHealthState tracks crash detection and auto-restart metadata for a VM.
type InstanceHealthState struct {
	CrashCount      int       `json:"crash_count"`
	LastCrashTime   time.Time `json:"last_crash_time"`
	LastCrashReason string    `json:"last_crash_reason,omitempty"`
	RestartCount    int       `json:"restart_count"`
	FirstCrashTime  time.Time `json:"first_crash_time"`

	// QMP health monitoring. Consecutive failures include transport errors and
	// non-running runstates; only a running poll clears impairment.
	QMPConsecutiveFailures int       `json:"qmp_consecutive_failures"`
	LastQMPSuccess         time.Time `json:"last_qmp_success,omitzero"`
	ImpairedSince          time.Time `json:"impaired_since,omitzero"`

	// IOErrorResumes counts consecutive cont attempts made against a VM paused
	// by werror=stop. It clears on the first running poll, so it measures a
	// backend that keeps failing rather than one that failed once.
	IOErrorResumes int       `json:"io_error_resumes,omitempty"`
	IOErrorSince   time.Time `json:"io_error_since,omitzero"`

	// AddressUnreachableSince marks a guest the cloud underneath is not
	// delivering a public address to. The guest is healthy and the infrastructure
	// is not, which is why it reports as a system-status failure rather than an
	// instance one.
	AddressUnreachableSince  time.Time `json:"address_unreachable_since,omitzero"`
	AddressUnreachableReason string    `json:"address_unreachable_reason,omitempty"`
}

// ExtraENI describes an additional VPC network interface attached to a VM
// beyond the primary ENI. Only system VMs (ALBs, RDS DB VMs) use multiple
// ENIs today.
type ExtraENI struct {
	ENIID    string `json:"eni_id"`
	ENIMac   string `json:"eni_mac"`
	ENIIP    string `json:"eni_ip"`
	SubnetID string `json:"subnet_id,omitempty"`

	// ENICIDRPrefix and Gateway let this ENI be configured statically instead
	// of via DHCP, so it never depends on the OVN lease being renewed (an RDS
	// DB VM's customer ENI is the case). Zero/empty falls back to DHCP.
	ENICIDRPrefix int    `json:"eni_cidr_prefix,omitempty"`
	Gateway       string `json:"gateway,omitempty"`
}

// DesiredState is the state an operator has asked an instance to be in. It is
// deliberately narrower than InstanceState: only a settled state can be desired,
// so "desired: stopping" cannot be expressed and the two enums cannot drift into
// meaning the same thing.
type DesiredState string

const (
	// DesiredRunning is the zero value, so an instance nobody has asked to stop
	// is one that should be running.
	DesiredRunning DesiredState = ""

	// DesiredStopped means the instance must stay stopped across a restart,
	// rather than being relaunched the way a drain-stopped one is.
	DesiredStopped DesiredState = "stopped"
)

// SQSStoreGuest is what an SQS store guest's fw_cfg files are rebuilt from.
// None of it is secret: the client key is a NATS public key and the CA a public
// certificate. NodeID is the only node allowed to relaunch it from this record.
type SQSStoreGuest struct {
	NodeID       string `json:"node_id"`
	DataVolumeID string `json:"data_volume_id"`
	ListenAddr   string `json:"listen_addr"`
	ClientNKey   string `json:"client_nkey"`
	Region       string `json:"region,omitempty"`
	GatewayURL   string `json:"gateway_url,omitempty"`
	CACert       string `json:"ca_cert,omitempty"`
	Netcfg       string `json:"netcfg"`
}

// SQSWorkerGuest is what an SQS worker guest's fw_cfg files are rebuilt from.
// None of it is secret: the CA is a public certificate. NodeID is the only
// node allowed to relaunch it from this record.
type SQSWorkerGuest struct {
	NodeID       string `json:"node_id"`
	DataVolumeID string `json:"data_volume_id"`
	Region       string `json:"region"`
	GatewayURL   string `json:"gateway_url"`
	CACert       string `json:"ca_cert"`
	Netcfg       string `json:"netcfg"`
}

// VM is one EC2 instance on this node: its observed and desired state, QEMU
// Config, attached volumes and ENIs, and the EC2 API records returned for it.
// It is persisted as JSON, minus the live QMPClient and unexported fields.
type VM struct {
	ID           string        `json:"id"`
	Status       InstanceState `json:"status"`
	InstanceType string        `json:"instance_type"`
	Config       Config        `json:"config"`

	EBSRequests EBSRequests `json:"ebs_requests"`
	ENIRequests ENIRequests `json:"eni_requests"`

	QMPClient *qmp.QMPClient `json:"-"`

	// attachMu serializes EBS volume hot-plug (attach/detach) for this instance
	// so PCIe hot-plug port allocation and the matching device_add are atomic.
	// Two concurrent attaches would otherwise pick the same port and the second
	// device_add fails with "slot 0 ... already occupied". Non-persisted; the
	// Manager hands out a stable *VM, so the lock is shared across calls.
	attachMu sync.Mutex `json:"-"`

	// rebooting marks the window in which this guest is powered off and its
	// QEMU replaced. The heartbeat leaves the guest alone for that window, and
	// claiming the flag serialises reboots of one instance.
	rebooting atomic.Bool `json:"-"`

	// guestPoweroff is set once the heartbeat has seen the guest power itself off
	// and asked QEMU to quit, so the exit that follows is a stop, not a crash.
	guestPoweroff atomic.Bool `json:"-"`

	// relaunchMu is held while a reboot swaps this guest's QEMU process, so a
	// stop or terminate never unmounts volumes under a process being started.
	relaunchMu sync.Mutex `json:"-"`

	// qemuPID is the QEMU process this manager started and still owns. Its
	// waiter reports a crash only while it is current; a reboot clears it.
	qemuPID atomic.Int64 `json:"-"`

	// superseded is the in-memory claim of the rejoin teardown. It is never
	// persisted, so a crash during the teardown leaves the journal unchanged.
	superseded atomic.Bool `json:"-"`

	// DesiredState is the state this instance has been asked to be in, as
	// opposed to Status, which is the state it is observed to be in.
	DesiredState DesiredState `json:"desired_state,omitempty"`

	// DeletionTimestamp is stamped when a terminate is accepted, before the
	// status transition lands. It is the marked-for-deletion signal a caller
	// needs during the window where Status has not caught up yet.
	DeletionTimestamp *time.Time `json:"deletion_timestamp,omitempty"`

	// LegacyAttributes is the command last stamped onto records written before
	// DesiredState existed. Read on decode to recover the operator-stop signal,
	// then dropped; never written.
	LegacyAttributes *ec2v1.EC2CommandAttributes `json:"attributes,omitempty"`

	// EC2 API metadata stored for AWS API compatibility.
	RunInstancesInput *ec2.RunInstancesInput `json:"run_instances_input,omitempty"`
	Reservation       *ec2.Reservation       `json:"reservation,omitempty"`
	Instance          *ec2.Instance          `json:"instance,omitempty"`

	// LastNode records which daemon node last ran this instance.
	// Set when ownership is released on stop for shared KV storage.
	LastNode string `json:"last_node,omitempty"`

	// recoveryRetries counts automatic retries of a recovery failure caused by
	// an unavailable dependency. Unexported and unpersisted on purpose: the
	// budget is per daemon run, so a node that restarts gets a fresh one, which
	// is right because a restart is new information about the dependency.
	recoveryRetries int

	// AZ is the availability zone of the node that last ran this instance,
	// stamped by that node from its own config. Placement observed by the
	// owner, not something an operator requests.
	AZ string `json:"az,omitempty"`

	// Metadata server address (e.g., "127.0.0.1:12345") for EC2 metadata service
	MetadataServerAddress string `json:"metadata_server_address,omitempty"`

	// Health tracks crash detection and auto-restart state
	Health InstanceHealthState `json:"health"`

	// AccountID is the AWS account that owns this instance, and is the account
	// its volume documents are keyed under.
	AccountID string `json:"account_id,omitempty"`

	// VPC networking: ENI attached to this instance (set by RunInstances when VPC mode is active)
	ENIId  string `json:"eni_id,omitempty"`
	ENIMac string `json:"eni_mac,omitempty"`

	// ExtraENIs lists additional VPC NICs beyond the primary ENI.
	// Each gets its own tap on br-int. Empty for single-ENI instances.
	ExtraENIs []ExtraENI `json:"extra_enis,omitempty"`

	// Public IP auto-assigned from external IPAM pool (released on termination)
	PublicIP     string `json:"public_ip,omitempty"`
	PublicIPPool string `json:"public_ip_pool,omitempty"`

	// PublicIPAllocID / PublicIPAssocID are set when the IP was allocated via the
	// EIP service; teardown must go through DisassociateAddress + ReleaseAddress.
	PublicIPAllocID string `json:"public_ip_alloc_id,omitempty"`
	PublicIPAssocID string `json:"public_ip_assoc_id,omitempty"`

	// AutoAssignPublicIP records that a stop returned an auto-assigned address to
	// its pool, so the start that follows must take a new one. It carries the
	// launch-time decision across a stop, which is where the subnet attribute
	// that made it is no longer the right thing to ask: changing it must not
	// retroactively add or remove an address from an instance already launched.
	AutoAssignPublicIP bool `json:"auto_assign_public_ip,omitempty"`

	// DevMAC is the MAC for the dev/hostfwd NIC (DEV_NETWORKING mode), used by
	// appendDevHostfwdNIC to give the user-mode NIC a stable address.
	DevMAC string `json:"dev_mac,omitempty"`

	// Management NIC for system instance control plane (reaches host via br-mgmt).
	// Tap name derived via MgmtTapName(ID); not persisted so terminate-during-launch
	// can still clean up.
	MgmtMAC string `json:"mgmt_mac,omitempty"` // MAC address (02:a0:00 prefix)
	MgmtIP  string `json:"mgmt_ip,omitempty"`  // Static IP on management subnet

	// Placement group tracking (set during RunInstances when a placement group is specified)
	PlacementGroupName string `json:"placement_group_name,omitempty"`
	PlacementGroupNode string `json:"placement_group_node,omitempty"`

	// HostfwdPorts lists the guest ports to forward from the host via the QEMU
	// user-mode dev NIC. Requested at launch; used by ALB VMs to expose HTTP
	// ports.
	HostfwdPorts []int `json:"hostfwd_ports,omitempty"`

	// HostfwdPortMap records which host port the launch actually bound for each
	// guest port in HostfwdPorts. Observed rather than requested, so it is
	// rebuilt on every launch and a port that could not be bound is absent.
	HostfwdPortMap map[int]int `json:"hostfwd_port_map,omitempty"`

	// LegacyExtraHostfwd is the single guest→host map records used before the
	// request and the observation were separated. Read on decode to recover
	// both halves, then dropped; never written.
	LegacyExtraHostfwd map[int]int `json:"extra_hostfwd,omitempty"`

	// ManagedBy identifies the Spinifex platform component that owns this
	// VM (e.g. "elbv2"). Empty for customer-launched instances. The UI
	// filters out tagged VMs from customer-facing listings.
	ManagedBy string `json:"managed_by,omitempty"`

	// SQSStoreGuest is the guest config of an SQS store instance, kept so a
	// relaunch on the same node can rewrite its fw_cfg files. Nil otherwise.
	SQSStoreGuest *SQSStoreGuest `json:"sqs_store_guest,omitempty"`

	// SQSWorkerGuest is the guest config of an SQS worker instance, kept so a
	// relaunch on the same node can rewrite its fw_cfg files. Nil otherwise.
	SQSWorkerGuest *SQSWorkerGuest `json:"sqs_worker_guest,omitempty"`

	// IamInstanceProfileArn is the ARN of the instance profile attached at
	// launch or via AssociateIamInstanceProfile. Empty when no profile is
	// attached. Auto-cleared on TerminateInstances; preserved across stop/start.
	IamInstanceProfileArn string `json:"iam_instance_profile_arn,omitempty"`

	// IamInstanceProfileAssociationId is the association ID used by
	// DescribeIamInstanceProfileAssociations. Regenerated on every Associate/Replace.
	IamInstanceProfileAssociationId string `json:"iam_instance_profile_association_id,omitempty"`

	// DirectBoot signals that Config was pre-built by the launcher (microvm path).
	// When true, startQEMU skips buildBaseVMConfig.
	DirectBoot bool `json:"direct_boot,omitempty"`

	// GPUAttachments describes GPU attachments. Each entry has either a PCI address
	// (whole-GPU VFIO passthrough) or an mdev path (MIG slice), never both.
	GPUAttachments []gpu.GPUAttachment `json:"gpu_attachments,omitempty"`

	// BootMode captures the AMI's boot mode at launch so firmware choice survives
	// restarts. Empty for legacy VMs; treated as "bios" by the launch path.
	BootMode string `json:"boot_mode,omitempty"`

	// Teardown records per-dependent terminate progress (dependent → done|
	// pending|failed). Stamped by terminateCleanup; the GC backstop retries
	// pending/failed and purges the record once all dependents are done.
	Teardown map[string]string `json:"teardown,omitempty"`

	// UnpublishOwed lists the volumes the last unmount on LastNode left
	// exported, so a terminate that clears their attachments records an
	// unpublish obligation for each. Every unmount replaces it.
	UnpublishOwed []string `json:"unpublish_owed,omitempty"`

	// TerminatedAt is when the instance entered StateTerminated. The GC backstop
	// keeps a completed terminated record describable until this is older than
	// the visibility window, after which it may reclaim it early; the bucket's
	// 1h TTL bounds visibility regardless.
	TerminatedAt time.Time `json:"terminated_at,omitzero"`

	// ShuttingDownAt is when the instance entered StateShuttingDown, stamped once
	// on the transition. The stuck-terminate backstop uses it to bound how long a
	// terminate may wedge before being force-completed.
	ShuttingDownAt time.Time `json:"shutting_down_at,omitzero"`

	// FirstLaunch is set from RunInstances until the instance first reaches
	// running. Only then may automatic failure handling terminate it: any
	// other instance holds data the customer owns (ADR-0003:S7).
	FirstLaunch bool `json:"first_launch,omitempty"`

	// UEFIStoreUnowned is set while a seed has not created this instance's
	// store record, so a store already under its ID is not its to delete.
	UEFIStoreUnowned bool `json:"uefi_store_unowned,omitempty"`

	// CapacityReservationId is the On-Demand Capacity Reservation this instance
	// was launched into (targeted launch). Empty for instances on general
	// capacity. Drives slot restore to the reservation on stop/terminate.
	CapacityReservationId string `json:"capacity_reservation_id,omitempty"`

	// InstanceLifecycle is "spot" when launched via RequestSpotInstances, empty
	// for on-demand (matching AWS, which sets it only for spot/scheduled/
	// capacity-block). SpotInstanceRequestId links the VM back to its SIR. Both
	// are stamped post-launch by the spot write-back; absence on old records is
	// tolerated by migrate.
	InstanceLifecycle     string `json:"instance_lifecycle,omitempty"`
	SpotInstanceRequestId string `json:"spot_instance_request_id,omitempty"`
}

// UnmarshalJSON folds the fields of legacy records that mixed a request with an
// observation into the pair that separates them. Done on decode so every read
// path inherits it and none has to remember, and so the legacy fields are
// dropped rather than written back out.
func (v *VM) UnmarshalJSON(data []byte) error {
	type alias VM
	if err := json.Unmarshal(data, (*alias)(v)); err != nil {
		return err
	}
	if v.DesiredState == DesiredRunning && v.LegacyAttributes != nil && v.LegacyAttributes.StopInstance {
		v.DesiredState = DesiredStopped
	}
	v.LegacyAttributes = nil

	if len(v.HostfwdPorts) == 0 && len(v.LegacyExtraHostfwd) > 0 {
		v.HostfwdPorts = make([]int, 0, len(v.LegacyExtraHostfwd))
		for guest, host := range v.LegacyExtraHostfwd {
			v.HostfwdPorts = append(v.HostfwdPorts, guest)
			if host != 0 {
				if v.HostfwdPortMap == nil {
					v.HostfwdPortMap = make(map[int]int, len(v.LegacyExtraHostfwd))
				}
				v.HostfwdPortMap[guest] = host
			}
		}
		slices.Sort(v.HostfwdPorts)
	}
	v.LegacyExtraHostfwd = nil
	return nil
}

// ResetNodeLocalState zeroes node-specific fields after deserializing a VM
// from shared KV before launching it on a new node.
func (v *VM) ResetNodeLocalState() {
	v.MetadataServerAddress = ""
	v.QMPClient = &qmp.QMPClient{}
	v.EBSRequests.Mu = sync.Mutex{}
	v.ENIRequests.Mu = sync.Mutex{}
}

// IsTerminationProtected reports whether the instance was launched with
// DisableApiTermination=true and that value has not been cleared via
// ModifyInstanceAttribute. Nil-safe for legacy instances missing
// RunInstancesInput.
func (v *VM) IsTerminationProtected() bool {
	if v == nil || v.RunInstancesInput == nil {
		return false
	}
	return aws.BoolValue(v.RunInstancesInput.DisableApiTermination)
}

// NetDev is one QEMU -netdev argument, rendered verbatim from Value.
type NetDev struct {
	Value string `json:"value"`
}

// Device is one QEMU -device argument, rendered verbatim from Value.
type Device struct {
	Value string `json:"value"`
}

// Drive is one QEMU -drive entry, used for the pflash firmware drives (the
// CODE blob and the variable store). Each set field becomes a key=value option.
type Drive struct {
	File   string `json:"file"`
	Format string `json:"format"`
	If     string `json:"if"`
	Media  string `json:"media"`
	ID     string `json:"id"`
	Cache  string `json:"cache,omitempty"`
	// Unit selects the pflash slot when If=="pflash": 0 is the CODE blob,
	// 1 is the per-VM variable store. Ignored for non-pflash drives.
	Unit int `json:"unit,omitempty"`
	// ReadOnly emits readonly=on; used for the pflash CODE blob.
	ReadOnly bool `json:"readonly,omitempty"`
}

// IOThread is one QEMU iothread object (-object iothread,id=ID) a device can
// run its I/O on.
type IOThread struct {
	ID string `json:"id"`
}

// Blockdev is a QEMU -blockdev entry: the command-line equivalent of the
// blockdev-add QMP command. Unlike a -drive with if=none, it produces a
// monitor-owned node addressable by node-name, which is what makes
// blockdev-del able to remove it later. Used for boot and data volumes, so a
// cold-booted data volume has the same detachable block-graph shape as a
// hot-attached one.
type Blockdev struct {
	Value string `json:"value"`
}

// Config is the QEMU command line for one instance, built by Execute. Memory
// is in MiB.
type Config struct {
	Name      string `json:"name"`
	PIDFile   string `json:"pid_file"`
	QMPSocket string `json:"qmp_socket"`
	// TelemetryQMPSocket is a second QMP monitor reserved for the metrics
	// collector, so telemetry polling never contends with the manager's
	// control socket (QMP serves one client per monitor).
	TelemetryQMPSocket string `json:"telemetry_qmp_socket,omitempty"`
	EnableKVM          bool   `json:"enable_kvm"`
	NoGraphic          bool   `json:"no_graphic"`
	MachineType        string `json:"machine_type"`
	ConsoleLogPath     string `json:"console_log_path,omitempty"`
	SerialSocket       string `json:"serial_socket,omitempty"`
	CPUType            string `json:"cpu_type"`
	CPUCount           int    `json:"cpu_count"`
	Memory             int    `json:"memory"`

	Drives    []Drive    `json:"drives"`
	IOThreads []IOThread `json:"io_threads,omitempty"`
	// Blockdevs are rendered as -blockdev, before Devices, so a -device's
	// drive= reference resolves against an already-declared node.
	Blockdevs []Blockdev `json:"blockdevs,omitempty"`

	Devices []Device `json:"devices"`
	NetDevs []NetDev `json:"net_devs"`

	// InstanceType is a friendly name (e.g., t3.micro, t4g.micro)
	InstanceType string `json:"instance_type"`
	Architecture string `json:"architecture"`

	// UseUEFI requests UEFI firmware. Execute() probes FirmwarePathCandidates and
	// returns an error if no pair is found — no silent SeaBIOS fallback.
	UseUEFI bool `json:"use_uefi,omitempty"`

	// SMBIOSUUID, SMBIOSManufacturer, SMBIOSAssetTag emit EC2-shaped DMI so a stock
	// cloud image's cloud-init activates the Ec2 datasource. cloud-init's identify_aws
	// keys on /sys/class/dmi/id/product_uuid starting with "ec2", so SMBIOSUUID must
	// carry that prefix.
	SMBIOSUUID         string `json:"smbios_uuid,omitempty"`
	SMBIOSManufacturer string `json:"smbios_manufacturer,omitempty"`
	SMBIOSAssetTag     string `json:"smbios_asset_tag,omitempty"`

	// BIOS is a firmware image passed with -bios. The microvm machine needs
	// one: its default, bios-microvm.bin, is not shipped under that name by
	// every distro.
	BIOS string `json:"bios,omitempty"`

	KernelImage   string       `json:"kernel_image,omitempty"`   // path to vmlinuz; emits -kernel when set
	Initrd        string       `json:"initrd,omitempty"`         // path to initramfs; emits -initrd when set
	KernelCmdline string       `json:"kernel_cmdline,omitempty"` // emits -append when set
	FwCfg         []FwCfgEntry `json:"fw_cfg,omitempty"`         // each emits -fw_cfg name=<name>,file=<path>
}

// FwCfgEntry describes a single QEMU firmware configuration file entry.
type FwCfgEntry struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// resolveQEMUBinary is a variable so tests run without QEMU installed.
var resolveQEMUBinary = hostos.QEMUBinary

// kvmOverride pins the /dev/kvm probe for tests: 0 probes the host, 1 reports
// KVM present, 2 absent. Atomic so a test can set it while others build argv.
var kvmOverride atomic.Int32

func kvmAvailable() bool {
	switch kvmOverride.Load() {
	case 1:
		return true
	case 2:
		return false
	}
	_, err := os.Stat("/dev/kvm")
	return err == nil
}

// SetKVMAvailableForTest makes Execute see KVM as present or absent for one test.
func SetKVMAvailableForTest(tb testing.TB, present bool) {
	tb.Helper()
	v := int32(2)
	if present {
		v = 1
	}
	prev := kvmOverride.Swap(v)
	tb.Cleanup(func() { kvmOverride.Store(prev) })
}

func (cfg *Config) Execute() (*exec.Cmd, error) {
	// Fail fast on the wrapper before any argv work: a missing setpriv is a
	// pre-process error that the caller already wraps with
	// errQEMUNotStarted, keeping the UEFI rollback semantics, and the
	// failure's meaning (nothing exec'd) survives the arg building below.
	setpriv, err := exec.LookPath("setpriv")
	if err != nil {
		return nil, fmt.Errorf("resolve setpriv: %w", err)
	}

	args := []string{}

	// debug-threads=on makes QEMU name its threads after what they do, so a
	// host-side `pidstat -t` can tell an IOThread from a vCPU thread. Without it
	// every row reads qemu-system-x86 and per-thread profiling is guesswork.
	if cfg.Name != "" {
		args = append(args, "-name", fmt.Sprintf("guest=%s,debug-threads=on", cfg.Name))
	}

	// A guest that powers itself off pauses QEMU instead of ending it, so the
	// manager sees the clean shutdown as a run state before the process goes.
	// Every path then closes it with quit.
	args = append(args, "-action", "shutdown=pause")

	if cfg.PIDFile != "" {
		args = append(args, "-pidfile", cfg.PIDFile)
	}

	if cfg.QMPSocket != "" {
		args = append(args, "-qmp", fmt.Sprintf("unix:%s,server,nowait", cfg.QMPSocket))
	}

	if cfg.TelemetryQMPSocket != "" {
		args = append(args, "-qmp", fmt.Sprintf("unix:%s,server,nowait", cfg.TelemetryQMPSocket))
	}

	// EC2-shaped SMBIOS so a stock cloud image's cloud-init selects the Ec2
	// datasource. -uuid sets the system UUID cloud-init's identify_aws keys on.
	if cfg.SMBIOSUUID != "" {
		args = append(args, "-uuid", cfg.SMBIOSUUID)
	}
	if cfg.SMBIOSManufacturer != "" {
		args = append(args, "-smbios", fmt.Sprintf("type=1,manufacturer=%s,serial=%s", cfg.SMBIOSManufacturer, cfg.SMBIOSUUID))
	}
	if cfg.SMBIOSAssetTag != "" {
		args = append(args, "-smbios", fmt.Sprintf("type=3,asset=%s", cfg.SMBIOSAssetTag))
	}

	if !kvmAvailable() {
		slog.Warn("Native KVM support not detected on host. Check permissions and host")
		//slog.Warn("Setting -cpu max, `host` CPU type unavailable")
		// Use qemu defaults
		//args = append(args, "-cpu", "max")
	} else {
		if cfg.EnableKVM {
			args = append(args, "-enable-kvm")
		}

		if cfg.CPUType != "" {
			args = append(args, "-cpu", cfg.CPUType)
		}
	}

	if cfg.NoGraphic {
		args = append(args, "-display", "none")
	}

	if IsMicrovm(cfg.MachineType) && cfg.ConsoleLogPath != "" {
		// microvm with isa-serial=on: the machine creates the ISA serial device.
		// Use -chardev file so output is captured without a socket client, then
		// -serial chardev:console0 wires it to the existing device (not a new one).
		// Do NOT use -device isa-serial here — that adds a second device (ttyS1)
		// while the kernel talks to ttyS0.
		args = append(args, "-chardev", fmt.Sprintf("file,id=console0,path=%s,append=on", cfg.ConsoleLogPath))
		args = append(args, "-serial", "chardev:console0")
	} else if cfg.SerialSocket != "" && cfg.ConsoleLogPath != "" {
		chardevOpts := fmt.Sprintf("socket,id=console0,path=%s,server=on,wait=off,logfile=%s,logappend=on",
			cfg.SerialSocket, cfg.ConsoleLogPath)
		args = append(args, "-chardev", chardevOpts)
		args = append(args, "-serial", "chardev:console0")
	}

	if cfg.CPUCount > 0 {
		args = append(args, "-smp", strconv.Itoa(cfg.CPUCount))
	} else {
		return nil, fmt.Errorf("cpu count is required")
	}

	if cfg.Memory > 0 {
		args = append(args, "-m", strconv.Itoa(cfg.Memory))
	} else {
		return nil, fmt.Errorf("memory is required")
	}

	for _, iot := range cfg.IOThreads {
		args = append(args, "-object", fmt.Sprintf("iothread,id=%s", iot.ID))
	}

	if len(cfg.Drives) == 0 && len(cfg.Blockdevs) == 0 && cfg.KernelImage == "" {
		return nil, fmt.Errorf("at least one drive, blockdev or a kernel image is required")
	}

	drives := cfg.Drives
	if cfg.UseUEFI {
		codePath, _, _, fwErr := FirmwarePaths(cfg.Architecture)
		if fwErr != nil {
			return nil, fwErr
		}
		// pflash CODE must come before VARS so QEMU loads firmware into the
		// readonly slot first; startQEMU emits the VARS drive (unit 1) from
		// the node's copy of the variable store.
		drives = append([]Drive{{If: "pflash", Format: "raw", Unit: 0, ReadOnly: true, File: codePath}}, drives...)
	}

	for _, drive := range drives {
		var opts []string

		if drive.File != "" {
			opts = append(opts, fmt.Sprintf("file=%s", drive.File))
		}

		if drive.Format != "" {
			opts = append(opts, fmt.Sprintf("format=%s", drive.Format))
		}

		if drive.If != "" {
			opts = append(opts, fmt.Sprintf("if=%s", drive.If))
		}

		if drive.If == "pflash" {
			opts = append(opts, fmt.Sprintf("unit=%d", drive.Unit))
		}

		if drive.ReadOnly {
			opts = append(opts, "readonly=on")
		}

		if drive.Media != "" {
			opts = append(opts, fmt.Sprintf("media=%s", drive.Media))
		}

		if drive.ID != "" {
			opts = append(opts, fmt.Sprintf("id=%s", drive.ID))
		}

		if drive.Cache != "" {
			opts = append(opts, fmt.Sprintf("cache=%s", drive.Cache))
		}

		args = append(args, "-drive", strings.Join(opts, ","))
	}

	// -blockdev entries must precede the -device entries that reference them
	// via drive= so QEMU resolves the node on first pass (QEMU itself
	// tolerates either order; this just matches how the file already reads).
	for _, blockdev := range cfg.Blockdevs {
		args = append(args, "-blockdev", blockdev.Value)
	}

	for _, device := range cfg.Devices {
		args = append(args, "-device", device.Value)
	}

	for _, netdev := range cfg.NetDevs {
		args = append(args, "-netdev", netdev.Value)
	}

	if cfg.BIOS != "" {
		args = append(args, "-bios", cfg.BIOS)
	}

	if cfg.KernelImage != "" {
		args = append(args, "-kernel", cfg.KernelImage)
	}

	if cfg.Initrd != "" {
		args = append(args, "-initrd", cfg.Initrd)
	}

	if cfg.KernelCmdline != "" {
		args = append(args, "-append", cfg.KernelCmdline)
	}

	for _, fw := range cfg.FwCfg {
		args = append(args, "-fw_cfg", fmt.Sprintf("name=%s,file=%s", fw.Name, fw.File))
	}

	if cfg.Architecture == "" {
		return nil, fmt.Errorf("architecture missing")
	}
	qemuBinary, err := resolveQEMUBinary(cfg.Architecture)
	if err != nil {
		return nil, err
	}

	// arm64 q35 is incompatible with the q35 PC machine; override to virt.
	// Firmware loading is unified: UseUEFI emits pflash drives above; no
	// SeaBIOS fallback (aarch64 has none, and a UEFI-only x86_64 guest under
	// SeaBIOS panics on missing ESP).
	if cfg.Architecture == "arm64" && cfg.MachineType == "q35" {
		args = append(args, "-M", "virt")
	} else if cfg.MachineType != "" {
		args = append(args, "-M", cfg.MachineType)
	}

	slog.Info("Executing QEMU command:", "cmd", qemuBinary, "args", args)

	// The exec-status marker is the deterministic pre-exec evidence: the
	// shell between setpriv and QEMU writes it after setpriv's privilege
	// setup succeeded and before it execs QEMU, so a launch whose marker is
	// absent at exit never reached QEMU's exec, and one whose marker is
	// present belongs to QEMU from that moment on — no QEMU exit path, clean
	// or killed, touches the file. It sits beside the QMP socket and is
	// removed before the command is built, so a previous launch's marker can
	// never vouch for this one. Launches without a QMP socket keep the plain
	// wrapper form and classify ambiguously.
	execPrefix := []string{"--", qemuBinary}
	if cfg.QMPSocket != "" {
		marker := cfg.QMPSocket + ".execed"
		// A previous launch's marker must be gone before this one starts,
		// or a pre-exec failure would look like a launch that ran. The
		// partial is cleaned too: the script builds the marker through it.
		for _, stale := range []string{marker, marker + ".partial"} {
			if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("remove the previous launch's exec-status marker %s: %w", stale, err)
			}
		}
		execPrefix = []string{"--", "/bin/sh", "-c", execStatusScript(marker), "sh", qemuBinary}
	}
	wrapperArgs := append([]string{
		"--ambient-caps=-all", "--inh-caps=-all", "--no-new-privs",
	}, execPrefix...)
	cmd := exec.Command(setpriv, append(wrapperArgs, args...)...)

	//cmd.Stdout = os.Stdout
	//cmd.Stderr = os.Stderr

	return cmd, nil
}

// Exit codes the exec-status script's own pre-exec failures use. A shell
// only produces them from these branches of the launch script, so they are
// positive evidence QEMU was never exec'd — not a heuristic on an exit
// status QEMU could also produce.
const (
	// execStatusQEMUBinaryInvalid is the code for a QEMU binary that is
	// missing or not executable, reported before the marker is written.
	execStatusQEMUBinaryInvalid = 91
	// execStatusMarkerWriteFailed is the code for a marker write that
	// failed — a full filesystem, an absent directory — before QEMU could
	// be exec'd.
	execStatusMarkerWriteFailed = 92
)

// execStatusScript builds the shell that sits between setpriv and QEMU on a
// launch with a QMP socket: validate the QEMU binary, write the exec-status
// marker beside the socket, then exec QEMU with the remaining arguments.
//
// The ordering is the contract the exit classification rests on: a marker
// absent at exit means the script never completed the write, so QEMU was
// never exec'd; every pre-exec failure — a rejected privilege change that
// setpriv reports before running this script, an invalid QEMU binary, a
// failed marker write, a failed exec — exits a dedicated code with its cause
// on stderr and leaves no marker. The marker comes into existence through
// one atomic rename after its content is written, so a failed write — a full
// filesystem, an absent directory — leaves neither a complete nor an empty
// marker behind. A failed exec is caught on both shells the wrapper can run:
// where execfail is supported (bash) the failed exec returns and the catch
// runs; elsewhere (dash) the shell exits and the EXIT trap removes the
// marker. The binary is $1 and the dummy name $0 is not part of $@, so exec
// "$@" lands on the binary itself; exec "$0" "$@" would run a second shell
// with the binary as a script.
func execStatusScript(marker string) string {
	q := strings.ReplaceAll(marker, "'", `'\''`)
	return `m='` + q + `'
[ -x "$1" ] || { echo "spx-launch: the QEMU binary is missing or not executable: $1" >&2; exit 91; }
echo execed > "$m.partial" || { rm -f "$m.partial"; echo "spx-launch: could not write the exec-status marker" >&2; exit 92; }
mv -f "$m.partial" "$m" 2>/dev/null || { rm -f "$m.partial"; echo "spx-launch: could not write the exec-status marker" >&2; exit 92; }
if command -v shopt >/dev/null 2>&1 && shopt -s execfail 2>/dev/null; then
	exec "$@" || { rm -f "$m"; echo "spx-launch: could not exec the QEMU binary: $1" >&2; exit 127; }
fi
trap 'rm -f "$m"; echo "spx-launch: could not exec the QEMU binary: $1" >&2' EXIT
exec "$@"`
}
