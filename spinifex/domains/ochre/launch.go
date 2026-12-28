package ochre

import (
	"context"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/domains/network/systemvpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// vllmServePort is the vLLM OpenAI-compatible server's listen port, baked
// into the vllm-serving AMI's systemd unit. Both the readiness probe and
// real inference traffic (from the awsgw process) dial this port on the
// serving VM's system-VPC ENI private IP.
const vllmServePort = 8000

// bedrockInstanceTagKey links an ENI or volume back to its serving VM, so a
// teardown or leak sweep can find them without the KV record.
const bedrockInstanceTagKey = "spinifex:bedrock-endpoint"

// A fresh budget rather than the caller's remainder: the unwind is often
// triggered by that deadline expiring, and a dead context deletes nothing.
const rollbackTimeout = 60 * time.Second

// eniAcknowledger records a new interface ID and its subnet before the VPC
// owner makes any effect. Its error stops the create with no VPC effects.
type eniAcknowledger = func(ctx context.Context, eniID, subnetID string) error

// eniNotAllocated is the mark the VPC owner puts on an acknowledged create
// that made no VPC effects.
type eniNotAllocated interface{ ENINotAllocated() bool }

func isENINotAllocated(err error) bool {
	var marked eniNotAllocated
	return errors.As(err, &marked) && marked.ENINotAllocated()
}

// errRollbackIncomplete marks a launch that stopped before any guest started
// but could not confirm every undo.
var errRollbackIncomplete = errors.New("rollback incomplete")

// errENIFencePending marks a launch that kept its confirmed serving ENI
// because nothing yet proves its port is withdrawn.
var errENIFencePending = errors.New("serving ENI kept until its port withdrawal is proved")

// errWeightsUncertain marks a launch that stopped with an acknowledged weights
// clone whose allocation is not confirmed. The claim keeps that clone's ID.
var errWeightsUncertain = errors.New("weights clone outcome unknown")

// errStageUncertain marks a launch whose inventory write outcome is unknown.
// The inventory may be recorded, so its ENI and weights volumes are kept.
var errStageUncertain = errors.New("launch inventory write outcome unknown")

// ErrNoWeightsStaged is returned when no weights snapshot has been staged for
// a model that otherwise has a serving spec — an operator must PutWeights
// before the model is servable.
var ErrNoWeightsStaged = errors.New("bedrock: no weights snapshot staged for this model")

type launchVPCProvisioner interface {
	CreateNetworkInterface(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string) (*ec2.CreateNetworkInterfaceOutput, error)
	// CreateNetworkInterfaceAcknowledged calls ack before any VPC effect.
	CreateNetworkInterfaceAcknowledged(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string, ack eniAcknowledger) (*ec2.CreateNetworkInterfaceOutput, error)
	DescribeNetworkInterfaces(ctx context.Context, input *ec2.DescribeNetworkInterfacesInput, accountID string) (*ec2.DescribeNetworkInterfacesOutput, error)
	DeleteNetworkInterface(ctx context.Context, input *ec2.DeleteNetworkInterfaceInput, accountID string) (*ec2.DeleteNetworkInterfaceOutput, error)
	DetachENI(ctx context.Context, accountID, eniID string) error
}

type launchVolumeProvisioner interface {
	// CreateWeightsCloneAcknowledged calls ack with the chosen ID before any
	// provider work; an ack error stops the clone with no allocation.
	CreateWeightsCloneAcknowledged(ctx context.Context, input *ec2.CreateVolumeInput, accountID, parent string, ack func(ctx context.Context, volumeID string) error) (*ec2.Volume, error)
	DeleteVolume(ctx context.Context, input *ec2.DeleteVolumeInput, accountID string) (*ec2.DeleteVolumeOutput, error)
}

// Split from launchVolumeProvisioner because attach is routed to the node
// owning the VM, not answered by whichever node picks the request up.
type volumeAttacher interface {
	AttachVolume(ctx context.Context, accountID, instanceID, volumeID, device string) (string, error)
}

// LaunchDeps bundles the EC2, VPC, AMI, volume and weights services a serving-VM launch drives, plus
// the daemon's own system-VPC port plumbing.
type LaunchDeps struct {
	Config    *config.Config
	SystemVPC systemvpc.Deps
	VPC       launchVPCProvisioner
	Instance  systeminstance.SystemInstanceLauncher
	Image     amiResolver
	Volume    launchVolumeProvisioner
	Attacher  volumeAttacher
	Weights   WeightsResolver
	// HostPort installs this daemon's own port into the system VPC. Without it
	// nothing the launch produces is reachable, so a launch refuses to run.
	HostPort hostPortPlumber
	// NodeID names the daemon replica, so each node's system-VPC port is a
	// distinct ENI rather than one they contend for.
	NodeID string
}

// LaunchMemberInput describes one model the shared VM must serve: its own
// family, the engine that serves it and any extra engine args. The
// launcher assigns its port and weights device deterministically — the
// caller never has to pick around a collision.
type LaunchMemberInput struct {
	ModelID    string
	Family     string
	Engine     Engine
	EngineArgs []string
}

// LaunchInput describes the serving VM to launch: the bundle's group id (used
// for the ENI/volume tags, and identical to a standalone model's own model id
// in the bundle-of-one case), the instance type, and every member the shared
// VM must serve. Everything here is already validated and admission-checked
// by the caller (Service.Ensure): the launch helper resolves and wires, it
// does not re-police capacity or catalog rules.
type LaunchInput struct {
	GroupID      string
	InstanceType string
	Members      []LaunchMemberInput
	// AcknowledgeENI, when set, records the serving interface ID before the
	// VPC owner makes any effect. Its error stops the create with no VPC effects.
	AcknowledgeENI eniAcknowledger
	// AcknowledgeWeights records a member's weights clone ID before the volume
	// owner sends any provider request. WeightsParent names the record it writes.
	AcknowledgeWeights func(ctx context.Context, member LaunchMemberOutput, modelID string) error
	WeightsParent      string
	// Stage, when set, records the primary ENI and weights volumes before the
	// launcher is called. An error from it stops the launch before dispatch.
	Stage func(ctx context.Context, staged *LaunchOutput) error
	// RecordInstance, when set, records a started VM's ID before any weights
	// attach. An error from it stops the launch; the VM is kept.
	RecordInstance func(ctx context.Context, instanceID string) error
}

// LaunchMemberOutput is one member's own address within the bundle's shared
// VM: its assigned port, the weights volume cloned for it, its family, and
// the engine it serves under, so a caller can pick that engine's own readiness
// route without a second catalog lookup.
type LaunchMemberOutput struct {
	Port            int
	WeightsVolumeID string
	Family          string
	Engine          Engine
}

// LaunchOutput reports the serving VM a launch produced: its instance, ENI and private IP, and
// each member's port and weights volume.
type LaunchOutput struct {
	InstanceID string
	ENIID      string
	PrivateIP  string
	// Members maps every launched member's model id to its own port and
	// weights volume within this VM.
	Members map[string]LaunchMemberOutput
	// PrimaryModelID is the bundle's generative (vLLM) member, or the sole
	// member for a bundle of one — the one EndpointRecord's BaseURL and
	// WeightsVolumeID mirror for callers that only care about the generative
	// model (the reaper's Prometheus scrape, the CLI's summary view).
	PrimaryModelID string
}

// MemberBaseURLs returns every member's own "http://ip:port" base address,
// keyed by model id.
func (o *LaunchOutput) MemberBaseURLs() map[string]string {
	out := make(map[string]string, len(o.Members))
	for modelID, m := range o.Members {
		out[modelID] = "http://" + net.JoinHostPort(o.PrivateIP, strconv.Itoa(m.Port))
	}
	return out
}

// MemberReadinessTargets returns every member's own base address paired with
// the path its engine's readiness must be probed on — what the multi-service
// readiness wait (waitReadyAll) polls.
func (o *LaunchOutput) MemberReadinessTargets() map[string]readinessTarget {
	out := make(map[string]readinessTarget, len(o.Members))
	for modelID, m := range o.Members {
		out[modelID] = readinessTarget{
			BaseURL: "http://" + net.JoinHostPort(o.PrivateIP, strconv.Itoa(m.Port)),
			Path:    m.Engine.describe().readinessPath,
		}
	}
	return out
}

// teiBasePort is the first port assigned to a non-vLLM (TEI) member; members
// beyond the first take the next port up. vllmServePort is never in this
// range, so a vLLM member's well-known port can never collide with one.
const teiBasePort = 8001

// assignMemberPorts assigns each member a deterministic serving port: the
// vLLM member always takes vllmServePort, since that is the
// well-known port real inference traffic already dials; every other member
// takes the next port from teiBasePort up, in the order given. A bundle never
// carries more than one vLLM member — LookupCoServeGroup's catalog data
// guarantees that — so there is never a collision to resolve.
func assignMemberPorts(members []LaunchMemberInput) map[string]int {
	ports := make(map[string]int, len(members))
	next := teiBasePort
	for _, m := range members {
		if port := m.Engine.describe().servePort; port != 0 {
			ports[m.ModelID] = port
			continue
		}
		ports[m.ModelID] = next
		next++
	}
	return ports
}

// nthWeightsDevice returns the nth (0-based) member's weights-volume device
// name: /dev/sdf, then /dev/sdg, and so on. One VM never carries more than a
// handful of co-served members, so the alphabet is not a real ceiling.
func nthWeightsDevice(n int) string {
	return fmt.Sprintf("/dev/sd%c", 'f'+n)
}

// LaunchServingVM boots one shared serving VM for every member in in.Members.
// Only a failure before dispatch or a marked refusal removes weights volumes;
// a confirmed serving ENI is always kept and returned with the inventory.
func LaunchServingVM(ctx context.Context, deps LaunchDeps, in LaunchInput) (out *LaunchOutput, err error) {
	if err := validateLaunchInput(in); err != nil {
		return nil, err
	}
	region, az := deps.Config.Region, deps.Config.AZ

	imageRole, err := servingImageRole(in.Members)
	if err != nil {
		return nil, err
	}
	amiID, err := resolveServingAMI(ctx, deps.Image, imageRole)
	if err != nil {
		return nil, err
	}

	// Every member's weights must resolve before anything is created: a
	// partially-stageable bundle must refuse the whole launch, not boot a VM
	// that can only ever serve some of its members.
	snapshotIDs := make(map[string]string, len(in.Members))
	for _, m := range in.Members {
		snapshotID, resolvable, err := deps.Weights.Resolve(ctx, m.ModelID)
		if err != nil {
			return nil, fmt.Errorf("bedrock: resolve weights for %s: %w", m.ModelID, err)
		}
		if !resolvable {
			return nil, fmt.Errorf("%w: %s", ErrNoWeightsStaged, m.ModelID)
		}
		snapshotIDs[m.ModelID] = snapshotID
	}

	sysRefs, err := EnsureSystemVPC(ctx, deps.SystemVPC, &deps.Config.Bedrock, awsidentifiers.GlobalAccountID, region)
	if err != nil {
		return nil, err
	}
	systemSubnetID := sysRefs.PrivateSubnetIDs[0]

	// Before anything is created: a VM this daemon cannot dial is worse than no
	// VM at all, since it holds a GPU for the whole readiness window first.
	if err := EnsureDaemonPort(ctx, deps, systemSubnetID, sysRefs.PrivateSubnetCIDRs[0]); err != nil {
		return nil, err
	}

	// Undo in reverse creation order. Each step appends its own undo as soon
	// as the resource exists.
	var rollback []func(context.Context) error
	// unreleased holds each member whose weights volume undo did not complete,
	// and each member whose acknowledged clone is not confirmed.
	unreleased := map[string]LaunchMemberOutput{}
	// retained is what the claim names. Its serving ENI is never undone here;
	// once a callee may have acted beyond it (unknown), only a marked refusal
	// still undoes the weights volumes.
	var retained *LaunchOutput
	unknown, vmStarted := false, false
	defer func() {
		if err == nil || vmStarted {
			return
		}
		if unknown && !errors.Is(err, systeminstance.ErrSystemInstanceNotLaunched) {
			out = retained
			return
		}
		// Detached, so a failure caused by the caller's own deadline can still clean up.
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		var rbErrs []error
		for _, v := range slices.Backward(rollback) {
			rbErrs = append(rbErrs, v(rbCtx))
		}
		rbErr := errors.Join(rbErrs...)
		switch {
		case rbErr != nil && retained != nil:
			out = &LaunchOutput{ENIID: retained.ENIID, PrivateIP: retained.PrivateIP, Members: unreleased}
			err = fmt.Errorf("%w; %w: %w; %w", err, errRollbackIncomplete, rbErr, errENIFencePending)
		case retained != nil && len(unreleased) > 0:
			out = &LaunchOutput{ENIID: retained.ENIID, PrivateIP: retained.PrivateIP, Members: unreleased}
			err = fmt.Errorf("%w; %w", err, errENIFencePending)
		case retained != nil:
			out = &LaunchOutput{ENIID: retained.ENIID, PrivateIP: retained.PrivateIP}
			err = fmt.Errorf("%w; %w", err, errENIFencePending)
		}
	}()

	eni, err := createLaunchENI(ctx, deps.VPC, systemSubnetID, in.GroupID, in.AcknowledgeENI)
	if err != nil {
		if eni != nil {
			// The interface may exist under its acknowledged ID.
			unknown = true
			retained = &LaunchOutput{ENIID: eni.id}
		}
		return nil, err
	}
	retained = &LaunchOutput{ENIID: eni.id, PrivateIP: eni.ip}

	ports := assignMemberPorts(in.Members)
	devices := make(map[string]string, len(in.Members))
	volumeIDs := make(map[string]string, len(in.Members))
	userDataMembers := make([]bundleMemberUserData, 0, len(in.Members))
	for i, m := range in.Members {
		device := nthWeightsDevice(i)
		devices[m.ModelID] = device

		member := LaunchMemberOutput{Port: ports[m.ModelID], Family: m.Family, Engine: m.Engine}
		acked := ""
		ack := func(ctx context.Context, volumeID string) error {
			member.WeightsVolumeID = volumeID
			if err := in.AcknowledgeWeights(ctx, member, m.ModelID); err != nil {
				return err
			}
			acked = volumeID
			return nil
		}
		weightsVolumeID, err := createWeightsVolume(ctx, deps.Volume, az, snapshotIDs[m.ModelID], m.ModelID, in.WeightsParent, ack)
		if err == nil && weightsVolumeID != acked {
			err = fmt.Errorf("bedrock: clone weights volume for %s returned %q, not the acknowledged %q", m.ModelID, weightsVolumeID, acked)
		}
		if err != nil {
			if acked != "" {
				// The clone may exist under its acknowledged ID: keep it, never undo it.
				member.WeightsVolumeID = acked
				unreleased[m.ModelID] = member
				return nil, fmt.Errorf("%w: %w", errWeightsUncertain, err)
			}
			return nil, err
		}
		volumeIDs[m.ModelID] = weightsVolumeID
		rollback = append(rollback, func(ctx context.Context) error {
			_, delErr := deps.Volume.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(weightsVolumeID)}, awsidentifiers.GlobalAccountID)
			if delErr != nil && !awserrors.IsNotFound(delErr) {
				slog.WarnContext(ctx, "bedrock: rollback delete of orphaned weights volume failed",
					"model", m.ModelID, "volumeId", weightsVolumeID, "err", delErr)
				unreleased[m.ModelID] = LaunchMemberOutput{Port: ports[m.ModelID], WeightsVolumeID: weightsVolumeID, Family: m.Family, Engine: m.Engine}
				return fmt.Errorf("delete weights volume %s: %w", weightsVolumeID, delErr)
			}
			return nil
		})

		userDataMembers = append(userDataMembers, bundleMemberUserData{
			ModelID:       m.ModelID,
			Engine:        m.Engine,
			EngineArgs:    m.EngineArgs,
			WeightsDevice: device,
			Port:          ports[m.ModelID],
		})
	}

	userData := buildBundleUserData(bundleUserDataInput{
		GroupID: in.GroupID,
		Members: userDataMembers,
	})

	memberOut := make(map[string]LaunchMemberOutput, len(in.Members))
	primaryModelID := in.Members[0].ModelID
	for _, m := range in.Members {
		memberOut[m.ModelID] = LaunchMemberOutput{Port: ports[m.ModelID], WeightsVolumeID: volumeIDs[m.ModelID], Family: m.Family, Engine: m.Engine}
		if m.Engine.describe().generative {
			primaryModelID = m.ModelID
		}
	}
	known := &LaunchOutput{
		ENIID:          eni.id,
		PrivateIP:      eni.ip,
		Members:        memberOut,
		PrimaryModelID: primaryModelID,
	}
	if in.Stage != nil {
		if err := in.Stage(ctx, known); err != nil {
			if !errors.Is(err, kvstore.ErrConflict) {
				// The inventory may be recorded: keep the volumes it names.
				retained, unknown = known, true
				return nil, fmt.Errorf("bedrock: record launch inventory for %s: %w: %w", in.GroupID, errStageUncertain, err)
			}
			return nil, fmt.Errorf("bedrock: record launch inventory for %s: %w", in.GroupID, err)
		}
	}
	retained = known
	unknown = true

	sysOut, err := deps.Instance.LaunchSystemInstance(&systeminstance.SystemInstanceInput{
		BootMode:     systeminstance.BootAMI,
		ManagedBy:    tags.ManagedByBedrock,
		InstanceType: in.InstanceType,
		ImageID:      amiID,
		// The VM and its primary NIC live in the system account: a serving VM
		// has no customer owner of its own, only the accountID the endpoint
		// record is keyed under (a separate, KV-level concern from VM ownership).
		AccountID: awsidentifiers.GlobalAccountID,
		SubnetID:  systemSubnetID,
		ENIID:     eni.id,
		ENIMac:    eni.mac,
		ENIIP:     eni.ip,
		UserData:  userData,
	})
	if err != nil {
		return nil, fmt.Errorf("bedrock: launch serving VM for %s: %w", in.GroupID, err)
	}
	if sysOut == nil || sysOut.InstanceID == "" {
		return nil, fmt.Errorf("bedrock: launch serving VM for %s: launcher returned no instance", in.GroupID)
	}
	instanceID := sysOut.InstanceID
	vmStarted = true
	known.InstanceID = instanceID
	out = known
	if in.RecordInstance != nil {
		if err := in.RecordInstance(ctx, instanceID); err != nil {
			return out, fmt.Errorf("bedrock: record serving VM %s for %s: %w", instanceID, in.GroupID, err)
		}
	}

	for _, m := range in.Members {
		weightsVolumeID := volumeIDs[m.ModelID]
		attachedDevice, err := deps.Attacher.AttachVolume(ctx, awsidentifiers.GlobalAccountID, instanceID, weightsVolumeID, devices[m.ModelID])
		if err != nil {
			return out, fmt.Errorf("bedrock: attach weights volume %s to %s: %w", weightsVolumeID, instanceID, err)
		}
		slog.InfoContext(ctx, "bedrock: member weights volume attached",
			"model", m.ModelID, "instanceId", instanceID, "device", attachedDevice)
	}

	slog.InfoContext(ctx, "bedrock: serving VM launched",
		"group", in.GroupID, "instanceId", instanceID, "ami", amiID,
		"eni", eni.id, "eniIp", eni.ip, "members", len(in.Members))

	return out, nil
}

