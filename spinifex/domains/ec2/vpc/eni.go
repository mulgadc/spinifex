package vpc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	KVBucketENIs        = "spinifex-vpc-enis"
	KVBucketENIsVersion = 1
)

// AutoENIDescriptionPrefix marks an ENI the launch path created for an
// instance, as opposed to one a caller created through the API. It is the only
// thing distinguishing the two before the attachment lands, which is what lets
// a sweep tell an abandoned launch from a deliberate standalone ENI.
const AutoENIDescriptionPrefix = "Primary network interface for "

// ENIRecord represents a stored Elastic Network Interface.
type ENIRecord struct {
	NetworkInterfaceId string `json:"network_interface_id"`
	SubnetId           string `json:"subnet_id"`
	VpcId              string `json:"vpc_id"`
	AvailabilityZone   string `json:"availability_zone"`
	PrivateIpAddress   string `json:"private_ip_address"`
	MacAddress         string `json:"mac_address"`
	Description        string `json:"description"`
	Status             string `json:"status"` // available, in-use
	AttachmentId       string `json:"attachment_id,omitempty"`
	InstanceId         string `json:"instance_id,omitempty"`
	// InstanceOwnerId is the account that owns the attached instance, mirroring
	// AWS's Attachment.InstanceOwnerId. It differs from the ENI's own account only
	// for system VMs (LB/EKS) that plug into a customer-account ENI; IMDS resolves
	// the instance and its IAM role under this account. Empty means same-account.
	InstanceOwnerId  string            `json:"instance_owner_id,omitempty"`
	DeviceIndex      int64             `json:"device_index"`
	AttachTime       time.Time         `json:"attach_time,omitzero"`
	PublicIpAddress  string            `json:"public_ip_address,omitempty"` // Auto-assigned or EIP
	PublicIpPool     string            `json:"public_ip_pool,omitempty"`    // Pool name the public IP came from
	SecurityGroupIds []string          `json:"security_group_ids,omitempty"`
	Tags             map[string]string `json:"tags"`
	CreatedAt        time.Time         `json:"created_at"`

	// AttachmentStatus carries the hot-plug transition state independent of
	// Status. AWS-parity field: "" (not transitioning), "attaching",
	// "attached", "detaching", "detached". Empty on records with a non-empty
	// AttachmentId pre-dating Sprint 3b is interpreted as "attached".
	AttachmentStatus string `json:"attachment_status,omitempty"`
	// HotPlugSlot is the PCIe root-port slot index (1-based) into which the
	// ENI was hot-plugged. Zero means the ENI is not on the hot-plug pool
	// (boot-time ENI or KV-only attach on a stopped instance).
	HotPlugSlot int `json:"hot_plug_slot,omitempty"`
	// LastAttachError captures the most recent attach-pipeline failure
	// reason so DescribeNetworkInterfaces can surface it. Cleared on the
	// next successful attach.
	LastAttachError string `json:"last_attach_error,omitempty"`
	// DetachForce records the force flag from the in-flight detach call so
	// the reconciler can replay with the original semantics.
	DetachForce bool `json:"detach_force,omitempty"`
	// AttachmentStateAt timestamps the most recent AttachmentStatus
	// transition. The reconciler ages transitions against this so it never
	// rolls back a record a live attach/detach handler is mid-pipeline on.
	AttachmentStateAt time.Time `json:"attachment_state_at,omitzero"`
	// DeleteOnTermination mirrors AWS's Attachment.DeleteOnTermination: true
	// deletes the ENI when its instance terminates, false only detaches it.
	// A pointer so a nil value (unset, including every record written before
	// this field existed) reads as true — the default for a system-attached
	// interface and the value DescribeNetworkInterfaces already advertised
	// before this field backed it.
	DeleteOnTermination *bool `json:"delete_on_termination,omitempty"`
	// SuppressDHCP marks a statically-addressed ENI whose port must never get
	// an OVN DHCP lease, so the guest's dhcpcd never flushes its static
	// address at lease expiry. Set from the internal dhcp-disabled tag at
	// create; threaded straight through to the port layer.
	SuppressDHCP bool `json:"suppress_dhcp,omitempty"`
	// SourceDestCheck is nil for the default, true. Only false is stored, so a
	// record from before this field reads as enabled.
	SourceDestCheck *bool `json:"source_dest_check,omitempty"`
	// InterfaceType is empty for "interface". A service sets another AWS type,
	// such as gateway_load_balancer, through CreateManagedNetworkInterface.
	InterfaceType string `json:"interface_type,omitempty"`
}

// Interface types a service can create and a customer cannot.
const (
	InterfaceTypeGatewayLoadBalancer         = "gateway_load_balancer"
	InterfaceTypeGatewayLoadBalancerEndpoint = "gateway_load_balancer_endpoint"
)

// hidesGroups reports an interface type that AWS shows with no security groups.
// The port keeps its managed group, because a port in no group is unrestricted.
func (r *ENIRecord) hidesGroups() bool {
	return r.InterfaceType == InterfaceTypeGatewayLoadBalancer || r.InterfaceType == InterfaceTypeGatewayLoadBalancerEndpoint
}

// ManagedInterface sets the create-time attributes of a service-managed
// interface that CreateNetworkInterface does not accept.
type ManagedInterface struct {
	InterfaceType           string
	SourceDestCheckDisabled bool
	// ID pins the interface ID, so a repeated create returns the first one.
	ID string
	// ChildPort marks an interface whose port the network reconciler builds as
	// a child of a load balancer node's trunk: it has no security group and no
	// port of its own here.
	ChildPort bool
	// Attachment, when set, is written with the interface.
	Attachment *ManagedAttachment
}

// ManagedAttachment is the attachment of an interface that a service holds
// with no instance.
type ManagedAttachment struct {
	ID              string
	DeviceIndex     int64
	InstanceOwnerID string
}

// SourceDestCheckEnabled reports the interface's source/destination check.
func (r *ENIRecord) SourceDestCheckEnabled() bool {
	return r.SourceDestCheck == nil || *r.SourceDestCheck
}

// eniIsLiveAttachment reports whether the ENI record is a live attachment to
// an instance — the rule #3 live reference that pins its subnet undeletable
// and blocks a plain ENI delete. Checks every structured attachment field so a
// single-field drift (e.g. Status cleared but AttachmentId retained) still
// counts. A detached/available ENI is not a live ref: it is itself deletable
// and reaped by the GC backstop, so it never pins its subnet.
func eniIsLiveAttachment(r *ENIRecord) bool {
	return r.LiveAttachment()
}

// LiveAttachment reports whether any attachment field shows the ENI attached.
func (r *ENIRecord) LiveAttachment() bool {
	return r.Status == "in-use" || r.InstanceId != "" || r.AttachmentId != ""
}

// ErrENINotAllocated marks an acknowledged create that made no VPC effects:
// no IP allocation, ENI record or port.
var ErrENINotAllocated = errors.New("network interface not allocated")

type eniNotAllocatedError struct{ err error }

func (e *eniNotAllocatedError) Error() string        { return e.err.Error() }
func (e *eniNotAllocatedError) Unwrap() error        { return e.err }
func (e *eniNotAllocatedError) Is(target error) bool { return target == ErrENINotAllocated }

// ENINotAllocated lets a consumer detect the mark without importing vpc.
func (e *eniNotAllocatedError) ENINotAllocated() bool { return true }

// CreateNetworkInterface creates a new ENI in the specified subnet.
func (s *VPCServiceImpl) CreateNetworkInterface(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string) (*ec2.CreateNetworkInterfaceOutput, error) {
	return s.createNetworkInterface(ctx, input, accountID, ManagedInterface{}, nil)
}

// CreateManagedNetworkInterface creates an ENI for a service with the type and
// check that m sets. The caller holds the feature level that admits them.
func (s *VPCServiceImpl) CreateManagedNetworkInterface(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string, m ManagedInterface) (*ec2.CreateNetworkInterfaceOutput, error) {
	return s.createNetworkInterface(ctx, input, accountID, m, nil)
}

