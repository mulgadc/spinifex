package eip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/migrate"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/singleflight"
)

// Ensure EIPServiceImpl implements EIPService.
var _ EIPService = (*EIPServiceImpl)(nil)

// EIPServiceImpl implements Elastic IP operations with NATS JetStream persistence.
type EIPServiceImpl struct {
	eipKV        jetstream.KeyValue
	externalIPAM *ec2vpc.ExternalIPAM
	vpcService   ec2vpc.VPCService
	natsConn     *nats.Conn
	// region is every address's NetworkBorderGroup: Spinifex has no Local or
	// Wavelength Zones, so the region is the only border group.
	region string

	// idemKV records AllocateAddress outcomes by retry token and allocSF joins
	// a retry to the call still in flight. Together they stop one SDK-level
	// retry from becoming a second allocation and a second DHCP lease.
	idemKV  jetstream.KeyValue
	allocSF singleflight.Group
}

// SubjectENIPublicIPChanged carries an EIP association to every daemon, because
// the node that serves AssociateAddress is load-balanced and is rarely the one
// running the instance. Fan-out with no queue group: the node holding the
// instance is the only one that acts, and every other ignores it.
const SubjectENIPublicIPChanged = "ec2.eni.public-ip-changed"

// ENIPublicIPChanged is the payload on SubjectENIPublicIPChanged. An empty
// PublicIP is a disassociate.
type ENIPublicIPChanged struct {
	InstanceID string `json:"instance_id"`
	ENIID      string `json:"eni_id"`
	PublicIP   string `json:"public_ip"`
	PoolName   string `json:"pool_name,omitempty"`
}

// NewEIPServiceImpl creates a new EIP service backed by NATS JetStream KV.
func NewEIPServiceImpl(ctx context.Context, natsConn *nats.Conn, externalIPAM *ec2vpc.ExternalIPAM, vpcService ec2vpc.VPCService, region string) (*EIPServiceImpl, error) {
	js, err := jetstream.New(natsConn)
	if err != nil {
		return nil, fmt.Errorf("failed to get JetStream context: %w", err)
	}

	eipKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketEIPs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketEIPs, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketEIPs, eipKV, KVBucketEIPsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketEIPs, err)
	}

	// TTL'd, so a failure to create it is not worth refusing to serve EIPs over:
	// a nil bucket only costs post-completion dedupe.
	idemKV, err := kvstore.GetOrCreateBucketWithTTL(ctx, js, KVBucketEIPIdempotency, 1, eipIdempotencyTTL)
	if err != nil {
		slog.Warn("EIP service: idempotency bucket unavailable; a retried AllocateAddress may allocate twice",
			"bucket", KVBucketEIPIdempotency, "err", err)
	}

	slog.Info("EIP service initialized with JetStream KV", "bucket", KVBucketEIPs)

	return &EIPServiceImpl{
		eipKV:        eipKV,
		externalIPAM: externalIPAM,
		vpcService:   vpcService,
		natsConn:     natsConn,
		region:       region,
		idemKV:       idemKV,
	}, nil
}

// AllocateAddress allocates a new Elastic IP from the external IPAM pool. A
// resend of the same call returns the first allocation rather than making
// another, so a slow DORA cannot multiply EIPs via SDK retries.
func (s *EIPServiceImpl) AllocateAddress(ctx context.Context, input *ec2.AllocateAddressInput, accountID string) (*ec2.AllocateAddressOutput, error) {
	return s.allocateOnce(ctx, accountID, func() (*ec2.AllocateAddressOutput, error) {
		return s.allocateAddress(ctx, input, accountID)
	})
}