// TerminateServingVM tears down a DRAINING endpoint's VM, ENI and weights
// volume. The VM is terminated first (ENI/volume deletes would otherwise be
// rejected as InUse), and every step is best-effort and logged rather than
// aborted on the first failure, so one stuck resource does not block the
// others from being reclaimed. The caller decides whether the returned error
// should block the KV record's DRAINING->ABSENT transition.
func TerminateServingVM(ctx context.Context, deps LaunchDeps, rec EndpointRecord) error {
	var errs []error
	if rec.InstanceID != "" {
		if err := deps.Instance.TerminateSystemInstance(rec.InstanceID); err != nil &&
			!errors.Is(err, systeminstance.ErrSystemInstanceNotFound) {
			wrapped := fmt.Errorf("terminate instance %s: %w", rec.InstanceID, err)
			if errors.Is(err, systeminstance.ErrSystemInstanceOwnershipUnknown) ||
				errors.Is(err, systeminstance.ErrSystemInstanceNotSystem) {
				// Possibly still running, or not ours to end: leave its ENI and volumes.
				return wrapped
			}
			errs = append(errs, wrapped)
		}
	}
	if rec.ENIID != "" {
		if err := deleteLaunchENI(ctx, deps.VPC, rec.ENIID); err != nil {
			errs = append(errs, err)
		}
	}
	for modelID, member := range rec.Members {
		if member.WeightsVolumeID == "" {
			continue
		}
		if _, err := deps.Volume.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(member.WeightsVolumeID)}, awsidentifiers.GlobalAccountID); err != nil &&
			!awserrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete weights volume %s for %s: %w", member.WeightsVolumeID, modelID, err))
		}
	}
	return errors.Join(errs...)
}