// CreateNetworkInterfaceAcknowledged calls ack with the new ID and validated
// subnet before any VPC effect; an ack error stops the create. Only an
// ErrENINotAllocated error proves the create made no VPC effects.
func (s *VPCServiceImpl) CreateNetworkInterfaceAcknowledged(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string, ack func(ctx context.Context, eniID, subnetID string) error) (*ec2.CreateNetworkInterfaceOutput, error) {
	if ack == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return s.createNetworkInterface(ctx, input, accountID, ManagedInterface{}, ack)
}

func (s *VPCServiceImpl) createNetworkInterface(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string, m ManagedInterface, ack func(ctx context.Context, eniID, subnetID string) error) (*ec2.CreateNetworkInterfaceOutput, error) {
	// An acknowledged create has no managed attributes; refuse the combination.
	if ack != nil && m != (ManagedInterface{}) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if input.SubnetId == nil || *input.SubnetId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	subnetId := *input.SubnetId

	// Verify subnet exists and belongs to this account
	subnetEntry, err := s.subnetKV.Get(ctx, kvstore.AccountKey(accountID, subnetId))
	if err != nil {
		return nil, kvReadError(err, errors.New(awserrors.ErrorInvalidSubnetIDNotFound))
	}

	var subnet SubnetRecord
	if err := json.Unmarshal(subnetEntry.Value(), &subnet); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var sgIdsIn []string
	for _, id := range input.Groups {
		if id != nil {
			sgIdsIn = append(sgIdsIn, *id)
		}
	}
	if m.ID != "" {
		if existing, err := s.getENIRecord(ctx, accountID, m.ID); err == nil {
			return &ec2.CreateNetworkInterfaceOutput{NetworkInterface: s.eniRecordToEC2(&existing, accountID, map[string]string{}, false)}, nil
		} else if !awserrors.IsNotFound(err) {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}
	if len(sgIdsIn) == 0 && !m.ChildPort {
		// AWS attaches the per-VPC default SG when the caller omits Groups.
		defaultSGId, err := s.findDefaultSGForVPC(ctx, accountID, subnet.VpcId)
		if err != nil || defaultSGId == "" {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		sgIdsIn = []string{defaultSGId}
	}
	if !m.ChildPort {
		if err := s.validateSGAttachment(ctx, accountID, sgIdsIn, subnet.VpcId); err != nil {
			return nil, err
		}
	}

	eniId := cmp.Or(m.ID, awsidentifiers.GenerateResourceID("eni"))
	if ack != nil {
		if err := ack(ctx, eniId, subnetId); err != nil {
			return nil, &eniNotAllocatedError{fmt.Errorf("acknowledge network interface %s: %w", eniId, err)}
		}
	}

	// Allocate IP from subnet, or claim the caller's requested address.
	var privateIP string
	if input.PrivateIpAddress != nil && *input.PrivateIpAddress != "" {
		ip, err := s.ipam.ClaimIP(ctx, subnetId, subnet.CidrBlock, PurposeENIPrimary, eniId, *input.PrivateIpAddress)
		if err != nil {
			switch {
			case errors.Is(err, ErrIPInUse):
				return nil, awserrors.Errorf(awserrors.ErrorInvalidIPAddressInUse, "The specified address is already in use.")
			case errors.Is(err, ErrIPOutOfRange):
				return nil, eniAddressError(*input.PrivateIpAddress, subnet.CidrBlock)
			default:
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
		}
		privateIP = ip
	} else {
		allocate := s.ipam.AllocateIP
		if ack != nil {
			allocate = s.ipam.allocateIPOnce
		}
		ip, err := allocate(ctx, subnetId, subnet.CidrBlock, PurposeENIPrimary, eniId)
		if err != nil {
			if ack != nil && errors.Is(err, ErrSubnetExhausted) {
				slog.WarnContext(ctx, "CreateNetworkInterface: subnet exhausted", "eniId", eniId, "subnetId", subnetId, "err", err)
				return nil, &eniNotAllocatedError{errors.New(awserrors.ErrorServerInternal)}
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		privateIP = ip
	}

	// Generate a deterministic MAC address
	macAddr := networkids.HashMAC(eniId)

	description := ""
	if input.Description != nil {
		description = *input.Description
	}

	// The dhcp-disabled tag is an internal signal from the launch path (a
	// statically-addressed customer ENI), not a customer-visible tag: strip it
	// from the persisted tag set once consumed.
	eniTags := tags.Extract(input.TagSpecifications, "network-interface")
	suppressDHCP := eniTags[tags.DHCPDisabledKey] == tags.DHCPDisabledValue
	delete(eniTags, tags.DHCPDisabledKey)

	record := ENIRecord{
		NetworkInterfaceId: eniId,
		SubnetId:           subnetId,
		VpcId:              subnet.VpcId,
		AvailabilityZone:   subnet.AvailabilityZone,
		PrivateIpAddress:   privateIP,
		MacAddress:         macAddr,
		Description:        description,
		Status:             "available",
		SecurityGroupIds:   sgIdsIn,
		Tags:               eniTags,
		CreatedAt:          time.Now(),
		SuppressDHCP:       suppressDHCP,
		InterfaceType:      m.InterfaceType,
	}
	if m.SourceDestCheckDisabled {
		record.SourceDestCheck = aws.Bool(false)
	}
	if a := m.Attachment; a != nil {
		record.Status = "in-use"
		record.AttachmentId = a.ID
		record.DeviceIndex = a.DeviceIndex
		record.InstanceOwnerId = a.InstanceOwnerID
		record.AttachTime = record.CreatedAt.UTC()
		record.DeleteOnTermination = aws.Bool(false)
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal ENI record: %w", err)
	}
	if _, err := s.eniKV.Put(ctx, kvstore.AccountKey(accountID, eniId), data); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CreateNetworkInterface completed", "eniId", eniId, "subnetId", subnetId, "ip", privateIP, "accountID", accountID)

	s.projectRecordTags(ctx, accountID, eniId, record.Tags)

	// Send vpc.create-port synchronously so vpcd OVSDB errors surface to the
	// caller. Fire-and-forget would let CreateNetworkInterface return success
	// while the LSP joins zero port groups (NATS hiccup or vpcd OVSDB error),
	// leaving the port unrestricted until the 30s reconciler heals it.
	if m.ChildPort {
		return &ec2.CreateNetworkInterfaceOutput{NetworkInterface: s.eniRecordToEC2(&record, accountID, map[string]string{}, false)}, nil
	}
	if err := s.requestPortEvent(eniId, subnetId, subnet.VpcId, privateIP, macAddr, sgIdsIn, record.SuppressDHCP); err != nil {
		slog.ErrorContext(ctx, "CreateNetworkInterface: vpcd create-port failed", "eniId", eniId, "err", err)
		return nil, err
	}

	groupNames := make(map[string]string)
	s.fillSGNames(ctx, accountID, record.SecurityGroupIds, groupNames)
	return &ec2.CreateNetworkInterfaceOutput{
		NetworkInterface: s.eniRecordToEC2(&record, accountID, groupNames, s.vpcDNSHostnames(ctx, accountID, record.VpcId)),
	}, nil
}

// DeleteNetworkInterface deletes an ENI. An in-use ENI is rejected; owner
// teardown deletes through DetachAndDeleteENI or DeleteENIIf instead.
func (s *VPCServiceImpl) DeleteNetworkInterface(ctx context.Context, input *ec2.DeleteNetworkInterfaceInput, accountID string) (*ec2.DeleteNetworkInterfaceOutput, error) {
	if input.NetworkInterfaceId == nil || *input.NetworkInterfaceId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return s.deleteNetworkInterface(ctx, *input.NetworkInterfaceId, accountID)
}

func (s *VPCServiceImpl) deleteNetworkInterface(ctx context.Context, eniId, accountID string) (*ec2.DeleteNetworkInterfaceOutput, error) {
	key := kvstore.AccountKey(accountID, eniId)

	// Get the ENI record
	entry, err := s.eniKV.Get(ctx, key)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, eniNotFoundError(eniId)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var record ENIRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Cannot delete an ENI that is a live attachment. An ENI whose instance is
	// gone is detached by terminate and falls through as deletable.
	if eniIsLiveAttachment(&record) {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "Network interface '%s' is currently in use.", eniId)
	}

	s.releaseENISideEffects(ctx, eniId, accountID, &record)

	if err := s.eniKV.Delete(ctx, key); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.clearRecordTags(ctx, accountID, eniId)

	slog.InfoContext(ctx, "DeleteNetworkInterface completed", "eniId", eniId, "accountID", accountID)

	// Publish vpc.delete-port event for vpcd topology cleanup. SG IDs are
	// included for consistency with create-port; vpcd's delete handler reads
	// current memberships from the libovsdb cache rather than the event.
	s.publishPortEvent(eniId, record.SubnetId, record.VpcId, record.PrivateIpAddress, record.MacAddress, record.SecurityGroupIds, false)

	return &ec2.DeleteNetworkInterfaceOutput{}, nil
}

// releaseENISideEffects releases the IPAM allocation and any auto-assigned
// public IP that belonged to record, ahead of the KV delete that finalizes
// it. Best-effort: a release failure is logged, not returned — a stuck IP
// release must never block the ENI delete it precedes.
func (s *VPCServiceImpl) releaseENISideEffects(ctx context.Context, eniId, accountID string, record *ENIRecord) {
	if err := s.ipam.ReleaseIP(ctx, record.SubnetId, record.PrivateIpAddress); err != nil {
		slog.WarnContext(ctx, "Failed to release IP during ENI delete", "eni", eniId, "ip", record.PrivateIpAddress, "err", err)
	}

	// Release auto-assigned public IP (if any) and remove NAT rule.
	// Skip if the public IP belongs to an EIP — those are managed independently.
	if record.PublicIpAddress != "" && s.externalIPAM != nil {
		owned, err := s.isEIPOwned(ctx, eniId, accountID)
		if err != nil {
			slog.ErrorContext(ctx, "releaseENISideEffects: failed to check EIP ownership, skipping public IP release to avoid data loss", "eniId", eniId, "err", err)
		} else if owned {
			slog.InfoContext(ctx, "releaseENISideEffects: public IP owned by EIP, skipping release", "eniId", eniId, "publicIp", record.PublicIpAddress)
		} else {
			portName := topology.Port(eniId)
			s.publishNATEvent(record.VpcId, record.PublicIpAddress, record.PrivateIpAddress, portName, record.MacAddress)
			if err := s.externalIPAM.ReleaseIP(ctx, record.PublicIpPool, record.PublicIpAddress, eniId); err != nil {
				slog.WarnContext(ctx, "Failed to release public IP during ENI delete", "eni", eniId, "ip", record.PublicIpAddress, "pool", record.PublicIpPool, "err", err)
			} else {
				slog.InfoContext(ctx, "Released auto-assigned public IP during ENI delete", "eniId", eniId, "publicIp", record.PublicIpAddress, "pool", record.PublicIpPool)
			}
		}
	}
}

// DetachAndDeleteENI detaches eniID and deletes it under a single KV read,
// carrying the revision from the detach into the delete via
// jetstream.LastRevision so a lagging replica's re-read can never decide the
// outcome. eniKV direct-gets may be served by any replica at R3 (nats.go
// hardcodes AllowDirect on KV buckets); reading twice — once for detach, once
// for delete, as the previous detach-then-delete call sequence did — left a
// window where the second read raced the first write. force skips the
// in-use guard for owner-driven teardown (an LB or instance deleting its own
// ENI). A revision conflict on either write means the local view was stale,
// so the whole flow (read, detach, delete) retries from a fresh read, bounded
// at 3 attempts.
//
// deleted reports whether this call actually removed the ENI, so callers can
// distinguish a real delete from an already-absent one instead of logging a
// deletion that did not happen.
func (s *VPCServiceImpl) DetachAndDeleteENI(ctx context.Context, accountID, eniID string, force bool) (deleted bool, err error) {
	const maxAttempts = 3
	key := kvstore.AccountKey(accountID, eniID)
	var lastErr error

	for range maxAttempts {
		entry, getErr := s.eniKV.Get(ctx, key)
		if getErr != nil {
			if errors.Is(getErr, jetstream.ErrKeyNotFound) {
				// Force (owner-driven) teardown tolerates an already-gone ENI,
				// as DeleteENIIf does.
				if force {
					return false, nil
				}
				return false, eniNotFoundError(eniID)
			}
			return false, errors.New(awserrors.ErrorServerInternal)
		}

		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			return false, errors.New(awserrors.ErrorServerInternal)
		}

		if !force && eniIsLiveAttachment(&record) {
			return false, errors.New(awserrors.ErrorInvalidNetworkInterfaceInUse)
		}

		record.ClearAttachment()

		data, marshalErr := json.Marshal(record)
		if marshalErr != nil {
			return false, fmt.Errorf("marshal ENI record: %w", marshalErr)
		}
		revision, updateErr := s.eniKV.Update(ctx, key, data, entry.Revision())
		if updateErr != nil {
			// Stale read: the key moved under us between Get and Update.
			// Retry the whole flow from a fresh read rather than trusting
			// anything else about this attempt.
			lastErr = updateErr
			continue
		}

		if delErr := s.eniKV.Delete(ctx, key, jetstream.LastRevision(revision)); delErr != nil {
			if errors.Is(delErr, jetstream.ErrKeyNotFound) {
				return false, nil // a concurrent delete already won
			}
			lastErr = delErr
			continue // revision moved again — retry the whole flow
		}

		// After the delete, never before it: a failed delete retries the whole
		// flow, and releasing twice can hand back an IP already reallocated to
		// another ENI.
		s.releaseENISideEffects(ctx, eniID, accountID, &record)

		slog.InfoContext(ctx, "DetachAndDeleteENI completed", "eniId", eniID, "accountID", accountID, "force", force)
		s.publishPortEvent(eniID, record.SubnetId, record.VpcId, record.PrivateIpAddress, record.MacAddress, record.SecurityGroupIds, false)
		return true, nil
	}

	// Carry the last write error: exhaustion from a genuine NATS fault must not
	// read as ordinary contention.
	return false, fmt.Errorf("DetachAndDeleteENI: exhausted %d CAS attempts for %s: %w", maxAttempts, eniID, lastErr)
}

// DeleteENIIf deletes eniID only while holds is true for the stored record,
// at the revision it judged, and releases the record's addresses only after
// that delete wins. An absent record returns the ENI's NotFound error.
func (s *VPCServiceImpl) DeleteENIIf(ctx context.Context, accountID, eniID string, holds func(*ENIRecord) bool) (deleted bool, err error) {
	const maxAttempts = 3
	key := kvstore.AccountKey(accountID, eniID)
	var lastErr error
	var lastIP string

	for range maxAttempts {
		entry, getErr := s.eniKV.Get(ctx, key)
		if errors.Is(getErr, jetstream.ErrKeyNotFound) {
			if lastErr != nil {
				// The store may have applied the failed delete; its release never ran.
				slog.ErrorContext(ctx, "DeleteENIIf: record absent after a failed delete, its address may still be allocated",
					"eniId", eniID, "accountID", accountID, "privateIp", lastIP, "err", lastErr)
			}
			return false, eniNotFoundError(eniID)
		}
		if getErr != nil {
			return false, &storeError{getErr}
		}
		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			return false, errors.New(awserrors.ErrorServerInternal)
		}
		if !holds(&record) {
			return false, nil
		}

		if delErr := s.eniKV.Delete(ctx, key, jetstream.LastRevision(entry.Revision())); delErr != nil {
			if errors.Is(delErr, jetstream.ErrKeyNotFound) {
				return false, eniNotFoundError(eniID)
			}
			lastErr, lastIP = delErr, record.PrivateIpAddress
			continue // the record moved; judge it again
		}

		s.releaseENISideEffects(ctx, eniID, accountID, &record)
		s.clearRecordTags(ctx, accountID, eniID)
		slog.InfoContext(ctx, "DeleteENIIf completed", "eniId", eniID, "accountID", accountID, "instanceId", record.InstanceId)
		s.publishPortEvent(eniID, record.SubnetId, record.VpcId, record.PrivateIpAddress, record.MacAddress, record.SecurityGroupIds, false)
		return true, nil
	}
	return false, fmt.Errorf("DeleteENIIf: exhausted %d attempts for %s: %w", maxAttempts, eniID, lastErr)
}

// ValidateModifyNetworkInterfaceAttributeAttributes checks the attribute fields
// of a ModifyNetworkInterfaceAttribute request, which AWS does before it looks
// the interface up. The gateway and the handler share it so their order agrees.
func ValidateModifyNetworkInterfaceAttributeAttributes(input *ec2.ModifyNetworkInterfaceAttributeInput) error {
	var set []string
	if input.SourceDestCheck != nil {
		set = append(set, "sourceDestCheck")
	}
	if input.Description != nil {
		set = append(set, "description")
	}
	if len(input.Groups) > 0 {
		set = append(set, "securityGroups")
	}
	if input.Attachment != nil {
		set = append(set, "attachment")
	}
	if len(set) == 0 {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if len(set) > 1 {
		return multipleAttributesError(set)
	}
	if input.Attachment != nil && (input.Attachment.AttachmentId == nil || *input.Attachment.AttachmentId == "") {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	return nil
}

// multipleAttributesError is AWS's answer to a Modify*Attribute request that
// sets more than one attribute. AWS's name order is not stable; this one is.
func multipleAttributesError(names []string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidParameterCombination,
		"Fields for multiple attribute types specified: %s", strings.Join(names, ", "))
}

// ModifyNetworkInterfaceAttribute modifies one ENI attribute: security groups,
// description, the attachment's DeleteOnTermination or the source/destination
// check. The reconciler applies a changed check to the port.
func (s *VPCServiceImpl) ModifyNetworkInterfaceAttribute(ctx context.Context, input *ec2.ModifyNetworkInterfaceAttributeInput, accountID string) (*ec2.ModifyNetworkInterfaceAttributeOutput, error) {
	if input.NetworkInterfaceId == nil || *input.NetworkInterfaceId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if err := ValidateModifyNetworkInterfaceAttributeAttributes(input); err != nil {
		return nil, err
	}
	var sdc *bool
	if input.SourceDestCheck != nil && input.SourceDestCheck.Value != nil {
		sdc = input.SourceDestCheck.Value
	}
	if sdc != nil && !*sdc {
		done, err := s.admitSourceDestCheckDisable(ctx)
		defer done()
		if err != nil {
			return nil, err
		}
	}

	eniId := *input.NetworkInterfaceId
	key := kvstore.AccountKey(accountID, eniId)

	entry, err := s.eniKV.Get(ctx, key)
	if err != nil {
		return nil, kvReadError(err, eniNotFoundError(eniId))
	}

	var record ENIRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		slog.ErrorContext(ctx, "ModifyNetworkInterfaceAttribute: corrupted ENI record", "eniId", eniId, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// A gateway interface carries no security group, so its groups stay as they are.
	if (input.SourceDestCheck != nil && isRequesterManaged(&record)) || (len(input.Groups) > 0 && record.hidesGroups()) {
		return nil, awserrors.Errorf(awserrors.ErrorAuthFailure, "You do not have permission to access the specified resource.")
	}

	var sgIds []string
	if len(input.Groups) > 0 {
		sgIds = make([]string, 0, len(input.Groups))
		for _, id := range input.Groups {
			if id != nil {
				sgIds = append(sgIds, *id)
			}
		}
		if err := s.validateSGAttachment(ctx, accountID, sgIds, record.VpcId); err != nil {
			return nil, err
		}
	}

	notFound := eniNotFoundError(eniId)
	noAttachment := errors.New(awserrors.ErrorInvalidAttachmentIDNotFound)
	updated, err := kvstore.Update(ctx, s.eniKV, key, kvstore.CASConfig{NotFound: notFound}, func(rec *ENIRecord) (bool, error) {
		if sgIds != nil {
			rec.SecurityGroupIds = sgIds
		}
		if input.Description != nil && input.Description.Value != nil {
			rec.Description = *input.Description.Value
		}
		if input.Attachment != nil {
			if rec.AttachmentId == "" || rec.AttachmentId != *input.Attachment.AttachmentId {
				return false, noAttachment
			}
			if input.Attachment.DeleteOnTermination != nil {
				rec.DeleteOnTermination = aws.Bool(*input.Attachment.DeleteOnTermination)
			}
		}
		if sdc != nil {
			// Only false is stored: an absent field reads as the default, true.
			rec.SourceDestCheck = nil
			if !*sdc {
				rec.SourceDestCheck = aws.Bool(false)
			}
		}
		return true, nil
	})
	if err != nil {
		if errors.Is(err, notFound) {
			return nil, notFound
		}
		if errors.Is(err, noAttachment) {
			return nil, noAttachment
		}
		slog.ErrorContext(ctx, "ModifyNetworkInterfaceAttribute: KV update failed", "eniId", eniId, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifyNetworkInterfaceAttribute completed", "eniId", eniId, "accountID", accountID)

	if sgIds != nil {
		if err := s.requestUpdatePortSGsEvent(eniId, updated.PrivateIpAddress, updated.SecurityGroupIds); err != nil {
			slog.ErrorContext(ctx, "ModifyNetworkInterfaceAttribute: vpcd request failed", "eniId", eniId, "err", err)
			return nil, err
		}
	}

	return &ec2.ModifyNetworkInterfaceAttributeOutput{}, nil
}

// admitSourceDestCheckDisable admits a disabled check at the feature level.
// The caller holds done until the record is written. Below the level the
// value stays unsupported, as on a build that does not know it.
func (s *VPCServiceImpl) admitSourceDestCheckDisable(ctx context.Context) (func(), error) {
	if s.interfaceRouteAdmit == nil {
		return func() {}, errors.New(awserrors.ErrorUnsupported)
	}
	done, ok, err := s.interfaceRouteAdmit(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "source/destination check admission unreadable", "err", err)
		return done, errors.New(awserrors.ErrorServerInternal)
	}
	if !ok {
		return done, errors.New(awserrors.ErrorUnsupported)
	}
	return done, nil
}

// isRequesterManaged reports an interface a Spinifex service manages for the
// customer, which the customer may not change the check of.
func isRequesterManaged(record *ENIRecord) bool {
	return record.Tags[tags.ManagedByKey] != ""
}

var describeNetworkInterfacesPaging = paging.EC2{
	MaxResults: 1000,
	TooLarge:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value smaller than or equal to 1000.",
	TooSmall:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value greater than or equal to 5.",
	WithIDs:    "The parameter NetworkInterfaceIds cannot be used with the parameter MaxResults",
}

var describeNetworkInterfacesValidFilters = map[string]bool{
	"network-interface-id":     true,
	"subnet-id":                true,
	"vpc-id":                   true,
	"status":                   true,
	"private-ip-address":       true,
	"availability-zone":        true,
	"group-id":                 true,
	"mac-address":              true,
	"description":              true,
	"attachment.attachment-id": true,
	"attachment.instance-id":   true,
	"attachment.status":        true,
	"tag-key":                  true,
	"tag-value":                true,
}

// DescribeNetworkInterfaces lists ENIs with optional awsfilters.
func (s *VPCServiceImpl) DescribeNetworkInterfaces(ctx context.Context, input *ec2.DescribeNetworkInterfacesInput, accountID string) (*ec2.DescribeNetworkInterfacesOutput, error) {
	pageReq, err := describeNetworkInterfacesPaging.Parse("DescribeNetworkInterfaces", input.MaxResults, input.NextToken, len(input.NetworkInterfaceIds))
	if err != nil {
		return nil, err
	}

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeNetworkInterfacesValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeNetworkInterfaces: invalid filter", "err", err)
		return nil, err
	}

	enis := make([]*ec2.NetworkInterface, 0)
	groupNames := make(map[string]string)

	eniIDs := make(map[string]bool)
	for _, id := range input.NetworkInterfaceIds {
		if id != nil {
			if err := eniIDMalformedError(*id); err != nil {
				return nil, err
			}
			eniIDs[*id] = true
		}
	}

	// Named interfaces are read by key, so an ID-scoped describe never lists the bucket.
	var keys []string
	if len(eniIDs) > 0 {
		for id := range eniIDs {
			keys = append(keys, kvstore.AccountKey(accountID, id))
		}
	} else {
		keys, err = s.eniKV.Keys(ctx)
		if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	prefix := accountID + "."
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}

		entry, err := s.eniKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			slog.ErrorContext(ctx, "DescribeNetworkInterfaces: failed to read ENI record", "key", key, "error", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "Failed to unmarshal ENI record", "key", key, "error", err)
			continue
		}

		if len(eniIDs) > 0 && !eniIDs[record.NetworkInterfaceId] {
			continue
		}
		if !eniMatchesFilters(&record, parsedFilters) {
			continue
		}

		s.fillSGNames(ctx, accountID, record.SecurityGroupIds, groupNames)
		enis = append(enis, s.eniRecordToEC2(&record, accountID, groupNames, s.vpcDNSHostnames(ctx, accountID, record.VpcId)))
	}

	// If specific ENI IDs were requested but not found, return error
	if len(eniIDs) > 0 {
		found := make(map[string]bool)
		for _, eni := range enis {
			if eni.NetworkInterfaceId != nil {
				found[*eni.NetworkInterfaceId] = true
			}
		}
		for _, id := range input.NetworkInterfaceIds {
			if id != nil && !found[*id] {
				return nil, eniNotFoundError(*id)
			}
		}
	}

	enis, nextToken := paging.EC2Page(enis, func(e *ec2.NetworkInterface) string { return *e.NetworkInterfaceId }, pageReq)

	slog.InfoContext(ctx, "DescribeNetworkInterfaces completed", "count", len(enis), "accountID", accountID)

	return &ec2.DescribeNetworkInterfacesOutput{
		NetworkInterfaces: enis,
		NextToken:         nextToken,
	}, nil
}

// eniMatchesFilters checks whether an ENI record matches all parsed awsfilters.
func eniMatchesFilters(record *ENIRecord, filters map[string][]string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}
		switch name {
		case "network-interface-id":
			if !awsfilters.MatchesAny(values, record.NetworkInterfaceId) {
				return false
			}
		case "subnet-id":
			if !awsfilters.MatchesAny(values, record.SubnetId) {
				return false
			}
		case "vpc-id":
			if !awsfilters.MatchesAny(values, record.VpcId) {
				return false
			}
		case "status":
			if !awsfilters.MatchesAny(values, record.Status) {
				return false
			}
		case "private-ip-address":
			if !awsfilters.MatchesAny(values, record.PrivateIpAddress) {
				return false
			}
		case "availability-zone":
			if !awsfilters.MatchesAny(values, record.AvailabilityZone) {
				return false
			}
		case "group-id":
			if record.hidesGroups() || !slices.ContainsFunc(record.SecurityGroupIds, func(sgId string) bool {
				return awsfilters.MatchesAny(values, sgId)
			}) {
				return false
			}
		case "mac-address":
			if !awsfilters.MatchesAny(values, record.MacAddress) {
				return false
			}
		case "description":
			if !awsfilters.MatchesAny(values, record.Description) {
				return false
			}
		case "attachment.attachment-id":
			if !awsfilters.MatchesAny(values, record.AttachmentId) {
				return false
			}
		case "attachment.instance-id":
			if !awsfilters.MatchesAny(values, record.InstanceId) {
				return false
			}
		case "attachment.status":
			status := "detached"
			if record.InstanceId != "" {
				status = "attached"
			}
			if !awsfilters.MatchesAny(values, status) {
				return false
			}
		default:
			return false
		}
	}
	return awsfilters.MatchesTags(filters, record.Tags)
}

