package instance

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/bluebottle/pkg/safecast"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/dns"
	ebsencryption "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/encryption"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ebspolicy "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instance/uefistore"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	ec2platform "github.com/mulgadc/spinifex/spinifex/domains/ec2/platform"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// bytesPerGiB converts the byte sizes the launch path works in to the GiB
// units ebsmetadata records.
const bytesPerGiB = 1024 * 1024 * 1024

// VolumeInfo holds volume information returned from GenerateVolumes
// for populating BlockDeviceMappings in the EC2 API response.
type VolumeInfo struct {
	VolumeId            string
	DeviceName          string
	AttachTime          time.Time
	DeleteOnTermination bool
}

// volumeParams holds parsed block device mapping parameters for volume creation.
type volumeParams struct {
	size                int
	deviceName          string
	volumeType          string
	iops                int
	imageId             string
	snapshotId          string
	deleteOnTermination bool
}

// amiLookupError answers a failed AMI read: not-found only when the document
// is absent. Any other failure, a corrupt document included, is a server error
// the client can retry, never a sign that the image is gone.
func amiLookupError(ctx context.Context, imageID string, err error) error {
	if _, keyErr := ebsmetadata.AMIKey(imageID); keyErr != nil {
		slog.WarnContext(ctx, "PrepareRunInstances: malformed AMI ID", "imageId", imageID, "err", keyErr)
		return errors.New(awserrors.ErrorInvalidAMIIDMalformed)
	}
	if objectstore.IsNoSuchKeyError(err) {
		slog.WarnContext(ctx, "PrepareRunInstances: AMI not found", "imageId", imageID)
		return errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}
	slog.ErrorContext(ctx, "PrepareRunInstances: failed to read AMI metadata", "imageId", imageID, "err", err)
	return ebsmetadata.AMIReadError()
}

// floorVolumeSizeToAMI ensures the requested size is at least the AMI's snapshot
// size. Under-sizing hangs the guest in dracut; we round up silently rather than
// returning InvalidParameterValue, since a slightly larger volume is less harmful.
func floorVolumeSizeToAMI(ctx context.Context, loader AMIMetaLoader, imageID string, requested int) int {
	if loader == nil || !strings.HasPrefix(imageID, "ami-") {
		return requested
	}
	amiMeta, err := loader.GetAMIConfig(ctx, imageID)
	if err != nil {
		slog.WarnContext(ctx, "floorVolumeSizeToAMI: AMI metadata fetch failed; using requested size — guest may dracut-hang if requested is smaller than the AMI snapshot", "imageId", imageID, "err", err)
		return requested
	}
	if amiMeta.VolumeSizeGiB == 0 {
		return requested
	}
	amiSize := safecast.Uint64ToInt64(amiMeta.VolumeSizeGiB) * 1024 * 1024 * 1024
	if amiSize <= int64(requested) {
		return requested
	}
	slog.InfoContext(ctx, "floorVolumeSizeToAMI: rounding up to AMI snapshot size", "imageId", imageID, "requestedBytes", requested, "amiBytes", amiSize)
	return int(amiSize)
}

// dataVolumeParams describes one non-root EBS mapping: an empty volume the
// launch creates and attaches at the device name the caller named.
type dataVolumeParams struct {
	deviceName          string
	sizeGiB             int64
	iops                int64
	deleteOnTermination bool
}

// parseDataVolumeParams returns the EBS mappings that are not the root, in the
// order the caller gave them. An instance store mapping names no volume, and a
// mapping with no Ebs block sizes nothing, so neither is one of them.
func parseDataVolumeParams(input *ec2.RunInstancesInput) []dataVolumeParams {
	root := SelectRootBlockDeviceMapping(input.BlockDeviceMappings)
	var out []dataVolumeParams
	for i, bdm := range input.BlockDeviceMappings {
		if i == root || bdm == nil || bdm.Ebs == nil || isEphemeralMapping(bdm) {
			continue
		}
		p := dataVolumeParams{
			deviceName: aws.StringValue(bdm.DeviceName),
			// A volume attached at launch is deleted with the instance unless
			// the caller says otherwise, as AWS does.
			deleteOnTermination: true,
		}
		if bdm.Ebs.VolumeSize != nil {
			p.sizeGiB = *bdm.Ebs.VolumeSize
		}
		if bdm.Ebs.Iops != nil {
			p.iops = *bdm.Ebs.Iops
		}
		if bdm.Ebs.DeleteOnTermination != nil {
			p.deleteOnTermination = *bdm.Ebs.DeleteOnTermination
		}
		out = append(out, p)
	}
	return out
}

// isEphemeralMapping reports whether a mapping names an instance store device
// rather than an EBS volume. These carry a VirtualName and no Ebs block, so the
// launch path neither creates nor owes them a volume.
func isEphemeralMapping(bdm *ec2.BlockDeviceMapping) bool {
	return bdm != nil && bdm.Ebs == nil && aws.StringValue(bdm.VirtualName) != ""
}

// SelectRootBlockDeviceMapping returns the index of the mapping addressing the
// root device, which is the one naming ebsmetadata.RootDeviceName, or -1 when
// none does. A mapping naming any other device is an additional volume and the
// root keeps the image's own mapping, as AWS does.
func SelectRootBlockDeviceMapping(mappings []*ec2.BlockDeviceMapping) int {
	for i, bdm := range mappings {
		if bdm == nil || isEphemeralMapping(bdm) {
			continue
		}
		if aws.StringValue(bdm.DeviceName) == ebsmetadata.RootDeviceName {
			return i
		}
	}
	return -1
}

// UnnamedBlockDeviceMapping reports whether a non-root EBS mapping names no
// device, which would leave its volume attached at an empty device name.
func UnnamedBlockDeviceMapping(mappings []*ec2.BlockDeviceMapping) bool {
	root := SelectRootBlockDeviceMapping(mappings)
	for i, bdm := range mappings {
		if i == root || bdm == nil || bdm.Ebs == nil || isEphemeralMapping(bdm) {
			continue
		}
		if aws.StringValue(bdm.DeviceName) == "" {
			return true
		}
	}
	return false
}

// UnservedBlockDeviceMappings names the non-root EBS mappings the launch path
// cannot serve, with the reason. A data volume is created empty, so a mapping
// naming a snapshot is refused rather than served as a blank volume.
func UnservedBlockDeviceMappings(mappings []*ec2.BlockDeviceMapping) []string {
	root := SelectRootBlockDeviceMapping(mappings)
	var unserved []string
	for i, bdm := range mappings {
		if i == root || bdm == nil || bdm.Ebs == nil || isEphemeralMapping(bdm) {
			continue
		}
		name := aws.StringValue(bdm.DeviceName)
		if name == "" {
			name = "(unnamed)"
		}
		switch {
		case aws.StringValue(bdm.Ebs.SnapshotId) != "":
			unserved = append(unserved, name+" (names a snapshot)")
		case aws.Int64Value(bdm.Ebs.VolumeSize) < 1:
			unserved = append(unserved, name+" (names no size)")
		}
	}
	return unserved
}

// parseVolumeParams extracts volume parameters from RunInstancesInput,
// applying defaults and resolving AMI-based image IDs.
func parseVolumeParams(input *ec2.RunInstancesInput) volumeParams {
	p := volumeParams{
		size:                4 * 1024 * 1024 * 1024, // 4GB default
		deviceName:          ebsmetadata.RootDeviceName,
		deleteOnTermination: true, // matches AWS RunInstances behavior
	}

	if root := SelectRootBlockDeviceMapping(input.BlockDeviceMappings); root >= 0 {
		bdm := input.BlockDeviceMappings[root]
		if bdm.DeviceName != nil {
			p.deviceName = *bdm.DeviceName
		}
		if bdm.Ebs != nil {
			if bdm.Ebs.VolumeSize != nil {
				p.size = int(*bdm.Ebs.VolumeSize) * 1024 * 1024 * 1024
			}
			if bdm.Ebs.VolumeType != nil {
				p.volumeType = *bdm.Ebs.VolumeType
			}
			if bdm.Ebs.Iops != nil {
				p.iops = int(*bdm.Ebs.Iops)
			}
			if bdm.Ebs.DeleteOnTermination != nil {
				p.deleteOnTermination = *bdm.Ebs.DeleteOnTermination
			}
		}
	}

	if strings.HasPrefix(*input.ImageId, "ami-") {
		p.imageId = awsidentifiers.GenerateResourceID("vol")
		p.snapshotId = *input.ImageId
	} else {
		p.imageId = *input.ImageId
	}

	return p
}

var _ InstanceService = (*InstanceServiceImpl)(nil)

// InstanceServiceImpl handles daemon-side EC2 instance operations.
type InstanceServiceImpl struct {
	config            *config.Config
	instanceTypes     map[string]*ec2.InstanceTypeInfo
	natsConn          *nats.Conn
	objectStore       objectstore.ObjectStore
	vmMgr             *vm.Manager
	resourceMgr       InstanceTypeAllocator
	stoppedStore      StoppedInstanceStore
	volumeDeleter     VolumeDeleter
	volumeCreator     VolumeCreator
	eniDeleter        ENIDeleter
	ipReleaser        PublicIPReleaser
	tagWriter         InstanceTagWriter
	uefiStores        UEFIStoreMarker
	gpuClaimer        GPUClaimer
	amiLoader         AMIMetaLoader
	ebsProvider       ebsprovider.EBSProvider
	unsealedChecker   ebsprovider.UnsealedWritesChecker
	stopIntent        StopIntentRecorder
	nodeID            string
	metadata          *ebsmetadata.Store
	keyValidator      KeyPairValidator
	eniCreator        ENICreator
	ipAllocator       PublicIPAllocator
	dnsBaseDomain     string
	dnsInternalDomain string

	// launchSlots bounds the launches running at once on this node.
	launchSlots chan struct{}
	// gpuClaimMu keeps GPU claims serial, so two multi-GPU claims cannot interleave.
	gpuClaimMu sync.Mutex
}

// maxConcurrentLaunches is the most instance launches one node runs at once.
const maxConcurrentLaunches = 4

// SetEBSProvider injects the provider boundary used for instance-created
// volumes. Once set, root volumes are allocated through it instead of a
// control-plane storage engine.
func (s *InstanceServiceImpl) SetEBSProvider(provider ebsprovider.EBSProvider) {
	s.ebsProvider = provider
}

// SetUnsealedWritesChecker injects the check a capacity refusal makes before
// letting a start fall back to another node, and the name this node is known by
// to that check.
func (s *InstanceServiceImpl) SetUnsealedWritesChecker(checker ebsprovider.UnsealedWritesChecker, nodeID string) {
	s.unsealedChecker = checker
	s.nodeID = nodeID
}

// StopIntentRecorder durably records a customer's stop of an instance whose
// guest a volume fence stopped, on that instance's own record, so no automatic
// restart undoes it.
type StopIntentRecorder interface {
	RecordStopIntent(ctx context.Context, instanceID string) error
}

// SetStopIntentRecorder injects the store a stop of a fenced instance is
// recorded in before it is acknowledged.
func (s *InstanceServiceImpl) SetStopIntentRecorder(r StopIntentRecorder) {
	s.stopIntent = r
}

// SetVolumeCreator injects the volume service a launch uses for the volumes it
// names beyond the root device.
func (s *InstanceServiceImpl) SetVolumeCreator(vc VolumeCreator) {
	s.volumeCreator = vc
}

// EBSProvider returns the injected provider boundary, or nil on the legacy
// embedded-engine path. Primarily for composition-root tests to observe wiring.
func (s *InstanceServiceImpl) EBSProvider() ebsprovider.EBSProvider {
	return s.ebsProvider
}

// NewInstanceServiceImpl creates a new instance service implementation for daemon use.
func NewInstanceServiceImpl(
	cfg *config.Config,
	instanceTypes map[string]*ec2.InstanceTypeInfo,
	nc *nats.Conn,
	store objectstore.ObjectStore,
	vmMgr *vm.Manager,
	resourceMgr InstanceTypeAllocator,
	stoppedStore StoppedInstanceStore,
) *InstanceServiceImpl {
	// cfg is nil-tolerated by the DNS resolvers below, so keep the metadata
	// store's bucket lookup equally tolerant.
	bucket := ""
	if cfg != nil {
		bucket = cfg.Predastore.Bucket
	}
	return &InstanceServiceImpl{
		config:            cfg,
		instanceTypes:     instanceTypes,
		natsConn:          nc,
		objectStore:       store,
		vmMgr:             vmMgr,
		resourceMgr:       resourceMgr,
		stoppedStore:      stoppedStore,
		metadata:          ebsmetadata.NewStore(store, bucket),
		dnsBaseDomain:     dns.ResolveBaseDomain(cfg),
		dnsInternalDomain: dns.ResolveInternalDomain(cfg),
		launchSlots:       make(chan struct{}, maxConcurrentLaunches),
	}
}

// SetTerminationDeps wires the dependencies required by the terminate paths.
// Kept separate from the main constructor so handlers needing only read or
// modify paths can construct a service without dragging the VPC/volume stack in.
func (s *InstanceServiceImpl) SetTerminationDeps(vd VolumeDeleter, ed ENIDeleter, pr PublicIPReleaser, tw InstanceTagWriter) {
	s.volumeDeleter = vd
	s.eniDeleter = ed
	s.ipReleaser = pr
	s.tagWriter = tw
}

// SetUEFIStores wires the store records a stopped instance's terminate marks
// for deletion. nil leaves terminate recording no UEFI store obligation.
func (s *InstanceServiceImpl) SetUEFIStores(m UEFIStoreMarker) {
	s.uefiStores = m
}

// SetGPUClaimer wires the GPU passthrough claim/release dependency used by
// StartStoppedInstance. nil disables GPU passthrough for the service.
func (s *InstanceServiceImpl) SetGPUClaimer(g GPUClaimer) {
	s.gpuClaimer = g
}

// SetRunInstancesDeps wires the AMI/key/VPC/IPAM dependencies required by
// RunInstances. Kept separate from the constructor so handlers needing only
// read paths can build the service without dragging the full stack in.
func (s *InstanceServiceImpl) SetRunInstancesDeps(ami AMIMetaLoader, key KeyPairValidator, eni ENICreator, ipam PublicIPAllocator) {
	s.amiLoader = ami
	s.keyValidator = key
	s.eniCreator = eni
	s.ipAllocator = ipam
}

// RunInstance creates a single EC2 instance (called per-instance by daemon)
// Returns the VM struct and EC2 instance metadata.
func (s *InstanceServiceImpl) RunInstance(input *ec2.RunInstancesInput) (*vm.VM, *ec2.Instance, error) {
	// Validate instance type exists
	_, exists := s.instanceTypes[*input.InstanceType]
	if !exists {
		return nil, nil, errors.New(awserrors.ErrorInvalidInstanceType)
	}

	instanceId := awsidentifiers.GenerateResourceID("i")

	// Create new instance structure
	instance := &vm.VM{
		ID:           instanceId,
		Status:       vm.StateProvisioning,
		InstanceType: *input.InstanceType,
		FirstLaunch:  true,
	}

	// Create EC2 instance metadata
	ec2Instance := &ec2.Instance{
		State: &ec2.InstanceState{},
	}
	ec2Instance.SetInstanceId(instance.ID)
	ec2Instance.SetInstanceType(*input.InstanceType)
	if input.ImageId != nil {
		ec2Instance.SetImageId(*input.ImageId)
	}
	if input.KeyName != nil {
		ec2Instance.SetKeyName(*input.KeyName)
	}
	ec2Instance.SetLaunchTime(time.Now())
	ec2Instance.State.SetCode(0)
	ec2Instance.State.SetName("pending")

	// Project the instance type's architecture onto the customer instance so it
	// flows to DescribeInstances and the IMDS identity document for free.
	if arch := instanceArchitecture(s.instanceTypes[*input.InstanceType]); arch != "" {
		ec2Instance.SetArchitecture(arch)
	}

	// Every image this platform serves boots from an EBS root at the same
	// device, and DescribeImages already reports both. DescribeInstances left
	// them null, so a caller comparing the two read a disagreement.
	ec2Instance.SetRootDeviceName(ebsmetadata.RootDeviceName)
	ec2Instance.SetRootDeviceType(ec2.DeviceTypeEbs)
	ec2Instance.SetEnaSupport(instanceEnaSupport)

	// Stamp the metadata-options block so DescribeInstances reports the posture;
	// the hop limit and the IMDSv1 opt-in are request-driven.
	var hopLimit *int64
	var httpTokens string
	if input.MetadataOptions != nil {
		hopLimit = input.MetadataOptions.HttpPutResponseHopLimit
		httpTokens = aws.StringValue(input.MetadataOptions.HttpTokens)
	}
	ec2Instance.MetadataOptions = buildMetadataOptions(hopLimit, httpTokens)

	// IAM instance profile attached at launch: gateway has already resolved
	// the reference to a canonical ARN and enforced iam:PassRole; here we
	// just persist it on the VM and generate the association ID. Id is left
	// for the gateway to enrich on DescribeInstances since daemons have no
	// IAM service access.
	if input.IamInstanceProfile != nil {
		arn := aws.StringValue(input.IamInstanceProfile.Arn)
		if arn != "" {
			instance.IamInstanceProfileArn = arn
			instance.IamInstanceProfileAssociationId = awsidentifiers.GenerateResourceID("iip-assoc")
			ec2Instance.IamInstanceProfile = &ec2.IamInstanceProfile{
				Arn: aws.String(arn),
			}
		}
	}

	// Apply instance-scoped tags from TagSpecifications so DescribeInstances
	// returns them and tag filters match. Node groups discover their workers by
	// the spinifex:eks-cluster tag; scale-up convergence depends on it.
	ec2Instance.Tags = instanceTagsFromSpec(input.TagSpecifications)

	// Store EC2 API metadata in VM for DescribeInstances compatibility
	instance.RunInstancesInput = input
	instance.Instance = ec2Instance

	return instance, ec2Instance, nil
}

// instanceTagsFromSpec extracts the instance-scoped tags from a RunInstances
// TagSpecifications list. Only ResourceType "instance" applies to the launched
// instance; the volume specs go to the root volume's metadata.
func instanceTagsFromSpec(specs []*ec2.TagSpecification) []*ec2.Tag {
	var tags []*ec2.Tag
	for _, spec := range specs {
		if spec == nil || aws.StringValue(spec.ResourceType) != "instance" {
			continue
		}
		for _, t := range spec.Tags {
			if t == nil || t.Key == nil {
				continue
			}
			tags = append(tags, &ec2.Tag{Key: t.Key, Value: t.Value})
		}
	}
	return tags
}