func (s *EIPServiceImpl) allocateAddress(ctx context.Context, input *ec2.AllocateAddressInput, accountID string) (*ec2.AllocateAddressOutput, error) {
	allocID := awsidentifiers.GenerateResourceID("eipalloc")

	var publicIP, poolName string
	var err error

	if input.PublicIpv4Pool != nil && *input.PublicIpv4Pool != "" {
		// Allocate from a specific named pool.
		poolName = *input.PublicIpv4Pool
		publicIP, err = s.externalIPAM.AllocateFromPool(ctx, poolName, ec2vpc.PurposeEIP, allocID, "", "")
		if err != nil {
			slog.ErrorContext(ctx, "AllocateAddress: IPAM pool allocation failed", "pool", poolName, "err", err)
			// Carry the allocator's own error rather than a flat capacity code:
			// the gateway resolves the AWS code out of the wrap chain, so a
			// genuinely exhausted pool still surfaces
			// InsufficientAddressCapacity while an upstream DHCP or IPAM fault
			// reports as itself instead of wearing a capacity code it did not
			// earn.
			return nil, fmt.Errorf("allocate from pool %s: %w", poolName, err)
		}
	} else {
		// Allocate from the best pool matching region/AZ (empty strings = global fallback).
		region := ""
		az := ""
		publicIP, poolName, err = s.externalIPAM.AllocateIP(ctx, region, az, ec2vpc.PurposeEIP, allocID, "", "")
		if err != nil {
			slog.ErrorContext(ctx, "AllocateAddress: IPAM allocation failed", "err", err)
			return nil, fmt.Errorf("allocate external IP: %w", err)
		}
	}

	record := EIPRecord{
		AllocationId: allocID,
		PublicIp:     publicIP,
		PoolName:     poolName,
		State:        "allocated",
		Tags:         awstags.Extract(input.TagSpecifications, "elastic-ip"),
		CreatedAt:    time.Now(),
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal EIP record: %w", err)
	}
	if _, err := s.eipKV.Put(ctx, kvstore.AccountKey(accountID, allocID), data); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "AllocateAddress completed", "allocationId", allocID, "publicIp", publicIP, "pool", poolName, "accountID", accountID)

	return &ec2.AllocateAddressOutput{
		AllocationId:       aws.String(allocID),
		PublicIp:           aws.String(publicIP),
		Domain:             aws.String("vpc"),
		PublicIpv4Pool:     aws.String(poolName),
		NetworkBorderGroup: aws.String(s.region),
	}, nil
}

// ReleaseAddress releases a previously allocated Elastic IP back to the IPAM pool.
func (s *EIPServiceImpl) ReleaseAddress(ctx context.Context, input *ec2.ReleaseAddressInput, accountID string) (*ec2.ReleaseAddressOutput, error) {
	if input.AllocationId == nil || *input.AllocationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	allocID := *input.AllocationId
	key := kvstore.AccountKey(accountID, allocID)

	// The delete carries the revision the checks read, so a release that races
	// a claim fails on the revision and frees nothing; it then reads again.
	for range claimAttempts {
		entry, err := s.eipKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
				return nil, awserrors.IDNotFound(awserrors.ErrorInvalidAllocationIDNotFound, "allocation", allocID)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record EIPRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		if record.HeldByService() {
			return nil, errNatGatewayHeld()
		}
		// Cannot release an EIP that is still associated.
		if record.State == "associated" {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidIPAddressInUse, "Address %s is in use.", record.PublicIp)
		}

		if err := s.eipKV.Delete(ctx, key, jetstream.LastRevision(entry.Revision())); err != nil {
			if kvstore.IsRevisionConflict(err) {
				continue
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		// Release IP back to IPAM pool. User-driven release of an already-detached
		// EIP — unconditional (no owner ENI to scope to).
		if err := s.externalIPAM.ReleaseIP(ctx, record.PoolName, record.PublicIp, ""); err != nil {
			slog.WarnContext(ctx, "Failed to release IP back to IPAM pool", "allocationId", allocID, "ip", record.PublicIp, "pool", record.PoolName, "err", err)
		}

		slog.InfoContext(ctx, "ReleaseAddress completed", "allocationId", allocID, "publicIp", record.PublicIp, "accountID", accountID)
		return &ec2.ReleaseAddressOutput{}, nil
	}
	return nil, errors.New(awserrors.ErrorServerInternal)
}

// AssociateAddress associates an Elastic IP with an ENI or instance.
func (s *EIPServiceImpl) AssociateAddress(ctx context.Context, input *ec2.AssociateAddressInput, accountID string) (*ec2.AssociateAddressOutput, error) {
	if input.AllocationId == nil || *input.AllocationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// A malformed override, an empty one included, is refused from the request
	// alone, before any lookup.
	var overrideIP string
	if input.PrivateIpAddress != nil {
		addr, err := netip.ParseAddr(*input.PrivateIpAddress)
		if err != nil || !addr.Is4() {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "Invalid value '%s' for PrivateIpAddress", *input.PrivateIpAddress)
		}
		overrideIP = addr.String()
	}

	allocID := *input.AllocationId
	key := kvstore.AccountKey(accountID, allocID)

	entry, err := s.eipKV.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return nil, awserrors.IDNotFound(awserrors.ErrorInvalidAllocationIDNotFound, "allocation", allocID)
	}
	if err != nil {
		slog.ErrorContext(ctx, "AssociateAddress: read EIP record failed", "allocationId", allocID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var record EIPRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if record.HeldByService() {
		return nil, errNatGatewayHeld()
	}

	// Resolve the target ENI. Either by direct NetworkInterfaceId or by InstanceId lookup.
	var eniID, instanceID, privateIP, vpcID, macAddr string

	if input.NetworkInterfaceId != nil && *input.NetworkInterfaceId != "" {
		eniID = *input.NetworkInterfaceId
		eni, err := s.lookupENI(ctx, accountID, eniID)
		if err != nil {
			return nil, err
		}
		instanceID = eni.InstanceId
		privateIP = eni.PrivateIpAddress
		vpcID = eni.VpcId
		macAddr = eni.MacAddress
	} else if input.InstanceId != nil && *input.InstanceId != "" {
		instanceID = *input.InstanceId
		eni, err := s.lookupENIByInstance(ctx, accountID, instanceID)
		if err != nil {
			return nil, err
		}
		eniID = eni.NetworkInterfaceId
		privateIP = eni.PrivateIpAddress
		vpcID = eni.VpcId
		macAddr = eni.MacAddress
	} else {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// An ENI holds one private address; an override naming any other would
	// publish a NAT rule for an address no guest answers on.
	if overrideIP != "" && overrideIP != privateIP {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"The private IP address %s is not assigned to network interface %s", overrideIP, eniID)
	}

	associationID := awsidentifiers.GenerateResourceID("eipassoc")

	record.AssociationId = associationID
	record.ENIId = eniID
	record.InstanceId = instanceID
	record.PrivateIp = privateIP
	record.VpcId = vpcID
	record.MacAddress = macAddr
	record.State = "associated"

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal EIP record: %w", err)
	}
	if _, err := s.eipKV.Update(ctx, key, data, entry.Revision()); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	s.bindPoolOwner(ctx, record.PoolName, record.PublicIp, eniID)
	s.releaseReplacedPublicIP(ctx, accountID, eniID, record.PublicIp)
	s.stampENIPublicIP(ctx, accountID, eniID, record.PublicIp, record.PoolName)
	s.announcePublicIP(ctx, instanceID, eniID, record.PublicIp, record.PoolName)

	// Publish vpc.add-nat event (fire-and-forget).
	s.publishNATEvent(networkv1.NATAddSubject, vpcID, record.PublicIp, privateIP, eniID, macAddr)

	slog.InfoContext(ctx, "AssociateAddress completed",
		"allocationId", allocID,
		"associationId", associationID,
		"eniId", eniID,
		"instanceId", instanceID,
		"publicIp", record.PublicIp,
		"privateIp", privateIP,
		"accountID", accountID)

	return &ec2.AssociateAddressOutput{
		AssociationId: aws.String(associationID),
	}, nil
}