// AttachENI marks an ENI as attached to an instance (internal use by RunInstances).
// accountID scopes the lookup to the correct KV key.
func (s *VPCServiceImpl) AttachENI(accountID, eniId, instanceId string, deviceIndex int64) (string, error) {
	return s.attachENI(context.Background(), accountID, eniId, instanceId, deviceIndex, "", false)
}

// AttachNetworkInterface attaches an ENI on a customer's AttachNetworkInterface
// call. As on AWS, the new attachment keeps the interface when the instance
// terminates. The same write marks the hot-plug as attaching.
func (s *VPCServiceImpl) AttachNetworkInterface(accountID, eniId, instanceId string, deviceIndex int64) (string, error) {
	return s.attachENI(context.Background(), accountID, eniId, instanceId, deviceIndex, "", true)
}

// AttachENIWithOwner attaches the ENI and records instanceOwnerID as the owner
// of the attached instance in the same write, so no later write can lose the
// stamp. An empty owner leaves the record's owner untouched.
func (s *VPCServiceImpl) AttachENIWithOwner(accountID, eniId, instanceId string, deviceIndex int64, instanceOwnerID string) (string, error) {
	return s.attachENI(context.Background(), accountID, eniId, instanceId, deviceIndex, instanceOwnerID, false)
}