// volumeTagsFromSpec extracts the volume-scoped tags from a RunInstances
// TagSpecifications list, in the shape ebsmetadata records them. Only the root
// volume exists at launch, so they all land on it.
func volumeTagsFromSpec(specs []*ec2.TagSpecification) map[string]string {
	var tags map[string]string
	for _, spec := range specs {
		if spec == nil || aws.StringValue(spec.ResourceType) != ec2.ResourceTypeVolume {
			continue
		}
		for _, t := range spec.Tags {
			if t == nil || aws.StringValue(t.Key) == "" {
				continue
			}
			if tags == nil {
				tags = make(map[string]string, len(spec.Tags))
			}
			tags[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
		}
	}
	return tags
}

// ApplyInstanceTagMutation applies a set or remove tag mutation to a tag list,
// mirroring the central tag store's merge, value-match delete, and clear-all
// semantics, and returns the resulting list sorted by key.
func ApplyInstanceTagMutation(existing []*ec2.Tag, data *ec2v1.InstanceTagsData, remove bool) []*ec2.Tag {
	tags := make(map[string]string, len(existing))
	for _, t := range existing {
		if t == nil || t.Key == nil {
			continue
		}
		tags[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
	}

	switch {
	case remove && data == nil:
		tagmirror.ApplyTagRemovals(tags, nil, nil)
	case remove:
		tagmirror.ApplyTagRemovals(tags, data.TagKeys, data.Tags)
	case data != nil:
		maps.Copy(tags, data.Tags)
	}

	out := make([]*ec2.Tag, 0, len(tags))
	for key, value := range tags {
		out = append(out, &ec2.Tag{Key: aws.String(key), Value: aws.String(value)})
	}
	sort.Slice(out, func(i, j int) bool { return aws.StringValue(out[i].Key) < aws.StringValue(out[j].Key) })
	return out
}

// TagsToMap converts a record tag list to the central tag store's map form,
// skipping nil entries and nil keys.
func TagsToMap(tags []*ec2.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		if t == nil || t.Key == nil {
			continue
		}
		out[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
	}
	return out
}

// WriteInstanceTags applies the tag mutation to the instance record (the source
// of truth) and writes the resulting full tag set to the central tag store, so
// both stores move together. Callers own record persistence and must not hold
// the vm.Manager lock, since the central write is an S3 round-trip.
func WriteInstanceTags(ctx context.Context, instance *vm.VM, data *ec2v1.InstanceTagsData, remove bool, central InstanceTagWriter, accountID string) error {
	if instance == nil || instance.Instance == nil || central == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	instance.Instance.Tags = ApplyInstanceTagMutation(instance.Instance.Tags, data, remove)
	return central.PutResourceTags(ctx, accountID, instance.ID, TagsToMap(instance.Instance.Tags))
}

// TagStoppedInstance applies a create-tags/delete-tags mutation to a stopped
// instance's shared KV record and the central tag store together. A missing or
// cross-account record returns InvalidID.NotFound and writes nothing.
func (s *InstanceServiceImpl) TagStoppedInstance(ctx context.Context, instanceID string, data *ec2v1.InstanceTagsData, remove bool, central InstanceTagWriter, accountID string) error {
	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "TagStoppedInstance: stopped store not available")
		return errors.New(awserrors.ErrorServerInternal)
	}

	instance, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil {
		slog.ErrorContext(ctx, "TagStoppedInstance: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil {
		return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "TagStoppedInstance: instance not visible",
			"instanceId", instanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if instance.Instance == nil {
		slog.ErrorContext(ctx, "TagStoppedInstance: instance.Instance is nil, data integrity issue", "instanceId", instanceID)
		return errors.New(awserrors.ErrorServerInternal)
	}

	if err := WriteInstanceTags(ctx, instance, data, remove, central, accountID); err != nil {
		slog.ErrorContext(ctx, "TagStoppedInstance: central tag store write failed", "instanceId", instanceID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}

	// CAS the tag mutation into the shared KV record instead of a wholesale
	// WriteStoppedInstance: createIfAbsent=false means a claim that deletes
	// the record between the Load above and this write fails cleanly with
	// kvstore.ErrNotFound rather than resurrecting a stale stopped entry.
	newTags := instance.Instance.Tags
	if _, err := s.stoppedStore.UpdateStoppedInstance(instanceID, func(v *vm.VM) {
		if v.Instance != nil {
			v.Instance.Tags = newTags
		}
	}); err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			slog.WarnContext(ctx, "TagStoppedInstance: instance claimed concurrently, not resurrecting", "instanceId", instanceID)
			return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
		}
		slog.ErrorContext(ctx, "TagStoppedInstance: failed to write stopped instance", "instanceId", instanceID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// SetStoppedInstanceMonitoring applies a monitoring-tier change to a stopped
// instance's shared KV record. Nothing polls a stopped instance, so there is
// no discovery file to rewrite: the next start stamps one from this flag.
func (s *InstanceServiceImpl) SetStoppedInstanceMonitoring(ctx context.Context, instanceID string, enabled bool, accountID string) error {
	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "SetStoppedInstanceMonitoring: stopped store not available")
		return errors.New(awserrors.ErrorServerInternal)
	}

	instance, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil {
		slog.ErrorContext(ctx, "SetStoppedInstanceMonitoring: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil {
		return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "SetStoppedInstanceMonitoring: instance not visible",
			"instanceId", instanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	// CAS with createIfAbsent=false so a start-claim that deletes the record
	// between the Load above and this write fails cleanly rather than
	// resurrecting a stale stopped entry.
	if _, err := s.stoppedStore.UpdateStoppedInstance(instanceID, func(v *vm.VM) {
		if v.RunInstancesInput == nil {
			return
		}
		if v.RunInstancesInput.Monitoring == nil {
			v.RunInstancesInput.Monitoring = &ec2.RunInstancesMonitoringEnabled{}
		}
		v.RunInstancesInput.Monitoring.Enabled = aws.Bool(enabled)
	}); err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			slog.WarnContext(ctx, "SetStoppedInstanceMonitoring: instance claimed concurrently, not resurrecting", "instanceId", instanceID)
			return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
		}
		slog.ErrorContext(ctx, "SetStoppedInstanceMonitoring: failed to write stopped instance", "instanceId", instanceID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	slog.InfoContext(ctx, "SetStoppedInstanceMonitoring: tier applied", "instanceId", instanceID, "enabled", enabled)
	return nil
}

// deleteCentralInstanceTags removes a terminated instance's central tag store
// entry so describe-tags stops reporting it, while the terminated record keeps
// its tags until TTL. Best-effort: the terminate already succeeded, so a
// failed delete is logged rather than surfaced.
func (s *InstanceServiceImpl) deleteCentralInstanceTags(ctx context.Context, instanceID, ownerAccountID string) {
	if s.tagWriter == nil || ownerAccountID == "" {
		return
	}
	if err := s.tagWriter.DeleteAllTags(ctx, ownerAccountID, instanceID); err != nil {
		slog.ErrorContext(ctx, "deleteCentralInstanceTags: central tag store delete failed",
			"instanceId", instanceID, "err", err)
	}
}

// PrepareRunInstances validates input, allocates capacity, creates VM metadata,
// auto-creates the primary ENI, and auto-assigns a public IP when needed.
// Does NOT touch vmMgr or NATS — callers insert VMs then call LaunchRunInstances.
//
// A non-empty reservationID makes this a targeted launch into an On-Demand
// Capacity Reservation: capacity is consumed from that reservation (net-zero
// swap), the count is capped at the reservation's free slots (never spilling
// onto general capacity), and every rollback site returns slots to the
// reservation rather than the general pool.
func (s *InstanceServiceImpl) PrepareRunInstances(ctx context.Context, input *ec2.RunInstancesInput, accountID, reservationID string) (*ec2.Reservation, []*vm.VM, *ec2.InstanceTypeInfo, error) {
	if accountID == "" {
		return nil, nil, nil, errors.New(awserrors.ErrorServerInternal)
	}
	if input == nil || input.InstanceType == nil {
		return nil, nil, nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// Reject a metadata-options downgrade before allocating capacity: http-tokens=
	// optional and other weakenings return UnsupportedOperation under IMDSv2
	// enforcement. RunInstance seeds the hop limit onto the per-instance block.
	if opts := input.MetadataOptions; opts != nil {
		if err := validateMetadataOptions(
			aws.StringValue(opts.HttpTokens),
			aws.StringValue(opts.HttpEndpoint),
			aws.StringValue(opts.HttpProtocolIpv6),
			aws.StringValue(opts.InstanceMetadataTags),
			opts.HttpPutResponseHopLimit,
		); err != nil {
			return nil, nil, nil, err
		}
	}

	instanceType, exists := s.instanceTypes[*input.InstanceType]
	if !exists {
		slog.ErrorContext(ctx, "PrepareRunInstances: invalid instance type", "InstanceType", *input.InstanceType)
		return nil, nil, nil, errors.New(awserrors.ErrorInvalidInstanceType)
	}

	if input.ImageId == nil || *input.ImageId == "" {
		slog.ErrorContext(ctx, "PrepareRunInstances: missing ImageId")
		return nil, nil, nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if s.amiLoader == nil {
		slog.ErrorContext(ctx, "PrepareRunInstances: AMI loader not initialized")
		return nil, nil, nil, errors.New(awserrors.ErrorServerInternal)
	}
	amiMeta, err := s.amiLoader.GetAMIConfig(ctx, *input.ImageId)
	if err != nil {
		return nil, nil, nil, amiLookupError(ctx, *input.ImageId, err)
	}
	// Caller must own the AMI or the owner alias must be non-account-ID (e.g. "self", "spinifex", "").
	amiOwner := amiMeta.ImageOwnerAlias
	if amiOwner != "" && amiOwner != accountID && awsidentifiers.IsAccountID(amiOwner) {
		slog.WarnContext(ctx, "PrepareRunInstances: AMI not owned by caller", "imageId", *input.ImageId, "amiOwner", amiOwner, "accountID", accountID)
		return nil, nil, nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}
	// A CreateImage AMI is pending until its snapshot completes, and failed if
	// it errors; neither has a root volume to clone.
	if !amiMeta.Available() {
		slog.WarnContext(ctx, "PrepareRunInstances: AMI is not available", "imageId", *input.ImageId, "state", amiMeta.State)
		return nil, nil, nil, amiMeta.UnavailableError(*input.ImageId)
	}
	if err := checkImageArchitecture(instanceType, amiMeta.Architecture); err != nil {
		slog.WarnContext(ctx, "PrepareRunInstances: AMI architecture does not match instance type", "imageId", *input.ImageId, "InstanceType", *input.InstanceType, "amiArchitecture", amiMeta.Architecture)
		return nil, nil, nil, err
	}

	if input.KeyName != nil && *input.KeyName != "" {
		if s.keyValidator == nil {
			slog.ErrorContext(ctx, "PrepareRunInstances: key validator not initialized")
			return nil, nil, nil, errors.New(awserrors.ErrorServerInternal)
		}
		if err := s.keyValidator.ValidateKeyPairExists(ctx, accountID, *input.KeyName); err != nil {
			// Only a key the store answered for is absent. Reporting an unreadable
			// store as a missing key sends the caller after a key that exists.
			if err.Error() != awserrors.ErrorInvalidKeyPairNotFound {
				slog.ErrorContext(ctx, "PrepareRunInstances: key pair unreadable", "keyName", *input.KeyName, "err", err)
				return nil, nil, nil, errors.New(awserrors.ErrorServerInternal)
			}
			slog.ErrorContext(ctx, "PrepareRunInstances: key pair not found", "keyName", *input.KeyName, "err", err)
			return nil, nil, nil, errors.New(awserrors.ErrorInvalidKeyPairNotFound)
		}
	}

	minCount := int(*input.MinCount)
	maxCount := int(*input.MaxCount)

	var allocatableCount int
	if reservationID == "" {
		allocatableCount = s.resourceMgr.CanAllocate(instanceType, maxCount)
	} else {
		// Targeted launch: confined to the reservation. Cap at its free slots so
		// the overflow never spills onto the node's general capacity.
		allocatableCount = min(s.resourceMgr.ReservationAvailable(reservationID, accountID, instanceType), maxCount)
	}
	if allocatableCount < minCount {
		errCode := awserrors.ErrorInsufficientInstanceCapacity
		if reservationID != "" {
			errCode = awserrors.ErrorReservationCapacityExceeded
		}
		slog.ErrorContext(ctx, "PrepareRunInstances: insufficient capacity", "requested", minCount, "available", allocatableCount, "InstanceType", *input.InstanceType, "reservationId", reservationID)
		return nil, nil, nil, errors.New(errCode)
	}

	launchCount := allocatableCount
	slog.InfoContext(ctx, "PrepareRunInstances: count determined", "min", minCount, "max", maxCount, "launching", launchCount)

	// Each Allocate is atomic; under contention we may get fewer than
	// allocatableCount — the < minCount branch below rolls back.
	var allocatedCount int
	var lastAllocErr error
	for i := 0; i < launchCount; i++ {
		var allocErr error
		if reservationID == "" {
			allocErr = s.resourceMgr.Allocate(instanceType)
		} else {
			allocErr = s.resourceMgr.AllocateFromReservation(reservationID, accountID, instanceType)
		}
		if allocErr != nil {
			slog.ErrorContext(ctx, "PrepareRunInstances: allocate failed mid-allocation", "allocated", allocatedCount, "err", allocErr)
			lastAllocErr = allocErr
			break
		}
		allocatedCount++
	}
	if allocatedCount < minCount {
		for i := 0; i < allocatedCount; i++ {
			if reservationID == "" {
				s.resourceMgr.Deallocate(instanceType)
			} else {
				s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
			}
		}
		errCode := awserrors.ErrorInsufficientInstanceCapacity
		// A reservation with free slots can still meet a node that has no room for the
		// volume: that is the node's capacity, not the reservation's.
		if reservationID != "" && (lastAllocErr == nil || lastAllocErr.Error() != awserrors.ErrorInsufficientInstanceCapacity) {
			errCode = awserrors.ErrorReservationCapacityExceeded
		}
		slog.ErrorContext(ctx, "PrepareRunInstances: insufficient capacity after allocation", "allocated", allocatedCount, "minCount", minCount)
		return nil, nil, nil, errors.New(errCode)
	}
	launchCount = allocatedCount

	var instances []*vm.VM
	var lastRunErr error
	// Whether this call created the instance's ENI, keyed by instance ID. An
	// abandoned batch deletes the ones it made and only detaches the rest.
	autoCreatedENI := make(map[string]bool)

	for i := 0; i < launchCount; i++ {
		instance, ec2Instance, err := s.RunInstance(input)
		if err != nil {
			slog.ErrorContext(ctx, "PrepareRunInstances: RunInstance failed", "index", i, "err", err)
			lastRunErr = err
			if reservationID == "" {
				s.resourceMgr.Deallocate(instanceType)
			} else {
				s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
			}
			continue
		}
		s.resourceMgr.BindExport(instance.ID)
		instance.BootMode = amiMeta.BootMode

		// Stamped at launch so DescribeInstances keeps reporting the AMI's platform
		// even if the image is later deregistered.
		ec2Instance.Platform = ec2platform.PlatformFromDetails(amiMeta.PlatformDetails)
		if amiMeta.PlatformDetails != "" {
			ec2Instance.PlatformDetails = aws.String(amiMeta.PlatformDetails)
		}
		if op := ec2platform.UsageOperationFromDetails(amiMeta.PlatformDetails); op != nil {
			ec2Instance.UsageOperation = op
			ec2Instance.UsageOperationUpdateTime = ec2Instance.LaunchTime
		}

		// RunInstance has no image in hand, so the platform-derived IMDS default
		// lands here, where the AMI is resolved.
		var requestedTokens string
		if input.MetadataOptions != nil {
			requestedTokens = aws.StringValue(input.MetadataOptions.HttpTokens)
		}
		applyPlatformTokenDefault(ec2Instance, requestedTokens, ec2Instance.Platform)

		// Terraform may pass subnet/SG/private IP via NetworkInterfaces[0]; lift to
		// top-level, mirroring AWS's flattening of the primary interface spec.
		if len(input.NetworkInterfaces) > 0 && input.NetworkInterfaces[0] != nil {
			nic := input.NetworkInterfaces[0]
			if (input.SubnetId == nil || *input.SubnetId == "") && nic.SubnetId != nil && *nic.SubnetId != "" {
				input.SubnetId = nic.SubnetId
			}
			if len(input.SecurityGroupIds) == 0 && len(nic.Groups) > 0 {
				input.SecurityGroupIds = nic.Groups
			}
			if input.PrivateIpAddress == nil || *input.PrivateIpAddress == "" {
				if nic.PrivateIpAddress != nil && *nic.PrivateIpAddress != "" {
					input.PrivateIpAddress = nic.PrivateIpAddress
				} else {
					for _, spec := range nic.PrivateIpAddresses {
						if spec != nil && aws.BoolValue(spec.Primary) &&
							spec.PrivateIpAddress != nil && *spec.PrivateIpAddress != "" {
							input.PrivateIpAddress = spec.PrivateIpAddress
							break
						}
					}
				}
			}
		}

		// Pre-created ENI: attach the existing ENI instead of auto-creating one
		// (AWS parity; used by EKS launcher to pre-create the ENI in customer VPC).
		preExistingENIID := ""
		if len(input.NetworkInterfaces) > 0 && input.NetworkInterfaces[0] != nil {
			preExistingENIID = aws.StringValue(input.NetworkInterfaces[0].NetworkInterfaceId)
		}
		if preExistingENIID != "" {
			if s.eniCreator == nil {
				slog.ErrorContext(ctx, "PrepareRunInstances: pre-created ENI specified but ENI service unavailable",
					"instanceId", instance.ID, "eniId", preExistingENIID)
				lastRunErr = errors.New(awserrors.ErrorServerInternal)
				if reservationID == "" {
					s.resourceMgr.Deallocate(instanceType)
				} else {
					s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
				}
				continue
			}
			if err := s.attachPreCreatedENI(ctx, accountID, preExistingENIID, instance, ec2Instance); err != nil {
				slog.ErrorContext(ctx, "PrepareRunInstances: pre-created ENI attach failed",
					"instanceId", instance.ID, "eniId", preExistingENIID, "err", err)
				lastRunErr = err
				if reservationID == "" {
					s.resourceMgr.Deallocate(instanceType)
				} else {
					s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
				}
				continue
			}
			ec2Instance.SetAmiLaunchIndex(int64(len(instances)))
			instances = append(instances, instance)
			continue
		}

		if (input.SubnetId == nil || *input.SubnetId == "") && s.eniCreator != nil {
			defaultSubnet, dsErr := s.eniCreator.GetDefaultSubnet(ctx, accountID)
			if dsErr == nil && defaultSubnet != nil {
				input.SubnetId = aws.String(defaultSubnet.SubnetID)
				slog.InfoContext(ctx, "PrepareRunInstances: resolved default subnet", "instanceId", instance.ID, "subnetId", defaultSubnet.SubnetID)
			}
		}

		if input.SubnetId != nil && *input.SubnetId != "" && s.eniCreator != nil {
			eniOut, eniErr := s.eniCreator.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{
				SubnetId:         input.SubnetId,
				Description:      aws.String(ec2vpc.AutoENIDescriptionPrefix + instance.ID),
				Groups:           input.SecurityGroupIds,
				PrivateIpAddress: input.PrivateIpAddress,
			}, accountID)
			if eniErr != nil {
				slog.ErrorContext(ctx, "PrepareRunInstances: auto-create ENI failed", "instanceId", instance.ID, "subnetId", *input.SubnetId, "err", eniErr)
				lastRunErr = eniErr
				if reservationID == "" {
					s.resourceMgr.Deallocate(instanceType)
				} else {
					s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
				}
				continue
			}

			eni := eniOut.NetworkInterface
			instance.ENIId = *eni.NetworkInterfaceId
			instance.ENIMac = *eni.MacAddress
			autoCreatedENI[instance.ID] = true

			attachmentID, attachErr := s.eniCreator.AttachENI(ctx, accountID, instance.ENIId, instance.ID, 0)
			if attachErr != nil {
				// Without the attachment RegisterTargets silently drops the target;
				// aborting prevents a leak of the auto-assigned EIP.
				slog.ErrorContext(ctx, "PrepareRunInstances: AttachENI failed — aborting launch",
					"eniId", instance.ENIId, "instanceId", instance.ID, "err", attachErr)
				s.detachAndDeleteENI(ctx, accountID, instance.ID, instance.ENIId, true)
				lastRunErr = attachErr
				if reservationID == "" {
					s.resourceMgr.Deallocate(instanceType)
				} else {
					s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
				}
				continue
			}
			ec2Instance.SetPrivateIpAddress(*eni.PrivateIpAddress)
			ec2Instance.SetSubnetId(*input.SubnetId)
			ec2Instance.SetVpcId(*eni.VpcId)
			ec2Instance.SecurityGroups = eni.Groups
			primaryNIC := &ec2.InstanceNetworkInterface{
				NetworkInterfaceId: eni.NetworkInterfaceId,
				PrivateIpAddress:   eni.PrivateIpAddress,
				MacAddress:         eni.MacAddress,
				SubnetId:           input.SubnetId,
				VpcId:              eni.VpcId,
				Status:             aws.String("in-use"),
				Groups:             eni.Groups,
				Attachment: &ec2.InstanceNetworkInterfaceAttachment{
					AttachmentId:        aws.String(attachmentID),
					AttachTime:          ec2Instance.LaunchTime,
					DeleteOnTermination: aws.Bool(true),
					DeviceIndex:         aws.Int64(0),
					Status:              aws.String("attached"),
				},
			}
			projectInterfaceFields(primaryNIC, accountID)
			ec2Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{primaryNIC}

			slog.InfoContext(ctx, "PrepareRunInstances: auto-created ENI for VPC instance",
				"instanceId", instance.ID,
				"eniId", instance.ENIId,
				"privateIp", *eni.PrivateIpAddress,
				"mac", instance.ENIMac,
			)

			subnet, subErr := s.eniCreator.GetSubnet(ctx, accountID, *input.SubnetId)
			wantPublic := subErr == nil && subnet != nil && subnet.MapPublicIpOnLaunch
			if len(input.NetworkInterfaces) > 0 && input.NetworkInterfaces[0] != nil && input.NetworkInterfaces[0].AssociatePublicIpAddress != nil {
				wantPublic = *input.NetworkInterfaces[0].AssociatePublicIpAddress
			}
			if wantPublic {
				publicIP, poolName, allocErr := s.allocatePublicIP(ctx, *eni.NetworkInterfaceId, instance.ID)
				if allocErr != nil {
					// Fail rather than boot an unreachable instance.
					slog.ErrorContext(ctx, "PrepareRunInstances: public IP allocation failed — aborting launch",
						"instanceId", instance.ID, "eniId", *eni.NetworkInterfaceId, "err", allocErr)
					s.detachAndDeleteENI(ctx, accountID, instance.ID, *eni.NetworkInterfaceId, true)
					// Carry the allocator's own error rather than a flat
					// capacity code: the gateway resolves the AWS code out
					// of the wrap chain, so a genuinely exhausted pool still
					// surfaces InsufficientAddressCapacity while an upstream
					// DHCP or IPAM fault reports as itself instead of
					// wearing a capacity code it did not earn.
					lastRunErr = fmt.Errorf("allocate public IP for %s: %w", instance.ID, allocErr)
					if reservationID == "" {
						s.resourceMgr.Deallocate(instanceType)
					} else {
						s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
					}
					continue
				}
				if updateErr := s.eniCreator.UpdateENIPublicIP(ctx, accountID, *eni.NetworkInterfaceId, publicIP, poolName); updateErr != nil {
					slog.WarnContext(ctx, "PrepareRunInstances: failed to update ENI with public IP", "eniId", *eni.NetworkInterfaceId, "err", updateErr)
				}
				portName := topology.Port(*eni.NetworkInterfaceId)
				if natErr := projection.New(s.natsConn).AddNAT(*eni.VpcId, publicIP, *eni.PrivateIpAddress, portName, *eni.MacAddress); natErr != nil {
					slog.ErrorContext(ctx, "PrepareRunInstances: vpc.add-nat failed — rolling back public IP to avoid surfacing an unreachable address",
						"instanceId", instance.ID, "publicIp", publicIP, "pool", poolName, "err", natErr)
					// Neutralise before releasing in case timeout committed the rule.
					projection.New(s.natsConn).RemoveNAT(*eni.VpcId, publicIP, *eni.PrivateIpAddress, portName, *eni.MacAddress)
					s.rollbackAutoAssignedPublicIP(ctx, accountID, instance.ID, *eni.NetworkInterfaceId, publicIP, poolName)
					lastRunErr = natErr
					if reservationID == "" {
						s.resourceMgr.Deallocate(instanceType)
					} else {
						s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
					}
					continue
				}
				ec2Instance.PublicIpAddress = aws.String(publicIP)
				instance.PublicIP = publicIP
				instance.PublicIPPool = poolName
				slog.InfoContext(ctx, "PrepareRunInstances: auto-assigned public IP",
					"instanceId", instance.ID,
					"publicIp", publicIP,
					"privateIp", *eni.PrivateIpAddress,
					"pool", poolName,
				)
			}
		}

		ec2Instance.SetAmiLaunchIndex(int64(len(instances)))
		instances = append(instances, instance)
	}

	if len(instances) < minCount {
		// The instances that succeeded are abandoned here too, so their
		// interfaces and external addresses have to go back with the capacity —
		// an orphaned ENI pins its subnet, VPC and account undeletable.
		for _, instance := range instances {
			s.rollbackPreparedInstance(ctx, accountID, instance, autoCreatedENI[instance.ID])
			if reservationID == "" {
				s.resourceMgr.Deallocate(instanceType)
			} else {
				s.resourceMgr.ReleaseToReservation(reservationID, instanceType)
			}
		}
		errCode := awserrors.ValidErrorCodeFromError(lastRunErr)
		// Log the cause next to the code: collapsing to the code alone is how
		// an upstream DHCP fault came to be recorded fleet-wide as an exhausted
		// address pool, with nothing left in the record to contradict it.
		slog.ErrorContext(ctx, "PrepareRunInstances: failed to create minimum instances",
			"created", len(instances), "minCount", minCount, "code", errCode, "err", lastRunErr)
		return nil, nil, nil, errors.New(errCode)
	}

	reservation := &ec2.Reservation{}
	reservation.SetReservationId(awsidentifiers.GenerateResourceID("r"))
	reservation.SetOwnerId(accountID)
	reservation.Instances = make([]*ec2.Instance, 0, len(instances))

	for _, instance := range instances {
		instance.Reservation = reservation
		instance.AccountID = accountID
		if reservationID != "" {
			instance.CapacityReservationId = reservationID
		}
		if input.Placement != nil && input.Placement.GroupName != nil && *input.Placement.GroupName != "" {
			instance.PlacementGroupName = *input.Placement.GroupName
		}

		// The response goes through the projection DescribeInstances uses, so the
		// two cannot report a different instance. StateReason is response-only:
		// AWS drops it once the instance leaves pending.
		projected, _ := ProjectInstance(instance, InstanceProjection{
			Region:                s.config.Region,
			DNSBaseDomain:         s.dnsBaseDomain,
			DNSInternalDomain:     s.dnsInternalDomain,
			AZ:                    s.config.AZ,
			IncludeRuntimeNetwork: true,
			FallbackStateCode:     0,
			FallbackStateName:     "pending",
		})
		projected.StateReason = &ec2.StateReason{Code: aws.String("pending"), Message: aws.String("pending")}
		reservation.Instances = append(reservation.Instances, projected)
	}

	return reservation, instances, instanceType, nil
}

// attachPreCreatedENI verifies the ENI is available, attaches it as device-0,
// and populates the VM + ec2.Instance. Public-IP auto-assignment is skipped;
// the caller manages that out-of-band.
func (s *InstanceServiceImpl) attachPreCreatedENI(ctx context.Context, accountID, eniID string, instance *vm.VM, ec2Instance *ec2.Instance) error {
	eniInfo, err := s.eniCreator.GetENI(ctx, accountID, eniID)
	if err != nil {
		return err
	}
	if eniInfo == nil {
		return errors.New(awserrors.ErrorInvalidNetworkInterfaceIDNotFound)
	}
	if eniInfo.Status == "in-use" {
		return errors.New(awserrors.ErrorInvalidNetworkInterfaceInUse)
	}
	attachmentID, err := s.eniCreator.AttachENI(ctx, accountID, eniID, instance.ID, 0)
	if err != nil {
		return err
	}

	instance.ENIId = eniID
	instance.ENIMac = eniInfo.MacAddress

	ec2Instance.SetPrivateIpAddress(eniInfo.PrivateIpAddress)
	ec2Instance.SetSubnetId(eniInfo.SubnetID)
	ec2Instance.SetVpcId(eniInfo.VpcID)
	if len(eniInfo.SecurityGroupIDs) > 0 {
		groups := make([]*ec2.GroupIdentifier, 0, len(eniInfo.SecurityGroupIDs))
		for _, id := range eniInfo.SecurityGroupIDs {
			groups = append(groups, &ec2.GroupIdentifier{GroupId: aws.String(id)})
		}
		ec2Instance.SecurityGroups = groups
	}
	primaryNIC := &ec2.InstanceNetworkInterface{
		NetworkInterfaceId: aws.String(eniID),
		PrivateIpAddress:   aws.String(eniInfo.PrivateIpAddress),
		MacAddress:         aws.String(eniInfo.MacAddress),
		SubnetId:           aws.String(eniInfo.SubnetID),
		VpcId:              aws.String(eniInfo.VpcID),
		Status:             aws.String("in-use"),
		Description:        aws.String(eniInfo.Description),
		Attachment: &ec2.InstanceNetworkInterfaceAttachment{
			AttachmentId:        aws.String(attachmentID),
			AttachTime:          ec2Instance.LaunchTime,
			DeleteOnTermination: aws.Bool(eniInfo.DeleteOnTermination),
			DeviceIndex:         aws.Int64(0),
			Status:              aws.String("attached"),
		},
	}
	projectInterfaceFields(primaryNIC, accountID)
	ec2Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{primaryNIC}

	slog.InfoContext(ctx, "PrepareRunInstances: attached pre-created ENI",
		"instanceId", instance.ID,
		"eniId", eniID,
		"privateIp", eniInfo.PrivateIpAddress,
		"mac", eniInfo.MacAddress,
	)
	return nil
}

// LaunchRunInstances runs the heavyweight launch loop for VMs already inserted
// into vmMgr: volume prep, GPU claim, vmMgr.Run. Partial failures are tolerated.
func (s *InstanceServiceImpl) LaunchRunInstances(ctx context.Context, instances []*vm.VM, input *ec2.RunInstancesInput, instanceType *ec2.InstanceTypeInfo) {
	// A user-mode NIC probes its forwarding ports before QEMU binds them, so
	// those batches launch one instance at a time.
	serial := s.config.Daemon.DevNetworking || slices.ContainsFunc(instances, func(v *vm.VM) bool { return v.ENIId == "" })
	var wg sync.WaitGroup
	var successCount atomic.Int32
	for _, instance := range instances {
		launch := func() {
			s.launchSlots <- struct{}{}
			defer func() { <-s.launchSlots }()
			if s.launchOne(ctx, instance, input, instanceType) {
				successCount.Add(1)
			}
		}
		if serial {
			launch()
		} else {
			wg.Go(launch)
		}
	}
	wg.Wait()

	slog.InfoContext(ctx, "LaunchRunInstances: completed", "requested", len(instances), "launched", successCount.Load())
}

// launchOne launches one instance of a batch and reports whether it reached
// running. Fields of the VM record are set under the manager lock, because
// another launch can persist every VM at the same time.
func (s *InstanceServiceImpl) launchOne(ctx context.Context, instance *vm.VM, input *ec2.RunInstancesInput, instanceType *ec2.InstanceTypeInfo) bool {
	// Skip if a concurrent terminate raced with prepare.
	status := s.vmMgr.Status(instance)
	if status != vm.StatePending && status != vm.StateProvisioning {
		slog.InfoContext(ctx, "LaunchRunInstances: instance state changed during provisioning, skipping launch",
			"instanceId", instance.ID, "status", string(status))
		return false
	}

	// Pre-compute dev MAC for per-interface cloud-init netplan (route suppression).
	if s.config.Daemon.DevNetworking && instance.ENIId != "" {
		devMAC := vm.GenerateDevMAC(instance.ID)
		s.vmMgr.Inspect(instance, func(v *vm.VM) { v.DevMAC = devMAC })
	}

	volumeInfos, err := s.GenerateVolumes(ctx, input, instance)
	if err != nil {
		slog.ErrorContext(ctx, "LaunchRunInstances: GenerateVolumes failed", "instanceId", instance.ID, "err", err)
		s.vmMgr.MarkFailed(ctx, instance, "volume_preparation_failed")
		return false
	}

	mappings := make([]*ec2.InstanceBlockDeviceMapping, 0, len(volumeInfos))
	for _, vi := range volumeInfos {
		mapping := &ec2.InstanceBlockDeviceMapping{}
		mapping.SetDeviceName(vi.DeviceName)
		mapping.Ebs = &ec2.EbsInstanceBlockDevice{}
		mapping.Ebs.SetVolumeId(vi.VolumeId)
		mapping.Ebs.SetAttachTime(vi.AttachTime)
		mapping.Ebs.SetDeleteOnTermination(vi.DeleteOnTermination)
		mapping.Ebs.SetStatus("attached")
		mappings = append(mappings, mapping)
	}
	s.vmMgr.Inspect(instance, func(v *vm.VM) { v.Instance.BlockDeviceMappings = mappings })

	if instancetypes.IsGPUType(instanceType) && !s.claimGPUs(ctx, instance, instanceType) {
		s.vmMgr.MarkFailed(ctx, instance, "gpu_claim_failed")
		return false
	}

	if err := s.vmMgr.Run(ctx, instance); err != nil {
		slog.ErrorContext(ctx, "LaunchRunInstances: vmMgr.Run failed", "instanceId", instance.ID, "err", err)
		if len(instance.GPUAttachments) > 0 && s.gpuClaimer != nil {
			if releaseErr := s.gpuClaimer.Release(instance.ID); releaseErr != nil {
				slog.ErrorContext(ctx, "LaunchRunInstances: GPU release failed after launch failure",
					"instanceId", instance.ID, "err", releaseErr)
			}
		}
		s.vmMgr.MarkFailed(ctx, instance, "launch_failed")
		return false
	}

	if s.vmMgr.Status(instance) != vm.StateRunning {
		slog.InfoContext(ctx, "LaunchRunInstances: launch did not reach running state", "instanceId", instance.ID)
		return false
	}
	s.vmMgr.LogGuestDeviceMap(instance)

	slog.InfoContext(ctx, "LaunchRunInstances: launched instance", "instanceId", instance.ID)
	return true
}

// claimGPUs claims the GPUs instanceType needs for instance and reports
// whether it got all of them. The caller marks the instance failed if not.
func (s *InstanceServiceImpl) claimGPUs(ctx context.Context, instance *vm.VM, instanceType *ec2.InstanceTypeInfo) bool {
	s.gpuClaimMu.Lock()
	defer s.gpuClaimMu.Unlock()

	// Admission gates on the daemon's GPU manager, which is a different
	// field wired at a different moment. Booting a GPU type without a
	// claimer would hand the customer a running, GPU-less instance.
	if s.gpuClaimer == nil {
		slog.ErrorContext(ctx, "LaunchRunInstances: GPU type admitted with no GPU claimer wired",
			"instanceId", instance.ID, "instanceType", aws.StringValue(instanceType.InstanceType))
		return false
	}
	profileName := instancetypes.MIGProfileFromType(aws.StringValue(instanceType.InstanceType))
	gpuCount := instancetypes.GPUCountForType(aws.StringValue(instanceType.InstanceType))
	attachments, gpuErr := s.gpuClaimer.Claim(instance.ID, profileName, gpuCount)
	if gpuErr != nil {
		slog.ErrorContext(ctx, "LaunchRunInstances: GPU claim failed", "instanceId", instance.ID, "count", gpuCount, "err", gpuErr)
		return false
	}
	if len(attachments) != gpuCount {
		slog.ErrorContext(ctx, "LaunchRunInstances: GPU claim returned the wrong count",
			"instanceId", instance.ID, "requested", gpuCount, "got", len(attachments))
		if releaseErr := s.gpuClaimer.Release(instance.ID); releaseErr != nil {
			slog.ErrorContext(ctx, "LaunchRunInstances: GPU release after short claim failed",
				"instanceId", instance.ID, "err", releaseErr)
		}
		return false
	}
	s.vmMgr.Inspect(instance, func(v *vm.VM) { v.GPUAttachments = attachments })
	slog.InfoContext(ctx, "LaunchRunInstances: GPUs claimed for instance", "instanceId", instance.ID,
		"count", len(attachments), "attachments", attachments)
	return true
}

// RunInstances is for non-daemon callers (tests). The daemon calls
// PrepareRunInstances + LaunchRunInstances directly to respond before launching.
func (s *InstanceServiceImpl) RunInstances(ctx context.Context, input *ec2.RunInstancesInput, accountID string) (*ec2.Reservation, error) {
	reservation, instances, instanceType, err := s.PrepareRunInstances(ctx, input, accountID, "")
	if err != nil {
		return nil, err
	}
	for _, instance := range instances {
		s.vmMgr.Insert(instance)
	}
	s.LaunchRunInstances(ctx, instances, input, instanceType)
	return reservation, nil
}

// RebootInstance handles an ec2.cmd reboot for a running instance on this node.
func (s *InstanceServiceImpl) RebootInstance(ctx context.Context, instance *vm.VM, command ec2v1.EC2InstanceCommand) error {
	slog.InfoContext(ctx, "RebootInstance: rebooting instance", "id", command.ID)

	if err := s.vmMgr.Reboot(ctx, instance.ID); err != nil {
		switch {
		case errors.Is(err, vm.ErrInstanceNotFound):
			return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
		case errors.Is(err, vm.ErrInvalidTransition):
			slog.ErrorContext(ctx, "RebootInstance: instance not in running state",
				"instanceId", command.ID, "err", err)
			return errors.New(awserrors.ErrorIncorrectInstanceState)
		default:
			slog.ErrorContext(ctx, "RebootInstance: reboot failed", "instanceId", command.ID, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
	}

	slog.InfoContext(ctx, "RebootInstance: rebooted", "instanceId", command.ID)
	return nil
}

// ErrInstanceAlreadyRunning is StartInstance's answer for a running instance,
// which AWS reports as a successful start from running to running.
var ErrInstanceAlreadyRunning = errors.New("instance is already running")

// StartInstance handles an ec2.cmd start for a locally stopped instance.
func (s *InstanceServiceImpl) StartInstance(ctx context.Context, instance *vm.VM, command ec2v1.EC2InstanceCommand) error {
	slog.InfoContext(ctx, "StartInstance: starting instance", "id", command.ID)

	status := s.vmMgr.Status(instance)
	if status == vm.StateRunning {
		return ErrInstanceAlreadyRunning
	}
	// StateError is startable so a crashed instance can be manually recovered.
	if status != vm.StateStopped && status != vm.StateError {
		slog.ErrorContext(ctx, "StartInstance: instance not in a startable state", "instanceId", command.ID, "status", status)
		return errors.New(awserrors.ErrorIncorrectInstanceState)
	}

	// A guest a fence could not show stopped still holds its charge, and uses it.
	needCharge, err := s.vmMgr.StartCharge(instance)
	if err != nil {
		slog.WarnContext(ctx, "StartInstance: refused", "instanceId", command.ID, "err", err)
		return errors.New(awserrors.ErrorIncorrectInstanceState)
	}
	instanceType, ok := s.resourceMgr.InstanceTypes()[instance.InstanceType]
	charged := false
	if ok && needCharge {
		if err := s.resourceMgr.Allocate(instanceType); err != nil {
			slog.ErrorContext(ctx, "StartInstance: failed to allocate resources", "id", command.ID, "err", err)
			return errors.New(awserrors.ErrorInsufficientInstanceCapacity)
		}
		if instancetypes.OpensVolume(instance.InstanceType) {
			s.resourceMgr.BindExport(instance.ID)
		}
		if !s.vmMgr.ChargeTaken(instance) {
			s.resourceMgr.Deallocate(instanceType)
			slog.WarnContext(ctx, "StartInstance: refused, a terminate took the instance", "instanceId", command.ID)
			return errors.New(awserrors.ErrorIncorrectInstanceState)
		}
		charged = true
	}

	// A stop that released the automatic address leaves the instance owed a new
	// one. Before the launch, so an empty pool refuses the start.
	startAddr, err := s.reassignAutoAssignedPublicIP(ctx, instance)
	if err != nil {
		if charged {
			s.vmMgr.ReleaseCharge(instance)
		}
		slog.ErrorContext(ctx, "StartInstance: public IP allocation failed, refusing the start",
			"instanceId", command.ID, "err", err)
		return errors.New(awserrors.ValidErrorCodeFromError(err))
	}

	// Clear the stop intent before launch; a stale DesiredStopped would cause
	// the daemon to skip QEMU reconnect on restart.
	s.vmMgr.UpdateState(instance.ID, func(v *vm.VM) { v.DesiredState = vm.DesiredRunning })

	if err := s.vmMgr.Start(ctx, instance.ID); err != nil {
		s.rollbackStartPublicIP(ctx, instance, startAddr)
		if charged {
			s.vmMgr.ReleaseCharge(instance)
		}
		switch {
		case errors.Is(err, vm.ErrInstanceNotFound):
			slog.WarnContext(ctx, "StartInstance: instance not found in manager",
				"instanceId", command.ID, "err", err)
			return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
		case errors.Is(err, vm.ErrInvalidTransition):
			slog.WarnContext(ctx, "StartInstance: refused", "instanceId", command.ID, "err", err)
			return errors.New(awserrors.ErrorIncorrectInstanceState)
		default:
			// A volume held elsewhere is the caller's 400, not a fault on this node.
			if refusal := volumeHeldElsewhereError(err); refusal != nil {
				slog.WarnContext(ctx, "StartInstance: vmMgr.Start failed", "instanceId", command.ID, "err", err)
				return refusal
			}
			if errors.Is(err, vm.ErrUEFIClaimHeld) {
				slog.WarnContext(ctx, "StartInstance: vmMgr.Start failed", "instanceId", command.ID, "err", err)
				return errInsufficientCapacity
			}
			slog.ErrorContext(ctx, "StartInstance: vmMgr.Start failed", "instanceId", command.ID, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
	}

	s.vmMgr.LogGuestDeviceMap(instance)

	slog.InfoContext(ctx, "StartInstance: started", "instanceId", instance.ID)
	return nil
}

// terminationProtectedError is AWS's refusal to terminate an instance whose
// disableApiTermination attribute is set.
func terminationProtectedError(instanceID string) error {
	return awserrors.Errorf(awserrors.ErrorOperationNotPermitted,
		"The instance '%s' may not be terminated. Modify its 'disableApiTermination' instance attribute and try again.", instanceID)
}

// ErrInstanceAlreadyStopped is StopOrTerminateInstance's answer for a stop of
// an instance the API shows as stopped, which AWS reports as a no-op success.
var ErrInstanceAlreadyStopped = errors.New("instance is already stopped")

// StopOrTerminateInstance handles an ec2.cmd stop or terminate. Validates the
// transition synchronously, then dispatches Stop/Terminate in a goroutine.
func (s *InstanceServiceImpl) StopOrTerminateInstance(ctx context.Context, instance *vm.VM, command ec2v1.EC2InstanceCommand) error {
	isTerminate := command.Attributes.TerminateInstance
	action := "Stopping"
	initialState := vm.StateStopping
	if isTerminate {
		action = "Terminating"
		initialState = vm.StateShuttingDown
	}

	slog.InfoContext(ctx, "StopOrTerminateInstance: "+action, "id", command.ID)

	// Single lock acquisition covers protection check, idempotency, transition
	// validation, and attribute stamp to prevent races with ModifyInstanceAttribute.
	var (
		protected, raced, stateMismatch, alreadyStopped bool
		recordStop, stopAfterRestart                    bool
		currentState                                    vm.InstanceState
	)
	ok := s.vmMgr.UpdateState(instance.ID, func(v *vm.VM) {
		currentState = v.Status
		if isTerminate && v.IsTerminationProtected() {
			protected = true
			return
		}
		if isTerminate && v.Status == vm.StateShuttingDown {
			raced = true
			return
		}
		// A fenced instance shows stopped, and AWS answers a stop of a stopped
		// instance with success. The fence reason stays; the stop is recorded so
		// that no restart in place undoes it.
		if !isTerminate && v.Status == vm.StateError && vm.VolumeFenced(v.Instance) && !v.FenceRelaunching() {
			v.DesiredState = vm.DesiredStopped
			alreadyStopped, recordStop = true, true
			return
		}
		if !isTerminate && v.Status == vm.StateStopped {
			alreadyStopped = true
			return
		}
		// A restart in place of a fenced guest is under way; it stops the guest
		// once its launch returns.
		if !isTerminate && (v.Status == vm.StatePending || v.Status == vm.StateError) && v.FenceRelaunching() {
			v.DesiredState = vm.DesiredStopped
			v.StopAfterRelaunch()
			recordStop, stopAfterRestart = true, true
			return
		}
		if !vm.IsValidTransition(v.Status, initialState) {
			stateMismatch = true
			return
		}
		now := time.Now().UTC()
		if isTerminate {
			v.DeletionTimestamp = &now
		} else {
			v.DesiredState = vm.DesiredStopped
		}
		stampUserInitiatedShutdown(v.Instance, now)
		// Auto-disassociate IAM profile on terminate (AWS parity; stop/start preserves it).
		// Done under the same lock so DescribeInstances never sees a terminated
		// instance advertising a profile.
		if isTerminate && v.IamInstanceProfileArn != "" {
			slog.InfoContext(ctx, "IAM instance profile auto-disassociated",
				"instance_id", v.ID,
				"association_id", v.IamInstanceProfileAssociationId,
				"profile_arn", v.IamInstanceProfileArn,
				"reason", "instance terminated")
			v.IamInstanceProfileArn = ""
			v.IamInstanceProfileAssociationId = ""
		}
	})
	if !ok {
		if isTerminate {
			// Idempotent terminate (rule #1): the instance was reclaimed/torn down
			// between resolve and lock, so it is already gone.
			slog.InfoContext(ctx, "StopOrTerminateInstance: instance already gone, terminate is idempotent",
				"instanceId", instance.ID)
			return nil
		}
		slog.WarnContext(ctx, "StopOrTerminateInstance: instance no longer in running map",
			"instanceId", instance.ID)
		return errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if protected {
		slog.WarnContext(ctx, "StopOrTerminateInstance: instance has termination protection",
			"instanceId", instance.ID)
		return terminationProtectedError(instance.ID)
	}
	if recordStop && s.stopIntent != nil {
		if err := s.stopIntent.RecordStopIntent(ctx, instance.ID); err != nil {
			slog.ErrorContext(ctx, "StopOrTerminateInstance: could not record the stop of a fenced instance",
				"instanceId", instance.ID, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
	}
	if alreadyStopped {
		slog.InfoContext(ctx, "StopOrTerminateInstance: instance already stopped, stop is a no-op",
			"instanceId", instance.ID, "currentState", string(currentState))
		return ErrInstanceAlreadyStopped
	}
	if stopAfterRestart {
		slog.InfoContext(ctx, "StopOrTerminateInstance: stop recorded, the restart in place stops the guest when its launch returns",
			"instanceId", instance.ID)
		return nil
	}
	if raced {
		// Idempotent: a concurrent terminate is already in progress.
		slog.InfoContext(ctx, "StopOrTerminateInstance: instance already shutting down, terminate is idempotent", "instanceId", instance.ID)
		return nil
	}
	if stateMismatch {
		// Surface IncorrectInstanceState synchronously (AWS SDK expects 400).
		slog.WarnContext(ctx, "StopOrTerminateInstance: instance in incorrect state for "+strings.ToLower(action),
			"instanceId", instance.ID, "currentState", string(currentState))
		return errors.New(awserrors.ErrorIncorrectInstanceState)
	}

	go func(id, ownerAccountID string) { //nolint:gosec // detached lifecycle op: stop/terminate continues after the API ack; request ctx would cancel it
		var err error
		if isTerminate {
			err = s.vmMgr.Terminate(id)
		} else {
			err = s.vmMgr.Stop(id)
		}
		if err != nil {
			if errors.Is(err, vm.ErrInvalidTransition) {
				slog.Warn("StopOrTerminateInstance: lifecycle transition raced; ack already sent",
					"id", id, "action", strings.ToLower(action), "err", err)
				return
			}
			slog.Error("StopOrTerminateInstance: failed to "+strings.ToLower(action), "err", err, "id", id)
			return
		}
		if isTerminate {
			s.deleteCentralInstanceTags(context.Background(), id, ownerAccountID)
		}
	}(instance.ID, instance.AccountID)

	return nil
}

// stampUserInitiatedShutdown records the reason AWS reports on an instance a
// customer stopped or terminated. inst may be nil on a damaged record. A fence
// reason is kept, since it is what keeps the guest out of automatic relaunch.
func stampUserInitiatedShutdown(inst *ec2.Instance, now time.Time) {
	if inst == nil || vm.VolumeFenced(inst) {
		return
	}
	inst.StateReason = &ec2.StateReason{
		Code:    aws.String("Client.UserInitiatedShutdown"),
		Message: aws.String("Client.UserInitiatedShutdown: User initiated shutdown"),
	}
	inst.StateTransitionReason = aws.String("User initiated (" + now.UTC().Format("2006-01-02 15:04:05") + " GMT)")
}

// AssociateIamInstanceProfile attaches an instance profile to a running instance.
// Validates no existing profile, then atomically writes the ARN + new association ID.
// InstanceProfile.Id is left nil; the gateway enriches it from IAMService.
func (s *InstanceServiceImpl) AssociateIamInstanceProfile(ctx context.Context, instance *vm.VM, command ec2v1.EC2InstanceCommand) (*ec2.IamInstanceProfileAssociation, error) {
	if command.IamProfileAssociationData == nil || command.IamProfileAssociationData.InstanceProfileArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	profileArn := command.IamProfileAssociationData.InstanceProfileArn
	newID := awsidentifiers.GenerateResourceID("iip-assoc")
	timestamp := time.Now().UTC()

	var alreadyAssociated bool
	found, err := s.vmMgr.UpdateAndPersist(instance.ID, func(v *vm.VM) bool {
		if v.IamInstanceProfileArn != "" {
			alreadyAssociated = true
			return false
		}
		v.IamInstanceProfileArn = profileArn
		v.IamInstanceProfileAssociationId = newID
		return true
	})
	if err != nil {
		slog.ErrorContext(ctx, "AssociateIamInstanceProfile: persist failed", "instanceId", instance.ID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if alreadyAssociated {
		return nil, errors.New(awserrors.ErrorIamInstanceProfileAlreadyAssociated)
	}
	if !found {
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	slog.InfoContext(ctx, "AssociateIamInstanceProfile: associated",
		"instanceId", instance.ID, "associationId", newID, "profileArn", profileArn)
	return &ec2.IamInstanceProfileAssociation{
		AssociationId:      aws.String(newID),
		InstanceId:         aws.String(instance.ID),
		IamInstanceProfile: &ec2.IamInstanceProfile{Arn: aws.String(profileArn)},
		State:              aws.String(ec2.IamInstanceProfileAssociationStateAssociated),
		Timestamp:          aws.Time(timestamp),
	}, nil
}

// DisassociateIamProfileAssociation clears the profile association on the local VM.
// Returns nil when no local VM owns the ID so the gateway fan-out can skip this node.
func (s *InstanceServiceImpl) DisassociateIamProfileAssociation(ctx context.Context, input *ec2.DisassociateIamInstanceProfileInput, accountID string) (*ec2.IamInstanceProfileAssociation, error) {
	if input == nil || input.AssociationId == nil || *input.AssociationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	associationID := *input.AssociationId
	owner, ok := s.findInstanceByAssociationID(associationID, accountID)
	if !ok {
		return nil, nil
	}

	var clearedArn string
	timestamp := time.Now().UTC()
	_, err := s.vmMgr.UpdateAndPersist(owner, func(v *vm.VM) bool {
		// Re-check under lock: a concurrent terminate may have cleared the association.
		if v.IamInstanceProfileAssociationId != associationID {
			return false
		}
		clearedArn = v.IamInstanceProfileArn
		v.IamInstanceProfileArn = ""
		v.IamInstanceProfileAssociationId = ""
		return true
	})
	if err != nil {
		slog.ErrorContext(ctx, "DisassociateIamProfileAssociation: persist failed", "instanceId", owner, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if clearedArn == "" {
		// Lost a race; NoOp so the gateway collector skips this node.
		return nil, nil
	}

	slog.InfoContext(ctx, "DisassociateIamProfileAssociation: disassociated",
		"instanceId", owner, "associationId", associationID, "profileArn", clearedArn)
	return &ec2.IamInstanceProfileAssociation{
		AssociationId:      aws.String(associationID),
		InstanceId:         aws.String(owner),
		IamInstanceProfile: &ec2.IamInstanceProfile{Arn: aws.String(clearedArn)},
		State:              aws.String(ec2.IamInstanceProfileAssociationStateDisassociating),
		Timestamp:          aws.Time(timestamp),
	}, nil
}

// ReplaceIamProfileAssociation atomically swaps the profile ARN and AssociationId.
// Returns nil when no local VM owns the old ID. The gateway has already resolved
// the ARN to canonical form.
func (s *InstanceServiceImpl) ReplaceIamProfileAssociation(ctx context.Context, input *ec2.ReplaceIamInstanceProfileAssociationInput, accountID string) (*ec2.IamInstanceProfileAssociation, error) {
	if input == nil || input.AssociationId == nil || *input.AssociationId == "" ||
		input.IamInstanceProfile == nil || aws.StringValue(input.IamInstanceProfile.Arn) == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	oldID := *input.AssociationId
	newArn := *input.IamInstanceProfile.Arn

	owner, ok := s.findInstanceByAssociationID(oldID, accountID)
	if !ok {
		return nil, nil
	}

	newID := awsidentifiers.GenerateResourceID("iip-assoc")
	timestamp := time.Now().UTC()
	var swapped bool
	_, err := s.vmMgr.UpdateAndPersist(owner, func(v *vm.VM) bool {
		if v.IamInstanceProfileAssociationId != oldID {
			return false
		}
		v.IamInstanceProfileArn = newArn
		v.IamInstanceProfileAssociationId = newID
		swapped = true
		return true
	})
	if err != nil {
		slog.ErrorContext(ctx, "ReplaceIamProfileAssociation: persist failed", "instanceId", owner, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !swapped {
		return nil, nil
	}

	slog.InfoContext(ctx, "ReplaceIamProfileAssociation: replaced",
		"instanceId", owner, "oldAssociationId", oldID, "newAssociationId", newID, "profileArn", newArn)
	return &ec2.IamInstanceProfileAssociation{
		AssociationId:      aws.String(newID),
		InstanceId:         aws.String(owner),
		IamInstanceProfile: &ec2.IamInstanceProfile{Arn: aws.String(newArn)},
		State:              aws.String(ec2.IamInstanceProfileAssociationStateAssociated),
		Timestamp:          aws.Time(timestamp),
	}, nil
}

// DescribeIamProfileAssociations returns live associations on this node visible to
// the caller. Supports "instance-id" and "state" filters; unknown filters return
// InvalidParameterValue.
func (s *InstanceServiceImpl) DescribeIamProfileAssociations(ctx context.Context, input *ec2.DescribeIamInstanceProfileAssociationsInput, accountID string) (*ec2.DescribeIamInstanceProfileAssociationsOutput, error) {
	assocFilter := awsidentifiers.Set(input.AssociationIds)
	instFilter := make(map[string]bool)
	stateFilter := make(map[string]bool)
	for _, f := range input.Filters {
		if f == nil || f.Name == nil {
			continue
		}
		switch *f.Name {
		case "instance-id":
			for _, v := range f.Values {
				if v != nil && *v != "" {
					instFilter[*v] = true
				}
			}
		case "state":
			for _, v := range f.Values {
				if v != nil && *v != "" {
					stateFilter[*v] = true
				}
			}
		default:
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}

	out := &ec2.DescribeIamInstanceProfileAssociationsOutput{}
	s.vmMgr.ForEach(func(v *vm.VM) {
		if v.IamInstanceProfileArn == "" || v.IamInstanceProfileAssociationId == "" {
			return
		}
		if !IsInstanceVisible(accountID, v.AccountID) {
			return
		}
		if len(assocFilter) > 0 && !assocFilter[v.IamInstanceProfileAssociationId] {
			return
		}
		if len(instFilter) > 0 && !instFilter[v.ID] {
			return
		}
		// Only "associated" state exists; other state filters yield empty results.
		const liveState = ec2.IamInstanceProfileAssociationStateAssociated
		if len(stateFilter) > 0 && !stateFilter[liveState] {
			return
		}
		out.IamInstanceProfileAssociations = append(out.IamInstanceProfileAssociations, &ec2.IamInstanceProfileAssociation{
			AssociationId:      aws.String(v.IamInstanceProfileAssociationId),
			InstanceId:         aws.String(v.ID),
			IamInstanceProfile: &ec2.IamInstanceProfile{Arn: aws.String(v.IamInstanceProfileArn)},
			State:              aws.String(liveState),
		})
	})
	return out, nil
}

// findInstanceByAssociationID returns the VM ID for the given AssociationId
// if the caller's account owns it. Mutations re-validate under UpdateAndPersist.
func (s *InstanceServiceImpl) findInstanceByAssociationID(associationID, accountID string) (string, bool) {
	var owner string
	s.vmMgr.ForEach(func(v *vm.VM) {
		if owner != "" || v.IamInstanceProfileAssociationId != associationID {
			return
		}
		if !IsInstanceVisible(accountID, v.AccountID) {
			return
		}
		owner = v.ID
	})
	if owner == "" {
		return "", false
	}
	return owner, true
}

func (s *InstanceServiceImpl) GenerateVolumes(ctx context.Context, input *ec2.RunInstancesInput, instance *vm.VM) ([]VolumeInfo, error) {
	p := parseVolumeParams(input)
	if input.ImageId != nil {
		p.size = floorVolumeSizeToAMI(ctx, s.amiLoader, *input.ImageId, p.size)
	}

	// Capture attach time for the root volume
	attachTime := time.Now()

	size := p.size
	imageId := p.imageId
	deviceName := p.deviceName
	deleteOnTermination := p.deleteOnTermination

	// Step 1: Create or validate root volume
	err := s.prepareRootVolume(ctx, input, imageId, deviceName, size, p.iops, instance, deleteOnTermination)
	if err != nil {
		return nil, err
	}

	// Step 2: Seed the UEFI variable store, which is not a volume. A failure
	// terminates the instance, and terminate deletes whatever store it left.
	image, err := s.imageUEFIVarStore(ctx, instance, aws.StringValue(input.ImageId))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to read the image's UEFI variable store", "instanceId", instance.ID,
			"imageId", aws.StringValue(input.ImageId), "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.vmMgr.SeedUEFIVarStore(ctx, instance, image); err != nil {
		slog.ErrorContext(ctx, "Failed to seed the UEFI variable store", "instanceId", instance.ID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Every volume the request named is reported.
	volumeInfos := []VolumeInfo{
		{
			VolumeId:            imageId,
			DeviceName:          deviceName,
			AttachTime:          attachTime,
			DeleteOnTermination: deleteOnTermination,
		},
	}

	// Step 3: Create a volume for each remaining EBS mapping.
	data, err := s.prepareDataVolumes(ctx, input, instance)
	if err != nil {
		return nil, err
	}
	volumeInfos = append(volumeInfos, data...)

	return volumeInfos, nil
}

// imageUEFIVarStore returns the store the launching AMI names for a UEFI
// instance to seed from, or nil when the instance boots without UEFI or the
// AMI names none.
func (s *InstanceServiceImpl) imageUEFIVarStore(ctx context.Context, instance *vm.VM, imageID string) (*uefistore.ImageVarStore, error) {
	if !vm.UsesUEFIVarStore(instance) || !strings.HasPrefix(imageID, "ami-") {
		return nil, nil
	}
	if s.amiLoader == nil {
		return nil, errors.New("AMI loader not initialized")
	}
	ami, err := s.amiLoader.GetAMIConfig(ctx, imageID)
	if err != nil {
		return nil, err
	}
	return uefistore.ImageVarStoreFromAMI(ami)
}

// prepareDataVolumes creates an empty volume for every EBS mapping that is not
// the root and records each as a non-boot request the launcher attaches. A
// failure unwinds the volumes this call created, so a refused launch leaves none.
func (s *InstanceServiceImpl) prepareDataVolumes(ctx context.Context, input *ec2.RunInstancesInput, instance *vm.VM) ([]VolumeInfo, error) {
	params := parseDataVolumeParams(input)
	if len(params) == 0 {
		return nil, nil
	}
	if s.volumeCreator == nil {
		slog.ErrorContext(ctx, "no volume creator configured", "op", "prepareDataVolumes")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var infos []VolumeInfo
	unwind := func() {
		for _, info := range infos {
			if _, err := s.volumeCreator.DeleteVolume(ctx, &ec2.DeleteVolumeInput{
				VolumeId: aws.String(info.VolumeId),
			}, instance.AccountID); err != nil {
				slog.WarnContext(ctx, "rollback delete of launch data volume failed",
					"volumeId", info.VolumeId, "err", err)
			}
		}
	}

	for _, p := range params {
		created, err := s.createDataVolume(ctx, input, instance.AccountID, p)
		if err != nil {
			unwind()
			return nil, err
		}
		volumeID := aws.StringValue(created.VolumeId)
		s.vmMgr.InspectRequests(instance, func(v *vm.VM) { appendDataEBSRequest(v, volumeID, p.deviceName, p.deleteOnTermination) })
		infos = append(infos, VolumeInfo{
			VolumeId:            volumeID,
			DeviceName:          p.deviceName,
			AttachTime:          time.Now(),
			DeleteOnTermination: p.deleteOnTermination,
		})
	}
	return infos, nil
}

// createDataVolume allocates one empty volume through the volume service, so
// the launch path reuses its validation and metadata write, then records the
// mapping's DeleteOnTermination, which CreateVolume has no field for.
func (s *InstanceServiceImpl) createDataVolume(ctx context.Context, input *ec2.RunInstancesInput, accountID string, p dataVolumeParams) (*ec2.Volume, error) {
	create := &ec2.CreateVolumeInput{
		AvailabilityZone:  aws.String(s.config.AZ),
		Size:              aws.Int64(p.sizeGiB),
		VolumeType:        aws.String(ebspolicy.VolumeTypeGP3),
		TagSpecifications: volumeTagSpecifications(input.TagSpecifications),
	}
	if p.iops > 0 {
		create.Iops = aws.Int64(p.iops)
	}
	created, err := s.volumeCreator.CreateVolume(ctx, create, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "launch data volume creation failed",
			"deviceName", p.deviceName, "sizeGiB", p.sizeGiB, "err", err)
		return nil, err
	}
	if created == nil || aws.StringValue(created.VolumeId) == "" {
		slog.ErrorContext(ctx, "launch data volume creation returned no volume", "deviceName", p.deviceName)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !p.deleteOnTermination {
		return created, nil
	}
	if _, err := s.metadata.UpdateVolume(ctx, accountID, aws.StringValue(created.VolumeId), func(meta *ebsmetadata.Volume) error {
		meta.DeleteOnTermination = true
		return nil
	}); err != nil {
		slog.ErrorContext(ctx, "launch data volume metadata write failed",
			"volumeId", aws.StringValue(created.VolumeId), "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return created, nil
}

// volumeTagSpecifications returns the volume tag specifications from a launch
// request, which AWS applies to every volume the launch creates.
func volumeTagSpecifications(specs []*ec2.TagSpecification) []*ec2.TagSpecification {
	var out []*ec2.TagSpecification
	for _, spec := range specs {
		if spec != nil && aws.StringValue(spec.ResourceType) == ec2.ResourceTypeVolume {
			out = append(out, spec)
		}
	}
	return out
}

// prepareRootVolume allocates the root volume through the EBS provider and
// records the boot volume the launcher must attach.
func (s *InstanceServiceImpl) prepareRootVolume(ctx context.Context, input *ec2.RunInstancesInput, imageId, deviceName string, size, iops int, instance *vm.VM, deleteOnTermination bool) error {
	if s.ebsProvider == nil {
		slog.ErrorContext(ctx, "no EBS provider configured", "op", "prepareRootVolume")
		return errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.createRootVolumeViaProvider(ctx, rootVolumeSpec{
		amiID:               aws.StringValue(input.ImageId),
		volumeID:            imageId,
		accountID:           instance.AccountID,
		sizeBytes:           size,
		iops:                iops,
		deleteOnTermination: deleteOnTermination,
		tags:                volumeTagsFromSpec(input.TagSpecifications),
	}); err != nil {
		return err
	}
	// Under the manager lock, because the daemon persists the VM record under it.
	s.vmMgr.InspectRequests(instance, func(v *vm.VM) { appendRootEBSRequest(v, imageId, deviceName, deleteOnTermination) })
	return nil
}

// appendRootEBSRequest records the boot volume the launcher must attach; the
// caller holds EBSRequests.Mu. The device name travels with it because the
// volume's metadata, which DescribeVolumes reports, records it.
func appendRootEBSRequest(instance *vm.VM, volumeID, deviceName string, deleteOnTermination bool) {
	instance.EBSRequests.Requests = append(instance.EBSRequests.Requests, vm.EBSRequest{
		Name:                volumeID,
		DeviceName:          deviceName,
		Boot:                true,
		DeleteOnTermination: deleteOnTermination,
	})
}

// appendDataEBSRequest records a non-boot volume the launcher must attach at
// the device name the request named; the caller holds EBSRequests.Mu.
func appendDataEBSRequest(instance *vm.VM, volumeID, deviceName string, deleteOnTermination bool) {
	instance.EBSRequests.Requests = append(instance.EBSRequests.Requests, vm.EBSRequest{
		Name:                volumeID,
		DeviceName:          deviceName,
		DeleteOnTermination: deleteOnTermination,
	})
}

// rootVolumeSpec describes the boot volume a launch needs, in provider-neutral
// terms taken from the launch request.
type rootVolumeSpec struct {
	amiID               string
	volumeID            string
	accountID           string
	sizeBytes           int
	iops                int
	deleteOnTermination bool
	tags                map[string]string
}

// createRootVolumeViaProvider allocates the root volume through the injected
// provider, cloning the AMI's snapshot, then records it in ebsmetadata. No
// control-plane engine is built, so a launch never becomes a second writer.
func (s *InstanceServiceImpl) createRootVolumeViaProvider(ctx context.Context, spec rootVolumeSpec) error {
	amiConfig, err := s.amiLoader.GetAMIConfig(ctx, spec.amiID)
	if err != nil {
		slog.ErrorContext(ctx, "Could not load AMI config", "imageId", spec.amiID, "err", err)
		return errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}
	if amiConfig.SnapshotID == "" {
		slog.ErrorContext(ctx, "AMI has no snapshot ID, cannot perform zero-copy clone", "imageId", spec.amiID)
		return errors.New(awserrors.ErrorServerInternal)
	}

	// The provider resolves a clone's base blocks against the snapshot's source
	// volume, so the wire contract requires both IDs together.
	sourceVolumeID, err := s.amiLoader.GetAMISourceVolumeID(ctx, spec.amiID)
	if err != nil {
		slog.ErrorContext(ctx, "Could not resolve AMI snapshot source volume",
			"imageId", spec.amiID, "snapshotId", amiConfig.SnapshotID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}

	// The control plane cannot see how a provider encrypts its volumes, but this
	// shared config knob is the same one the legacy path derives Encrypted from.
	encrypted, err := ebsencryption.Enabled(s.config.Viperblock.EncryptionKeyFile)
	if err != nil {
		slog.ErrorContext(ctx, "Could not load encryption key for root volume", "volumeId", spec.volumeID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "Creating root volume from AMI snapshot via EBS provider",
		"imageId", spec.amiID, "volumeId", spec.volumeID, "snapshotId", amiConfig.SnapshotID, "sourceVolumeId", sourceVolumeID)

	params, err := ebsprovider.NewVolumeParameters(ebspolicy.VolumeTypeGP3)
	if err != nil {
		slog.ErrorContext(ctx, "Encode root volume provider parameters failed", "volumeId", spec.volumeID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.metadata.CheckVolumeCreate(spec.accountID, spec.volumeID); err != nil {
		slog.ErrorContext(ctx, "The root volume document cannot be written", "volumeId", spec.volumeID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}

	created, err := s.ebsProvider.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned:              ebsprovider.NewVersioned(),
		VolumeID:               spec.volumeID,
		CapacityRange:          ebsprovider.CapacityRange{RequiredBytes: int64(spec.sizeBytes)},
		AvailabilityZone:       s.config.AZ,
		SourceSnapshotID:       amiConfig.SnapshotID,
		SourceSnapshotVolumeID: sourceVolumeID,
		Parameters:             params,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Provider root volume creation failed",
			"volumeId", spec.volumeID, "snapshotId", amiConfig.SnapshotID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if created == nil {
		slog.ErrorContext(ctx, "Provider returned no volume for the root volume", "volumeId", spec.volumeID)
		return errors.New(awserrors.ErrorServerInternal)
	}

	// DescribeVolumes enumerates ebsmetadata documents only, so a root volume
	// without one is invisible and its attach-time state write fails.
	if err := s.metadata.CreateVolume(ctx, ebsmetadata.Volume{
		VolumeID: spec.volumeID, TenantID: spec.accountID,
		CapacityGiB: safecast.IntToUint64(spec.sizeBytes / bytesPerGiB),
		State:       string(ebsprovider.VolumeStateAvailable),
		CreatedAt:   time.Now(), AvailabilityZone: s.config.AZ,
		VolumeType: ebspolicy.VolumeTypeGP3, IOPS: rootVolumeIOPS(spec.iops),
		Throughput: ebspolicy.DefaultGP3Throughput, SnapshotID: amiConfig.SnapshotID,
		DeleteOnTermination: spec.deleteOnTermination, Encrypted: encrypted,
		Tags:           spec.tags,
		ProviderHandle: created.Handle,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to persist root volume metadata", "volumeId", spec.volumeID, "err", err)
		// A failed write may still land later, so the provider volume stays; the
		// orphan listing shows it if no document ever names it.
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// rootVolumeIOPS falls back to the gp3 baseline when the launch request named
// no Iops, so DescribeVolumes never reports a root volume as having zero.
func rootVolumeIOPS(requested int) int {
	if requested <= 0 {
		return ebspolicy.DefaultGP3IOPS
	}
	return requested
}

// checkImageArchitecture refuses an AMI whose architecture the instance type
// does not support, as AWS does. An unrecorded architecture on either side is
// not a mismatch.
func checkImageArchitecture(it *ec2.InstanceTypeInfo, amiArch string) error {
	if amiArch == "aarch64" { // admin image import accepts it as an alias
		amiArch = "arm64"
	}
	if amiArch == "" || it == nil || it.ProcessorInfo == nil || len(it.ProcessorInfo.SupportedArchitectures) == 0 {
		return nil
	}
	if slices.Contains(aws.StringValueSlice(it.ProcessorInfo.SupportedArchitectures), amiArch) {
		return nil
	}
	return awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
		"The architecture '%s' of the specified instance type does not match the architecture '%s' of the specified AMI. Specify an instance type and an AMI that have matching architectures, and try again. You can use 'describe-instance-types' or 'describe-images' to discover the architecture of the instance type or AMI.",
		instanceArchitecture(it), amiArch)
}

// instanceArchitecture returns the AWS architecture string from the instance type.
// Returns "" on nil/malformed spec; the caller's firmware probe surfaces the error.
func instanceArchitecture(it *ec2.InstanceTypeInfo) string {
	if it == nil || it.ProcessorInfo == nil || len(it.ProcessorInfo.SupportedArchitectures) == 0 || it.ProcessorInfo.SupportedArchitectures[0] == nil {
		return ""
	}
	return *it.ProcessorInfo.SupportedArchitectures[0]
}

// DescribeInstancesValidFilters lists the filter names accepted by DescribeInstances
// (and the stopped/terminated variants, which share the same filter shape).
var DescribeInstancesValidFilters = map[string]bool{
	"instance-state-name": true,
	"instance-id":         true,
	"instance-type":       true,
	"vpc-id":              true,
	"subnet-id":           true,
	"tag-key":             true,
	"tag-value":           true,
	"private-ip-address":  true,

	"network-interface.private-ip-address":           true,
	"network-interface.addresses.private-ip-address": true,
}

// DescribeInstanceStatusValidFilters lists the filter names accepted by
// DescribeInstanceStatus. event.* and status.* filters are excluded as
// Mulga's health model has a single static value per status field.
var DescribeInstanceStatusValidFilters = map[string]bool{
	"availability-zone":   true,
	"instance-state-code": true,
	"instance-state-name": true,
}

// IsInstanceVisible reports whether the caller can see this instance.
// Pre-Phase4 instances (empty AccountID) are only visible to root (GlobalAccountID).
func IsInstanceVisible(callerAccountID, ownerAccountID string) bool {
	if ownerAccountID == "" {
		return callerAccountID == awsidentifiers.GlobalAccountID
	}
	return callerAccountID == ownerAccountID
}

// IsInstanceVisibleToCaller combines account ownership with the
// platform-managed hide rule: LB/EKS control-plane VMs are system-account-owned
// and stay hidden from customer listings, visible only to the Global account.
func IsInstanceVisibleToCaller(accountID string, v *vm.VM) bool {
	if !IsInstanceVisible(accountID, v.AccountID) {
		return false
	}
	return v.ManagedBy == "" || accountID == awsidentifiers.GlobalAccountID
}

// instanceMatchesFilters checks whether a VM + its built ec2.Instance copy satisfy all parsed awsfilters.
func instanceMatchesFilters(inst *vm.VM, ic *ec2.Instance, filters map[string][]string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}

		// A terminated instance has released its addresses, so AWS matches none.
		if strings.HasSuffix(name, "private-ip-address") && ic.State != nil && aws.StringValue(ic.State.Name) == ec2.InstanceStateNameTerminated {
			return false
		}

		var field string
		switch name {
		case "instance-state-name":
			if ic.State != nil && ic.State.Name != nil {
				field = *ic.State.Name
			}
		case "instance-id":
			field = inst.ID
		case "instance-type":
			field = inst.InstanceType
		case "vpc-id":
			if ic.VpcId != nil {
				field = *ic.VpcId
			}
		case "subnet-id":
			if ic.SubnetId != nil {
				field = *ic.SubnetId
			}
		case "private-ip-address":
			field = aws.StringValue(ic.PrivateIpAddress)
		case "network-interface.private-ip-address":
			if !matchNICPrivateIP(ic.NetworkInterfaces, values) {
				return false
			}
			continue
		case "network-interface.addresses.private-ip-address":
			if !matchNICAnyPrivateIP(ic.NetworkInterfaces, values) {
				return false
			}
			continue
		default:
			// Filter name passed ParseFilters but has no case — treat as non-match
			// to avoid silently ignoring it.
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	tags := awsfilters.EC2TagsToMap(ic.Tags)
	return awsfilters.MatchesTags(filters, tags)
}

// matchNICPrivateIP reports whether any interface's private IPv4 address
// matches the values. Interfaces carry only a primary address.
func matchNICPrivateIP(nics []*ec2.InstanceNetworkInterface, values []string) bool {
	return slices.ContainsFunc(nics, func(nic *ec2.InstanceNetworkInterface) bool {
		return nic != nil && nic.PrivateIpAddress != nil && awsfilters.MatchesAny(values, *nic.PrivateIpAddress)
	})
}

// matchNICAnyPrivateIP matches any address an interface carries: its primary
// address, checked directly because the stored list can omit it, and every
// PrivateIpAddresses entry.
func matchNICAnyPrivateIP(nics []*ec2.InstanceNetworkInterface, values []string) bool {
	return slices.ContainsFunc(nics, func(nic *ec2.InstanceNetworkInterface) bool {
		if nic == nil {
			return false
		}
		if nic.PrivateIpAddress != nil && awsfilters.MatchesAny(values, *nic.PrivateIpAddress) {
			return true
		}
		return slices.ContainsFunc(nic.PrivateIpAddresses, func(a *ec2.InstancePrivateIpAddress) bool {
			return a != nil && a.PrivateIpAddress != nil && awsfilters.MatchesAny(values, *a.PrivateIpAddress)
		})
	})
}

// DescribeInstances returns instances on this node visible to the caller's account.
func (s *InstanceServiceImpl) DescribeInstances(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error) {
	slog.InfoContext(ctx, "Processing DescribeInstances request from this node", "accountID", accountID)

	instanceIDFilter, err := ParseInstanceIDFilter(input.InstanceIds)
	if err != nil {
		return nil, err
	}

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, DescribeInstancesValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeInstances: invalid filter", "err", err)
		return nil, err
	}

	reservationMap := make(map[string]*ec2.Reservation)
	strict := natsmsg.StrictProjection(ctx)
	var malformed []string

	// Iterate under the manager lock to avoid races on Status, Instance, PublicIP, etc.
	s.vmMgr.View(func(vms map[string]*vm.VM) {
		for _, instance := range vms {
			if !IsInstanceVisibleToCaller(accountID, instance) {
				continue
			}
			if len(instanceIDFilter) > 0 && !instanceIDFilter[instance.ID] {
				continue
			}
			if instance.Reservation == nil || instance.Instance == nil {
				// A strict caller must not read a skipped instance as absent.
				if strict {
					malformed = append(malformed, instance.ID)
				}
				continue
			}

			resID := ""
			if instance.Reservation.ReservationId != nil {
				resID = *instance.Reservation.ReservationId
			}

			// Project every vm.VM-sourced field via the shared projection, the
			// same call the daemon's running path makes, so both define the field
			// set once. Running instances include their runtime network and
			// capacity reservation; an unmapped status falls back to pending/0.
			projected, stateMapped := ProjectInstance(instance, InstanceProjection{
				Region:                s.config.Region,
				DNSBaseDomain:         s.dnsBaseDomain,
				DNSInternalDomain:     s.dnsInternalDomain,
				AZ:                    s.config.AZ,
				IncludeRuntimeNetwork: true,
				FallbackStateCode:     0,
				FallbackStateName:     "pending",
			})
			if !stateMapped {
				slog.WarnContext(ctx, "Instance has unmapped status, reporting as pending",
					"instanceId", instance.ID, "status", string(instance.Status))
			}

			if len(parsedFilters) > 0 && !instanceMatchesFilters(instance, projected, parsedFilters) {
				continue
			}

			// Only create the reservation entry once an instance has survived
			// filtering, so a reservation with every instance filtered out
			// never appears in the response.
			if _, exists := reservationMap[resID]; !exists {
				reservation := &ec2.Reservation{}
				reservation.SetReservationId(resID)
				if instance.Reservation.OwnerId != nil {
					reservation.SetOwnerId(*instance.Reservation.OwnerId)
				}
				reservation.Instances = []*ec2.Instance{}
				reservationMap[resID] = reservation
			}

			reservationMap[resID].Instances = append(reservationMap[resID].Instances, projected)
		}
	})
	if len(malformed) > 0 {
		slog.ErrorContext(ctx, "DescribeInstances: strict listing refused, instance has no reservation or instance projection",
			"instances", malformed)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	reservations := slices.Collect(maps.Values(reservationMap))

	slog.InfoContext(ctx, "DescribeInstances completed", "count", len(reservations))
	return &ec2.DescribeInstancesOutput{Reservations: reservations}, nil
}

// DescribeInstanceTypes returns supported instance types. With filter
// capacity=true, each admissible type is returned once with the number of
// instances of it this node can take, for cluster-wide capacity aggregation.
func (s *InstanceServiceImpl) DescribeInstanceTypes(ctx context.Context, input *ec2.DescribeInstanceTypesInput, _ string) (*DescribeInstanceTypesNodeOutput, error) {
	slog.InfoContext(ctx, "Processing DescribeInstanceTypes request from this node")

	if s.resourceMgr == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	showCapacity := false
	for _, f := range input.Filters {
		if f.Name != nil && *f.Name == "capacity" {
			for _, v := range f.Values {
				if v != nil && *v == "true" {
					showCapacity = true
					break
				}
			}
		}
	}

	if !showCapacity {
		types := s.resourceMgr.GetSupportedInstanceTypeInfos()
		slog.InfoContext(ctx, "DescribeInstanceTypes completed", "count", len(types), "showCapacity", false)
		return &DescribeInstanceTypesNodeOutput{InstanceTypes: types}, nil
	}

	avail := s.resourceMgr.GetInstanceTypeAvailability()
	out := &DescribeInstanceTypesNodeOutput{
		InstanceTypes: make([]*ec2.InstanceTypeInfo, 0, len(avail)),
		Availability:  make(map[string]int64, len(avail)),
	}
	totalSlots := int64(0)
	for _, a := range avail {
		if a.Info == nil || a.Info.InstanceType == nil || a.Available <= 0 {
			continue
		}
		out.InstanceTypes = append(out.InstanceTypes, a.Info)
		out.Availability[*a.Info.InstanceType] = a.Available
		totalSlots += a.Available
	}

	slog.InfoContext(ctx, "DescribeInstanceTypes completed", "count", len(out.InstanceTypes),
		"total_available_slots", totalSlots, "showCapacity", true)
	return out, nil
}

// DescribeStoppedInstances returns stopped instances from shared KV.
func (s *InstanceServiceImpl) DescribeStoppedInstances(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error) {
	if s.stoppedStore == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return s.describeInstancesFromKV(ctx, input, accountID, s.stoppedStore.ListStoppedInstances, s.stoppedStore.LoadStoppedInstance, 80, "stopped", "DescribeStoppedInstances", false)
}

// DescribeAccountInstanceRecords returns every non-terminated instance record
// the account owns, whichever node holds it. It is the existence source for the
// strict account inventory, so a record it cannot project fails the call rather
// than being skipped.
func (s *InstanceServiceImpl) DescribeAccountInstanceRecords(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error) {
	if s.stoppedStore == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return s.describeInstancesFromKV(ctx, input, accountID, s.stoppedStore.ListNonTerminatedInstances, nil, 0, "pending", "DescribeAccountInstanceRecords", true)
}

// DescribeTerminatedInstances returns terminated instances from the terminated KV bucket.
func (s *InstanceServiceImpl) DescribeTerminatedInstances(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error) {
	if s.stoppedStore == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return s.describeInstancesFromKV(ctx, input, accountID, s.stoppedStore.ListTerminatedInstances, nil, 48, "terminated", "DescribeTerminatedInstances", false)
}

// describeInstancesFromKV projects the records listFn returns, or, when the
// input names instance IDs and loadFn is set, reads only those records with one
// Get each so a lookup by ID never scans the bucket.
func (s *InstanceServiceImpl) describeInstancesFromKV(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string, listFn func() ([]*vm.VM, error), loadFn func(string) (*vm.VM, error), fallbackCode int64, fallbackName, opName string, strict bool) (*ec2.DescribeInstancesOutput, error) {
	instanceIDFilter, err := ParseInstanceIDFilter(input.InstanceIds)
	if err != nil {
		return nil, err
	}

	parsedFilters, filterErr := awsfilters.ParseFilters(input.Filters, DescribeInstancesValidFilters)
	if filterErr != nil {
		slog.WarnContext(ctx, opName+": invalid filter", "err", filterErr)
		return nil, filterErr
	}

	var instances []*vm.VM
	if len(instanceIDFilter) > 0 && loadFn != nil {
		instances, err = loadInstancesByID(instanceIDFilter, loadFn)
	} else {
		instances, err = listFn()
	}
	if err != nil {
		slog.ErrorContext(ctx, opName+": failed to read instances", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	reservationMap := make(map[string]*ec2.Reservation)

	for _, instance := range instances {
		if !IsInstanceVisible(accountID, instance.AccountID) {
			continue
		}
		if len(instanceIDFilter) > 0 && !instanceIDFilter[instance.ID] {
			continue
		}
		if instance.Reservation == nil || instance.Instance == nil {
			if strict {
				slog.ErrorContext(ctx, opName+": record has nil Reservation/Instance, refusing a listing that would omit it",
					"instanceId", instance.ID)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			slog.WarnContext(ctx, opName+": skipping instance with nil Reservation/Instance (data integrity issue)",
				"instanceId", instance.ID)
			continue
		}

		resID := ""
		if instance.Reservation.ReservationId != nil {
			resID = *instance.Reservation.ReservationId
		}

		// Reuse the shared projection so stopped/terminated instances carry the
		// same fields as the running path. Runtime network and the capacity
		// reservation are released on stop, so IncludeRuntimeNetwork stays false;
		// Placement, Spot lineage and the private DNS name survive and are
		// projected. The caller's fallback labels an unmapped stored status.
		projected, _ := ProjectInstance(instance, InstanceProjection{
			Region:            s.config.Region,
			DNSBaseDomain:     s.dnsBaseDomain,
			DNSInternalDomain: s.dnsInternalDomain,
			AZ:                s.config.AZ,
			FallbackStateCode: fallbackCode,
			FallbackStateName: fallbackName,
		})

		if len(parsedFilters) > 0 && !instanceMatchesFilters(instance, projected, parsedFilters) {
			continue
		}

		// Only create the reservation entry once an instance has survived
		// filtering, so a reservation with every instance filtered out
		// never appears in the response.
		if _, exists := reservationMap[resID]; !exists {
			reservation := &ec2.Reservation{}
			reservation.SetReservationId(resID)
			if instance.Reservation.OwnerId != nil {
				reservation.SetOwnerId(*instance.Reservation.OwnerId)
			}
			reservation.Instances = []*ec2.Instance{}
			reservationMap[resID] = reservation
		}

		reservationMap[resID].Instances = append(reservationMap[resID].Instances, projected)
	}

	reservations := slices.Collect(maps.Values(reservationMap))

	slog.InfoContext(ctx, opName+" completed", "count", len(reservations))
	return &ec2.DescribeInstancesOutput{Reservations: reservations}, nil
}

// loadInstancesByID reads each named instance with loadFn, skipping the IDs
// that hold no record. A read error fails the whole lookup.
func loadInstancesByID(ids map[string]bool, loadFn func(string) (*vm.VM, error)) ([]*vm.VM, error) {
	instances := make([]*vm.VM, 0, len(ids))
	for id := range ids {
		instance, err := loadFn(id)
		if err != nil {
			return nil, err
		}
		if instance != nil {
			instances = append(instances, instance)
		}
	}
	return instances, nil
}

// ModifyInstanceAttribute applies a single attribute change. SourceDestCheck
// goes to the only interface. InstanceType/UserData require a stopped instance.
func (s *InstanceServiceImpl) ModifyInstanceAttribute(ctx context.Context, input *ec2.ModifyInstanceAttributeInput, accountID string) (*ec2.ModifyInstanceAttributeOutput, error) {
	if input.InstanceId == nil || *input.InstanceId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	instanceID := *input.InstanceId

	state, found, err := s.modifiableInstanceState(instanceID, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyInstanceAttribute: failed to resolve instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !found {
		slog.WarnContext(ctx, "ModifyInstanceAttribute: instance not found or not visible", "instanceId", instanceID, "callerAccount", accountID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if state == vm.StateShuttingDown || state == vm.StateTerminated {
		return nil, awserrors.Errorf(awserrors.ErrorIncorrectInstanceState,
			"The instance '%s' must be in a 'running', 'pending', 'stopping' or 'stopped' state for this operation.", instanceID)
	}

	if len(input.Groups) > 0 {
		return s.modifyInstanceGroups(ctx, instanceID, accountID, aws.StringValueSlice(input.Groups))
	}

	if input.SourceDestCheck != nil {
		enabled := input.SourceDestCheck.Value == nil || *input.SourceDestCheck.Value
		if err := s.modifyInstanceSourceDestCheck(ctx, instanceID, accountID, enabled); err != nil {
			return nil, err
		}
		return &ec2.ModifyInstanceAttributeOutput{}, nil
	}

	// DisableApiTermination applies to both running and stopped instances.
	// Try the running map first; fall through to the stopped-store path only
	// if the instance isn't currently running on this node.
	if input.DisableApiTermination != nil && input.DisableApiTermination.Value != nil {
		newVal := input.DisableApiTermination.Value
		var notVisible bool
		updated, persistErr := s.vmMgr.UpdateAndPersist(instanceID, func(v *vm.VM) bool {
			if !IsInstanceVisible(accountID, v.AccountID) {
				notVisible = true
				return false
			}
			if v.RunInstancesInput == nil {
				v.RunInstancesInput = &ec2.RunInstancesInput{}
			}
			v.RunInstancesInput.DisableApiTermination = newVal
			return true
		})
		if notVisible {
			slog.WarnContext(ctx, "ModifyInstanceAttribute: instance not visible",
				"instanceId", instanceID, "callerAccount", accountID)
			return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
		}
		if updated {
			if persistErr != nil {
				slog.ErrorContext(ctx, "ModifyInstanceAttribute: persist failed",
					"instanceId", instanceID, "err", persistErr)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			slog.InfoContext(ctx, "ModifyInstanceAttribute: updated DisableApiTermination on running instance",
				"instanceId", instanceID, "value", *newVal)
			return &ec2.ModifyInstanceAttributeOutput{}, nil
		}
		// Not in running map — fall through to stopped-store path.
	}

	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "ModifyInstanceAttribute: stopped store not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	instance, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyInstanceAttribute: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil || instance.Status != vm.StateStopped {
		slog.WarnContext(ctx, "ModifyInstanceAttribute: instance not in stopped state", "instanceId", instanceID, "status", state)
		return nil, notStoppedError(instanceID)
	}

	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "ModifyInstanceAttribute: instance not visible",
			"instanceId", instanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	if input.InstanceType != nil && input.InstanceType.Value != nil {
		newType := *input.InstanceType.Value
		if newType == "" || instancetypes.IsSystemType(newType) {
			slog.ErrorContext(ctx, "ModifyInstanceAttribute: instance type value is empty or internal", "instanceId", instanceID, "newType", newType)
			return nil, errors.New(awserrors.ErrorInvalidInstanceAttributeValue)
		}
		if instance.Instance == nil {
			slog.ErrorContext(ctx, "ModifyInstanceAttribute: instance.Instance is nil, data integrity issue", "instanceId", instanceID)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		slog.InfoContext(ctx, "ModifyInstanceAttribute: changing instance type",
			"instanceId", instanceID, "oldType", instance.InstanceType, "newType", newType)
	}

	// CAS the mutations into the shared KV record instead of a wholesale
	// WriteStoppedInstance: createIfAbsent=false means a claim that deletes
	// the record between the Load above and this write fails cleanly with
	// kvstore.ErrNotFound rather than resurrecting a stale stopped entry.
	_, err = s.stoppedStore.UpdateStoppedInstance(instanceID, func(v *vm.VM) {
		if input.InstanceType != nil && input.InstanceType.Value != nil && v.Instance != nil {
			newType := *input.InstanceType.Value
			v.InstanceType = newType
			v.Config.InstanceType = newType
			v.Instance.InstanceType = aws.String(newType)
		}

		if input.UserData != nil && input.UserData.Value != nil {
			slog.InfoContext(ctx, "ModifyInstanceAttribute: changing user data", "instanceId", instanceID)
			if v.RunInstancesInput == nil {
				v.RunInstancesInput = &ec2.RunInstancesInput{}
			}
			v.RunInstancesInput.UserData = aws.String(base64.StdEncoding.EncodeToString(input.UserData.Value))
		}

		if input.DisableApiTermination != nil && input.DisableApiTermination.Value != nil {
			slog.InfoContext(ctx, "ModifyInstanceAttribute: changing DisableApiTermination on stopped instance",
				"instanceId", instanceID, "value", *input.DisableApiTermination.Value)
			if v.RunInstancesInput == nil {
				v.RunInstancesInput = &ec2.RunInstancesInput{}
			}
			v.RunInstancesInput.DisableApiTermination = input.DisableApiTermination.Value
		}
	})
	if err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			// The record existed moments ago (Load above) but a concurrent
			// claim removed it: the instance is mid-transition, not gone.
			slog.WarnContext(ctx, "ModifyInstanceAttribute: instance claimed concurrently, not resurrecting", "instanceId", instanceID)
			return nil, notStoppedError(instanceID)
		}
		slog.ErrorContext(ctx, "ModifyInstanceAttribute: failed to write modified instance to KV",
			"instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifyInstanceAttribute: completed successfully", "instanceId", instanceID)
	return &ec2.ModifyInstanceAttributeOutput{}, nil
}

// modifyInstanceGroups replaces the security groups of the instance's only
// interface, then records the new set on the instance. A running instance is
// changed by its owner; a stopped one through the shared record.
func (s *InstanceServiceImpl) modifyInstanceGroups(ctx context.Context, instanceID, accountID string, groupIDs []string) (*ec2.ModifyInstanceAttributeOutput, error) {
	eniID, running, err := s.soleInstanceENI(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if s.eniCreator == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	groups, err := s.eniCreator.SetENISecurityGroups(ctx, accountID, eniID, groupIDs)
	if err != nil {
		slog.WarnContext(ctx, "ModifyInstanceAttribute: security group change refused", "instanceId", instanceID, "eniId", eniID, "err", err)
		return nil, err
	}

	err = s.updateInstanceRecord(ctx, instanceID, running, func(v *vm.VM) {
		if v.Instance == nil {
			return
		}
		v.Instance.SecurityGroups = groups
		for _, nic := range v.Instance.NetworkInterfaces {
			if nic != nil && aws.StringValue(nic.NetworkInterfaceId) == eniID {
				nic.Groups = groups
			}
		}
	})
	if err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "ModifyInstanceAttribute: replaced security groups", "instanceId", instanceID, "eniId", eniID, "groups", groupIDs)
	return &ec2.ModifyInstanceAttributeOutput{}, nil
}

// modifyInstanceSourceDestCheck sets the check of the instance's only
// interface, then records it on the instance so DescribeInstances reads it
// without an ENI read.
func (s *InstanceServiceImpl) modifyInstanceSourceDestCheck(ctx context.Context, instanceID, accountID string, enabled bool) error {
	eniID, running, err := s.soleInstanceENI(ctx, instanceID)
	if err != nil {
		return err
	}
	if s.eniCreator == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.eniCreator.SetENISourceDestCheck(ctx, accountID, eniID, enabled); err != nil {
		slog.WarnContext(ctx, "ModifyInstanceAttribute: source/destination check change refused", "instanceId", instanceID, "eniId", eniID, "err", err)
		return err
	}
	var stored *bool
	if !enabled {
		stored = aws.Bool(false)
	}
	err = s.updateInstanceRecord(ctx, instanceID, running, func(v *vm.VM) {
		if v.Instance == nil {
			return
		}
		v.Instance.SourceDestCheck = stored
		for _, nic := range v.Instance.NetworkInterfaces {
			if nic != nil && aws.StringValue(nic.NetworkInterfaceId) == eniID {
				nic.SourceDestCheck = stored
			}
		}
	})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "ModifyInstanceAttribute: set source/destination check", "instanceId", instanceID, "eniId", eniID, "enabled", enabled)
	return nil
}

// soleInstanceENI returns the instance's only interface, read from the
// instance record, and whether the instance runs on this node. More than one
// interface, or none, answers InvalidInstanceID as AWS does.
func (s *InstanceServiceImpl) soleInstanceENI(ctx context.Context, instanceID string) (string, bool, error) {
	var eniIDs []string
	var running bool
	if s.vmMgr != nil {
		var v *vm.VM
		if v, running = s.vmMgr.Get(instanceID); running {
			var primary string
			var extra []vm.ExtraENI
			s.vmMgr.Inspect(v, func(v *vm.VM) { primary, extra = v.ENIId, v.ExtraENIs })
			eniIDs = instanceENIIDs(primary, s.vmMgr.ENISlotMapKeys(v), extra)
		}
	}
	if !running {
		if s.stoppedStore == nil {
			return "", false, errors.New(awserrors.ErrorServerInternal)
		}
		v, err := s.stoppedStore.LoadStoppedInstance(instanceID)
		if err != nil {
			slog.ErrorContext(ctx, "ModifyInstanceAttribute: failed to load stopped instance", "instanceId", instanceID, "err", err)
			return "", false, errors.New(awserrors.ErrorServerInternal)
		}
		if v == nil || v.Status != vm.StateStopped {
			return "", false, notStoppedError(instanceID)
		}
		eniIDs = instanceENIIDs(v.ENIId, slices.Collect(maps.Keys(v.ENIRequests.AttachedByENIID)), v.ExtraENIs)
	}

	switch {
	case len(eniIDs) > 1:
		return "", false, awserrors.Errorf(awserrors.ErrorInvalidInstanceID,
			"There are multiple interfaces attached to instance '%s'. Please specify an interface ID for the operation instead.", instanceID)
	case len(eniIDs) == 0:
		return "", false, awserrors.Errorf(awserrors.ErrorInvalidInstanceID,
			"The instance '%s' has no network interface.", instanceID)
	}
	return eniIDs[0], running, nil
}

// updateInstanceRecord applies edit to the running or stopped instance record.
func (s *InstanceServiceImpl) updateInstanceRecord(ctx context.Context, instanceID string, running bool, edit func(*vm.VM)) error {
	if running {
		found, err := s.vmMgr.UpdateAndPersist(instanceID, func(v *vm.VM) bool {
			edit(v)
			return true
		})
		if err != nil {
			slog.ErrorContext(ctx, "ModifyInstanceAttribute: persist failed", "instanceId", instanceID, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		if !found {
			return notStoppedError(instanceID)
		}
		return nil
	}
	if _, err := s.stoppedStore.UpdateStoppedInstance(instanceID, edit); err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			return notStoppedError(instanceID)
		}
		slog.ErrorContext(ctx, "ModifyInstanceAttribute: failed to write modified instance to KV", "instanceId", instanceID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// instanceENIIDs lists the interfaces an instance record holds: the launch
// interface, each hot-plugged one and each system extra. It reads no ENI
// records, so its cost does not grow with the account's interfaces.
func instanceENIIDs(primary string, hotPlugged []string, extra []vm.ExtraENI) []string {
	var ids []string
	if primary != "" {
		ids = append(ids, primary)
	}
	for _, id := range hotPlugged {
		if id != primary {
			ids = append(ids, id)
		}
	}
	for _, e := range extra {
		ids = append(ids, e.ENIID)
	}
	return ids
}

// modifiableInstanceState reads instanceID's state from this node's running set,
// then the shared record any node's instance keeps, then the terminated record.
// found is false when none holds it or the caller's account cannot see it.
func (s *InstanceServiceImpl) modifiableInstanceState(instanceID, accountID string) (vm.InstanceState, bool, error) {
	if s.vmMgr != nil {
		if v, ok := s.vmMgr.Get(instanceID); ok {
			return s.vmMgr.Status(v), IsInstanceVisible(accountID, v.AccountID), nil
		}
	}
	if s.stoppedStore == nil {
		return "", false, errors.New("stopped store not available")
	}
	state, owner, found, err := s.stoppedStore.InstanceStateOf(instanceID)
	if err != nil || !found {
		return "", false, err
	}
	return state, IsInstanceVisible(accountID, owner), nil
}

// ResetInstanceAttribute checks that the instance can take the reset.
// sourceDestCheck goes back to true on the only interface; kernel and ramdisk
// are never set, so there is nothing to change.
func (s *InstanceServiceImpl) ResetInstanceAttribute(ctx context.Context, input *ec2.ResetInstanceAttributeInput, accountID string) (*ec2.ResetInstanceAttributeOutput, error) {
	if input.InstanceId == nil || *input.InstanceId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	instanceID := *input.InstanceId
	attribute := aws.StringValue(input.Attribute)

	state, found, err := s.modifiableInstanceState(instanceID, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "ResetInstanceAttribute: failed to resolve instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !found {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidInstanceIDNotFound, "The instance ID '%s' does not exist", instanceID)
	}
	switch {
	case state == vm.StateShuttingDown || state == vm.StateTerminated:
		return nil, awserrors.Errorf(awserrors.ErrorIncorrectInstanceState,
			"The instance '%s' must be in a 'running', 'pending', 'stopping' or 'stopped' state for this operation.", instanceID)
	case attribute != ec2.InstanceAttributeNameSourceDestCheck && state != vm.StateStopped:
		return nil, notStoppedError(instanceID)
	case attribute == ec2.InstanceAttributeNameSourceDestCheck:
		if err := s.modifyInstanceSourceDestCheck(ctx, instanceID, accountID, true); err != nil {
			return nil, err
		}
		return &ec2.ResetInstanceAttributeOutput{}, nil
	}
	slog.InfoContext(ctx, "ResetInstanceAttribute: attribute already at its default", "instanceId", instanceID, "attribute", attribute)
	return &ec2.ResetInstanceAttributeOutput{}, nil
}

// instanceSourceDestCheck reads the check of the instance's primary interface
// from its ENI record. With no record, the value on the instance record holds.
func (s *InstanceServiceImpl) instanceSourceDestCheck(ctx context.Context, instance *vm.VM) (bool, error) {
	var eniID string
	stored := true
	s.vmMgr.Inspect(instance, func(v *vm.VM) {
		eniID = v.ENIId
		if v.Instance != nil && v.Instance.SourceDestCheck != nil {
			stored = *v.Instance.SourceDestCheck
		}
	})
	if eniID == "" || s.eniCreator == nil {
		return stored, nil
	}
	info, err := s.eniCreator.GetENI(ctx, instance.AccountID, eniID)
	if err != nil {
		if code, ok := awserrors.ResolveErrorCode(err); ok && code == awserrors.ErrorInvalidNetworkInterfaceIDNotFound {
			return stored, nil
		}
		slog.ErrorContext(ctx, "DescribeInstanceAttribute: ENI read failed", "instanceId", instance.ID, "eniId", eniID, "err", err)
		return false, errors.New(awserrors.ErrorServerInternal)
	}
	return info.SourceDestCheck, nil
}

// notStoppedError is AWS's answer to a stopped-only attribute change on an
// instance in any other live state.
func notStoppedError(instanceID string) error {
	return awserrors.Errorf(awserrors.ErrorIncorrectInstanceState, "The instance '%s' is not in the 'stopped' state.", instanceID)
}

// ModifyInstanceMetadataOptions applies a metadata-options change; only the hop
// limit is mutable. It mirrors DisableApiTermination's running-first/stopped path
// — no stopped-only guard, since AWS permits this on running instances.
func (s *InstanceServiceImpl) ModifyInstanceMetadataOptions(ctx context.Context, input *ec2.ModifyInstanceMetadataOptionsInput, accountID string) (*ec2.ModifyInstanceMetadataOptionsOutput, error) {
	if input.InstanceId == nil || *input.InstanceId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	instanceID := *input.InstanceId

	if err := validateMetadataOptions(
		aws.StringValue(input.HttpTokens),
		aws.StringValue(input.HttpEndpoint),
		aws.StringValue(input.HttpProtocolIpv6),
		aws.StringValue(input.InstanceMetadataTags),
		input.HttpPutResponseHopLimit,
	); err != nil {
		return nil, err
	}

	// Running-first: mutate the live instance's block, falling through to the
	// stopped store only when the instance isn't running on this node.
	var notVisible, integrityErr bool
	var options *ec2.InstanceMetadataOptionsResponse
	updated, persistErr := s.vmMgr.UpdateAndPersist(instanceID, func(v *vm.VM) bool {
		if !IsInstanceVisible(accountID, v.AccountID) {
			notVisible = true
			return false
		}
		if v.Instance == nil {
			integrityErr = true
			return false
		}
		applyMetadataOptions(v.Instance, input.HttpPutResponseHopLimit, aws.StringValue(input.HttpTokens))
		opt := *v.Instance.MetadataOptions
		options = &opt
		return true
	})
	if notVisible {
		slog.WarnContext(ctx, "ModifyInstanceMetadataOptions: instance not visible",
			"instanceId", instanceID, "callerAccount", accountID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if integrityErr {
		slog.ErrorContext(ctx, "ModifyInstanceMetadataOptions: instance.Instance is nil, data integrity issue", "instanceId", instanceID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if updated {
		if persistErr != nil {
			slog.ErrorContext(ctx, "ModifyInstanceMetadataOptions: persist failed", "instanceId", instanceID, "err", persistErr)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		slog.InfoContext(ctx, "ModifyInstanceMetadataOptions: updated running instance", "instanceId", instanceID)
		return &ec2.ModifyInstanceMetadataOptionsOutput{InstanceId: aws.String(instanceID), InstanceMetadataOptions: options}, nil
	}

	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "ModifyInstanceMetadataOptions: stopped store not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	instance, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyInstanceMetadataOptions: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil {
		slog.WarnContext(ctx, "ModifyInstanceMetadataOptions: instance not found", "instanceId", instanceID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "ModifyInstanceMetadataOptions: instance not visible",
			"instanceId", instanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if instance.Instance == nil {
		slog.ErrorContext(ctx, "ModifyInstanceMetadataOptions: instance.Instance is nil, data integrity issue", "instanceId", instanceID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	applyMetadataOptions(instance.Instance, input.HttpPutResponseHopLimit, aws.StringValue(input.HttpTokens))
	if err := s.stoppedStore.WriteStoppedInstance(instanceID, instance); err != nil {
		slog.ErrorContext(ctx, "ModifyInstanceMetadataOptions: failed to persist stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	slog.InfoContext(ctx, "ModifyInstanceMetadataOptions: updated stopped instance", "instanceId", instanceID)
	return &ec2.ModifyInstanceMetadataOptionsOutput{InstanceId: aws.String(instanceID), InstanceMetadataOptions: instance.Instance.MetadataOptions}, nil
}

// StoppedInstanceNode returns the node that last hosted the stopped instance,
// used to route start requests back to the original node when possible.
func (s *InstanceServiceImpl) StoppedInstanceNode(instanceID string) string {
	if s.stoppedStore == nil {
		return ""
	}
	instance, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil || instance == nil {
		return ""
	}
	return instance.LastNode
}

// StoppedInstanceConsole returns the node that last ran a stopped instance the
// caller can see, and the console file path it wrote there. An unknown ID or
// another account's instance is InvalidInstanceID.NotFound.
func (s *InstanceServiceImpl) StoppedInstanceConsole(ctx context.Context, instanceID, accountID string) (lastNode, logPath string, err error) {
	if s.stoppedStore == nil {
		return "", "", errors.New(awserrors.ErrorServerInternal)
	}
	instance, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil && !errors.Is(err, jetstream.ErrInvalidKey) {
		slog.ErrorContext(ctx, "StoppedInstanceConsole: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return "", "", errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil || !IsInstanceVisible(accountID, instance.AccountID) {
		return "", "", awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", instanceID)
	}
	return instance.LastNode, instance.Config.ConsoleLogPath, nil
}

// startLocalRecord answers a start for an instance this node holds locally but
// the stopped store does not, reading the record's state rather than its mere
// presence. Only an error-state record is started here: it is what a failed
// recovery leaves behind, it never reaches the stopped store, and refusing it
// as "already running" is what dead-ends the instance.
//
// Every other state stays a refusal. A local record in any startable state is
// a claim another caller is part-way through — it inserts the instance before
// it launches — so starting it here would put two launches on one volume.
func (s *InstanceServiceImpl) startLocalRecord(ctx context.Context, local *vm.VM, accountID string) (*StartStoppedInstanceOutput, error) {
	if !IsInstanceVisible(accountID, local.AccountID) {
		slog.WarnContext(ctx, "StartStoppedInstance: instance not visible",
			"instanceId", local.ID, "callerAccount", accountID, "ownerAccount", local.AccountID)
		return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", local.ID)
	}

	status := s.vmMgr.Status(local)
	switch status {
	case vm.StateError:
		slog.InfoContext(ctx, "StartStoppedInstance: starting an error-state record the stopped store does not hold",
			"instanceId", local.ID)
		if err := s.StartInstance(ctx, local, ec2v1.EC2InstanceCommand{ID: local.ID}); err != nil {
			return nil, err
		}
		return &StartStoppedInstanceOutput{Status: "running", InstanceID: local.ID}, nil
	case vm.StateTerminated:
		slog.WarnContext(ctx, "StartStoppedInstance: local record is terminated", "instanceId", local.ID)
		return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", local.ID)
	default:
		slog.WarnContext(ctx, "StartStoppedInstance: instance already being started locally",
			"instanceId", local.ID, "status", string(status))
		return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
	}
}

// StartStoppedInstance picks up a stopped instance from shared KV, re-launches
// it on this daemon node, then removes it from shared KV.
func (s *InstanceServiceImpl) StartStoppedInstance(ctx context.Context, input *StartStoppedInstanceInput, accountID string) (*StartStoppedInstanceOutput, error) {
	if input.InstanceID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "StartStoppedInstance: stopped store not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if s.resourceMgr == nil {
		slog.ErrorContext(ctx, "StartStoppedInstance: resource manager not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if s.vmMgr == nil {
		slog.ErrorContext(ctx, "StartStoppedInstance: vm manager not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	instance, err := s.stoppedStore.LoadStoppedInstance(input.InstanceID)
	if err != nil {
		slog.ErrorContext(ctx, "StartStoppedInstance: failed to load stopped instance", "instanceId", input.InstanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil {
		// No shared record, but this node may still hold a local one, and what
		// that record says decides the answer. A cross-node winner is invisible
		// here and falls through to NotFound.
		if local, ok := s.vmMgr.Get(input.InstanceID); ok {
			return s.startLocalRecord(ctx, local, accountID)
		}
		slog.WarnContext(ctx, "StartStoppedInstance: instance not found in shared KV", "instanceId", input.InstanceID)
		return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", input.InstanceID)
	}
	if instance.Status != vm.StateStopped {
		slog.ErrorContext(ctx, "StartStoppedInstance: instance not in stopped state", "instanceId", input.InstanceID, "status", instance.Status)
		return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
	}
	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "StartStoppedInstance: instance not visible",
			"instanceId", input.InstanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", input.InstanceID)
	}

	// The load balancer type is charged no volume slot, so an instance with a volume
	// starts on no node with it. A change of its type lets it start.
	if !instancetypes.OpensVolume(instance.InstanceType) && !instance.DirectBoot {
		slog.WarnContext(ctx, "StartStoppedInstance: an instance with a volume cannot start on an internal type",
			"instanceId", instance.ID, "instanceType", instance.InstanceType)
		return nil, errors.New(awserrors.ErrorInsufficientInstanceCapacity)
	}

	// Refuse a start this node cannot place before the claim changes the
	// record's intent. Allocate after the claim still decides, and its undo
	// covers capacity that goes in between.
	if it, ok := s.resourceMgr.InstanceTypes()[instance.InstanceType]; !ok || s.resourceMgr.CanAllocate(it, 1) < 1 {
		// A start with no root volume fails on that, not on capacity.
		if s.missingRootRequest(instance) {
			return nil, noRootVolumeError(instance)
		}
		slog.WarnContext(ctx, "StartStoppedInstance: no capacity on this node, refusing before the claim",
			"instanceId", instance.ID, "instanceType", instance.InstanceType)
		return nil, s.capacityRefusal(ctx, instance)
	}

	// Atomic claim: at most one caller across the cluster can win this race
	// — a forwarded call and this node's local fallback, or two nodes
	// racing the same forwarded call, both pass the checks above, but only
	// one succeeds here. The loser must not touch resourceMgr/vmMgr at
	// all, closing the double-start-onto-the-same-volume race. This also
	// replaces the plain Load used above as the record of truth going
	// forward: `instance` is reassigned to the freshest claimed value.
	instance, err = s.stoppedStore.ClaimStoppedInstance(input.InstanceID)
	if err != nil {
		if errors.Is(err, vm.ErrStoppedInstanceClaimed) {
			slog.WarnContext(ctx, "StartStoppedInstance: lost race to claim stopped instance",
				"instanceId", input.InstanceID)
			return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
		}
		slog.ErrorContext(ctx, "StartStoppedInstance: failed to claim stopped instance",
			"instanceId", input.InstanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Reset node-local fields that are stale after cross-node migration.
	if err := s.launchClaimedInstance(ctx, instance, func() { s.restoreClaimedStoppedInstance(ctx, instance) }); err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "Started stopped instance from shared KV", "instanceId", instance.ID)
	return &StartStoppedInstanceOutput{Status: "running", InstanceID: instance.ID}, nil
}

// unsealedCheckTimeout bounds the unsealed-writes check. It must stay well under
// the forwarder's wait for this node, or a wedged provider answers after the
// forwarder has already started the instance elsewhere. A var so tests shrink it.
var unsealedCheckTimeout = 5 * time.Second

// errInsufficientCapacity is the plain capacity refusal.
var errInsufficientCapacity = errors.New(awserrors.ErrorInsufficientInstanceCapacity)

// UnsealedWritesError is a capacity refusal from a node that still holds
// unsealed writes for the instance's volumes, or could not say whether it does.
// It reads as InsufficientInstanceCapacity everywhere; only the ec2.start
// forwarder looks for it, to refuse a start on a node with the older copy.
type UnsealedWritesError struct {
	InstanceID string
	Volumes    []string
	// CheckErr is set when the node could not read the markers.
	CheckErr error
}

func (e *UnsealedWritesError) Error() string { return awserrors.ErrorInsufficientInstanceCapacity }

func (e *UnsealedWritesError) Unwrap() error { return errInsufficientCapacity }

// capacityRefusal is the error a launch that cannot take the instance returns.
// When this node holds unsealed writes for the instance's volumes the refusal is
// typed, because the volumes would otherwise be opened elsewhere from the backend
// checkpoint. A check that cannot be made counts as held.
func (s *InstanceServiceImpl) capacityRefusal(ctx context.Context, instance *vm.VM) error {
	if s.unsealedChecker == nil {
		return errInsufficientCapacity
	}
	instance.EBSRequests.Mu.Lock()
	volumes := make([]string, 0, len(instance.EBSRequests.Requests))
	for _, req := range instance.EBSRequests.Requests {
		volumes = append(volumes, req.Name)
	}
	instance.EBSRequests.Mu.Unlock()
	if len(volumes) == 0 {
		return errInsufficientCapacity
	}

	checkCtx, cancel := context.WithTimeout(ctx, unsealedCheckTimeout)
	defer cancel()
	held, err := s.unsealedChecker.HoldsUnsealedWrites(checkCtx, s.nodeID, volumes)
	if err != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: could not check for unsealed writes, refusing to let the start fall back",
			"instanceId", instance.ID, "err", err)
		return &UnsealedWritesError{InstanceID: instance.ID, Volumes: volumes, CheckErr: err}
	}
	if len(held) == 0 {
		return errInsufficientCapacity
	}
	slog.WarnContext(ctx, "launchClaimedInstance: at capacity while holding unsealed writes",
		"instanceId", instance.ID, "volumes", held)
	return &UnsealedWritesError{InstanceID: instance.ID, Volumes: held}
}

// launchClaimedInstance runs an instance this node has already won the right
// to run, and is the whole of the launch both claims share.
//
// undo hands the record back to whoever should hold it if the launch does not
// happen, which is the one thing the two callers disagree about: an explicit
// start returns it to the stopped store, a recovery returns it to the node it
// was taken from.
func (s *InstanceServiceImpl) launchClaimedInstance(ctx context.Context, instance *vm.VM, undo func()) error {
	// Before anything is stamped or claimed, so the record handed back is the
	// one that was claimed.
	if err := s.vmMgr.CheckUEFIVarStore(ctx, instance); err != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: refusing to launch a UEFI instance without exactly one variable store",
			"instanceId", instance.ID, "err", err)
		undo()
		return errors.New(awserrors.ErrorServerInternal)
	}

	instance.ResetNodeLocalState()

	// AWS restamps LaunchTime on every start. The pending watchdog times a
	// launch from it, so a stale one terminates the instance mid-boot.
	if instance.Instance != nil {
		instance.Instance.LaunchTime = aws.Time(time.Now())
	}
	// A claimed instance has run before, so it must never be terminated by a
	// failure of this launch.
	instance.FirstLaunch = false

	if err := s.reconcileStartVolumes(ctx, instance); err != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: volumes cannot be reconciled", "instanceId", instance.ID, "err", err)
		undo()
		return err
	}

	instanceType, ok := s.resourceMgr.InstanceTypes()[instance.InstanceType]
	if !ok {
		slog.ErrorContext(ctx, "launchClaimedInstance: instance type not available on this node",
			"instanceId", instance.ID, "instanceType", instance.InstanceType)
		undo()
		return s.capacityRefusal(ctx, instance)
	}
	if err := s.resourceMgr.Allocate(instanceType); err != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: failed to allocate resources", "instanceId", instance.ID, "err", err)
		undo()
		return s.capacityRefusal(ctx, instance)
	}
	if instancetypes.OpensVolume(instance.InstanceType) {
		s.resourceMgr.BindExport(instance.ID)
	}

	// Add to local map + clear the stop intent before launch.
	instance.DesiredState = vm.DesiredRunning
	s.vmMgr.Insert(instance)

	// Reclaim the GPU count the instance type advertises, which is what the
	// instance was admitted against. A record holding a different number was
	// written by a build that took the count from somewhere else.
	gpuClaimed := false
	if instancetypes.IsGPUType(instanceType) {
		// Admission gates on the daemon's GPU manager, which is a different
		// field wired at a different moment. Starting a GPU type without a
		// claimer would hand the customer a running, GPU-less instance.
		if s.gpuClaimer == nil {
			slog.ErrorContext(ctx, "launchClaimedInstance: GPU type admitted with no GPU claimer wired",
				"instanceId", instance.ID, "instanceType", instance.InstanceType)
			s.resourceMgr.Deallocate(instanceType)
			s.vmMgr.Delete(instance.ID)
			undo()
			return s.capacityRefusal(ctx, instance)
		}
		profileName := instancetypes.MIGProfileFromType(aws.StringValue(instanceType.InstanceType))
		gpuCount := instancetypes.GPUCountForType(instance.InstanceType)
		if recorded := len(instance.GPUAttachments); recorded > 0 && recorded != gpuCount {
			slog.WarnContext(ctx, "launchClaimedInstance: recorded GPU count differs from the instance type",
				"instanceId", instance.ID, "instanceType", instance.InstanceType,
				"recorded", recorded, "reclaiming", gpuCount)
		}
		attachments, gpuErr := s.gpuClaimer.Claim(instance.ID, profileName, gpuCount)
		if gpuErr == nil && len(attachments) != gpuCount {
			slog.ErrorContext(ctx, "launchClaimedInstance: GPU claim returned the wrong count",
				"instanceId", instance.ID, "requested", gpuCount, "got", len(attachments))
			if relErr := s.gpuClaimer.Release(instance.ID); relErr != nil {
				slog.ErrorContext(ctx, "launchClaimedInstance: GPU release after short claim failed",
					"instanceId", instance.ID, "err", relErr)
			}
			gpuErr = errors.New("GPU claim returned fewer GPUs than the instance type requires")
		}
		if gpuErr != nil {
			slog.ErrorContext(ctx, "launchClaimedInstance: GPU claim failed", "instanceId", instance.ID, "count", gpuCount, "err", gpuErr)
			s.resourceMgr.Deallocate(instanceType)
			s.vmMgr.Delete(instance.ID)
			undo()
			return s.capacityRefusal(ctx, instance)
		}
		instance.GPUAttachments = attachments
		gpuClaimed = true
		slog.InfoContext(ctx, "GPUs claimed for instance", "instanceId", instance.ID,
			"count", len(attachments), "attachments", attachments)
	}

	// Before Run, so a pool with nothing left refuses the start instead of
	// booting a guest the customer cannot reach.
	startAddr, err := s.reassignAutoAssignedPublicIP(ctx, instance)
	if err != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: public IP allocation failed — refusing the start",
			"instanceId", instance.ID, "err", err)
		if gpuClaimed {
			if relErr := s.gpuClaimer.Release(instance.ID); relErr != nil {
				slog.ErrorContext(ctx, "launchClaimedInstance: GPU release failed after address allocation failure",
					"instanceId", instance.ID, "err", relErr)
			}
		}
		s.resourceMgr.Deallocate(instanceType)
		s.vmMgr.Delete(instance.ID)
		undo()
		return errors.New(awserrors.ValidErrorCodeFromError(err))
	}

	// The record names on-host state by path, and this host is not the one that
	// wrote it. A system instance whose boot blobs are not rebuilt here is handed
	// paths that exist only on the node it is being recovered from, so it either
	// refuses to start or starts with no network configuration at all.
	launchErr := s.vmMgr.PrepareRelaunch(instance)
	if launchErr != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: could not rebuild this node's copy of the instance's boot state",
			"instanceId", instance.ID, "managedBy", instance.ManagedBy, "err", launchErr)
	} else {
		launchErr = s.vmMgr.Run(ctx, instance)
	}
	if err := launchErr; err != nil {
		slog.ErrorContext(ctx, "launchClaimedInstance: relaunch failed", "instanceId", instance.ID, "err", err)
		s.rollbackStartPublicIP(ctx, instance, startAddr)
		if gpuClaimed {
			if relErr := s.gpuClaimer.Release(instance.ID); relErr != nil {
				slog.ErrorContext(ctx, "launchClaimedInstance: GPU release failed after launch failure",
					"instanceId", instance.ID, "err", relErr)
			}
		}
		// Through the one return point, since a fence during the launch may have returned it.
		s.vmMgr.ReleaseCharge(instance)
		s.vmMgr.Delete(instance.ID)
		undo()
		if refusal := volumeHeldElsewhereError(err); refusal != nil {
			return refusal
		}
		// A live node holds the variable store, so another node may take it.
		if errors.Is(err, vm.ErrUEFIClaimHeld) {
			return s.capacityRefusal(ctx, instance)
		}
		return errors.New(awserrors.ErrorServerInternal)
	}

	s.vmMgr.LogGuestDeviceMap(instance)

	return nil
}

// RecoverInstance launches an instance whose record this node has already
// claimed from a node that stopped heartbeating.
//
// It makes no decision of its own: the claim decided who launches, and the
// volume leases decide whether the launch may proceed. A refusal because the
// old owner still holds a lease is ordinary and retryable — it means the
// source's own self-fence has not finished yet — so it is returned as-is for
// the caller to try again rather than turned into a failure.
func (s *InstanceServiceImpl) RecoverInstance(ctx context.Context, instance *vm.VM, undo func()) error {
	if s.resourceMgr == nil || s.vmMgr == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}

	// The record was written by a node that never got to stop the instance, so
	// it still says running and a launch would read that as a terminate racing
	// it. Pending is the same shape a drain-stop leaves behind, which restore
	// already relaunches from.
	instance.Status = vm.StatePending
	return s.launchClaimedInstance(ctx, instance, undo)
}

// volumeHeldElsewhereError converts a mount the EBS provider refused with its
// held-elsewhere code into IncorrectState naming the holder, wrapping
// ec2v1.ErrVolumeHeldElsewhere, and returns nil for anything else.
func volumeHeldElsewhereError(err error) error {
	if !errors.Is(err, ebsprovider.ErrVolumeHeldElsewhere) {
		return nil
	}
	return fmt.Errorf("%w: %w", ec2v1.ErrVolumeHeldElsewhere,
		awserrors.Errorf(awserrors.ErrorIncorrectState, "%s", err.Error()))
}

// restoreClaimedStoppedInstance writes a claimed instance back as stopped after
// a failed start. It writes once: a retry after a write that landed could
// overwrite a newer claim. The caller has an error to return, so this only logs.
func (s *InstanceServiceImpl) restoreClaimedStoppedInstance(ctx context.Context, instance *vm.VM) {
	if err := s.stoppedStore.WriteStoppedInstance(instance.ID, instance); err != nil {
		slog.ErrorContext(ctx, "StartStoppedInstance: failed to restore claimed instance to shared KV after downstream failure",
			"instanceId", instance.ID, "err", err)
	}
}

// TerminateStoppedInstance terminates a stopped instance: deletes its volumes,
// releases its public IP and ENI, and moves it to the terminated KV bucket.
func (s *InstanceServiceImpl) TerminateStoppedInstance(ctx context.Context, input *TerminateStoppedInstanceInput, accountID string) (*TerminateStoppedInstanceOutput, error) {
	if input.InstanceID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "TerminateStoppedInstance: stopped store not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	instance, err := s.stoppedStore.LoadStoppedInstance(input.InstanceID)
	if err != nil {
		slog.ErrorContext(ctx, "TerminateStoppedInstance: failed to load stopped instance", "instanceId", input.InstanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if instance == nil {
		slog.WarnContext(ctx, "TerminateStoppedInstance: instance not found in shared KV", "instanceId", input.InstanceID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}
	if instance.Status != vm.StateStopped {
		slog.ErrorContext(ctx, "TerminateStoppedInstance: instance not in stopped state", "instanceId", input.InstanceID, "status", instance.Status)
		return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
	}
	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "TerminateStoppedInstance: instance not visible",
			"instanceId", input.InstanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	if instance.IsTerminationProtected() {
		slog.WarnContext(ctx, "TerminateStoppedInstance: instance has termination protection",
			"instanceId", input.InstanceID)
		return nil, terminationProtectedError(input.InstanceID)
	}

	s.deleteInstanceVolumes(ctx, instance, input.InstanceID)
	s.releaseInstancePublicIP(ctx, instance, input.InstanceID)
	s.deleteInstanceENI(ctx, instance, input.InstanceID)
	hasUEFIStore := s.stampUEFIStoreTeardown(ctx, instance)

	// Write to terminated KV FIRST so the instance is visible in DescribeInstances.
	// If this fails the instance stays in the stopped bucket — safe to retry.
	instance.Status = vm.StateTerminated
	stampUserInitiatedShutdown(instance.Instance, time.Now().UTC())
	if err := s.stoppedStore.WriteTerminatedInstance(input.InstanceID, instance); err != nil {
		slog.ErrorContext(ctx, "TerminateStoppedInstance: failed to write to terminated KV, aborting", "instanceId", input.InstanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Marked only once the terminate is durable: a stopped instance whose
	// terminate failed keeps its store. A failed mark leaves the teardown entry
	// pending, from which the store reaper completes it.
	if hasUEFIStore {
		if _, err := s.uefiStores.MarkDeleting(ctx, input.InstanceID); err != nil {
			slog.WarnContext(ctx, "TerminateStoppedInstance: failed to record UEFI variable store for deletion",
				"instanceId", input.InstanceID, "err", err)
		}
	}

	// Now safe to remove from stopped KV. Retry once on failure so the instance
	// doesn't appear in both buckets.
	if err := s.stoppedStore.DeleteStoppedInstance(input.InstanceID); err != nil {
		slog.WarnContext(ctx, "TerminateStoppedInstance: first stopped KV delete failed, retrying",
			"instanceId", input.InstanceID, "err", err)
		if retryErr := s.stoppedStore.DeleteStoppedInstance(input.InstanceID); retryErr != nil {
			slog.ErrorContext(ctx, "TerminateStoppedInstance: stopped KV delete failed after retry, instance may appear in both buckets",
				"instanceId", input.InstanceID, "err", retryErr)
		}
	}

	s.deleteCentralInstanceTags(ctx, input.InstanceID, instance.AccountID)

	slog.InfoContext(ctx, "Terminated stopped instance from shared KV", "instanceId", input.InstanceID)
	return &TerminateStoppedInstanceOutput{Status: "terminated", InstanceID: input.InstanceID}, nil
}

// stampUEFIStoreTeardown records the UEFI store teardown entry the terminated
// record carries, and reports whether the instance has a store to mark. An
// unreadable bucket is stamped failed, which the store reaper resolves.
func (s *InstanceServiceImpl) stampUEFIStoreTeardown(ctx context.Context, instance *vm.VM) bool {
	if s.uefiStores == nil {
		return false
	}
	has, err := s.uefiStores.Exists(ctx, instance.ID)
	state := vm.TeardownPending
	switch {
	case err != nil:
		slog.WarnContext(ctx, "TerminateStoppedInstance: failed to read UEFI store record", "instanceId", instance.ID, "err", err)
		state = vm.TeardownFailed
	case !has:
		return false
	}
	if instance.Teardown == nil {
		instance.Teardown = make(map[string]string)
	}
	instance.Teardown[vm.TeardownUEFI] = string(state)
	return has
}

func (s *InstanceServiceImpl) deleteInstanceVolumes(ctx context.Context, instance *vm.VM, instanceID string) {
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()

	// Tracks whether every DeleteOnTermination volume was actually deleted, so
	// Teardown[vm.TeardownVolumes] below mirrors markTeardownResult's
	// done/failed semantics (runtime/compute/vm/teardown.go) — the same mark the
	// running-instance path already stamps via terminateCleanup. Without this,
	// TerminateStoppedInstance never touches Teardown at all, so
	// daemon.leakedVolumeInstances() and VolumeLeakReaper can never see a
	// stopped-path delete failure.
	var lastErr error

	// A volume whose seal failed at stop is still exported on the node that
	// stopped it, so clearing its attachment owes that node an unpublish.
	owedFor := func(volumeID string) OwedUnpublish {
		if instance.LastNode == "" || !slices.Contains(instance.UnpublishOwed, volumeID) {
			return OwedUnpublish{}
		}
		return OwedUnpublish{NodeID: instance.LastNode, InstanceID: instance.ID}
	}

	for _, ebsRequest := range instance.EBSRequests.Requests {
		// No release creates an EFI request and start refuses one, so nothing
		// serves it; its objects go with the root volume or the orphan report.
		if ebsRequest.EFI {
			slog.WarnContext(ctx, "TerminateStoppedInstance: skipping leftover EFI volume request",
				"name", ebsRequest.Name, "instanceId", instanceID)
			continue
		}

		// User-visible volumes: DeleteOnTermination=false survives terminate, but
		// terminate still implies detach (AWS semantics) for every volume, Boot or
		// not. Unmount clears a non-Boot attachment only when the seal succeeded,
		// so a volume whose seal failed is still attached to an instance that is
		// about to stop existing.
		if !ebsRequest.DeleteOnTermination {
			slog.InfoContext(ctx, "TerminateStoppedInstance: volume has DeleteOnTermination=false, detaching without deleting", "name", ebsRequest.Name)
			if s.volumeDeleter == nil {
				slog.WarnContext(ctx, "TerminateStoppedInstance: volume deleter not configured, skipping detach", "name", ebsRequest.Name)
				lastErr = errors.New("volume deleter not configured")
				continue
			}
			// A volume already gone is the detach's own goal, not a failure.
			if err := s.volumeDeleter.DetachVolumeOnTerminate(ctx, ebsRequest.Name, instance.AccountID, instance.ID, owedFor(ebsRequest.Name)); err != nil &&
				!awserrors.IsNotFound(err) && !objectstore.IsNoSuchKeyError(err) {
				slog.ErrorContext(ctx, "TerminateStoppedInstance: failed to detach volume", "name", ebsRequest.Name, "err", err)
				lastErr = err
			}
			continue
		}

		slog.InfoContext(ctx, "TerminateStoppedInstance: deleting volume with DeleteOnTermination=true", "name", ebsRequest.Name)
		if s.volumeDeleter == nil {
			slog.WarnContext(ctx, "TerminateStoppedInstance: volume deleter not configured, skipping", "name", ebsRequest.Name)
			lastErr = errors.New("volume deleter not configured")
			continue
		}
		// Terminate implies detach: DeleteVolumeOnTerminate clears the stale
		// AttachedInstance left over from Stop (Unmount deliberately never
		// clears a Boot volume, runtime/daemon/vm_adapters.go) before deleting, so
		// DeleteVolume's in-use guard does not reject an otherwise-legitimate
		// delete. The resulting error is surfaced into lastErr, not swallowed.
		if err := s.volumeDeleter.DeleteVolumeOnTerminate(ctx, ebsRequest.Name, instance.AccountID, instance.ID, owedFor(ebsRequest.Name)); err != nil {
			slog.ErrorContext(ctx, "TerminateStoppedInstance: failed to delete volume", "name", ebsRequest.Name, "err", err)
			lastErr = err
		}
	}

	if instance.Teardown == nil {
		instance.Teardown = make(map[string]string)
	}
	instance.Teardown[vm.TeardownVolumes] = string(vm.TeardownDone)
	if lastErr != nil {
		instance.Teardown[vm.TeardownVolumes] = string(vm.TeardownFailed)
	}

	_ = instanceID
}

// allocatePublicIP allocates an auto-assigned public IP for a new ENI. A node
// whose external IPAM never initialised has no allocator wired: report no
// capacity so the caller aborts rather than booting an unreachable instance.
func (s *InstanceServiceImpl) allocatePublicIP(ctx context.Context, eniID, instanceID string) (string, string, error) {
	if s.ipAllocator == nil {
		return "", "", fmt.Errorf("no public IP allocator on this node: %w", errors.New(awserrors.ErrorInsufficientAddressCapacity))
	}
	region := ""
	az := ""
	if s.config != nil {
		region = s.config.Region
		az = s.config.AZ
	}
	return s.ipAllocator.AllocateIP(ctx, region, az, ec2vpc.PurposeENIPublic, "", eniID, instanceID)
}

// reassignAutoAssignedPublicIP gives a starting instance the fresh address AWS
// would. The one it had went back to its pool when it stopped, so an address is
// taken here and stamped everywhere the datapath reads it.
//
// It does nothing unless the stop actually released one, which is what keeps an
// instance that never had a public address, one holding an Elastic IP, and one
// stopped by a build that predates this from being handed an address on start.
// An exhausted pool is returned as an error so the caller refuses the start
// rather than booting a guest the customer cannot reach.
//
// The address fields are written under the manager lock, and only on the record
// this start holds. An address that came out of the pool is returned, and only
// that lease may be handed back by rollbackStartPublicIP.
func (s *InstanceServiceImpl) reassignAutoAssignedPublicIP(ctx context.Context, instance *vm.VM) (*startAddress, error) {
	var owed, held bool
	var accountID, eniID string
	// An absent record is left to the launch, which reports it as not found.
	found := s.vmMgr.UpdateState(instance.ID, func(v *vm.VM) {
		held = v == instance
		owed = held && v.AutoAssignPublicIP && v.PublicIP == "" && v.ENIId != ""
		accountID, eniID = v.AccountID, v.ENIId
	})
	if found && !held {
		return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
	}
	if !owed {
		return nil, nil
	}
	// The flag is cleared only once the instance is holding an address, so a
	// refused start stays owed one and the retry does not bring it up with none.
	eni, err := s.eniInfoForStart(ctx, accountID, eniID)
	if err != nil {
		return nil, err
	}

	// The stop clears the ENI's address, so one here is an Elastic IP associated
	// while the instance was stopped, or a clear that failed. Only then is the
	// association scan worth its cost. An EIP is adopted and nothing is allocated.
	if eni.PublicIpAddress != "" {
		owned, eipErr := s.eniCreator.ENIHasEIP(ctx, accountID, eniID)
		if eipErr != nil {
			return nil, fmt.Errorf("check EIP association for %s: %w", eniID, eipErr)
		}
		if owned {
			s.setStartAddress(instance, eni.PublicIpAddress, eni.PublicIpPool)
			slog.InfoContext(ctx, "StartStoppedInstance: instance starts on the Elastic IP associated to its interface",
				"instanceId", instance.ID, "eniId", eniID, "publicIp", eni.PublicIpAddress)
			return nil, nil
		}
	}

	publicIP, poolName, err := s.allocatePublicIP(ctx, eniID, instance.ID)
	if err != nil {
		return nil, fmt.Errorf("allocate public IP for %s: %w", instance.ID, err)
	}
	addr := &startAddress{accountID: accountID, eniID: eniID, ip: publicIP, pool: poolName,
		vpcID: eni.VpcID, privateIP: eni.PrivateIpAddress, mac: eni.MacAddress}
	// The reconciler builds the NAT rule from the ENI record, so an address the
	// record does not hold is an address nothing routes: refuse the start. The
	// write goes only over the address read above, so an Elastic IP stamped since is kept.
	swapped, err := s.eniCreator.SwapENIPublicIP(ctx, accountID, eniID, eni.PublicIpAddress, publicIP, poolName)
	switch {
	case err != nil:
		s.releaseStartLease(ctx, addr)
		return nil, fmt.Errorf("record public IP on ENI %s: %w", eniID, err)
	case !swapped:
		s.releaseStartLease(ctx, addr)
		slog.WarnContext(ctx, "StartStoppedInstance: the interface took another address during the start, refusing it",
			"instanceId", instance.ID, "eniId", eniID)
		return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
	}
	if natErr := projection.New(s.natsConn).AddNAT(addr.vpcID, publicIP, addr.privateIP,
		topology.Port(eniID), addr.mac); natErr != nil {
		// Neutralise before releasing in case the timeout committed the rule.
		s.giveBackStartAddress(ctx, addr)
		return nil, natErr
	}

	switch s.setStartAddress(instance, publicIP, poolName) {
	case startAddressSet:
		slog.InfoContext(ctx, "StartStoppedInstance: auto-assigned a new public IP",
			"instanceId", instance.ID, "publicIp", publicIP, "pool", poolName)
		return addr, nil
	case startAddressKept:
		// An AssociateAddress landed first; the instance keeps what it gave.
		s.giveBackStartAddress(ctx, addr)
		return nil, nil
	default:
		s.giveBackStartAddress(ctx, addr)
		return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
	}
}

// startAddress is a pool address one start took, with what is needed to give
// it back without touching an address another request wrote since.
type startAddress struct {
	accountID, eniID, ip, pool string
	vpcID, privateIP, mac      string
}

type startAddressResult int

const (
	startAddressGone startAddressResult = iota
	startAddressKept
	startAddressSet
)

// setStartAddress writes ip to the record this start holds, if it still has
// no address. It reports whether the record was gone or replaced, already had
// an address, or took ip.
func (s *InstanceServiceImpl) setStartAddress(instance *vm.VM, ip, pool string) startAddressResult {
	result := startAddressGone
	s.vmMgr.UpdateState(instance.ID, func(v *vm.VM) {
		switch {
		case v != instance:
		case v.PublicIP != "":
			result = startAddressKept
		default:
			v.PublicIP = ip
			v.PublicIPPool = pool
			v.AutoAssignPublicIP = false
			if v.Instance != nil {
				v.Instance.PublicIpAddress = aws.String(ip)
			}
			result = startAddressSet
		}
	})
	return result
}

// eniInfoForStart reads the interface a start is bringing back up. The stored
// instance carries the launch-time copy, which a cross-node start and an EIP
// associated while stopped both outdate, so the record is read fresh.
func (s *InstanceServiceImpl) eniInfoForStart(ctx context.Context, accountID, eniID string) (*ENIInfo, error) {
	if s.eniCreator == nil {
		return nil, fmt.Errorf("no ENI service on this node: %w", errors.New(awserrors.ErrorServerInternal))
	}
	eni, err := s.eniCreator.GetENI(ctx, accountID, eniID)
	if err != nil {
		return nil, fmt.Errorf("read ENI %s: %w", eniID, err)
	}
	return eni, nil
}

// rollbackStartPublicIP returns the address a start took when the launch that
// followed failed, so a refused start does not cost the pool a slot per attempt.
// The instance stays owed an address unless another request gave it one.
func (s *InstanceServiceImpl) rollbackStartPublicIP(ctx context.Context, instance *vm.VM, addr *startAddress) {
	if addr == nil {
		return
	}
	s.giveBackStartAddress(ctx, addr)
	s.vmMgr.UpdateState(instance.ID, func(v *vm.VM) {
		if v != instance || v.PublicIP != addr.ip {
			return
		}
		v.PublicIP = ""
		v.PublicIPPool = ""
		v.AutoAssignPublicIP = true
		if v.Instance != nil {
			v.Instance.PublicIpAddress = nil
			v.Instance.PublicDnsName = nil
		}
	})
}

// giveBackStartAddress removes the NAT rule for a start's address, clears the
// ENI only while it still names that address, and releases the lease.
func (s *InstanceServiceImpl) giveBackStartAddress(ctx context.Context, addr *startAddress) {
	projection.New(s.natsConn).RemoveNAT(addr.vpcID, addr.ip, addr.privateIP, topology.Port(addr.eniID), addr.mac)
	if _, err := s.eniCreator.SwapENIPublicIP(ctx, addr.accountID, addr.eniID, addr.ip, "", ""); err != nil {
		slog.WarnContext(ctx, "StartStoppedInstance: failed to clear the start's public IP from the ENI",
			"eniId", addr.eniID, "publicIp", addr.ip, "err", err)
	}
	s.releaseStartLease(ctx, addr)
}

// releaseStartLease returns a start's address to its pool. The release is
// scoped to the ENI, so an address the pool has since given out is not freed.
func (s *InstanceServiceImpl) releaseStartLease(ctx context.Context, addr *startAddress) {
	if s.ipReleaser == nil {
		return
	}
	if err := s.ipReleaser.ReleaseIP(ctx, addr.pool, addr.ip, addr.eniID); err != nil {
		slog.WarnContext(ctx, "StartStoppedInstance: failed to release the start's public IP",
			"publicIp", addr.ip, "pool", addr.pool, "err", err)
	}
}

// rollbackAutoAssignedPublicIP unwinds a failed auto-assign: clears the ENI
// public IP record, releases the IPAM lease, then detaches and deletes the ENI.
func (s *InstanceServiceImpl) rollbackAutoAssignedPublicIP(ctx context.Context, accountID, instanceID, eniID, publicIP, poolName string) {
	_ = s.releaseAutoAssignedPublicIP(ctx, accountID, eniID, publicIP, poolName)
	_ = s.detachAndDeleteENI(ctx, accountID, instanceID, eniID, true)
}

// releaseAutoAssignedPublicIP clears the ENI's public IP record and returns the
// lease to its pool, reporting whether both steps landed. Clearing the record
// first is what keeps the ENI delete from releasing the same address again.
func (s *InstanceServiceImpl) releaseAutoAssignedPublicIP(ctx context.Context, accountID, eniID, publicIP, poolName string) bool {
	released := true
	if s.eniCreator != nil {
		if err := s.eniCreator.UpdateENIPublicIP(ctx, accountID, eniID, "", ""); err != nil {
			slog.WarnContext(ctx, "PrepareRunInstances: failed to clear ENI public IP during launch rollback",
				"eniId", eniID, "publicIp", publicIP, "err", err)
			released = false
		}
	}
	if s.ipReleaser != nil {
		if err := s.ipReleaser.ReleaseIP(ctx, poolName, publicIP, eniID); err != nil {
			slog.WarnContext(ctx, "PrepareRunInstances: failed to release public IP during launch rollback",
				"publicIp", publicIP, "pool", poolName, "err", err)
			released = false
		}
	}
	return released
}

// detachAndDeleteENI releases the interface a rolled-back launch is holding and
// reports whether it is safely gone. An auto-created ENI goes through the
// atomic detach-and-delete: the launch owns it, so force is right, and the
// single read is what stops a lagging replica rejecting the delete as in-use
// and stranding the very orphan this rollback exists to prevent. A
// caller-supplied ENI outlives the launch it was offered to, so it is detached
// only, matching DeleteOnTermination=false on the terminate sweep.
func (s *InstanceServiceImpl) detachAndDeleteENI(ctx context.Context, accountID, instanceID, eniID string, autoCreated bool) bool {
	if !autoCreated {
		if s.eniCreator == nil {
			slog.ErrorContext(ctx, "PrepareRunInstances: no ENI service wired — caller-supplied ENI left attached to an instance that never launched",
				"eniId", eniID, "instanceId", instanceID)
			return false
		}
		if err := s.eniCreator.DetachENI(ctx, accountID, eniID); err != nil {
			slog.ErrorContext(ctx, "PrepareRunInstances: failed to detach caller-supplied ENI during launch rollback",
				"eniId", eniID, "instanceId", instanceID, "err", err)
			return false
		}
		return true
	}

	if s.eniDeleter == nil {
		slog.ErrorContext(ctx, "PrepareRunInstances: no ENI deleter wired — auto-created ENI orphaned by launch rollback",
			"eniId", eniID, "instanceId", instanceID)
		return false
	}
	deleted, err := s.eniDeleter.DetachAndDeleteENI(ctx, accountID, eniID, true)
	if err != nil {
		// Not a warning: the interface survives, and it will refuse its
		// subnet's delete and then its VPC's until something reaps it.
		slog.ErrorContext(ctx, "PrepareRunInstances: failed to release auto-created ENI during launch rollback — interface orphaned",
			"eniId", eniID, "instanceId", instanceID, "err", err)
		return false
	}
	slog.InfoContext(ctx, "PrepareRunInstances: released auto-created ENI during launch rollback",
		"eniId", eniID, "instanceId", instanceID, "deleted", deleted)
	return true
}

// rollbackPreparedInstance unwinds the network resources a prepared instance
// holds when the batch is abandoned, in the reverse order they were taken: NAT
// rule, external address, then the interface itself. The VM needs no teardown —
// it is metadata the caller never received.
func (s *InstanceServiceImpl) rollbackPreparedInstance(ctx context.Context, accountID string, instance *vm.VM, autoCreatedENI bool) {
	if instance == nil || instance.ENIId == "" {
		return
	}
	rolledBack := true
	if instance.PublicIP != "" {
		vpcID := ""
		privateIP := ""
		if instance.Instance != nil {
			vpcID = aws.StringValue(instance.Instance.VpcId)
			privateIP = aws.StringValue(instance.Instance.PrivateIpAddress)
		}
		projection.New(s.natsConn).RemoveNAT(vpcID, instance.PublicIP, privateIP,
			topology.Port(instance.ENIId), instance.ENIMac)
		rolledBack = s.releaseAutoAssignedPublicIP(ctx, accountID, instance.ENIId, instance.PublicIP, instance.PublicIPPool)
	}
	// Evaluated before the &&: the interface must be released whether or not
	// the address came back.
	rolledBack = s.detachAndDeleteENI(ctx, accountID, instance.ID, instance.ENIId, autoCreatedENI) && rolledBack

	if !rolledBack {
		slog.ErrorContext(ctx, "PrepareRunInstances: prepared-instance rollback incomplete — ENI or address may be orphaned",
			"instanceId", instance.ID, "eniId", instance.ENIId,
			"publicIp", instance.PublicIP, "eniAutoCreated", autoCreatedENI)
		return
	}
	slog.InfoContext(ctx, "PrepareRunInstances: rolled back prepared instance",
		"instanceId", instance.ID, "eniId", instance.ENIId,
		"publicIp", instance.PublicIP, "eniAutoCreated", autoCreatedENI)
}

func (s *InstanceServiceImpl) releaseInstancePublicIP(ctx context.Context, instance *vm.VM, instanceID string) {
	if instance.PublicIP == "" || instance.PublicIPPool == "" || s.ipReleaser == nil {
		return
	}
	portName := topology.Port(instance.ENIId)
	vpcID := ""
	logicalIP := ""
	if instance.Instance != nil {
		if instance.Instance.VpcId != nil {
			vpcID = *instance.Instance.VpcId
		}
		if instance.Instance.PrivateIpAddress != nil {
			logicalIP = *instance.Instance.PrivateIpAddress
		}
	}
	projection.New(s.natsConn).RemoveNAT(vpcID, instance.PublicIP, logicalIP, portName, "")

	if err := s.ipReleaser.ReleaseIP(ctx, instance.PublicIPPool, instance.PublicIP, instance.ENIId); err != nil {
		slog.WarnContext(ctx, "TerminateStoppedInstance: failed to release public IP", "ip", instance.PublicIP, "pool", instance.PublicIPPool, "err", err)
	} else {
		slog.InfoContext(ctx, "TerminateStoppedInstance: released public IP", "ip", instance.PublicIP, "instanceId", instanceID)
	}
}

func (s *InstanceServiceImpl) deleteInstanceENI(ctx context.Context, instance *vm.VM, instanceID string) {
	if instance.ENIId != "" && s.eniDeleter != nil {
		// Detach first to clear the attachment record. A stopped instance's ENI may
		// still show Status=in-use/AttachmentId set; without the detach the
		// force=false DeleteNetworkInterface below fails the in-use InvalidParameterValue,
		// stranding the ENI record after the instance is already gone from the store
		// and blocking VPC/subnet delete. Best-effort: the delete is
		// the authoritative gate.
		if s.eniCreator != nil {
			if err := s.eniCreator.DetachENI(ctx, instance.AccountID, instance.ENIId); err != nil {
				slog.WarnContext(ctx, "TerminateStoppedInstance: failed to detach ENI before delete",
					"eni", instance.ENIId, "instanceId", instanceID, "err", err)
			}
		}
		_, err := s.eniDeleter.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
			NetworkInterfaceId: &instance.ENIId,
		}, instance.AccountID)
		switch {
		case err == nil,
			awserrors.IsErrorCode(err, awserrors.ErrorInvalidNetworkInterfaceIDNotFound),
			awserrors.IsErrorCode(err, awserrors.ErrorInvalidNetworkInterfaceNotFound):
			slog.InfoContext(ctx, "TerminateStoppedInstance: deleted ENI", "eni", instance.ENIId, "instanceId", instanceID)
		default:
			slog.ErrorContext(ctx, "TerminateStoppedInstance: failed to delete ENI", "eni", instance.ENIId, "err", err)
		}
	}

	s.releaseAttachedENIs(ctx, instance, instanceID)
}

// releaseAttachedENIs enumerates every ENI the KV still records against
// instanceID and releases each one, independent of instance.ENIId. Covers
// post-launch attachments (e.g. ECS awsvpc, direct AttachNetworkInterface)
// that never update the launch-time ENIId scalar. Best-effort and idempotent
// per ENI: one failure is logged and the sweep continues, so a re-run of
// terminate converges. DeleteOnTermination=false detaches only.
func (s *InstanceServiceImpl) releaseAttachedENIs(ctx context.Context, instance *vm.VM, instanceID string) {
	if s.eniCreator == nil || s.eniDeleter == nil {
		return
	}
	records, err := s.eniCreator.ListInstanceENIs(ctx, instance.AccountID, instance.ID)
	if err != nil {
		slog.WarnContext(ctx, "TerminateStoppedInstance: failed to enumerate attached ENIs",
			"instanceId", instanceID, "err", err)
		return
	}

	for _, record := range records {
		eniID := record.NetworkInterfaceID
		if err := s.eniCreator.DetachENI(ctx, instance.AccountID, eniID); err != nil {
			slog.WarnContext(ctx, "TerminateStoppedInstance: failed to detach attached ENI",
				"eni", eniID, "instanceId", instanceID, "err", err)
		}

		if !record.DeleteOnTermination {
			slog.InfoContext(ctx, "TerminateStoppedInstance: detached attached ENI, DeleteOnTermination=false",
				"eni", eniID, "instanceId", instanceID)
			continue
		}

		_, delErr := s.eniDeleter.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
			NetworkInterfaceId: &eniID,
		}, instance.AccountID)
		switch {
		case delErr == nil,
			awserrors.IsErrorCode(delErr, awserrors.ErrorInvalidNetworkInterfaceIDNotFound),
			awserrors.IsErrorCode(delErr, awserrors.ErrorInvalidNetworkInterfaceNotFound):
			slog.InfoContext(ctx, "TerminateStoppedInstance: deleted attached ENI", "eni", eniID, "instanceId", instanceID)
		default:
			slog.ErrorContext(ctx, "TerminateStoppedInstance: failed to delete attached ENI",
				"eni", eniID, "instanceId", instanceID, "err", delErr)
		}
	}
}

// DescribeInstanceAttribute returns a single requested attribute for an instance.
// Checks running instances first (in-memory), then falls back to stopped instances in KV.
func (s *InstanceServiceImpl) DescribeInstanceAttribute(ctx context.Context, input *ec2.DescribeInstanceAttributeInput, accountID string) (*ec2.DescribeInstanceAttributeOutput, error) {
	if input.InstanceId == nil || *input.InstanceId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if input.Attribute == nil || *input.Attribute == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	instanceID := *input.InstanceId
	attribute := *input.Attribute

	var instance *vm.VM
	if running, ok := s.vmMgr.Get(instanceID); ok {
		instance = running
	}

	if instance == nil {
		if s.stoppedStore == nil {
			slog.ErrorContext(ctx, "DescribeInstanceAttribute: stopped store not available")
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		stopped, err := s.stoppedStore.LoadStoppedInstance(instanceID)
		if err != nil {
			slog.ErrorContext(ctx, "DescribeInstanceAttribute: failed to load stopped instance",
				"instanceId", instanceID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		instance = stopped
	}

	if instance == nil {
		slog.WarnContext(ctx, "DescribeInstanceAttribute: instance not found",
			"instanceId", instanceID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	if !IsInstanceVisible(accountID, instance.AccountID) {
		slog.WarnContext(ctx, "DescribeInstanceAttribute: instance not visible",
			"instanceId", instanceID, "callerAccount", accountID, "ownerAccount", instance.AccountID)
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	output := &ec2.DescribeInstanceAttributeOutput{
		InstanceId: &instanceID,
	}

	switch attribute {
	case ec2.InstanceAttributeNameInstanceType:
		val := instance.InstanceType
		output.InstanceType = &ec2.AttributeValue{Value: &val}

	case ec2.InstanceAttributeNameUserData:
		// AWS returns user-data base64-encoded; RunInstancesInput.UserData is the
		// canonical base64 store, set at launch and kept in sync by Modify. An
		// instance with no user data carries no Value at all, not an empty one.
		output.UserData = &ec2.AttributeValue{}
		if instance.RunInstancesInput != nil && aws.StringValue(instance.RunInstancesInput.UserData) != "" {
			output.UserData.Value = aws.String(*instance.RunInstancesInput.UserData)
		}

	case ec2.InstanceAttributeNameDisableApiTermination:
		// Read under the manager lock so we serialise with a concurrent
		// ModifyInstanceAttribute writer. Inspect is a no-op race-wise for
		// stopped instances (no concurrent writers) but keeps the call site
		// uniform.
		var val bool
		s.vmMgr.Inspect(instance, func(v *vm.VM) {
			val = v.IsTerminationProtected()
		})
		output.DisableApiTermination = &ec2.AttributeBooleanValue{Value: &val}

	case ec2.InstanceAttributeNameDisableApiStop:
		val := false
		output.DisableApiStop = &ec2.AttributeBooleanValue{Value: &val}

	case ec2.InstanceAttributeNameInstanceInitiatedShutdownBehavior:
		val := ec2.ShutdownBehaviorStop
		output.InstanceInitiatedShutdownBehavior = &ec2.AttributeValue{Value: &val}

	case ec2.InstanceAttributeNameEbsOptimized:
		val := false
		output.EbsOptimized = &ec2.AttributeBooleanValue{Value: &val}

	case ec2.InstanceAttributeNameKernel:
		output.KernelId = &ec2.AttributeValue{}

	case ec2.InstanceAttributeNameRamdisk:
		output.RamdiskId = &ec2.AttributeValue{}

	case ec2.InstanceAttributeNameProductCodes:
		output.ProductCodes = []*ec2.ProductCode{}

	case ec2.InstanceAttributeNameSriovNetSupport:
		output.SriovNetSupport = &ec2.AttributeValue{Value: aws.String("simple")}

	case ec2.InstanceAttributeNameRootDeviceName:
		// Records written before launch stamped the field fall back to the
		// device every image boots from, as start and detach already do.
		root := ebsmetadata.RootDeviceName
		s.vmMgr.Inspect(instance, func(v *vm.VM) {
			if v.Instance != nil && aws.StringValue(v.Instance.RootDeviceName) != "" {
				root = aws.StringValue(v.Instance.RootDeviceName)
			}
		})
		output.RootDeviceName = &ec2.AttributeValue{Value: aws.String(root)}

	case ec2.InstanceAttributeNameBlockDeviceMapping:
		// Copied under the manager lock: attach and detach rewrite the slice.
		output.BlockDeviceMappings = []*ec2.InstanceBlockDeviceMapping{}
		s.vmMgr.Inspect(instance, func(v *vm.VM) {
			if v.Instance == nil {
				return
			}
			for _, m := range v.Instance.BlockDeviceMappings {
				if m == nil {
					continue
				}
				mCopy := *m
				if m.Ebs != nil {
					ebsCopy := *m.Ebs
					mCopy.Ebs = &ebsCopy
				}
				output.BlockDeviceMappings = append(output.BlockDeviceMappings, &mCopy)
			}
		})

	case ec2.InstanceAttributeNameEnclaveOptions:
		enabled := false
		s.vmMgr.Inspect(instance, func(v *vm.VM) {
			if v.Instance != nil && v.Instance.EnclaveOptions != nil {
				enabled = aws.BoolValue(v.Instance.EnclaveOptions.Enabled)
			}
		})
		output.EnclaveOptions = &ec2.EnclaveOptions{Enabled: aws.Bool(enabled)}

	case ec2.InstanceAttributeNameSourceDestCheck:
		val, err := s.instanceSourceDestCheck(ctx, instance)
		if err != nil {
			return nil, err
		}
		output.SourceDestCheck = &ec2.AttributeBooleanValue{Value: &val}

	case ec2.InstanceAttributeNameGroupSet:
		if instance.Instance != nil && len(instance.Instance.SecurityGroups) > 0 {
			output.Groups = instance.Instance.SecurityGroups
		} else {
			output.Groups = []*ec2.GroupIdentifier{}
		}

	default:
		// AWS lists enaSupport in the attribute enum yet refuses it here, with
		// this text, as it does any name it does not know.
		slog.WarnContext(ctx, "DescribeInstanceAttribute: unsupported attribute",
			"instanceId", instanceID, "attribute", attribute)
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"Value (%s) for parameter attribute is invalid. Unknown attribute.", attribute)
	}

	slog.InfoContext(ctx, "DescribeInstanceAttribute: completed",
		"instanceId", instanceID, "attribute", attribute, "accountID", accountID)
	return output, nil
}

// Terminated and error states are deliberately never surfaced: terminated
// matches AWS (drops from DescribeInstanceStatus shortly after termination);
// error is a Spinifex-internal state whose name is not a valid AWS state label.
var (
	describeInstanceStatusRunningOnly = map[vm.InstanceState]bool{vm.StateRunning: true}
	describeInstanceStatusAllIncluded = map[vm.InstanceState]bool{
		vm.StateRunning:      true,
		vm.StatePending:      true,
		vm.StateProvisioning: true,
		vm.StateStopping:     true,
		vm.StateStopped:      true,
		vm.StateShuttingDown: true,
	}
)

// hostHealthReporter is an optional capability on the resource manager that
// reports node-level memory pressure, surfaced as DescribeInstanceStatus
// SystemStatus. Implemented by daemon.ResourceManager.
type hostHealthReporter interface {
	HostUnderMemoryPressure() bool
}

// hostUnderMemoryPressure reports whether the node is under memory pressure when
// the resource manager supports the check, false otherwise (fail open).
func (s *InstanceServiceImpl) hostUnderMemoryPressure() bool {
	if hr, ok := s.resourceMgr.(hostHealthReporter); ok {
		return hr.HostUnderMemoryPressure()
	}
	return false
}

// az is passed rather than read from config because a cache-backed caller
// projects a record owned by another node, whose AZ is on the record.
func buildInstanceStatus(v *vm.VM, systemImpaired bool, az string) *ec2.InstanceStatus {
	state := &ec2.InstanceState{}
	if info, ok := vm.EC2APIState(v.Status); ok {
		state.SetCode(info.Code)
		state.SetName(info.Name)
	} else {
		state.SetCode(vm.EC2StateCodes[vm.StatePending].Code)
		state.SetName(vm.EC2StateCodes[vm.StatePending].Name)
	}

	status, reachability, impairedSince := instanceHealthSummary(v)

	instDetail := &ec2.InstanceStatusDetails{
		Name:   aws.String(reachabilityDetailName),
		Status: aws.String(reachability),
	}
	if impairedSince != nil {
		instDetail.ImpairedSince = impairedSince
	}

	// SystemStatus reflects host/node health, independent of the VM process: a
	// running VM's host is reachable unless under memory pressure. A guest held
	// on a backend I/O error is an infrastructure fault rather than a guest one,
	// which is the distinction this check exists to draw. So is a guest whose
	// public address the cloud underneath is not delivering here: it answers on
	// its private address and on nothing else, and reporting that as healthy is
	// the one outcome worse than reporting it as down.
	systemStatus, systemReach := instanceStatusOK, instanceStatusPassed
	addressDark := !v.Health.AddressUnreachableSince.IsZero()
	switch {
	case v.Status != vm.StateRunning:
		systemStatus, systemReach = instanceStatusNotApplicable, instanceStatusNotApplicable
	case systemImpaired, v.Health.IOErrorResumes > 0, addressDark:
		systemStatus, systemReach = instanceStatusImpaired, instanceStatusFailed
	}

	sysDetail := &ec2.InstanceStatusDetails{
		Name:   aws.String(reachabilityDetailName),
		Status: aws.String(systemReach),
	}
	if addressDark && v.Status == vm.StateRunning {
		since := v.Health.AddressUnreachableSince
		sysDetail.ImpairedSince = &since
	}

	return &ec2.InstanceStatus{
		AvailabilityZone: aws.String(az),
		InstanceId:       aws.String(v.ID),
		InstanceState:    state,
		InstanceStatus:   statusSummary(status, instDetail),
		SystemStatus:     statusSummary(systemStatus, sysDetail),
	}
}

// statusSummary omits the detail of a not-applicable check, as AWS does.
func statusSummary(status string, detail *ec2.InstanceStatusDetails) *ec2.InstanceStatusSummary {
	summary := &ec2.InstanceStatusSummary{Status: aws.String(status)}
	if status != instanceStatusNotApplicable {
		summary.Details = []*ec2.InstanceStatusDetails{detail}
	}
	return summary
}

// instanceInitializingGrace is the post-launch window during which a running VM
// reports initializing, matching AWS's status-check grace period.
const instanceInitializingGrace = 2 * time.Minute

// instanceHealthSummary maps a VM's runtime and QMP health into AWS
// InstanceStatus fields: the status label, the reachability detail status, and
// an optional ImpairedSince timestamp. Only running VMs carry real health; all
// other states are not-applicable per AWS behavior.
func instanceHealthSummary(v *vm.VM) (status, reachability string, impairedSince *time.Time) {
	if v.Status != vm.StateRunning {
		return instanceStatusNotApplicable, instanceStatusNotApplicable, nil
	}

	// QMP unresponsive past the failure gate → impaired/failed.
	if v.Health.QMPConsecutiveFailures >= vm.QMPMaxConsecutiveFailures {
		var impPtr *time.Time
		if !v.Health.ImpairedSince.IsZero() {
			since := v.Health.ImpairedSince
			impPtr = &since
		}
		return instanceStatusImpaired, instanceStatusFailed, impPtr
	}

	// Paused by werror=stop on a backend I/O error. The counter is cleared the
	// moment a poll sees the guest running again, so this reports for exactly
	// as long as the guest is actually held.
	if v.Health.IOErrorResumes > 0 {
		var impPtr *time.Time
		if !v.Health.IOErrorSince.IsZero() {
			since := v.Health.IOErrorSince
			impPtr = &since
		}
		return instanceStatusImpaired, instanceStatusFailed, impPtr
	}

	// Grace period: freshly launched VMs report initializing until reachable.
	if v.Instance != nil && v.Instance.LaunchTime != nil &&
		time.Since(*v.Instance.LaunchTime) < instanceInitializingGrace {
		return instanceStatusInitializing, instanceStatusInitializing, nil
	}

	return instanceStatusOK, instanceStatusPassed, nil
}

const (
	instanceStatusOK            = "ok"
	instanceStatusPassed        = "passed"
	instanceStatusNotApplicable = "not-applicable"
	instanceStatusImpaired      = "impaired"
	instanceStatusFailed        = "failed"
	instanceStatusInitializing  = "initializing"
	reachabilityDetailName      = "reachability"
)

func instanceStatusMatchesFilters(v *vm.VM, is *ec2.InstanceStatus, filters map[string][]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			continue
		}
		var field string
		switch name {
		case "availability-zone":
			if is.AvailabilityZone != nil {
				field = *is.AvailabilityZone
			}
		case "instance-state-name":
			if is.InstanceState != nil && is.InstanceState.Name != nil {
				field = *is.InstanceState.Name
			}
		case "instance-state-code":
			if is.InstanceState != nil && is.InstanceState.Code != nil {
				field = strconv.FormatInt(*is.InstanceState.Code, 10)
			}
		default:
			return false
		}
		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	if v.Instance != nil {
		tags := awsfilters.EC2TagsToMap(v.Instance.Tags)
		return awsfilters.MatchesTags(filters, tags)
	}
	return awsfilters.MatchesTags(filters, nil)
}

// DescribeInstanceStatus returns per-VM status entries for VMs on this node
// visible to the caller. Stopped instances come from the gateway's KV query,
// not this handler.
func (s *InstanceServiceImpl) DescribeInstanceStatus(ctx context.Context, input *ec2.DescribeInstanceStatusInput, accountID string) (*ec2.DescribeInstanceStatusOutput, error) {
	slog.InfoContext(ctx, "Processing DescribeInstanceStatus request from this node", "accountID", accountID)

	selection, err := ParseStatusSelection(input, accountID)
	if err != nil {
		return nil, err
	}

	// SystemStatus is node-wide: evaluate host memory pressure once per request
	// rather than per instance.
	opts := StatusOptions{SystemImpaired: s.hostUnderMemoryPressure(), AZ: s.config.AZ}

	var statuses []*ec2.InstanceStatus
	s.vmMgr.View(func(vms map[string]*vm.VM) {
		for _, v := range vms {
			if is := selection.StatusFor(v, opts); is != nil {
				statuses = append(statuses, is)
			}
		}
	})

	slog.InfoContext(ctx, "DescribeInstanceStatus completed", "count", len(statuses))
	return &ec2.DescribeInstanceStatusOutput{InstanceStatuses: statuses}, nil
}

// DetachVolumeFromStopped removes a data volume from a stopped instance's
// record, so a later start no longer attaches it. It does not touch the
// volume's own state; the caller releases that once the record is clean. The
// device the volume held comes back on the attachment.
func (s *InstanceServiceImpl) DetachVolumeFromStopped(ctx context.Context, input *ec2.DetachVolumeInput, accountID string) (*ec2.VolumeAttachment, error) {
	if input == nil || aws.StringValue(input.InstanceId) == "" || aws.StringValue(input.VolumeId) == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if s.stoppedStore == nil {
		slog.ErrorContext(ctx, "DetachVolumeFromStopped: stopped store not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	instanceID, volumeID := *input.InstanceId, *input.VolumeId

	stored, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil {
		slog.ErrorContext(ctx, "DetachVolumeFromStopped: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if stored == nil || !IsInstanceVisible(accountID, stored.AccountID) {
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	req, ok := findVolumeRequest(stored, volumeID)
	if !ok {
		return nil, errors.New(awserrors.ErrorIncorrectState)
	}
	if req.EFI {
		return nil, errors.New(awserrors.ErrorOperationNotPermitted)
	}

	var removed bool
	_, err = s.stoppedStore.UpdateStoppedInstance(instanceID, func(v *vm.VM) {
		removed = removeVolumeFromRecord(v, volumeID)
	})
	if err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			slog.WarnContext(ctx, "DetachVolumeFromStopped: instance claimed concurrently", "instanceId", instanceID)
			return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
		}
		slog.ErrorContext(ctx, "DetachVolumeFromStopped: failed to update stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !removed {
		return nil, errors.New(awserrors.ErrorIncorrectState)
	}

	return &ec2.VolumeAttachment{
		VolumeId:   aws.String(volumeID),
		InstanceId: aws.String(instanceID),
		Device:     aws.String(req.DeviceName),
		State:      aws.String(ec2.VolumeAttachmentStateDetaching),
	}, nil
}

// AttachVolumeToStopped adds an available volume to a stopped instance's
// record, so the next start mounts it. The volume is claimed in-use first and
// released again if the record edit fails, so a failure never leaves the record
// naming a volume another instance could take.
func (s *InstanceServiceImpl) AttachVolumeToStopped(ctx context.Context, input *ec2.AttachVolumeInput, accountID string) (*ec2.VolumeAttachment, error) {
	if input == nil || aws.StringValue(input.InstanceId) == "" || aws.StringValue(input.VolumeId) == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if s.stoppedStore == nil || s.metadata == nil {
		slog.ErrorContext(ctx, "AttachVolumeToStopped: stores not available")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	instanceID, volumeID := *input.InstanceId, *input.VolumeId

	stored, err := s.stoppedStore.LoadStoppedInstance(instanceID)
	if err != nil {
		slog.ErrorContext(ctx, "AttachVolumeToStopped: failed to load stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if stored == nil || !IsInstanceVisible(accountID, stored.AccountID) {
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	meta, err := s.metadata.GetVolume(ctx, accountID, volumeID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		slog.ErrorContext(ctx, "AttachVolumeToStopped: failed to read volume", "volumeId", volumeID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if meta.TenantID != accountID {
		return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
	}
	if meta.EffectiveState() == ebsmetadata.VolumeStateInUse {
		return nil, awserrors.Errorf(awserrors.ErrorVolumeInUse, "%s is already attached to an instance", volumeID)
	}
	if meta.EffectiveState() != ebsmetadata.VolumeStateAvailable {
		return nil, errors.New(awserrors.ErrorVolumeInUse)
	}
	if meta.AvailabilityZone != "" && s.config != nil && s.config.AZ != "" && meta.AvailabilityZone != s.config.AZ {
		return nil, errors.New(awserrors.ErrorInvalidVolumeZoneMismatch)
	}

	device, boot, err := stoppedAttachDevice(stored, aws.StringValue(input.Device))
	if err != nil {
		return nil, err
	}

	// The claim repeats the checks above in one compare-and-set, so a delete
	// or attach that landed since the read refuses it.
	claimed := ebsmetadata.Attachment{InstanceID: instanceID, AttachedAt: time.Now().UTC()}
	if _, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		switch {
		case v.EffectiveState() == ebsmetadata.VolumeStateInUse:
			return awserrors.Errorf(awserrors.ErrorVolumeInUse, "%s is already attached to an instance", volumeID)
		case v.EffectiveState() != ebsmetadata.VolumeStateAvailable || v.AttachedInstance != "":
			return errors.New(awserrors.ErrorVolumeInUse)
		}
		v.State = ebsmetadata.VolumeStateInUse
		v.AttachedInstance = claimed.InstanceID
		v.AttachedAt = claimed.AttachedAt
		v.DeviceName = device
		return nil
	}); err != nil {
		if _, coded := awserrors.ResolveErrorCode(err); coded {
			return nil, err
		}
		slog.ErrorContext(ctx, "AttachVolumeToStopped: failed to claim volume", "volumeId", volumeID, "err", err)
		// An ambiguous claim may have landed; release exactly it.
		s.releaseStoppedClaim(ctx, accountID, volumeID, claimed)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var conflict error
	_, err = s.stoppedStore.UpdateStoppedInstance(instanceID, func(v *vm.VM) {
		// The device was chosen against a snapshot, so it is checked again
		// against the record the edit is applied to.
		if _, _, cerr := stoppedAttachDevice(v, device); cerr != nil {
			conflict = cerr
			return
		}
		addVolumeToRecord(v, volumeID, device, boot)
	})
	if err == nil && conflict != nil {
		err = conflict
	}
	if err != nil {
		s.releaseStoppedClaim(ctx, accountID, volumeID, claimed)
		if conflict != nil {
			return nil, conflict
		}
		if errors.Is(err, kvstore.ErrNotFound) {
			slog.WarnContext(ctx, "AttachVolumeToStopped: instance claimed concurrently", "instanceId", instanceID)
			return nil, errors.New(awserrors.ErrorIncorrectInstanceState)
		}
		slog.ErrorContext(ctx, "AttachVolumeToStopped: failed to update stopped instance", "instanceId", instanceID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	return &ec2.VolumeAttachment{
		VolumeId:   aws.String(volumeID),
		InstanceId: aws.String(instanceID),
		Device:     aws.String(device),
		State:      aws.String(ec2.VolumeAttachmentStateAttaching),
	}, nil
}

// releaseStoppedClaim clears exactly the attachment a stopped attach made, so
// a later attachment of the volume is never cleared.
func (s *InstanceServiceImpl) releaseStoppedClaim(ctx context.Context, accountID, volumeID string, claimed ebsmetadata.Attachment) {
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		if !v.Attachment().Same(claimed) {
			return errClaimGone
		}
		v.State = ebsmetadata.VolumeStateAvailable
		v.AttachedInstance = ""
		v.DeviceName = ""
		v.AttachedAt = time.Time{}
		return nil
	})
	if err != nil && !errors.Is(err, errClaimGone) && !objectstore.IsNoSuchKeyError(err) {
		slog.ErrorContext(ctx, "AttachVolumeToStopped: failed to release the volume claim", "volumeId", volumeID, "err", err)
	}
}

// errClaimGone ends a release that finds the claim already gone.
var errClaimGone = errors.New("volume claim already gone")

// AccountTeardownOutstanding reports instances not terminated with every dependent done.
// Terminated records expire after 1h, so it is never sole evidence an account is clear.
// An unreadable record or one with no instance ID fails the read.
func (s *InstanceServiceImpl) AccountTeardownOutstanding(accountID string) ([]OutstandingInstance, error) {
	if s.stoppedStore == nil {
		return nil, errors.New("instance record store not configured")
	}
	live, err := s.stoppedStore.ListNonTerminatedInstances()
	if err != nil {
		return nil, fmt.Errorf("list non-terminated instances: %w", err)
	}
	primaryTerminated, err := s.stoppedStore.ListTerminatedInPrimary()
	if err != nil {
		return nil, fmt.Errorf("list terminated instances in primary store: %w", err)
	}
	terminated, err := s.stoppedStore.ListTerminatedInstances()
	if err != nil {
		return nil, fmt.Errorf("list terminated instances: %w", err)
	}

	// An instance can sit in both stores while a terminate is mid-flight. The
	// non-terminated record is listed first and wins, so it is never reported
	// as torn down on the strength of the terminated copy.
	byID := map[string]OutstandingInstance{}
	for _, store := range []struct {
		name    string
		records []*vm.VM
	}{{"non-terminated", live}, {"primary terminated", primaryTerminated}, {"terminated", terminated}} {
		for _, v := range store.records {
			if v == nil || v.ID == "" {
				return nil, fmt.Errorf("%s instance store holds a record with no instance ID", store.name)
			}
			if !IsInstanceVisible(accountID, v.AccountID) {
				continue
			}
			if v.Status == vm.StateTerminated && v.TeardownComplete() {
				continue
			}
			if _, seen := byID[v.ID]; seen {
				continue
			}
			byID[v.ID] = OutstandingInstance{
				InstanceID: v.ID,
				State:      string(v.Status),
				Teardown:   maps.Clone(v.Teardown),
			}
		}
	}

	return slices.SortedFunc(maps.Values(byID), func(a, b OutstandingInstance) int {
		return cmp.Compare(a.InstanceID, b.InstanceID)
	}), nil
}