// DisassociateAddress removes an Elastic IP association from an ENI.
func (s *EIPServiceImpl) DisassociateAddress(ctx context.Context, input *ec2.DisassociateAddressInput, accountID string) (*ec2.DisassociateAddressOutput, error) {
	if input.AssociationId == nil || *input.AssociationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	associationID := *input.AssociationId

	// Find the EIP record by association ID.
	record, key, revision, err := s.findByAssociationID(ctx, accountID, associationID)
	if err != nil {
		return nil, err
	}
	if record.HeldByService() {
		return nil, errNatGatewayHeld()
	}

	// Publish vpc.delete-nat event before clearing association (fire-and-forget).
	if record.ENIId != "" {
		eni, lookupErr := s.lookupENI(ctx, accountID, record.ENIId)
		macAddr := ""
		if lookupErr == nil {
			macAddr = eni.MacAddress
		}
		s.publishNATEvent(networkv1.NATDeleteSubject, record.VpcId, record.PublicIp, record.PrivateIp, record.ENIId, macAddr)
	}

	poolName, publicIP := record.PoolName, record.PublicIp
	eniID, instanceID := record.ENIId, record.InstanceId
	clearAssociation(record)

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal EIP record: %w", err)
	}
	if _, err := s.eipKV.Update(ctx, key, data, revision); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.bindPoolOwner(ctx, poolName, publicIP, "")
	s.stampENIPublicIP(ctx, accountID, eniID, "", "")
	s.announcePublicIP(ctx, instanceID, eniID, "", "")

	slog.InfoContext(ctx, "DisassociateAddress completed", "associationId", associationID, "accountID", accountID)

	return &ec2.DisassociateAddressOutput{}, nil
}

// eniRecordReader is the ENI read releaseReplacedPublicIP needs: the described
// interface carries no pool name, and a release must name the pool.
type eniRecordReader interface {
	GetENIRecord(accountID, eniID string) (ec2vpc.ENIRecord, error)
}