func (s *VPCServiceImpl) attachENI(ctx context.Context, accountID, eniId, instanceId string, deviceIndex int64, instanceOwnerID string, hotPlug bool) (string, error) {
	attachmentId := awsidentifiers.GenerateResourceID("eni-attach")
	err := s.casENI(ctx, kvstore.AccountKey(accountID, eniId), eniId, func(record *ENIRecord) error {
		if record.Status == "in-use" {
			return errors.New(awserrors.ErrorInvalidNetworkInterfaceInUse)
		}
		// A record detached by older code can still hold an earlier
		// attachment's hot-plug state; none of it belongs to this one.
		record.ClearAttachment()
		record.Status = "in-use"
		record.AttachmentId = attachmentId
		record.InstanceId = instanceId
		record.DeviceIndex = deviceIndex
		record.AttachTime = time.Now().UTC()
		if instanceOwnerID != "" {
			record.InstanceOwnerId = instanceOwnerID
		}
		// A customer attach keeps the interface on terminate, as on AWS. Other
		// attaches default to true and keep an earlier explicit value.
		if hotPlug {
			record.AttachmentStatus = "attaching"
			record.AttachmentStateAt = time.Now()
			record.LastAttachError = ""
			record.DeleteOnTermination = aws.Bool(false)
		} else if record.DeleteOnTermination == nil {
			record.DeleteOnTermination = aws.Bool(true)
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	slog.InfoContext(ctx, "ENI attached", "eniId", eniId, "instanceId", instanceId, "attachmentId", attachmentId)
	return attachmentId, nil
}

// DetachENI marks an ENI as detached from an instance (internal use by TerminateInstances).
// accountID scopes the lookup to the correct KV key.
func (s *VPCServiceImpl) DetachENI(ctx context.Context, accountID, eniId string) error {
	key := kvstore.AccountKey(accountID, eniId)
	entry, err := s.eniKV.Get(ctx, key)
	if err != nil {
		return kvReadError(err, eniNotFoundError(eniId))
	}

	var record ENIRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return errors.New(awserrors.ErrorServerInternal)
	}

	// One write at the revision read, never retried: a retry would detach
	// whatever attachment the record holds by then.
	record.ClearAttachment()

	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("failed to marshal ENI record: %w", err)
	}
	if _, err := s.eniKV.Update(ctx, key, data, entry.Revision()); err != nil {
		return errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ENI detached", "eniId", eniId)
	return nil
}

// ClearAttachment ends the record's attachment and its hot-plug state, so the
// interface is available with nothing left of the attachment it held.
func (r *ENIRecord) ClearAttachment() {
	r.Status = "available"
	r.InstanceId = ""
	r.AttachmentId = ""
	r.DeviceIndex = 0
	r.AttachTime = time.Time{}
	r.AttachmentStatus = ""
	r.HotPlugSlot = 0
	r.DetachForce = false
	r.AttachmentStateAt = time.Time{}
}

// DeletesOnTermination reads an unset flag as true, the default terminate uses.
func (r *ENIRecord) DeletesOnTermination() bool {
	return r.DeleteOnTermination == nil || *r.DeleteOnTermination
}

// HoldsAttachment matches a record that still holds the attachment id.
func HoldsAttachment(id string) func(*ENIRecord) bool {
	return func(r *ENIRecord) bool { return id != "" && r.AttachmentId == id }
}

// SameAttachment matches a record still in the attachment state seen had, so a
// writer that acts on a listed record never acts on a later attachment.
func SameAttachment(seen *ENIRecord) func(*ENIRecord) bool {
	instanceID, attachmentID, status := seen.InstanceId, seen.AttachmentId, seen.AttachmentStatus
	return func(r *ENIRecord) bool {
		return r.InstanceId == instanceID && r.AttachmentId == attachmentID && r.AttachmentStatus == status
	}
}

// errNotHeld stops a conditional write whose record no longer holds.
var errNotHeld = errors.New("ENI record no longer holds the attachment")

// UpdateENIIf applies fn only while holds is true for the stored record, and
// judges holds again after a revision conflict. applied is false when the
// record is absent or no longer holds.
func (s *VPCServiceImpl) UpdateENIIf(ctx context.Context, accountID, eniID string, holds func(*ENIRecord) bool, fn func(*ENIRecord)) (applied bool, err error) {
	err = s.casENI(ctx, kvstore.AccountKey(accountID, eniID), eniID, func(r *ENIRecord) error {
		if !holds(r) {
			return errNotHeld
		}
		fn(r)
		return nil
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errNotHeld), awserrors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// DetachENIIf ends the attachment only while holds is true for the stored record.
func (s *VPCServiceImpl) DetachENIIf(ctx context.Context, accountID, eniID string, holds func(*ENIRecord) bool) (bool, error) {
	return s.UpdateENIIf(ctx, accountID, eniID, holds, (*ENIRecord).ClearAttachment)
}

// GetENIRecord reads the ENIRecord for eniId scoped to accountID. Used by
// hot-plug handlers that need the record's MAC + AttachmentId before
// running the QMP pipeline.
func (s *VPCServiceImpl) GetENIRecord(accountID, eniId string) (ENIRecord, error) {
	return s.getENIRecord(context.Background(), accountID, eniId)
}

func (s *VPCServiceImpl) getENIRecord(ctx context.Context, accountID, eniId string) (ENIRecord, error) {
	key := kvstore.AccountKey(accountID, eniId)
	entry, err := s.eniKV.Get(ctx, key)
	if err != nil {
		return ENIRecord{}, kvReadError(err, eniNotFoundError(eniId))
	}
	var record ENIRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return ENIRecord{}, errors.New(awserrors.ErrorServerInternal)
	}
	return record, nil
}

// UpdateENI applies fn to the ENIRecord identified by eniId and persists
// the result under the same revision token (compare-and-swap). fn must
// not block on external I/O; the KV update slot is contended.
func (s *VPCServiceImpl) UpdateENI(accountID, eniId string, fn func(*ENIRecord)) error {
	return s.updateENI(context.Background(), accountID, eniId, fn)
}

func (s *VPCServiceImpl) updateENI(ctx context.Context, accountID, eniId string, fn func(*ENIRecord)) error {
	return s.casENI(ctx, kvstore.AccountKey(accountID, eniId), eniId, func(r *ENIRecord) error {
		fn(r)
		return nil
	})
}

const (
	eniCASAttempts = 3
	eniCASBackoff  = 10 * time.Millisecond
)

// storeError reports ServerInternal to API callers while keeping the store
// failure reachable through errors.Is for the caller's log.
type storeError struct{ cause error }

func (e *storeError) Error() string { return awserrors.ErrorServerInternal }
func (e *storeError) Unwrap() error { return e.cause }

// casENI reads the ENI record, applies mutate and writes it back under the
// revision it read. A direct get can be answered by a replica that has not yet
// applied the caller's own earlier write, so a revision conflict re-reads and
// re-applies mutate, bounded. mutate may run more than once and must only
// depend on the record it is given.
func (s *VPCServiceImpl) casENI(ctx context.Context, key, eniId string, mutate func(*ENIRecord) error) error {
	var lastErr error
	attempts := 0
	for attempt := range eniCASAttempts {
		attempts = attempt + 1
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return &storeError{ctx.Err()}
			case <-time.After(time.Duration(attempt) * eniCASBackoff):
			}
		}
		entry, err := s.eniKV.Get(ctx, key)
		if err != nil {
			return kvReadError(err, eniNotFoundError(eniId))
		}
		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			return errors.New(awserrors.ErrorServerInternal)
		}
		if err := mutate(&record); err != nil {
			return err
		}
		data, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("marshal ENI record: %w", err)
		}
		if _, err = s.eniKV.Update(ctx, key, data, entry.Revision()); err == nil {
			if attempt > 0 {
				slog.InfoContext(ctx, "ENI write succeeded after revision conflict", "eniId", eniId, "attempt", attempt+1)
			}
			return nil
		}
		lastErr = err
		if !errors.Is(err, jetstream.ErrKeyExists) {
			break
		}
	}
	slog.ErrorContext(ctx, "ENI write failed", "eniId", eniId, "attempts", attempts, "err", lastErr)
	return &storeError{lastErr}
}