func validateLaunchInput(in LaunchInput) error {
	switch {
	case in.GroupID == "":
		return errors.New("bedrock: LaunchServingVM empty group id")
	case in.InstanceType == "":
		return errors.New("bedrock: LaunchServingVM empty instance type")
	case in.AcknowledgeWeights == nil || in.WeightsParent == "":
		return errors.New("bedrock: LaunchServingVM needs a weights acknowledgment and its parent")
	case len(in.Members) == 0:
		return errors.New("bedrock: LaunchServingVM no members")
	}
	for _, m := range in.Members {
		if m.ModelID == "" {
			return errors.New("bedrock: LaunchServingVM member with empty model id")
		}
	}
	return nil
}

type launchENI struct {
	id  string
	ip  string
	mac string
}

// The system NIC is unreachable from any customer VPC — a serving VM has no
// customer-facing surface — so it needs no security group of its own. On
// error, a non-nil result carries only the acknowledged ID the NIC may hold.
func createLaunchENI(ctx context.Context, vpcSvc launchVPCProvisioner, subnetID, modelID string, ack eniAcknowledger) (*launchENI, error) {
	var ackedID string
	out, err := vpcSvc.CreateNetworkInterfaceAcknowledged(ctx, &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetID),
		Description: aws.String("Bedrock serving NIC for " + modelID),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("network-interface"),
			Tags: []*ec2.Tag{
				{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByBedrock)},
				{Key: aws.String(bedrockInstanceTagKey), Value: aws.String(modelID)},
			},
		}},
	}, awsidentifiers.GlobalAccountID, func(ctx context.Context, eniID, ackSubnetID string) error {
		if eniID == "" {
			return errors.New("acknowledged empty interface ID")
		}
		if ackSubnetID != subnetID {
			return fmt.Errorf("acknowledged subnet %s, want %s", ackSubnetID, subnetID)
		}
		if ack != nil {
			if err := ack(ctx, eniID, ackSubnetID); err != nil {
				return err
			}
		}
		ackedID = eniID
		return nil
	})
	if ackedID == "" && err != nil || isENINotAllocated(err) {
		return nil, fmt.Errorf("bedrock: create ENI in subnet %s: %w", subnetID, err)
	}
	if err != nil {
		return &launchENI{id: ackedID}, fmt.Errorf("bedrock: create ENI %s in subnet %s: outcome unknown: %w", ackedID, subnetID, err)
	}
	var ni *ec2.NetworkInterface
	if out != nil {
		ni = out.NetworkInterface
	}
	if ni == nil || ackedID == "" || aws.StringValue(ni.NetworkInterfaceId) != ackedID ||
		aws.StringValue(ni.SubnetId) != subnetID || aws.StringValue(ni.PrivateIpAddress) == "" {
		return &launchENI{id: ackedID}, fmt.Errorf("bedrock: create ENI in subnet %s: reply does not confirm acknowledged interface %q", subnetID, ackedID)
	}
	return &launchENI{
		id:  ackedID,
		ip:  aws.StringValue(ni.PrivateIpAddress),
		mac: aws.StringValue(ni.MacAddress),
	}, nil
}

