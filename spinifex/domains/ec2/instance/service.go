// Package instance implements the EC2 instance actions: the
// InstanceService contract, its daemon-side implementation that launches and
// describes instances on this node, and its NATS client.
package instance

import (
	"context"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instance/uefistore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// InstanceService defines the interface for EC2 instance operations business logic.
type InstanceService interface {
	RunInstances(ctx context.Context, input *ec2.RunInstancesInput, accountID string) (*ec2.Reservation, error)
	DescribeInstances(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error)
	DescribeInstanceStatus(ctx context.Context, input *ec2.DescribeInstanceStatusInput, accountID string) (*ec2.DescribeInstanceStatusOutput, error)
	DescribeInstanceTypes(ctx context.Context, input *ec2.DescribeInstanceTypesInput, accountID string) (*DescribeInstanceTypesNodeOutput, error)
	DescribeInstanceAttribute(ctx context.Context, input *ec2.DescribeInstanceAttributeInput, accountID string) (*ec2.DescribeInstanceAttributeOutput, error)
	DescribeStoppedInstances(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error)
	DescribeTerminatedInstances(ctx context.Context, input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error)
	ModifyInstanceAttribute(ctx context.Context, input *ec2.ModifyInstanceAttributeInput, accountID string) (*ec2.ModifyInstanceAttributeOutput, error)
	ModifyInstanceMetadataOptions(ctx context.Context, input *ec2.ModifyInstanceMetadataOptionsInput, accountID string) (*ec2.ModifyInstanceMetadataOptionsOutput, error)
	ResetInstanceAttribute(ctx context.Context, input *ec2.ResetInstanceAttributeInput, accountID string) (*ec2.ResetInstanceAttributeOutput, error)
	StartStoppedInstance(ctx context.Context, input *StartStoppedInstanceInput, accountID string) (*StartStoppedInstanceOutput, error)
	TerminateStoppedInstance(ctx context.Context, input *TerminateStoppedInstanceInput, accountID string) (*TerminateStoppedInstanceOutput, error)
}

// StartStoppedInstanceInput is the payload for ec2.StartStoppedInstance.
type StartStoppedInstanceInput struct {
	InstanceID string `json:"instance_id"`
}

// StartStoppedInstanceOutput is the response payload.
type StartStoppedInstanceOutput struct {
	Status     string `json:"status"`
	InstanceID string `json:"instanceId"`
}

// TerminateStoppedInstanceInput is the payload for ec2.TerminateStoppedInstance.
type TerminateStoppedInstanceInput struct {
	InstanceID string `json:"instance_id"`
}

// TerminateStoppedInstanceOutput is the response payload.
type TerminateStoppedInstanceOutput struct {
	Status     string `json:"status"`
	InstanceID string `json:"instanceId"`
}

// DescribeInstanceTypesNodeOutput is one node's reply to the describe fan-out.
// Availability is a count per instance type, so the reply is bounded by the
// number of types and never by how much capacity is free.
type DescribeInstanceTypesNodeOutput struct {
	InstanceTypes []*ec2.InstanceTypeInfo `json:"InstanceTypes"`

	// Set only for the capacity request, keyed by instance type name. A type
	// present in InstanceTypes with no entry here has no free slot on the node.
	Availability map[string]int64 `json:"Availability,omitempty"`
}

// InstanceTypeAvailability pairs an instance type with the number of instances
// of it the node can currently admit.
type InstanceTypeAvailability struct {
	Info      *ec2.InstanceTypeInfo
	Available int64
}

// ResourceCapacityProvider exposes per-node instance-type availability.
// GetInstanceTypeAvailability counts the free slots per type;
// GetSupportedInstanceTypeInfos returns all configured types regardless of
// allocation.
type ResourceCapacityProvider interface {
	GetInstanceTypeAvailability() []InstanceTypeAvailability
	GetSupportedInstanceTypeInfos() []*ec2.InstanceTypeInfo
}

// InstanceTypeAllocator extends ResourceCapacityProvider with the mutating
// resource-reservation methods used by StartStoppedInstance. Implemented by
// daemon.ResourceManager.
type InstanceTypeAllocator interface {
	ResourceCapacityProvider
	Allocate(instanceType *ec2.InstanceTypeInfo) error
	Deallocate(instanceType *ec2.InstanceTypeInfo)
	// BindExport gives the allocation just made its instance ID, so its pending
	// viperblock charge ends with that instance and no other.
	BindExport(id string)
	CanAllocate(instanceType *ec2.InstanceTypeInfo, count int) int
	AllocateFromReservation(reservationID, accountID string, instanceType *ec2.InstanceTypeInfo) error
	ReleaseToReservation(reservationID string, instanceType *ec2.InstanceTypeInfo)
	ReservationAvailable(reservationID, accountID string, instanceType *ec2.InstanceTypeInfo) int
	InstanceTypes() map[string]*ec2.InstanceTypeInfo
}

// GPUClaimer binds GPUs for a starting instance and returns their attachment
// descriptors. For whole-GPU passthrough each descriptor carries a PCI address;
// for MIG slices it carries an mdev path. Claims are all-or-nothing. A nil
// claimer means no GPU passthrough.
type GPUClaimer interface {
	Claim(instanceID, profileName string, count int) ([]gpu.GPUAttachment, error)
	Release(instanceID string) error
}

// StoppedInstanceStore covers KV-backed read/write access for stopped instances
// and read+write access for terminated instances. Implemented by
// daemon.JetStreamManager.
type StoppedInstanceStore interface {
	LoadStoppedInstance(instanceID string) (*vm.VM, error)
	// InstanceStateOf reports an instance's state and account from its live
	// record in any state, or else its terminated one; found is false for neither.
	InstanceStateOf(instanceID string) (state vm.InstanceState, accountID string, found bool, err error)
	ListStoppedInstances() ([]*vm.VM, error)
	ListNonTerminatedInstances() ([]*vm.VM, error)
	ListTerminatedInPrimary() ([]*vm.VM, error)
	ListTerminatedInstances() ([]*vm.VM, error)
	WriteStoppedInstance(instanceID string, instance *vm.VM) error
	DeleteStoppedInstance(instanceID string) error
	// UpdateStoppedInstance atomically applies mutate to the current stopped
	// record under optimistic concurrency (CAS) with createIfAbsent=false, so
	// a caller racing a winning ClaimStoppedInstance gets a clean
	// kvstore.ErrNotFound instead of resurrecting a deleted record.
	UpdateStoppedInstance(instanceID string, mutate func(*vm.VM)) (*vm.VM, error)
	WriteTerminatedInstance(instanceID string, instance *vm.VM) error
	// ClaimStoppedInstance atomically removes instanceID's record and
	// returns the VM it held, so at most one caller can ever win a race to
	// (re)launch the same stopped instance. Returns vm.ErrStoppedInstanceClaimed
	// if a concurrent caller already claimed (or otherwise removed) the record.
	ClaimStoppedInstance(instanceID string) (*vm.VM, error)
}

// UEFIStoreMarker records a terminated instance's UEFI variable store for
// deletion. Implemented by uefistore.Store.
type UEFIStoreMarker interface {
	Exists(ctx context.Context, instanceID string) (bool, error)
	MarkDeleting(ctx context.Context, instanceID string) (bool, error)
}

var _ UEFIStoreMarker = (*uefistore.Store)(nil)

// InstanceTagWriter projects an instance record's full tag set into the
// central tag store, and removes it on terminate. Implemented by
// domains/ec2/tags.TagsServiceImpl.
type InstanceTagWriter interface {
	PutResourceTags(ctx context.Context, accountID, resourceID string, tags map[string]string) error
	DeleteAllTags(ctx context.Context, accountID, resourceID string) error
}

// OwedUnpublish names the publish a terminate leaves in place when its unmount
// did not complete: the node still exporting the volume and the instance it
// served. The zero value means the unmount completed and nothing is owed.
type OwedUnpublish struct {
	NodeID     string
	InstanceID string
}

// Owed reports whether a publish is left in place.
func (o OwedUnpublish) Owed() bool { return o.NodeID != "" }

// VolumeDeleter deletes EBS volumes. Implemented by domains/ec2/volume's
// VolumeServiceImpl (used by the daemon).
type VolumeDeleter interface {
	DeleteVolume(ctx context.Context, input *ec2.DeleteVolumeInput, accountID string) (*ec2.DeleteVolumeOutput, error)

	// DeleteVolumeOnTerminate deletes a DeleteOnTermination volume as part of
	// instanceID's terminate: it clears that instance's attachment (terminate
	// implies detach) before deleting, so a still-attached boot volume left
	// over from Stop is not rejected by DeleteVolume's in-use guard. A volume
	// attached elsewhere or already deleting is left alone. When owed names a
	// publish, an unpublish obligation is recorded before the clear.
	DeleteVolumeOnTerminate(ctx context.Context, volumeID, accountID, instanceID string, owed OwedUnpublish) error

	// DetachVolumeOnTerminate clears instanceID's attachment on terminate
	// without deleting the volume, matching AWS semantics for a
	// DeleteOnTermination=false volume. A volume attached elsewhere or
	// deleting is not changed. When owed names a publish, an unpublish
	// obligation is recorded first.
	DetachVolumeOnTerminate(ctx context.Context, volumeID, accountID, instanceID string, owed OwedUnpublish) error
}

// VolumeCreator creates the volumes a launch names beyond the root device, and
// deletes them again when the launch fails. Implemented by domains/ec2/volume's
// VolumeServiceImpl.
type VolumeCreator interface {
	CreateVolume(ctx context.Context, input *ec2.CreateVolumeInput, accountID string) (*ec2.Volume, error)
	DeleteVolume(ctx context.Context, input *ec2.DeleteVolumeInput, accountID string) (*ec2.DeleteVolumeOutput, error)
}

// ENIDeleter deletes ENIs. Implemented by domains/ec2/vpc's VPCServiceImpl.
type ENIDeleter interface {
	DeleteNetworkInterface(ctx context.Context, input *ec2.DeleteNetworkInterfaceInput, accountID string) (*ec2.DeleteNetworkInterfaceOutput, error)

	// DetachAndDeleteENI releases an ENI under a single KV read. A separate
	// DetachENI + DeleteNetworkInterface pair lets a lagging replica serve the
	// delete's read the pre-detach record, which then rejects as in-use and
	// strands the interface. force skips the in-use guard for an owner
	// tearing down its own ENI. deleted is false when the ENI was already gone.
	DetachAndDeleteENI(ctx context.Context, accountID, eniID string, force bool) (deleted bool, err error)
}

// PublicIPReleaser releases a previously allocated public IP back to a pool.
// Implemented by domains/ec2/vpc.ExternalIPAM. ownerENIID scopes the release
// to the ENI that owns the lease so a stale teardown for a recycled IP no-ops.
type PublicIPReleaser interface {
	ReleaseIP(ctx context.Context, pool, ip, ownerENIID string) error
}

// AMIMetaLoader resolves an AMI ID to its metadata for ownership/validation
// during RunInstances. ImageServiceImpl converts on its embedded path, so
// this boundary names no viperblock type whichever EBS provider is selected.
type AMIMetaLoader interface {
	GetAMIConfig(ctx context.Context, imageID string) (ebsmetadata.AMI, error)

	// GetAMISourceVolumeID returns the volume whose blocks the AMI's snapshot
	// references. An EBS provider needs it alongside the snapshot ID to resolve
	// the clone's base data.
	GetAMISourceVolumeID(ctx context.Context, imageID string) (string, error)
}

// KeyPairValidator checks that a named key pair exists for an account during
// RunInstances. Implemented by domains/ec2/key.KeyServiceImpl.
type KeyPairValidator interface {
	ValidateKeyPairExists(ctx context.Context, accountID, keyName string) error
}

// SubnetInfo carries the subset of subnet metadata RunInstances needs to
// resolve default subnets and decide whether to auto-assign a public IP.
type SubnetInfo struct {
	SubnetID            string
	VpcID               string
	MapPublicIpOnLaunch bool
}

// ENIInfo carries the ENI metadata RunInstances needs for a pre-created primary
// interface. Translated from domains/ec2/vpc.ENIRecord to avoid a cyclic import.
type ENIInfo struct {
	NetworkInterfaceID string
	SubnetID           string
	VpcID              string
	PrivateIpAddress   string
	MacAddress         string
	Description        string
	Status             string
	SecurityGroupIDs   []string
	// PublicIpAddress / PublicIpPool are the address the interface is currently
	// reachable on. The record outlives a stop, so a start reads them to find an
	// Elastic IP associated while the instance was down.
	PublicIpAddress string
	PublicIpPool    string
	// DeleteOnTermination mirrors the stored ENIRecord field, defaulted true
	// when unset. Read by the terminate sweep to decide detach-only vs delete.
	DeleteOnTermination bool
	// SourceDestCheck is the interface's source/destination check.
	SourceDestCheck bool
}

// ENICreator covers the VPC/ENI operations RunInstances uses to auto-attach a
// primary interface, plus the enumeration the terminate path uses to release
// every ENI attached to an instance. DetachENI is here (not ENIDeleter) so the
// NAT-rollback path can flip the ENI to "available" before deletion.
type ENICreator interface {
	GetDefaultSubnet(ctx context.Context, accountID string) (*SubnetInfo, error)
	GetSubnet(ctx context.Context, accountID, subnetID string) (*SubnetInfo, error)
	GetENI(ctx context.Context, accountID, eniID string) (*ENIInfo, error)
	CreateNetworkInterface(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string) (*ec2.CreateNetworkInterfaceOutput, error)
	AttachENI(ctx context.Context, accountID, eniID, instanceID string, deviceIndex int64) (string, error)
	DetachENI(ctx context.Context, accountID, eniID string) error
	UpdateENIPublicIP(ctx context.Context, accountID, eniID, publicIP, poolName string) error
	// SwapENIPublicIP sets the ENI's public address to to only while the record
	// names from, so an address another request wrote is kept. swapped is
	// false when the record names another address or is gone.
	SwapENIPublicIP(ctx context.Context, accountID, eniID, from, to, poolName string) (swapped bool, err error)
	// ENIHasEIP reports whether an Elastic IP is associated with the ENI. A
	// start must not auto-assign an address beside one the customer already
	// owns: the EIP is what the instance is reachable on, and a second address
	// is one they never asked for and would be billed for on some providers.
	ENIHasEIP(ctx context.Context, accountID, eniID string) (bool, error)
	// ListInstanceENIs returns every ENI currently attached to instanceID.
	// Used by the terminate sweep for post-launch attachments the launch-time
	// ENIId scalar on vm.VM never carries.
	ListInstanceENIs(ctx context.Context, accountID, instanceID string) ([]ENIInfo, error)
	// SetENISecurityGroups replaces the ENI's security groups after checking
	// each exists in the ENI's VPC, and returns the new set with group names.
	SetENISecurityGroups(ctx context.Context, accountID, eniID string, groupIDs []string) ([]*ec2.GroupIdentifier, error)
	// SetENISourceDestCheck sets the ENI's source/destination check through
	// the ENI's own attribute write, with its admission and refusals.
	SetENISourceDestCheck(ctx context.Context, accountID, eniID string, enabled bool) error
}

// PublicIPAllocator allocates a public IP to an instance/ENI from a pool.
// Implemented by domains/ec2/vpc.ExternalIPAM.
type PublicIPAllocator interface {
	AllocateIP(ctx context.Context, region, az, allocType, allocID, eniID, instanceID string) (publicIP, poolName string, err error)
}