// releaseReplacedPublicIP returns the auto-assigned address an Elastic IP
// displaces to its pool, as AWS releases it on associate. Nothing refers to it
// once the ENI is restamped, so it stayed allocated, and billed by a cloud pool.
//
// An address another associated EIP holds is the customer's and is left alone.
// Logged rather than returned, like bindPoolOwner: the association has landed.
func (s *EIPServiceImpl) releaseReplacedPublicIP(ctx context.Context, accountID, eniID, eipPublicIP string) {
	reader, ok := s.vpcService.(eniRecordReader)
	if !ok || eniID == "" {
		return
	}
	eni, err := reader.GetENIRecord(accountID, eniID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the ENI an Elastic IP is replacing the public IP of",
			"eniId", eniID, "err", err)
		return
	}
	ip, pool := eni.PublicIpAddress, eni.PublicIpPool
	if ip == "" || pool == "" || ip == eipPublicIP {
		return
	}
	matches, err := s.findByENI(ctx, accountID, eniID)
	if err != nil {
		slog.WarnContext(ctx, "could not check the displaced public IP against Elastic IPs; leaving it allocated",
			"eniId", eniID, "publicIp", ip, "err", err)
		return
	}
	for _, m := range matches {
		if m.record.PublicIp == ip {
			return
		}
	}

	s.publishNATEvent(networkv1.NATDeleteSubject, eni.VpcId, ip, eni.PrivateIpAddress, eniID, eni.MacAddress)
	if err := s.externalIPAM.ReleaseIP(ctx, pool, ip, eniID); err != nil {
		slog.WarnContext(ctx, "failed to release the public IP an Elastic IP displaced",
			"eniId", eniID, "publicIp", ip, "pool", pool, "err", err)
		return
	}
	slog.InfoContext(ctx, "released the auto-assigned public IP an Elastic IP displaced",
		"eniId", eniID, "publicIp", ip, "pool", pool)
}

// bindPoolOwner tells the pool which ENI now holds publicIP, empty for none.
// Most pools have nothing to do with it; a pool whose addresses are delivered
// to one node needs it, because an EIP is allocated with no ENI and this is the
// only point the owner is ever known.
//
// Logged rather than returned: the association itself has already been written
// and is what AWS answers on, so failing the call here would report an error for
// an association that did happen. The pool's own reconcile converges it.
func (s *EIPServiceImpl) bindPoolOwner(ctx context.Context, poolName, publicIP, eniID string) {
	if poolName == "" || publicIP == "" {
		return
	}
	if err := s.externalIPAM.BindOwner(ctx, poolName, publicIP, eniID); err != nil {
		slog.WarnContext(ctx, "failed to record the EIP owner with its pool",
			"pool", poolName, "publicIp", publicIP, "eniId", eniID, "err", err)
	}
}

// announcePublicIP tells every daemon that eniID's public address changed, so
// the one running the instance can report it. Best-effort: the EIP and ENI
// records are already written and are what the next reconcile reads, so a lost
// announcement costs a stale DescribeInstances until then, not correctness.
func (s *EIPServiceImpl) announcePublicIP(ctx context.Context, instanceID, eniID, publicIP, poolName string) {
	if s.natsConn == nil || instanceID == "" {
		return
	}
	payload, err := json.Marshal(ENIPublicIPChanged{
		InstanceID: instanceID, ENIID: eniID, PublicIP: publicIP, PoolName: poolName,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to encode the public-IP change announcement",
			"instanceId", instanceID, "err", err)
		return
	}
	if err := s.natsConn.Publish(SubjectENIPublicIPChanged, payload); err != nil {
		slog.WarnContext(ctx, "failed to announce the public-IP change",
			"instanceId", instanceID, "eniId", eniID, "publicIp", publicIP, "err", err)
	}
}

// eniPublicIPStamper is the ENI-record write the EIP service needs. Narrowed to
// this one method rather than widening VPCService, which every other consumer
// would then have to implement.
type eniPublicIPStamper interface {
	UpdateENIPublicIP(accountID, eniID, publicIP, poolName string) error
}

// stampENIPublicIP records the address on the ENI, empty to clear it. The ENI
// record is what IMDS serves and what the network reconcile reads, so without
// this an associated EIP was visible only on the EIP record and the interface
// still advertised whatever launch assigned it.
//
// Logged rather than returned, like bindPoolOwner: the association is already
// written and answered on, so failing here would report an error for something
// that did happen.
func (s *EIPServiceImpl) stampENIPublicIP(ctx context.Context, accountID, eniID, publicIP, poolName string) {
	if eniID == "" {
		return
	}
	stamper, ok := s.vpcService.(eniPublicIPStamper)
	if !ok {
		return
	}
	if err := stamper.UpdateENIPublicIP(accountID, eniID, publicIP, poolName); err != nil {
		slog.WarnContext(ctx, "failed to stamp the public IP on the ENI record",
			"eniId", eniID, "publicIp", publicIP, "err", err)
	}
}