// ListInstanceENIs returns every ENIRecord in accountID currently attached to
// instanceID. Used by the hot-plug reconciler to converge a node's instances
// against KV on restart.
func (s *VPCServiceImpl) ListInstanceENIs(accountID, instanceID string) ([]ENIRecord, error) {
	return s.listInstanceENIs(context.Background(), accountID, instanceID)
}

func (s *VPCServiceImpl) listInstanceENIs(ctx context.Context, accountID, instanceID string) ([]ENIRecord, error) {
	keys, err := s.eniKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	prefix := accountID + "."
	var out []ENIRecord
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.eniKV.Get(ctx, key)
		if err != nil {
			continue
		}
		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}
		if record.InstanceId == instanceID {
			out = append(out, record)
		}
	}
	return out, nil
}

// AccountENI pairs a record with the account its key is scoped by, which a
// cluster-wide sweep needs because it has no single account to scope to.
type AccountENI struct {
	AccountID string
	Record    ENIRecord
}

// ListAbandonedInstanceENIs returns auto-created instance ENIs that never
// reached an attachment and are older than minAge.
//
// A launch attaches within seconds of creating the ENI, and stopping an
// instance leaves the attachment in place, so an unattached one this old is
// the residue of a launch that died in between. Such a record keeps its
// security group undeletable forever, since the SG dependency check counts it.
func (s *VPCServiceImpl) ListAbandonedInstanceENIs(ctx context.Context, minAge time.Duration) ([]AccountENI, error) {
	return s.scanENIs(ctx, func(record *ENIRecord) bool {
		return eniIsAbandonedLaunch(record, minAge)
	})
}