// Detach comes first because a terminated VM can leave the attachment record
// behind, which a plain delete rejects as InUse.
func deleteLaunchENI(ctx context.Context, vpcSvc launchVPCProvisioner, eniID string) error {
	if err := vpcSvc.DetachENI(ctx, awsidentifiers.GlobalAccountID, eniID); err != nil && !awserrors.IsNotFound(err) {
		slog.DebugContext(ctx, "bedrock: rollback ENI detach failed", "eniId", eniID, "err", err)
	}
	if _, err := vpcSvc.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(eniID),
	}, awsidentifiers.GlobalAccountID); err != nil && !awserrors.IsNotFound(err) {
		slog.WarnContext(ctx, "bedrock: rollback delete of orphaned ENI failed", "eniId", eniID, "err", err)
		return fmt.Errorf("delete ENI %s: %w", eniID, err)
	}
	return nil
}

// createWeightsVolume COW-clones modelID's staged weights snapshot into a
// fresh volume this endpoint's VM attaches — Phase-0's bake-into-a-volume,
// CreateSnapshot, COW-clone-per-endpoint resolution.
func createWeightsVolume(ctx context.Context, volSvc launchVolumeProvisioner, az, snapshotID, modelID, parent string, ack func(ctx context.Context, volumeID string) error) (string, error) {
	volume, err := volSvc.CreateWeightsCloneAcknowledged(ctx, &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(az),
		SnapshotId:       aws.String(snapshotID),
		VolumeType:       aws.String("gp3"),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("volume"),
			Tags: []*ec2.Tag{
				{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByBedrock)},
				{Key: aws.String(bedrockInstanceTagKey), Value: aws.String(modelID)},
			},
		}},
	}, awsidentifiers.GlobalAccountID, parent+"#"+modelID, ack)
	if err != nil {
		return "", fmt.Errorf("bedrock: clone weights volume for %s from snapshot %s: %w", modelID, snapshotID, err)
	}
	if volume == nil || aws.StringValue(volume.VolumeId) == "" {
		return "", fmt.Errorf("bedrock: clone weights volume for %s: empty volume id", modelID)
	}
	return aws.StringValue(volume.VolumeId), nil
}