// errNatGatewayHeld is AWS's answer to disassociating or releasing the address
// a NAT gateway holds; associating it elsewhere is refused the same way. An
// address a load balancer holds gets the same answer.
func errNatGatewayHeld() error {
	return awserrors.Errorf(awserrors.ErrorAuthFailure, "You do not have permission to access the specified resource.")
}

// clearAssociation reverts a record to the unassociated "allocated" state. The
// allocation itself survives: disassociating never hands the address back.
func clearAssociation(record *EIPRecord) {
	record.AssociationId = ""
	record.ENIId = ""
	record.InstanceId = ""
	record.PrivateIp = ""
	record.VpcId = ""
	record.MacAddress = ""
	record.State = "allocated"
}

// DisassociateByENI releases the association an EIP holds on eniID, reporting
// whether one was found. Instance teardown deletes the ENI but nothing released
// the EIP behind it, so the record stayed "associated" against a guest that no
// longer exists and the reconciler kept re-asserting its dnat_and_snat and
// probing a port that could never bind. No association is success, so a re-run
// of terminate converges. The allocation is left intact, matching AWS: an EIP
// survives the instance it was attached to.
func (s *EIPServiceImpl) DisassociateByENI(ctx context.Context, accountID, eniID string) (bool, error) {
	if eniID == "" {
		return false, nil
	}
	matches, err := s.findByENI(ctx, accountID, eniID)
	if err != nil {
		return false, err
	}
	if len(matches) == 0 {
		return false, nil
	}

	for _, m := range matches {
		record := m.record

		// The MAC comes off the record rather than a fresh ENI lookup: this runs
		// as part of tearing that ENI down, so the interface may already be gone.
		s.publishNATEvent(networkv1.NATDeleteSubject, record.VpcId, record.PublicIp, record.PrivateIp, eniID, record.MacAddress)

		publicIP, allocationID, poolName := record.PublicIp, record.AllocationId, record.PoolName
		clearAssociation(record)

		data, err := json.Marshal(record)
		if err != nil {
			return false, fmt.Errorf("marshal EIP record: %w", err)
		}
		if _, err := s.eipKV.Update(ctx, m.key, data, m.revision); err != nil {
			return false, errors.New(awserrors.ErrorServerInternal)
		}
		s.bindPoolOwner(ctx, poolName, publicIP, "")
		// No ENI stamp to clear: this runs while that ENI is being deleted.

		slog.InfoContext(ctx, "DisassociateByENI completed",
			"eniId", eniID, "publicIp", publicIP, "allocationId", allocationID, "accountID", accountID)
	}
	return true, nil
}

// eipMatch is a decoded EIP record with the CAS handle needed to write it back.
type eipMatch struct {
	record   *EIPRecord
	key      string
	revision uint64
}

// findByENI returns every associated EIP record holding eniID, empty when the
// account has none. Unlike findByAssociationID an absent match is not an error:
// teardown asks this of every ENI, and most carry no EIP. All matches are
// returned, not the first: an ENI can hold more than one EIP, and stopping at
// one strands the rest associated to an interface that is being deleted.
func (s *EIPServiceImpl) findByENI(ctx context.Context, accountID, eniID string) ([]eipMatch, error) {
	prefix := accountID + "."
	keys, err := s.eipKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var matches []eipMatch
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if k == kvstore.VersionKey || !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := s.eipKV.Get(ctx, k)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			// An unreadable record must not read as "this ENI has no EIP":
			// the caller deletes the interface on that answer, and the
			// association would be stranded with nothing left to find it.
			return nil, fmt.Errorf("eipKV.Get(%s): %w", k, err)
		}
		var record EIPRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "findByENI: malformed EIP record", "key", k, "err", err)
			continue
		}
		if record.ENIId == eniID {
			matches = append(matches, eipMatch{record: &record, key: k, revision: entry.Revision()})
		}
	}
	return matches, nil
}

// describeAddressesValidFilters defines the set of filter names accepted by DescribeAddresses.
var describeAddressesValidFilters = map[string]bool{
	"allocation-id":  true,
	"public-ip":      true,
	"instance-id":    true,
	"association-id": true,
	"domain":         true,
}