// ListAttachedInstanceENIs returns every ENI older than minAge that still names
// an instance. The caller decides which of them are stale by asking whether the
// instance still exists; this only narrows the bucket to the records where that
// question is worth asking.
func (s *VPCServiceImpl) ListAttachedInstanceENIs(ctx context.Context, minAge time.Duration) ([]AccountENI, error) {
	return s.scanENIs(ctx, func(record *ENIRecord) bool {
		return eniNamesInstance(record, minAge)
	})
}

// scanENIs walks every account's ENI records and returns those match accepts.
// An unreadable or undecodable record is skipped: one bad entry must not stop a
// cluster-wide sweep.
func (s *VPCServiceImpl) scanENIs(ctx context.Context, match func(*ENIRecord) bool) ([]AccountENI, error) {
	keys, err := s.eniKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var out []AccountENI
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		accountID, _, found := strings.Cut(key, ".")
		if !found || accountID == "" {
			continue
		}
		entry, err := s.eniKV.Get(ctx, key)
		if err != nil {
			continue
		}
		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}
		if !match(&record) {
			continue
		}
		out = append(out, AccountENI{AccountID: accountID, Record: record})
	}
	return out, nil
}

// eniIsAbandonedLaunch reports whether a record is an instance ENI left behind
// by a launch that never attached it. A zero CreatedAt is not reapable: age is
// the only guard against deleting an ENI a launch is still using.
func eniIsAbandonedLaunch(record *ENIRecord, minAge time.Duration) bool {
	if !strings.HasPrefix(record.Description, AutoENIDescriptionPrefix) {
		return false
	}
	if record.InstanceId != "" || record.AttachmentId != "" || record.Status == "in-use" {
		return false
	}
	if record.CreatedAt.IsZero() {
		return false
	}
	return time.Since(record.CreatedAt) >= minAge
}

// eniNamesInstance reports whether a record claims an instance and is old enough
// that a launch could no longer still be wiring it up. A zero CreatedAt is
// excluded for the same reason it is in eniIsAbandonedLaunch: age is the only
// guard against acting on an ENI a launch is still using.
func eniNamesInstance(record *ENIRecord, minAge time.Duration) bool {
	if record.InstanceId == "" {
		return false
	}
	if record.CreatedAt.IsZero() {
		return false
	}
	return time.Since(record.CreatedAt) >= minAge
}

// FindENIByAttachment scans the ENI bucket for the record with the given
// AttachmentId. Used by DetachNetworkInterface which identifies by attachment ID.
func (s *VPCServiceImpl) FindENIByAttachment(accountID, attachmentId string) (ENIRecord, error) {
	return s.findENIByAttachment(context.Background(), accountID, attachmentId)
}

func (s *VPCServiceImpl) findENIByAttachment(ctx context.Context, accountID, attachmentId string) (ENIRecord, error) {
	keys, err := s.eniKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return ENIRecord{}, errors.New(awserrors.ErrorServerInternal)
	}
	prefix := accountID + "."
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.eniKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue // deleted after Keys()
		}
		if err != nil {
			return ENIRecord{}, &storeError{err}
		}
		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}
		if record.AttachmentId == attachmentId {
			return record, nil
		}
	}
	return ENIRecord{}, AttachmentNotFoundError(attachmentId)
}

// AttachmentNotFoundError is EC2's InvalidAttachmentID.NotFound answer for an
// interface attachment ID that names no attachment.
func AttachmentNotFoundError(attachmentID string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidAttachmentIDNotFound, "The interface attachment '%s' does not exist.", attachmentID)
}

// UpdateENIPublicIP updates the PublicIpAddress and PublicIpPool on an ENI record.
func (s *VPCServiceImpl) UpdateENIPublicIP(accountID, eniId, publicIP, poolName string) error {
	return s.updateENIPublicIP(context.Background(), accountID, eniId, publicIP, poolName)
}

func (s *VPCServiceImpl) updateENIPublicIP(ctx context.Context, accountID, eniId, publicIP, poolName string) error {
	key := kvstore.AccountKey(accountID, eniId)
	entry, err := s.eniKV.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("ENI %s not found: %w", eniId, err)
	}

	var record ENIRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return fmt.Errorf("unmarshal ENI record: %w", err)
	}

	record.PublicIpAddress = publicIP
	record.PublicIpPool = poolName

	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal ENI record: %w", err)
	}
	if _, err := s.eniKV.Update(ctx, key, data, entry.Revision()); err != nil {
		return fmt.Errorf("update ENI record: %w", err)
	}

	slog.InfoContext(ctx, "Updated ENI with public IP", "eniId", eniId, "publicIp", publicIP, "pool", poolName)
	return nil
}

// SwapENIPublicIP sets the ENI's public address to to only while the record
// names from, and judges that again after a revision conflict. swapped is
// false when the record is absent or names another address.
func (s *VPCServiceImpl) SwapENIPublicIP(ctx context.Context, accountID, eniID, from, to, poolName string) (swapped bool, err error) {
	return s.UpdateENIIf(ctx, accountID, eniID,
		func(r *ENIRecord) bool { return r.PublicIpAddress == from },
		func(r *ENIRecord) { r.PublicIpAddress, r.PublicIpPool = to, poolName })
}

// fillSGNames records in names the name of each group in ids it does not
// already hold. A group that cannot be read is recorded as "", so it is listed
// without a name and not looked up again.
func (s *VPCServiceImpl) fillSGNames(ctx context.Context, accountID string, ids []string, names map[string]string) {
	for _, id := range ids {
		if _, ok := names[id]; ok {
			continue
		}
		names[id] = ""
		entry, err := s.sgKV.Get(ctx, kvstore.AccountKey(accountID, id))
		if err != nil {
			slog.WarnContext(ctx, "fillSGNames: SG read failed", "groupId", id, "err", err)
			continue
		}
		var rec SecurityGroupRecord
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			slog.WarnContext(ctx, "fillSGNames: SG unmarshal failed", "groupId", id, "err", err)
			continue
		}
		names[id] = rec.GroupName
	}
}

// vpcDNSHostnames reports whether the VPC has enableDnsHostnames on. An
// unreadable VPC reads as off, so its interfaces go unnamed.
func (s *VPCServiceImpl) vpcDNSHostnames(ctx context.Context, accountID, vpcID string) bool {
	entry, err := s.vpcKV.Get(ctx, kvstore.AccountKey(accountID, vpcID))
	if err != nil {
		slog.WarnContext(ctx, "vpcDNSHostnames: VPC read failed", "vpcId", vpcID, "err", err)
		return false
	}
	var rec VPCRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		slog.WarnContext(ctx, "vpcDNSHostnames: VPC unmarshal failed", "vpcId", vpcID, "err", err)
		return false
	}
	return rec.EnableDnsHostnames
}