// DescribeAddresses lists Elastic IPs with optional filtering by allocation ID.
func (s *EIPServiceImpl) DescribeAddresses(ctx context.Context, input *ec2.DescribeAddressesInput, accountID string) (*ec2.DescribeAddressesOutput, error) {
	allocIDs := awsidentifiers.Set(input.AllocationIds)

	publicIPs := awsidentifiers.Set(input.PublicIps)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeAddressesValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeAddresses: invalid filter", "err", err)
		return nil, err
	}

	prefix := accountID + "."
	keys, err := s.eipKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var addresses []*ec2.Address
	for _, k := range keys {
		if k == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(k, prefix) {
			continue
		}

		entry, err := s.eipKV.Get(ctx, k)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue // deleted between Keys() and Get()
			}
			slog.ErrorContext(ctx, "Failed to get EIP record", "key", k, "error", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record EIPRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "Failed to unmarshal EIP record", "key", k, "error", err)
			continue
		}

		if len(allocIDs) > 0 && !allocIDs[record.AllocationId] {
			continue
		}
		if len(publicIPs) > 0 && !publicIPs[record.PublicIp] {
			continue
		}

		if len(parsedFilters) > 0 && !addressMatchesFilters(&record, parsedFilters) {
			continue
		}

		addresses = append(addresses, s.eipRecordToEC2(&record, accountID))
	}

	// If specific allocation IDs were requested but not found, return error.
	if len(allocIDs) > 0 {
		found := make(map[string]bool)
		for _, addr := range addresses {
			if addr.AllocationId != nil {
				found[*addr.AllocationId] = true
			}
		}
		for _, id := range input.AllocationIds {
			if id != nil && !found[*id] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidAllocationIDNotFound, "The allocation ID '%s' does not exist", *id)
			}
		}
	}

	if len(publicIPs) > 0 {
		found := make(map[string]bool)
		for _, addr := range addresses {
			found[aws.StringValue(addr.PublicIp)] = true
		}
		for _, ip := range input.PublicIps {
			if ip != nil && !found[*ip] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidAddressNotFound, "Address '%s' not found.", *ip)
			}
		}
	}

	slog.InfoContext(ctx, "DescribeAddresses completed", "count", len(addresses), "accountID", accountID)

	return &ec2.DescribeAddressesOutput{
		Addresses: addresses,
	}, nil
}

// addressMatchesFilters checks whether an EIPRecord satisfies all parsed awsfilters.
func addressMatchesFilters(record *EIPRecord, filters map[string][]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			continue
		}

		var field string
		switch name {
		case "allocation-id":
			field = record.AllocationId
		case "public-ip":
			field = record.PublicIp
		case "instance-id":
			field = record.InstanceId
		case "association-id":
			field = record.AssociationId
		case "domain":
			field = "vpc" // Spinifex only supports VPC domain
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	return awsfilters.MatchesTags(filters, record.Tags)
}

// DescribeAddressesAttribute returns per-EIP attributes. PtrRecord is always nil
// (no reverse-DNS support). Returns an empty list, not an error, for missing IDs.
func (s *EIPServiceImpl) DescribeAddressesAttribute(ctx context.Context, input *ec2.DescribeAddressesAttributeInput, accountID string) (*ec2.DescribeAddressesAttributeOutput, error) {
	// The gateway checks the MaxResults range; Parse here checks only the token.
	pageReq, err := paging.EC2{}.Parse("DescribeAddressesAttribute", nil, input.NextToken, 0)
	if err != nil {
		return nil, err
	}
	pageReq.Limit = int(aws.Int64Value(input.MaxResults))

	var addresses []*ec2.AddressAttribute

	if len(input.AllocationIds) > 0 {
		// Direct lookups by requested IDs; a repeated ID would stall the page token.
		seen := map[string]bool{}
		for _, id := range input.AllocationIds {
			if id == nil || seen[*id] {
				continue
			}
			seen[*id] = true
			key := kvstore.AccountKey(accountID, *id)
			entry, err := s.eipKV.Get(ctx, key)
			if err != nil {
				continue // not found, skip
			}
			var record EIPRecord
			if err := json.Unmarshal(entry.Value(), &record); err != nil {
				slog.WarnContext(ctx, "Failed to unmarshal EIP record", "key", key, "error", err)
				continue
			}
			addresses = append(addresses, &ec2.AddressAttribute{
				AllocationId: aws.String(record.AllocationId),
				PublicIp:     aws.String(record.PublicIp),
			})
		}
	} else {
		// No filter — scan all EIPs for this account.
		prefix := accountID + "."
		keys, err := s.eipKV.Keys(ctx)
		if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		for _, k := range keys {
			if k == kvstore.VersionKey {
				continue
			}
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			entry, err := s.eipKV.Get(ctx, k)
			if err != nil {
				slog.WarnContext(ctx, "Failed to get EIP record", "key", k, "error", err)
				continue
			}
			var record EIPRecord
			if err := json.Unmarshal(entry.Value(), &record); err != nil {
				slog.WarnContext(ctx, "Failed to unmarshal EIP record", "key", k, "error", err)
				continue
			}
			addresses = append(addresses, &ec2.AddressAttribute{
				AllocationId: aws.String(record.AllocationId),
				PublicIp:     aws.String(record.PublicIp),
			})
		}
	}

	addresses, nextToken := paging.EC2Page(addresses, func(a *ec2.AddressAttribute) string { return *a.AllocationId }, pageReq)

	slog.InfoContext(ctx, "DescribeAddressesAttribute completed", "count", len(addresses), "accountID", accountID)

	return &ec2.DescribeAddressesAttributeOutput{
		Addresses: addresses,
		NextToken: nextToken,
	}, nil
}