// eniRecordToEC2 converts an ENI record to an EC2 NetworkInterface, naming
// each security group from groupNames. AWS names the interface only while its
// VPC has enableDnsHostnames on.
func (s *VPCServiceImpl) eniRecordToEC2(record *ENIRecord, accountID string, groupNames map[string]string, dnsHostnames bool) *ec2.NetworkInterface {
	// ENIs with spinifex:managed-by tag are system-managed (e.g. by ELBv2)
	requesterManaged := isRequesterManaged(record)

	eni := &ec2.NetworkInterface{
		NetworkInterfaceId: aws.String(record.NetworkInterfaceId),
		SubnetId:           aws.String(record.SubnetId),
		VpcId:              aws.String(record.VpcId),
		AvailabilityZone:   aws.String(record.AvailabilityZone),
		PrivateIpAddress:   aws.String(record.PrivateIpAddress),
		MacAddress:         aws.String(record.MacAddress),
		Description:        aws.String(record.Description),
		Status:             aws.String(record.Status),
		OwnerId:            aws.String(accountID),
		RequesterManaged:   aws.Bool(requesterManaged),
		InterfaceType:      aws.String(cmp.Or(record.InterfaceType, "interface")),
		SourceDestCheck:    aws.Bool(record.SourceDestCheckEnabled()),
		PrivateIpAddresses: []*ec2.NetworkInterfacePrivateIpAddress{
			{
				Primary:          aws.Bool(true),
				PrivateIpAddress: aws.String(record.PrivateIpAddress),
			},
		},
		Groups: []*ec2.GroupIdentifier{},
	}

	if len(record.SecurityGroupIds) > 0 && !record.hidesGroups() {
		groups := make([]*ec2.GroupIdentifier, 0, len(record.SecurityGroupIds))
		for _, sgId := range record.SecurityGroupIds {
			group := &ec2.GroupIdentifier{GroupId: aws.String(sgId)}
			if name := groupNames[sgId]; name != "" {
				group.GroupName = aws.String(name)
			}
			groups = append(groups, group)
		}
		eni.Groups = groups
	}

	if dnsHostnames && s.privateDNSName != nil && record.PrivateIpAddress != "" {
		if name := s.privateDNSName(record.PrivateIpAddress); name != "" {
			eni.PrivateDnsName = aws.String(name)
			eni.PrivateIpAddresses[0].PrivateDnsName = aws.String(name)
		}
	}

	if record.PublicIpAddress != "" {
		eni.Association = &ec2.NetworkInterfaceAssociation{
			PublicIp: aws.String(record.PublicIpAddress),
		}
	}

	if record.AttachmentId != "" {
		// A system VM's owner is the internal system account, which AWS never
		// exposes: its service-managed ENIs report the ELB service alias instead.
		instanceOwner := cmp.Or(record.InstanceOwnerId, accountID)
		if instanceOwner == awsidentifiers.GlobalAccountID {
			instanceOwner = "amazon-elb"
		}
		eni.Attachment = &ec2.NetworkInterfaceAttachment{
			AttachmentId:        aws.String(record.AttachmentId),
			InstanceOwnerId:     aws.String(instanceOwner),
			DeviceIndex:         aws.Int64(record.DeviceIndex),
			NetworkCardIndex:    aws.Int64(0),
			Status:              aws.String("attached"),
			DeleteOnTermination: aws.Bool(record.DeletesOnTermination()),
		}
		if !record.AttachTime.IsZero() {
			eni.Attachment.AttachTime = aws.Time(record.AttachTime)
		}
		// A service attachment names no instance, as on AWS.
		if record.InstanceId != "" {
			eni.Attachment.InstanceId = aws.String(record.InstanceId)
		}
	}

	eni.TagSet = tags.MapToEC2(record.Tags)

	return eni
}

// publishPortEvent sends vpc.delete-port via request-reply so vpcd confirms
// the LSP is gone before a same-IP recreate can collide with a stale one.
// Non-fatal: the ENI KV row is already gone, so a failure is only logged.
func (s *VPCServiceImpl) publishPortEvent(eniId, subnetId, vpcId, privateIP, macAddr string, sgIds []string, suppressDHCP bool) {
	err := projection.New(s.natsConn).DeletePort(networkv1.PortEvent{
		NetworkInterfaceId: eniId,
		SubnetId:           subnetId,
		VpcId:              vpcId,
		PrivateIpAddress:   privateIP,
		MacAddress:         macAddr,
		SecurityGroupIds:   sgIds,
		SuppressDHCP:       suppressDHCP,
	})
	if err != nil {
		slog.Warn("vpc: delete-port request failed, relying on reconciler orphan prune",
			"eniId", eniId, "err", err)
	}
}

// requestPortEvent sends a port lifecycle event via request-reply so vpcd
// OVSDB failures surface to the caller rather than being swallowed.
func (s *VPCServiceImpl) requestPortEvent(eniId, subnetId, vpcId, privateIP, macAddr string, sgIds []string, suppressDHCP bool) error {
	return projection.New(s.natsConn).CreatePort(networkv1.PortEvent{
		NetworkInterfaceId: eniId,
		SubnetId:           subnetId,
		VpcId:              vpcId,
		PrivateIpAddress:   privateIP,
		MacAddress:         macAddr,
		SecurityGroupIds:   sgIds,
		SuppressDHCP:       suppressDHCP,
	})
}

// requestUpdatePortSGsEvent sends a vpc.update-port-sgs event to vpcd via
// request-reply. Errors surface to the caller; vpcd computes the OVN diff.
func (s *VPCServiceImpl) requestUpdatePortSGsEvent(eniId, privateIP string, sgIds []string) error {
	return projection.New(s.natsConn).UpdatePortSecurityGroups(networkv1.PortSecurityGroupsUpdateEvent{
		NetworkInterfaceId: eniId,
		PrivateIpAddress:   privateIP,
		SecurityGroupIds:   sgIds,
	})
}

// publishNATEvent announces vpc.delete-nat unacknowledged: no ack, no retry.
// DeleteNetworkInterface's KV row is already gone, so there is nothing left
// to roll back to; the reconciler's orphan sweep is the backstop.
func (s *VPCServiceImpl) publishNATEvent(vpcId, externalIP, logicalIP, portName, mac string) {
	projection.New(s.natsConn).AnnounceNATDelete(vpcId, externalIP, logicalIP, portName, mac)
}

// validateSGAttachment validates SG IDs before any KV write. Returns
// InvalidGroup.NotFound, InvalidParameterValue, SecurityGroupsPerInterfaceLimitExceeded,
// or MissingParameter per AWS contract.
const sgPerInterfaceLimit = 5

func (s *VPCServiceImpl) validateSGAttachment(ctx context.Context, accountID string, sgIds []string, vpcId string) error {
	if len(sgIds) == 0 {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if len(sgIds) > sgPerInterfaceLimit {
		return errors.New(awserrors.ErrorSecurityGroupsPerInterfaceLimitExceeded)
	}

	if err := s.requireVPCExists(ctx, accountID, vpcId); err != nil {
		return err
	}

	// Each SG must exist in the caller's account and belong to the same VPC.
	for _, sgId := range sgIds {
		sgEntry, err := s.sgKV.Get(ctx, kvstore.AccountKey(accountID, sgId))
		if err != nil {
			return kvReadError(err, sgNotFoundError(sgId))
		}
		var sg SecurityGroupRecord
		if err := json.Unmarshal(sgEntry.Value(), &sg); err != nil {
			return errors.New(awserrors.ErrorServerInternal)
		}
		if sg.VpcId != vpcId {
			return errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}
	return nil
}

// ENIHasEIP reports whether an Elastic IP is associated with eniID. It is the
// one question three different moments in an instance's life have to ask: an
// ENI delete may not return an EIP-backed address to the pool, a stop may not
// reclaim one, and a start must not auto-assign a second address beside one.
func (s *VPCServiceImpl) ENIHasEIP(ctx context.Context, accountID, eniID string) (bool, error) {
	return s.isEIPOwned(ctx, eniID, accountID)
}

// isEIPOwned checks whether the given ENI's public IP is owned by an Elastic IP.
// Returns (true, nil) if an EIP record references this ENI, (false, nil) if none
// match, or (false, err) if the KV store could not be read.
func (s *VPCServiceImpl) isEIPOwned(ctx context.Context, eniId, accountID string) (bool, error) {
	if s.eipKV == nil {
		return false, nil
	}
	keys, err := s.eipKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return false, nil
		}
		return false, fmt.Errorf("eipKV.Keys: %w", err)
	}
	prefix := accountID + "."
	for _, k := range keys {
		if len(k) < len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		entry, err := s.eipKV.Get(ctx, k)
		if err != nil {
			return false, fmt.Errorf("eipKV.Get(%s): %w", k, err)
		}
		var record struct {
			ENIId string `json:"eni_id"`
		}
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "isEIPOwned: malformed EIP record", "key", k, "err", err)
			continue
		}
		if record.ENIId == eniId {
			return true, nil
		}
	}
	return false, nil
}

// eniAddressError answers a requested private IP the subnet cannot hold, with
// AWS's message when the address lies outside the subnet's CIDR.
func eniAddressError(requested, cidrBlock string) error {
	addr, addrErr := netip.ParseAddr(requested)
	prefix, prefixErr := netip.ParsePrefix(cidrBlock)
	if addrErr == nil && prefixErr == nil && !prefix.Contains(addr) {
		return awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "Address does not fall within the subnet's address range")
	}
	return awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
		"%s is not a usable address in subnet %s", requested, cidrBlock)
}