// lookupENI retrieves an ENI record by its ID using the VPC service.
func (s *EIPServiceImpl) lookupENI(ctx context.Context, accountID, eniID string) (*ec2vpc.ENIRecord, error) {
	output, err := s.vpcService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniID)},
	}, accountID)
	if err != nil {
		return nil, err
	}
	if len(output.NetworkInterfaces) == 0 {
		return nil, errors.New(awserrors.ErrorInvalidNetworkInterfaceIDNotFound)
	}

	ni := output.NetworkInterfaces[0]
	record := &ec2vpc.ENIRecord{
		NetworkInterfaceId: aws.StringValue(ni.NetworkInterfaceId),
		PrivateIpAddress:   aws.StringValue(ni.PrivateIpAddress),
		VpcId:              aws.StringValue(ni.VpcId),
		MacAddress:         aws.StringValue(ni.MacAddress),
		SubnetId:           aws.StringValue(ni.SubnetId),
	}
	if ni.Attachment != nil && ni.Attachment.InstanceId != nil {
		record.InstanceId = aws.StringValue(ni.Attachment.InstanceId)
	}
	return record, nil
}

// lookupENIByInstance finds the primary ENI for an instance.
func (s *EIPServiceImpl) lookupENIByInstance(ctx context.Context, accountID, instanceID string) (*ec2vpc.ENIRecord, error) {
	output, err := s.vpcService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{
				Name:   aws.String("attachment.instance-id"),
				Values: []*string{aws.String(instanceID)},
			},
		},
	}, accountID)
	if err != nil {
		return nil, err
	}
	if len(output.NetworkInterfaces) == 0 {
		return nil, errors.New(awserrors.ErrorInvalidInstanceIDNotFound)
	}

	// Use the first ENI (primary).
	ni := output.NetworkInterfaces[0]
	record := &ec2vpc.ENIRecord{
		NetworkInterfaceId: aws.StringValue(ni.NetworkInterfaceId),
		PrivateIpAddress:   aws.StringValue(ni.PrivateIpAddress),
		VpcId:              aws.StringValue(ni.VpcId),
		MacAddress:         aws.StringValue(ni.MacAddress),
		SubnetId:           aws.StringValue(ni.SubnetId),
	}
	if ni.Attachment != nil && ni.Attachment.InstanceId != nil {
		record.InstanceId = aws.StringValue(ni.Attachment.InstanceId)
	}
	return record, nil
}

// findByAssociationID scans EIP records to find one matching the given association ID.
func (s *EIPServiceImpl) findByAssociationID(ctx context.Context, accountID, associationID string) (*EIPRecord, string, uint64, error) {
	prefix := accountID + "."
	keys, err := s.eipKV.Keys(ctx)
	if err != nil {
		return nil, "", 0, errors.New(awserrors.ErrorServerInternal)
	}

	for _, k := range keys {
		if k == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(k, prefix) {
			continue
		}

		entry, err := s.eipKV.Get(ctx, k)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue // deleted between Keys() and Get()
			}
			return nil, "", 0, errors.New(awserrors.ErrorServerInternal)
		}

		var record EIPRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}

		if record.AssociationId == associationID {
			return &record, k, entry.Revision(), nil
		}
	}

	return nil, "", 0, awserrors.IDNotFound(awserrors.ErrorInvalidAssociationIDNotFound, "association", associationID)
}

// AssociatedPublicIPForInstance returns the public IP of the EIP associated with
// instanceID, if any. Used by the daemon to re-announce dnat_and_snat on relaunch
// when the instance's own PublicIP field is unset (EIP-assigned vs auto-assigned).
func (s *EIPServiceImpl) AssociatedPublicIPForInstance(ctx context.Context, accountID, instanceID string) (string, bool) {
	if instanceID == "" {
		return "", false
	}
	prefix := accountID + "."
	keys, err := s.eipKV.Keys(ctx)
	if err != nil {
		return "", false
	}
	for _, k := range keys {
		if k == kvstore.VersionKey || !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := s.eipKV.Get(ctx, k)
		if err != nil {
			continue
		}
		var record EIPRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}
		if record.State == "associated" && record.InstanceId == instanceID && record.PublicIp != "" {
			return record.PublicIp, true
		}
	}
	return "", false
}

// ReleaseAllocationOnENI disassociates and releases allocID, wherever its record
// lives across accounts, but only while it is still associated with eniID. It is
// the idempotent backstop for the launch allocation of a system VM whose owning
// node never ran the per-instance release. Any other address, including one a
// customer associated to the same ENI, is left alone. No-op when nothing matches.
func (s *EIPServiceImpl) ReleaseAllocationOnENI(allocID, eniID string) error {
	ctx := context.Background()
	if allocID == "" || eniID == "" {
		return nil
	}
	keys, err := s.eipKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil
		}
		return fmt.Errorf("list eip keys: %w", err)
	}
	for _, k := range keys {
		accountID, keyAlloc, found := strings.Cut(k, ".")
		if !found || keyAlloc != allocID {
			continue
		}
		entry, err := s.eipKV.Get(ctx, k)
		if err != nil {
			continue
		}
		var record EIPRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}
		if record.AllocationId != allocID || record.ENIId != eniID || record.AssociationId == "" {
			continue
		}
		var errs []error
		if _, err := s.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{
			AssociationId: aws.String(record.AssociationId),
		}, accountID); err != nil {
			errs = append(errs, fmt.Errorf("disassociate %s: %w", allocID, err))
		}
		if _, err := s.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{
			AllocationId: aws.String(allocID),
		}, accountID); err != nil {
			errs = append(errs, fmt.Errorf("release %s: %w", allocID, err))
		}
		return errors.Join(errs...)
	}
	return nil
}

// publishNATEvent publishes a NAT lifecycle event to NATS for vpcd (fire-and-forget).
// PortName must use topology.Port(eniID) to match the OVN logical switch port name;
// a mismatch causes OVN to never program the DNAT flow.
// vpc.delete-nat goes through the shared helper so an undelivered teardown is
// retried across a vpcd restart and reported when it still fails. vpc.add-nat
// stays fire-and-forget here: the shared helper blocks it on the flows barrier,
// and associating an address must not inherit that latency.
func (s *EIPServiceImpl) publishNATEvent(topic, vpcID, externalIP, logicalIP, eniID, mac string) {
	portName := topology.Port(eniID)
	if topic == networkv1.NATDeleteSubject {
		projection.New(s.natsConn).RemoveNAT(vpcID, externalIP, logicalIP, portName, mac)
		return
	}
	projection.New(s.natsConn).AnnounceNATAdd(vpcID, externalIP, logicalIP, portName, mac)
}

// eipRecordToEC2 converts an EIPRecord to an EC2 Address. An address only
// associates with an interface in its own account, so that account owns it.
func (s *EIPServiceImpl) eipRecordToEC2(record *EIPRecord, accountID string) *ec2.Address {
	addr := &ec2.Address{
		AllocationId:       aws.String(record.AllocationId),
		PublicIp:           aws.String(record.PublicIp),
		Domain:             aws.String("vpc"),
		PublicIpv4Pool:     aws.String(record.PoolName),
		NetworkBorderGroup: aws.String(s.region),
	}

	if record.AssociationId != "" {
		addr.AssociationId = aws.String(record.AssociationId)
	}
	if record.ENIId != "" {
		addr.NetworkInterfaceId = aws.String(record.ENIId)
		addr.NetworkInterfaceOwnerId = aws.String(accountID)
	}
	if record.InstanceId != "" {
		addr.InstanceId = aws.String(record.InstanceId)
	}
	if record.PrivateIp != "" {
		addr.PrivateIpAddress = aws.String(record.PrivateIp)
	}

	addr.Tags = awstags.MapToEC2(record.Tags)

	return addr
}

// ApplyRecordTags mirrors CreateTags into the owning EIP KV record so
// tag-filtered describes observe tags added after create. Resource ids this
// service does not own are skipped; absent records are a no-op.
func (s *EIPServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return tagmirror.MirrorKVRecordTags(context.Background(), s.eipKV, accountID, "eipalloc-", input.Resources,
		func(r *EIPRecord) *map[string]string { return &r.Tags },
		tagmirror.MergeTagsMut(input))
}

// RemoveRecordTags mirrors DeleteTags into the owning EIP KV record with
// AWS-faithful delete semantics.
func (s *EIPServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return tagmirror.MirrorKVRecordTags(context.Background(), s.eipKV, accountID, "eipalloc-", input.Resources,
		func(r *EIPRecord) *map[string]string { return &r.Tags },
		tagmirror.RemoveTagsMut(input))
}

var _ eniRecordReader = (*ec2vpc.VPCServiceImpl)(nil)
