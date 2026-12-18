package vpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/zoneid"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/migrate"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Ensure VPCServiceImpl implements VPCService.
var _ VPCService = (*VPCServiceImpl)(nil)

const (
	KVBucketVPCs       = "spinifex-vpc-vpcs"
	KVBucketSubnets    = "spinifex-vpc-subnets"
	KVBucketVNICounter = "spinifex-vpc-vni-counter"
	vniCounterKey      = "counter"
	vniStart           = 100 // Starting VNI value (avoid 0 and low numbers)
	vniCASAttempts     = 16  // every node's startup allocates at once on a fresh cluster

	KVBucketVPCsVersion       = 1
	KVBucketSubnetsVersion    = 1
	KVBucketVNICounterVersion = 1
)

// VPCRecord represents a stored VPC. AZ is stamped at create time; empty AZ
// is a legacy value that matches every AZ in the reconciler.
type VPCRecord struct {
	VpcId                            string            `json:"vpc_id"`
	CidrBlock                        string            `json:"cidr_block"`
	State                            string            `json:"state"`
	IsDefault                        bool              `json:"is_default"`
	VNI                              int64             `json:"vni"`
	AZ                               string            `json:"az,omitempty"`
	EnableDnsHostnames               bool              `json:"enable_dns_hostnames"`
	EnableDnsSupport                 bool              `json:"enable_dns_support"`
	EnableNetworkAddressUsageMetrics bool              `json:"enable_network_address_usage_metrics"`
	Tags                             map[string]string `json:"tags"`
	CreatedAt                        time.Time         `json:"created_at"`
	// Deleting is set by DeleteVpc at the revision it checked, before its
	// steps that cannot be undone. Attachment admission treats it as absent.
	Deleting bool `json:"deleting,omitempty"`
}

// SubnetRecord represents a stored Subnet.
type SubnetRecord struct {
	SubnetId            string            `json:"subnet_id"`
	VpcId               string            `json:"vpc_id"`
	CidrBlock           string            `json:"cidr_block"`
	AvailabilityZone    string            `json:"availability_zone"`
	State               string            `json:"state"`
	IsDefault           bool              `json:"is_default"`
	MapPublicIpOnLaunch bool              `json:"map_public_ip_on_launch"`
	Tags                map[string]string `json:"tags"`
	CreatedAt           time.Time         `json:"created_at"`
	// Deleting is DeleteSubnet's mark, as VPCRecord.Deleting is DeleteVpc's.
	Deleting bool `json:"deleting,omitempty"`
}

// VPCServiceImpl implements VPC, Subnet, and ENI operations with NATS JetStream persistence.
type VPCServiceImpl struct {
	config     *config.Config
	natsConn   *nats.Conn
	vpcKV      jetstream.KeyValue
	subnetKV   jetstream.KeyValue
	zoneIDs    ZoneIDSource
	vniKV      jetstream.KeyValue
	eniKV      jetstream.KeyValue
	sgKV       jetstream.KeyValue
	defaultsKV jetstream.KeyValue // one default-resource claim per account
	rtbKV      jetstream.KeyValue // route table bucket for auto-creating main route table
	igwKV      jetstream.KeyValue // internet gateway bucket for the DeleteVpc dependency check
	eigwKV     jetstream.KeyValue // egress-only internet gateway bucket for the DeleteVpc dependency check
	natgwKV    jetstream.KeyValue // NAT gateway bucket for the DeleteSubnet and DeleteVpc dependency checks
	natgwIdxKV jetstream.KeyValue // per-subnet NAT gateway index for the DeleteSubnet check
	ipam       *IPAM

	// Optional: injected after construction for public IP cleanup in DeleteNetworkInterface.
	externalIPAM *ExternalIPAM
	eipKV        jetstream.KeyValue

	// Optional: injected after construction so create paths can project their
	// stored tags into the central tag store and delete paths can clear them.
	// A nil value leaves both unchanged.
	centralTags CentralTagStore

	// Optional: injected after construction to name interfaces' private
	// addresses. Nil leaves them unnamed.
	privateDNSName func(privateIP string) string

	// Optional: admits a write adding a prefix-list peer at the feature level.
	// Nil refuses every such write as an unknown list.
	prefixListAdmit func(ctx context.Context) (done func(), ok bool, err error)

	// Optional: admits a disabled source/destination check at the feature
	// level. Nil refuses every such write as unsupported.
	interfaceRouteAdmit func(ctx context.Context) (done func(), ok bool, err error)

	// disableDefaultPublicIP seeds default subnets with MapPublicIpOnLaunch=false
	// (non-pool external modes have no public IPs to assign). Zero value keeps
	// the AWS-faithful default of true.
	disableDefaultPublicIP bool

	// Reports, per dependent resource kind owned elsewhere, whether one blocks
	// DeleteVpc. Set before serving.
	dependencyChecks map[string]DependencyCheck

	// The same, for DeleteSubnet; the check receives the subnet ID.
	subnetDependencyChecks map[string]DependencyCheck

	// The same, for DeleteSecurityGroup; the check receives the group ID.
	sgDependencyChecks map[string]DependencyCheck

	// Admits the deletion mark at the Transit Gateway level; nil marks always.
	markAdmit func(ctx context.Context) (done func(), ok bool, err error)
}

// DependencyCheck reports whether a resource of one kind blocks deleting
// accountID's VPC vpcID.
type DependencyCheck func(ctx context.Context, accountID, vpcID string) (bool, error)

// SetDependencyCheck injects the DeleteVpc check for one dependent resource
// kind another service owns, replacing any earlier check for that kind.
func (s *VPCServiceImpl) SetDependencyCheck(kind string, check DependencyCheck) {
	if s.dependencyChecks == nil {
		s.dependencyChecks = map[string]DependencyCheck{}
	}
	s.dependencyChecks[kind] = check
}

// SetSubnetDependencyCheck is SetDependencyCheck for DeleteSubnet: check
// receives the subnet ID in place of the VPC ID.
func (s *VPCServiceImpl) SetSubnetDependencyCheck(kind string, check DependencyCheck) {
	if s.subnetDependencyChecks == nil {
		s.subnetDependencyChecks = map[string]DependencyCheck{}
	}
	s.subnetDependencyChecks[kind] = check
}

// SetSecurityGroupDependencyCheck is SetDependencyCheck for
// DeleteSecurityGroup: check receives the group ID in place of the VPC ID.
func (s *VPCServiceImpl) SetSecurityGroupDependencyCheck(kind string, check DependencyCheck) {
	if s.sgDependencyChecks == nil {
		s.sgDependencyChecks = map[string]DependencyCheck{}
	}
	s.sgDependencyChecks[kind] = check
}

// SetDeletionMarkAdmission installs the feature-level admission a VPC or
// subnet delete holds while it runs. Below the level it writes no mark, so a
// rollback that counted the marks cannot be overtaken by a new one.
func (s *VPCServiceImpl) SetDeletionMarkAdmission(admit func(ctx context.Context) (done func(), ok bool, err error)) {
	s.markAdmit = admit
}

// admitMark reports whether a parent delete writes the deletion mark. The
// caller holds done until the delete ends.
func (s *VPCServiceImpl) admitMark(ctx context.Context, op, id string) (func(), bool, error) {
	if s.markAdmit == nil {
		return func() {}, true, nil
	}
	done, ok, err := s.markAdmit(ctx)
	if err != nil {
		done()
		slog.ErrorContext(ctx, op+": feature level unreadable", "id", id, "err", err)
		return nil, false, errors.New(awserrors.ErrorServerInternal)
	}
	return done, ok, nil
}

// SetPrefixListAdmission installs the feature-level admission a write adding a
// prefix-list peer holds until its record is written.
func (s *VPCServiceImpl) SetPrefixListAdmission(admit func(ctx context.Context) (done func(), ok bool, err error)) {
	s.prefixListAdmit = admit
}

// SetInterfaceRouteAdmission installs the feature-level admission a write
// disabling an interface's source/destination check holds until it is written.
func (s *VPCServiceImpl) SetInterfaceRouteAdmission(admit func(ctx context.Context) (done func(), ok bool, err error)) {
	s.interfaceRouteAdmit = admit
}

// SetDefaultPublicIPMapping controls whether default subnets are seeded with
// MapPublicIpOnLaunch. Call with false when the cluster has no external IPAM.
func (s *VPCServiceImpl) SetDefaultPublicIPMapping(enabled bool) {
	s.disableDefaultPublicIP = !enabled
}

// SetExternalIPAM injects external IPAM and EIP KV store references so that
// DeleteNetworkInterface can release auto-assigned public IPs and NAT rules.
func (s *VPCServiceImpl) SetExternalIPAM(ipam *ExternalIPAM, eipKV jetstream.KeyValue) {
	s.externalIPAM = ipam
	s.eipKV = eipKV
}

// SetPrivateDNSNamer injects how a private address is named, so an interface
// reports the same PrivateDnsName as the instance using it. Nil, or a namer
// that answers "", leaves interfaces unnamed.
func (s *VPCServiceImpl) SetPrivateDNSNamer(namer func(privateIP string) string) {
	s.privateDNSName = namer
}

// ZoneIDSource returns the stored availability-zone ID for a zone name.
type ZoneIDSource interface {
	ZoneID(ctx context.Context, az string) (string, error)
}

// SetZoneIDSource sets where subnets read their availability-zone ID. Without one the ID is omitted.
func (s *VPCServiceImpl) SetZoneIDSource(src ZoneIDSource) { s.zoneIDs = src }

// SetCentralTagStore injects the central tag store so create paths project
// their record tags into it and delete paths clear them. Nil leaves both
// unchanged.
func (s *VPCServiceImpl) SetCentralTagStore(st CentralTagStore) {
	s.centralTags = st
}

// localAZ returns the node's local availability zone, sourced from
// s.config.AZ. Returns "" when no config is wired (mostly test paths),
// which the reconciler treats as a legacy record matching every AZ.
func (s *VPCServiceImpl) localAZ() string {
	if s.config == nil {
		return ""
	}
	return s.config.AZ
}

// region returns the configured AWS region, falling back to the default when
// no config or region is wired.
func (s *VPCServiceImpl) region() string {
	if s.config == nil || s.config.Region == "" {
		return config.DefaultAWSRegion
	}
	return s.config.Region
}

// NewVPCServiceImplWithNATS creates a VPC service with NATS JetStream for persistence.
func NewVPCServiceImplWithNATS(ctx context.Context, cfg *config.Config, natsConn *nats.Conn) (*VPCServiceImpl, error) {
	js, err := jetstream.New(natsConn)
	if err != nil {
		return nil, fmt.Errorf("create JetStream client: %w", err)
	}

	vpcKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketVPCs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketVPCs, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketVPCs, vpcKV, KVBucketVPCsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketVPCs, err)
	}

	subnetKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketSubnets, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketSubnets, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketSubnets, subnetKV, KVBucketSubnetsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketSubnets, err)
	}

	vniKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketVNICounter, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketVNICounter, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketVNICounter, vniKV, KVBucketVNICounterVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketVNICounter, err)
	}

	eniKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketENIs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketENIs, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketENIs, eniKV, KVBucketENIsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketENIs, err)
	}

	sgKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketSecurityGroups, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketSecurityGroups, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketSecurityGroups, sgKV, KVBucketSecurityGroupsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketSecurityGroups, err)
	}

	defaultsKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketDefaultVPCs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketDefaultVPCs, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketDefaultVPCs, defaultsKV, KVBucketDefaultVPCsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketDefaultVPCs, err)
	}

	rtbKV, err := kvstore.GetOrCreateBucket(ctx, js, "spinifex-vpc-route-tables", 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket spinifex-vpc-route-tables: %w", err)
	}

	// Named literally, like the route table bucket above: the IGW package
	// imports this one, so its constant cannot be referenced here.
	igwKV, err := kvstore.GetOrCreateBucket(ctx, js, "spinifex-igw", 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket spinifex-igw: %w", err)
	}
	eigwKV, err := kvstore.GetOrCreateBucket(ctx, js, "spinifex-eigw", 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket spinifex-eigw: %w", err)
	}
	natgwKV, err := kvstore.GetOrCreateBucket(ctx, js, kvBucketNatGateways, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", kvBucketNatGateways, err)
	}
	natgwIdxKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketSubnetNatGateways, KVBucketSubnetNatGatewaysHistory)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketSubnetNatGateways, err)
	}

	ipam, err := NewIPAM(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize IPAM: %w", err)
	}

	slog.Info("VPC service initialized with JetStream KV",
		"vpcBucket", KVBucketVPCs,
		"subnetBucket", KVBucketSubnets,
		"vniBucket", KVBucketVNICounter,
		"eniBucket", KVBucketENIs,
		"sgBucket", KVBucketSecurityGroups)

	return &VPCServiceImpl{
		config:     cfg,
		natsConn:   natsConn,
		vpcKV:      vpcKV,
		subnetKV:   subnetKV,
		vniKV:      vniKV,
		eniKV:      eniKV,
		sgKV:       sgKV,
		defaultsKV: defaultsKV,
		rtbKV:      rtbKV,
		igwKV:      igwKV,
		eigwKV:     eigwKV,
		natgwKV:    natgwKV,
		natgwIdxKV: natgwIdxKV,
		ipam:       ipam,
	}, nil
}

// nextVNI allocates the next VNI using atomic increment on the NATS KV counter.
func (s *VPCServiceImpl) nextVNI(ctx context.Context) (int64, error) {
	var allocated int64
	_, err := kvstore.Update(ctx, s.vniKV, vniCounterKey, kvstore.CASConfig{CreateIfAbsent: true, Attempts: vniCASAttempts},
		func(next *int64) (bool, error) {
			if *next == 0 {
				*next = vniStart
			}
			allocated = *next
			*next++
			return true, nil
		})
	if err != nil {
		return 0, fmt.Errorf("allocate VNI: %w", err)
	}
	return allocated, nil
}

// linkLocal is 169.254.0.0/16, which no VPC CIDR may overlap.
var linkLocal = &net.IPNet{IP: net.IPv4(169, 254, 0, 0).To4(), Mask: net.CIDRMask(16, 32)}

// invalidCIDRBlockError is AWS's answer to a CidrBlock that does not parse.
func invalidCIDRBlockError(cidr string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
		"Value (%s) for parameter cidrBlock is invalid. This is not a valid CIDR block.", cidr)
}

// CreateVpc creates a new VPC.
func (s *VPCServiceImpl) CreateVpc(ctx context.Context, input *ec2.CreateVpcInput, accountID string) (*ec2.CreateVpcOutput, error) {
	if input.CidrBlock == nil || *input.CidrBlock == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	_, ipNet, err := net.ParseCIDR(*input.CidrBlock)
	if err != nil {
		return nil, invalidCIDRBlockError(*input.CidrBlock)
	}

	// AWS allows /16 to /28 for VPC CIDR blocks
	ones, _ := ipNet.Mask.Size()
	if ones < 16 || ones > 28 {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidVpcRange, "The CIDR '%s' is invalid.", *input.CidrBlock)
	}
	// AWS reserves the link-local block, which also carries Transit Gateway links.
	if ipNet.Contains(linkLocal.IP) || linkLocal.Contains(ipNet.IP) {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidVpcRange, "The CIDR '%s' is invalid.", *input.CidrBlock)
	}

	// Allocate VNI for overlay network
	vni, err := s.nextVNI(ctx)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	vpcID := awsidentifiers.GenerateResourceID("vpc")

	record := VPCRecord{
		VpcId:              vpcID,
		CidrBlock:          ipNet.String(), // Normalize CIDR
		State:              "available",
		IsDefault:          false,
		VNI:                vni,
		AZ:                 s.localAZ(),
		EnableDnsSupport:   true,  // AWS default
		EnableDnsHostnames: false, // AWS default
		Tags:               awstags.Extract(input.TagSpecifications, "vpc"),
		CreatedAt:          time.Now(),
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal VPC record: %w", err)
	}
	if _, err := s.vpcKV.Put(ctx, kvstore.AccountKey(accountID, vpcID), data); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CreateVpc completed", "vpcId", vpcID, "cidrBlock", record.CidrBlock, "vni", vni, "accountID", accountID)

	s.projectRecordTags(ctx, accountID, vpcID, record.Tags)

	// Publish vpc.create event for vpcd topology translation
	s.publishVPCEvent(networkv1.VPCCreateSubject, record.VpcId, record.CidrBlock, record.VNI)

	// Auto-create main route table with local route (matches AWS behavior)
	if s.rtbKV != nil {
		if err := s.createMainRouteTable(ctx, accountID, vpcID, record.CidrBlock); err != nil {
			slog.ErrorContext(ctx, "Failed to create main route table for VPC", "vpcId", vpcID, "err", err)
		}
	}

	// Provision the per-VPC default SG synchronously. On failure the VPC
	// record persists; user must DeleteVpc and retry.
	if _, err := s.createDefaultSecurityGroupInternal(ctx, accountID, vpcID); err != nil {
		slog.ErrorContext(ctx, "Failed to create default security group for VPC", "vpcId", vpcID, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// AWS renders the empty IPv6 association list on CreateVpc only;
	// DescribeVpcs omits it.
	vpc := s.vpcRecordToEC2(&record, accountID)
	vpc.Ipv6CidrBlockAssociationSet = []*ec2.VpcIpv6CidrBlockAssociation{}
	return &ec2.CreateVpcOutput{Vpc: vpc}, nil
}

// kvReadError answers notFound only when the key is absent or malformed.
// Any other KV read failure is ServerInternal, because the resource may exist.
func kvReadError(err, notFound error) error {
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return notFound
	}
	return &storeError{err}
}

// requireVPCExists returns InvalidVpcID.NotFound if the VPC doesn't exist for
// this account.
func (s *VPCServiceImpl) requireVPCExists(ctx context.Context, accountID, vpcId string) error {
	if _, err := s.vpcKV.Get(ctx, kvstore.AccountKey(accountID, vpcId)); err != nil {
		return kvReadError(err, vpcNotFoundError(vpcId))
	}
	return nil
}

// DeleteVpc deletes a VPC.
func (s *VPCServiceImpl) DeleteVpc(ctx context.Context, input *ec2.DeleteVpcInput, accountID string) (*ec2.DeleteVpcOutput, error) {
	if input.VpcId == nil || *input.VpcId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	vpcID := *input.VpcId
	key := kvstore.AccountKey(accountID, vpcID)

	// The marked write at the checked revision is the commit point: the
	// cascade below cannot be undone, so admission must lose to the mark.
	done, mark, err := s.admitMark(ctx, "DeleteVpc", vpcID)
	if err != nil {
		return nil, err
	}
	defer done()
	var markedRev uint64
	var defaultSGId string
	for attempt := 1; ; attempt++ {
		entry, err := s.vpcKV.Get(ctx, key)
		if err != nil {
			// AWS-faithful: an absent VPC is NotFound (the tofu/SDK provider
			// tolerates it on destroy). A transient read error stays a server error.
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return nil, vpcNotFoundError(vpcID)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		if defaultSGId, err = s.checkVpcDependencies(ctx, accountID, vpcID); err != nil {
			return nil, err
		}
		if !mark {
			markedRev = entry.Revision()
			break
		}
		markedRev, err = markDeleting(ctx, s.vpcKV, key, entry)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrParentChanged) || attempt == markAttempts {
			slog.ErrorContext(ctx, "DeleteVpc: deletion mark failed", "vpcId", vpcID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	// Cascade-delete the default SG before removing the VPC record so a vpcd
	// failure surfaces to the caller and leaves both records intact for retry.
	if defaultSGId != "" {
		if err := s.deleteSecurityGroupInternal(ctx, accountID, defaultSGId); err != nil {
			slog.ErrorContext(ctx, "DeleteVpc: cascade-delete of default SG failed", "vpcId", vpcID, "groupId", defaultSGId, "err", err)
			return nil, err
		}
	}

	// Reap the VPC's main route table: CreateVpc auto-creates it and
	// DeleteRouteTable refuses to delete a main RT, so nothing else reclaims it
	// — without this rtbKV leaks one orphaned main RT per deleted VPC.
	rtbID, err := s.findMainRouteTableID(ctx, accountID, vpcID)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteVpc: main route table lookup failed", "vpcId", vpcID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if rtbID != "" {
		if err := s.rtbKV.Delete(ctx, kvstore.AccountKey(accountID, rtbID)); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.ErrorContext(ctx, "DeleteVpc: main route table reap failed", "vpcId", vpcID, "routeTableId", rtbID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		slog.InfoContext(ctx, "DeleteVpc: reaped main route table", "vpcId", vpcID, "routeTableId", rtbID)
	}

	// A conflict here means a later DeleteVpc wrote the mark again and
	// finishes the delete itself.
	if err := s.vpcKV.Delete(ctx, key, jetstream.LastRevision(markedRev)); err != nil {
		slog.ErrorContext(ctx, "DeleteVpc: record delete at the marked revision failed", "vpcId", vpcID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.releaseDefaultVPCClaim(ctx, accountID, vpcID)
	s.clearRecordTags(ctx, accountID, vpcID)

	slog.InfoContext(ctx, "DeleteVpc completed", "vpcId", vpcID, "accountID", accountID)

	// Publish vpc.delete event for vpcd topology cleanup
	s.publishVPCEvent(networkv1.VPCDeleteSubject, vpcID, "", 0)

	return &ec2.DeleteVpcOutput{}, nil
}

// checkVpcDependencies returns DependencyViolation while anything but the
// default security group and the main route table still needs vpcID. It
// returns the default security group's ID for the cascade.
func (s *VPCServiceImpl) checkVpcDependencies(ctx context.Context, accountID, vpcID string) (defaultSGId string, err error) {
	prefix := accountID + "."
	// Check for dependent subnets owned by this account
	subnetKeys, err := s.subnetKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	for _, k := range subnetKeys {
		if k == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, k)
		if err != nil {
			// ErrKeyNotFound means the subnet was deleted between Keys() and
			// Get() — fine to skip. Any other error is fail-closed: a
			// transient read error must not let DeleteVpc bypass a subnet
			// dependency it can't see.
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.WarnContext(ctx, "DeleteVpc: subnet read failed", "key", k, "err", err)
			return "", errors.New(awserrors.ErrorServerInternal)
		}
		var subnet SubnetRecord
		if err := json.Unmarshal(entry.Value(), &subnet); err != nil {
			slog.WarnContext(ctx, "DeleteVpc: subnet unmarshal failed", "key", k, "err", err)
			return "", errors.New(awserrors.ErrorServerInternal)
		}
		if subnet.VpcId == vpcID {
			slog.WarnContext(ctx, "DeleteVpc: VPC has a dependent subnet", "vpcId", vpcID, "subnetId", subnet.SubnetId)
			return "", awserrors.HasDependencies("vpc", vpcID)
		}
	}

	// Reject if any non-default SG remains in this VPC; the cascade only
	// auto-deletes the default SG (matches AWS DeleteVpc semantics).
	sgKeys, err := s.sgKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	for _, k := range sgKeys {
		if k == kvstore.VersionKey || !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := s.sgKV.Get(ctx, k)
		if err != nil {
			// ErrKeyNotFound means the SG was deleted between Keys() and
			// Get() — fine to skip. Any other error is fail-closed: a
			// transient read error must not let DeleteVpc orphan a
			// non-default SG it can't see.
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.WarnContext(ctx, "DeleteVpc: SG read failed", "key", k, "err", err)
			return "", errors.New(awserrors.ErrorServerInternal)
		}
		var sg SecurityGroupRecord
		if err := json.Unmarshal(entry.Value(), &sg); err != nil {
			slog.WarnContext(ctx, "DeleteVpc: SG unmarshal failed", "key", k, "err", err)
			return "", errors.New(awserrors.ErrorServerInternal)
		}
		if sg.VpcId != vpcID {
			continue
		}
		if !sg.IsDefault {
			slog.WarnContext(ctx, "DeleteVpc: VPC has a dependent security group", "vpcId", vpcID, "groupId", sg.GroupId)
			return "", awserrors.HasDependencies("vpc", vpcID)
		}
		defaultSGId = sg.GroupId
	}

	// Reject if any non-main route table remains in this VPC; DeleteVpc only
	// auto-reaps the main route table (matches AWS DeleteVpc semantics).
	rtbKeys, err := s.rtbKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	for _, k := range rtbKeys {
		if k == kvstore.VersionKey || !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := s.rtbKV.Get(ctx, k)
		if err != nil {
			// ErrKeyNotFound means the route table was deleted between Keys()
			// and Get() — fine to skip. Any other error is fail-closed: a
			// transient read error must not let DeleteVpc orphan a
			// non-main route table it can't see.
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.WarnContext(ctx, "DeleteVpc: route table read failed", "key", k, "err", err)
			return "", errors.New(awserrors.ErrorServerInternal)
		}
		var rtb struct {
			RouteTableId string `json:"route_table_id"`
			VpcId        string `json:"vpc_id"`
			IsMain       bool   `json:"is_main"`
		}
		if err := json.Unmarshal(entry.Value(), &rtb); err != nil {
			slog.WarnContext(ctx, "DeleteVpc: route table unmarshal failed", "key", k, "err", err)
			return "", errors.New(awserrors.ErrorServerInternal)
		}
		if rtb.VpcId != vpcID {
			continue
		}
		if !rtb.IsMain {
			slog.WarnContext(ctx, "DeleteVpc: VPC has a dependent route table", "vpcId", vpcID, "routeTableId", rtb.RouteTableId)
			return "", awserrors.HasDependencies("vpc", vpcID)
		}
	}

	// Reject if an internet gateway or egress-only internet gateway still names
	// this VPC, as AWS does. Without this the gateway outlives the only VPC id
	// that can detach it, and it can then never be detached or deleted.
	if err := rejectAttachedGateway(ctx, s.igwKV, accountID, vpcID); err != nil {
		return "", err
	}
	if err := rejectAttachedGateway(ctx, s.eigwKV, accountID, vpcID); err != nil {
		return "", err
	}
	// A NAT gateway's record leaves this bucket once deleted, so any record
	// naming the VPC is one AWS would still count as a dependency.
	if err := rejectAttachedGateway(ctx, s.natgwKV, accountID, vpcID); err != nil {
		return "", err
	}
	if err := rejectOwnedDependency(ctx, s.dependencyChecks, "vpc", accountID, vpcID); err != nil {
		return "", err
	}
	return defaultSGId, nil
}

// rejectOwnedDependency returns DependencyViolation while a resource another
// service owns, such as a peering connection or an endpoint, still needs the
// VPC or subnet id. A failed check fails closed.
func rejectOwnedDependency(ctx context.Context, checks map[string]DependencyCheck, resource, accountID, id string) error {
	for _, kind := range slices.Sorted(maps.Keys(checks)) {
		blocked, err := checks[kind](ctx, accountID, id)
		if err != nil {
			slog.WarnContext(ctx, "Delete: dependency check failed", "kind", kind, "resource", resource, "id", id, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		if blocked {
			return awserrors.HasDependencies(resource, id)
		}
	}
	return nil
}

// rejectAttachedGateway returns DependencyViolation when a gateway record in kv
// still names vpcID. It reads the raw record rather than a describe projection,
// because an attachment awaiting confirmation is hidden from the AWS surface but
// still blocks the delete.
func rejectAttachedGateway(ctx context.Context, kv jetstream.KeyValue, accountID, vpcID string) error {
	if kv == nil {
		return nil
	}

	prefix := accountID + "."
	keys, err := kv.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil
		}
		slog.WarnContext(ctx, "DeleteVpc: gateway key listing failed", "bucket", kv.Bucket(), "vpcId", vpcID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}

	for _, k := range keys {
		if k == kvstore.VersionKey || !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := kv.Get(ctx, k)
		if err != nil {
			// Deleted between Keys() and Get() is fine to skip. Any other read
			// error is fail-closed: an attachment this cannot see must not let
			// DeleteVpc strip the only id that can detach it.
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.WarnContext(ctx, "DeleteVpc: gateway read failed", "bucket", kv.Bucket(), "key", k, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		var gw struct {
			VpcId string `json:"vpc_id"`
		}
		if err := json.Unmarshal(entry.Value(), &gw); err != nil {
			slog.WarnContext(ctx, "DeleteVpc: gateway unmarshal failed", "bucket", kv.Bucket(), "key", k, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		if gw.VpcId == vpcID {
			slog.WarnContext(ctx, "DeleteVpc: VPC has an attached gateway", "bucket", kv.Bucket(), "vpcId", vpcID, "key", k)
			return awserrors.HasDependencies("vpc", vpcID)
		}
	}

	return nil
}

// describeVpcsValidFilters defines the set of filter names accepted by DescribeVpcs.
// cidr-block and is-default are the spellings an internal caller
// (domains/rds/instance/network.go) is pinned to; cidr and isDefault are the
// spellings AWS itself sends, so both must be accepted side by side.
var describeVpcsValidFilters = map[string]bool{
	"vpc-id":                            true,
	"state":                             true,
	"cidr-block":                        true,
	"cidr":                              true,
	"is-default":                        true,
	"isDefault":                         true,
	"owner-id":                          true,
	"cidr-block-association.cidr-block": true,
	"tag-key":                           true,
	"tag-value":                         true,
}

// SupportsDescribeVpcsFilter reports whether DescribeVpcs accepts a filter name.
// Exported so in-process callers that build DescribeVpcs input can assert their
// filter names against this surface in a unit test, rather than discovering the
// rejection as an InvalidParameterValue at runtime.
func SupportsDescribeVpcsFilter(name string) bool {
	return describeVpcsValidFilters[name]
}

// DescribeVpcs describes VPCs.
func (s *VPCServiceImpl) DescribeVpcs(ctx context.Context, input *ec2.DescribeVpcsInput, accountID string) (*ec2.DescribeVpcsOutput, error) {
	var vpcs []*ec2.Vpc

	pageReq, err := describeVpcsPaging.Parse("DescribeVpcs", input.MaxResults, input.NextToken, len(input.VpcIds))
	if err != nil {
		return nil, err
	}

	vpcIDs := awsidentifiers.Set(input.VpcIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeVpcsValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeVpcs: invalid filter", "err", err)
		return nil, err
	}

	prefix := accountID + "."
	keys, err := s.vpcKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}

		entry, err := s.vpcKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue // deleted after Keys()
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to get VPC record", "key", key, "error", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record VPCRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "Failed to unmarshal VPC record", "key", key, "error", err)
			continue
		}

		if len(vpcIDs) > 0 && !vpcIDs[record.VpcId] {
			continue
		}

		if len(parsedFilters) > 0 && !vpcMatchesFilters(&record, accountID, parsedFilters) {
			continue
		}

		vpcs = append(vpcs, s.vpcRecordToEC2(&record, accountID))
	}

	// If specific VPC IDs were requested but not found, return error
	if len(vpcIDs) > 0 {
		found := make(map[string]bool)
		for _, vpc := range vpcs {
			if vpc.VpcId != nil {
				found[*vpc.VpcId] = true
			}
		}
		for _, id := range input.VpcIds {
			if id != nil && !found[*id] {
				return nil, vpcNotFoundError(*id)
			}
		}
	}

	vpcs, nextToken := paging.EC2Page(vpcs, func(v *ec2.Vpc) string { return *v.VpcId }, pageReq)

	slog.InfoContext(ctx, "DescribeVpcs completed", "count", len(vpcs), "accountID", accountID)

	return &ec2.DescribeVpcsOutput{
		Vpcs:      vpcs,
		NextToken: nextToken,
	}, nil
}

// CreateSubnet creates a new subnet within a VPC.
func (s *VPCServiceImpl) CreateSubnet(ctx context.Context, input *ec2.CreateSubnetInput, accountID string) (*ec2.CreateSubnetOutput, error) {
	if input.VpcId == nil || *input.VpcId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if input.CidrBlock == nil || *input.CidrBlock == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	vpcID := *input.VpcId

	// AWS rejects an unparseable CIDR before it looks the VPC up.
	_, subnetNet, err := net.ParseCIDR(*input.CidrBlock)
	if err != nil {
		return nil, invalidCIDRBlockError(*input.CidrBlock)
	}

	// Verify VPC exists and belongs to this account
	vpcEntry, err := s.vpcKV.Get(ctx, kvstore.AccountKey(accountID, vpcID))
	if err != nil {
		return nil, kvReadError(err, vpcNotFoundError(vpcID))
	}

	var vpcRecord VPCRecord
	if err := json.Unmarshal(vpcEntry.Value(), &vpcRecord); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// AWS allows /16 to /28 for subnet CIDR blocks
	ones, _ := subnetNet.Mask.Size()
	if ones < 16 || ones > 28 {
		return nil, subnetRangeError(*input.CidrBlock)
	}

	// Verify subnet CIDR is within VPC CIDR
	_, vpcNet, err := net.ParseCIDR(vpcRecord.CidrBlock)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if !vpcNet.Contains(subnetNet.IP) {
		return nil, subnetRangeError(*input.CidrBlock)
	}

	// Check for CIDR conflicts with existing subnets in this VPC (same account)
	prefix := accountID + "."
	subnetKeys, err := s.subnetKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	for _, k := range subnetKeys {
		if k == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, k)
		if err != nil {
			continue
		}
		var existing SubnetRecord
		if err := json.Unmarshal(entry.Value(), &existing); err != nil {
			continue
		}
		if existing.VpcId != vpcID {
			continue
		}
		_, existingNet, err := net.ParseCIDR(existing.CidrBlock)
		if err != nil {
			continue
		}
		if existingNet.Contains(subnetNet.IP) || subnetNet.Contains(existingNet.IP) {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidSubnetConflict, "The CIDR '%s' conflicts with another subnet", *input.CidrBlock)
		}
	}

	// Determine AZ
	az := ""
	if input.AvailabilityZone != nil {
		az = *input.AvailabilityZone
	} else if s.config != nil {
		az = s.config.AZ
	}

	// Pin the zone's ID before anything is written, so a refused zone leaves no subnet behind.
	zoneID, err := s.zoneIDFor(ctx, az)
	if err != nil {
		if errors.Is(err, zoneid.ErrTooManyZones) {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "The Region already has the maximum of %d distinct availability zones", zoneid.MaxZones)
		}
		slog.ErrorContext(ctx, "CreateSubnet: zone id pin failed", "az", az, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	subnetID := awsidentifiers.GenerateResourceID("subnet")

	// Calculate available IPs (total hosts minus AWS reserved: network, router, DNS, future, broadcast)
	// ones is validated to be 16-28 above, so (32-ones) is always 4-16 and safe for uint conversion
	totalHosts := max((1<<(32-ones))-5, 0) //#nosec G115 - ones validated 16-28

	record := SubnetRecord{
		SubnetId:         subnetID,
		VpcId:            vpcID,
		CidrBlock:        subnetNet.String(),
		AvailabilityZone: az,
		State:            "available",
		IsDefault:        false,
		Tags:             awstags.Extract(input.TagSpecifications, "subnet"),
		CreatedAt:        time.Now(),
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal subnet record: %w", err)
	}
	if _, err := s.subnetKV.Put(ctx, kvstore.AccountKey(accountID, subnetID), data); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CreateSubnet completed", "subnetId", subnetID, "vpcId", vpcID, "cidrBlock", record.CidrBlock, "accountID", accountID)

	s.projectRecordTags(ctx, accountID, subnetID, record.Tags)

	// Publish vpc.create-subnet event for vpcd topology translation
	s.publishSubnetEvent(networkv1.SubnetCreateSubject, record.SubnetId, record.VpcId, record.CidrBlock)

	return &ec2.CreateSubnetOutput{Subnet: s.subnetRecordToEC2(&record, totalHosts, accountID, zoneID)}, nil
}

// DeleteSubnet deletes a subnet.
func (s *VPCServiceImpl) DeleteSubnet(ctx context.Context, input *ec2.DeleteSubnetInput, accountID string) (*ec2.DeleteSubnetOutput, error) {
	if input.SubnetId == nil || *input.SubnetId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	subnetID := *input.SubnetId
	key := kvstore.AccountKey(accountID, subnetID)

	// The marked write at the checked revision is the commit point, before
	// the association clear that cannot be undone.
	done, mark, err := s.admitMark(ctx, "DeleteSubnet", subnetID)
	if err != nil {
		return nil, err
	}
	defer done()
	var subnetRecord SubnetRecord
	var markedRev uint64
	for attempt := 1; ; attempt++ {
		subnetEntry, err := s.subnetKV.Get(ctx, key)
		if err != nil {
			// AWS-faithful: an absent subnet is NotFound (provider tolerates it on
			// destroy). A transient read error stays a server error.
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidSubnetIDNotFound, "The subnet ID '%s' does not exist", subnetID)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		// The record is read for the vpcd event only.
		_ = json.Unmarshal(subnetEntry.Value(), &subnetRecord)

		// Block while a live ENI attachment (hence a resident instance) remains in
		// the subnet. Orphan/available ENIs do not pin it: tofu deletes them
		// first and the GC backstop reaps leftovers.
		if err := s.checkSubnetResidents(ctx, accountID, subnetID); err != nil {
			return nil, err
		}
		if err := rejectOwnedDependency(ctx, s.subnetDependencyChecks, "subnet", accountID, subnetID); err != nil {
			return nil, err
		}
		if !mark {
			markedRev = subnetEntry.Revision()
			break
		}
		markedRev, err = markDeleting(ctx, s.subnetKV, key, subnetEntry)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrParentChanged) || attempt == markAttempts {
			slog.ErrorContext(ctx, "DeleteSubnet: deletion mark failed", "subnetId", subnetID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	// Clear route table associations naming this subnet before the subnet
	// record is gone, so DeleteRouteTable's association check can never be
	// pinned on a subnet nothing can ever delete again. Runs before the
	// subnet delete so a mid-way failure leaves the subnet present and the
	// whole operation retryable.
	if err := s.clearRouteTableAssociationsForSubnet(ctx, accountID, subnetID); err != nil {
		return nil, err
	}

	// A conflict here means a later DeleteSubnet wrote the mark again and
	// finishes the delete itself.
	if err := s.subnetKV.Delete(ctx, key, jetstream.LastRevision(markedRev)); err != nil {
		slog.ErrorContext(ctx, "DeleteSubnet: record delete at the marked revision failed", "subnetId", subnetID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.clearRecordTags(ctx, accountID, subnetID)

	slog.InfoContext(ctx, "DeleteSubnet completed", "subnetId", subnetID, "accountID", accountID)

	// Publish vpc.delete-subnet event for vpcd topology cleanup
	s.publishSubnetEvent(networkv1.SubnetDeleteSubject, subnetID, subnetRecord.VpcId, subnetRecord.CidrBlock)

	return &ec2.DeleteSubnetOutput{}, nil
}

// checkSubnetResidents returns DependencyViolation if any ENI residing in the
// subnet is a live attachment (rule #3). Fail-closed on a KV read error so a
// transient fault never lets a delete orphan a port.
func (s *VPCServiceImpl) checkSubnetResidents(ctx context.Context, accountID, subnetID string) error {
	keys, err := s.eniKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil
		}
		slog.ErrorContext(ctx, "DeleteSubnet: ENI scan failed, blocking delete to avoid orphaning ports", "subnetId", subnetID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	prefix := accountID + "."
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.eniKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return errors.New(awserrors.ErrorServerInternal)
		}
		var record ENIRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.ErrorContext(ctx, "DeleteSubnet: ENI unmarshal failed, blocking delete to avoid orphaning ports", "subnetId", subnetID, "key", key, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		if record.SubnetId == subnetID && eniIsLiveAttachment(&record) {
			return awserrors.HasDependencies("subnet", subnetID)
		}
	}
	return s.checkSubnetNatGateways(ctx, accountID, subnetID)
}

// clearRouteTableAssociationsForSubnet removes every route table association
// naming subnetID. Without this, DeleteRouteTable's association check blocks
// on a subnet ID that can never be deleted again once the subnet itself is
// gone, permanently pinning the route table. Fail-closed on a KV read error,
// matching checkSubnetResidents.
func (s *VPCServiceImpl) clearRouteTableAssociationsForSubnet(ctx context.Context, accountID, subnetID string) error {
	// routetable imports vpc, so routetable.RouteTableRecord cannot be named
	// here. Rather than mirror the whole record and silently drop any field the
	// mirror lacks on write-back, decode to raw fields and rewrite only
	// "associations".
	type associationRecord struct {
		AssociationId string `json:"association_id"`
		SubnetId      string `json:"subnet_id,omitempty"`
		Main          bool   `json:"main"`
	}

	keys, err := s.rtbKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil
		}
		slog.ErrorContext(ctx, "DeleteSubnet: route table scan failed, blocking delete to avoid stranding an association", "subnetId", subnetID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	prefix := accountID + "."
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.rtbKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.ErrorContext(ctx, "DeleteSubnet: route table read failed, blocking delete to avoid stranding an association", "key", key, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}

		var record map[string]json.RawMessage
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.ErrorContext(ctx, "DeleteSubnet: route table unmarshal failed", "key", key, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		var associations []associationRecord
		if raw, ok := record["associations"]; ok {
			if err := json.Unmarshal(raw, &associations); err != nil {
				slog.ErrorContext(ctx, "DeleteSubnet: route table associations unmarshal failed", "key", key, "err", err)
				return errors.New(awserrors.ErrorServerInternal)
			}
		}

		kept := associations[:0]
		changed := false
		for _, assoc := range associations {
			if assoc.SubnetId == subnetID {
				changed = true
				continue
			}
			kept = append(kept, assoc)
		}
		if !changed {
			continue
		}

		// Route table ID is for logging only, so a missing one must not fail the clear.
		var routeTableID string
		_ = json.Unmarshal(record["route_table_id"], &routeTableID)

		updated, err := json.Marshal(kept)
		if err != nil {
			return fmt.Errorf("marshal associations for route table %s: %w", routeTableID, err)
		}
		record["associations"] = updated

		data, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("marshal route table %s: %w", routeTableID, err)
		}
		if _, err := s.rtbKV.Update(ctx, key, data, entry.Revision()); err != nil {
			slog.ErrorContext(ctx, "DeleteSubnet: route table association clear failed", "routeTableId", routeTableID, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
		slog.InfoContext(ctx, "DeleteSubnet: cleared route table association", "routeTableId", routeTableID, "subnetId", subnetID)
	}
	return nil
}

// DescribeSubnets describes subnets.
func (s *VPCServiceImpl) DescribeSubnets(ctx context.Context, input *ec2.DescribeSubnetsInput, accountID string) (*ec2.DescribeSubnetsOutput, error) {
	var subnets []*ec2.Subnet

	pageReq, err := describeSubnetsPaging.Parse("DescribeSubnets", input.MaxResults, input.NextToken, len(input.SubnetIds))
	if err != nil {
		return nil, err
	}

	subnetIDs := awsidentifiers.Set(input.SubnetIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeSubnetsValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeSubnets: invalid filter", "err", err)
		return nil, err
	}

	prefix := accountID + "."
	keys, err := s.subnetKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}

		entry, err := s.subnetKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue // deleted after Keys()
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to get subnet record", "key", key, "error", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record SubnetRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "Failed to unmarshal subnet record", "key", key, "error", err)
			continue
		}

		if len(subnetIDs) > 0 && !subnetIDs[record.SubnetId] {
			continue
		}

		zoneID, err := s.zoneIDFor(ctx, record.AvailabilityZone)
		if err != nil {
			slog.ErrorContext(ctx, "subnet zone id lookup failed", "subnetId", record.SubnetId, "az", record.AvailabilityZone, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		if len(parsedFilters) > 0 && !subnetMatchesFilters(&record, parsedFilters, aws.StringValue(zoneID)) {
			continue
		}

		// Calculate available IPs
		_, subnetNet, err := net.ParseCIDR(record.CidrBlock)
		availableIPs := 0
		if err == nil {
			ones, _ := subnetNet.Mask.Size()
			availableIPs = max((1<<(32-ones))-5, 0) //#nosec G115 - ones from validated CIDR
		}

		subnets = append(subnets, s.subnetRecordToEC2(&record, availableIPs, accountID, zoneID))
	}

	// If specific subnet IDs were requested but not found, return error
	if len(subnetIDs) > 0 {
		found := make(map[string]bool)
		for _, subnet := range subnets {
			if subnet.SubnetId != nil {
				found[*subnet.SubnetId] = true
			}
		}
		for _, id := range input.SubnetIds {
			if id != nil && !found[*id] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidSubnetIDNotFound, "The subnet ID '%s' does not exist", *id)
			}
		}
	}

	subnets, nextToken := paging.EC2Page(subnets, func(s *ec2.Subnet) string { return *s.SubnetId }, pageReq)

	slog.InfoContext(ctx, "DescribeSubnets completed", "count", len(subnets), "accountID", accountID)

	return &ec2.DescribeSubnetsOutput{
		Subnets:   subnets,
		NextToken: nextToken,
	}, nil
}

// ApplyRecordTags mirrors CreateTags into the owning subnet/vpc KV record so
// tag-filtered describes (DescribeSubnets/DescribeVpcs, e.g. LBC subnet
// auto-discovery) observe tags added after create. Resource types this service
// does not own are skipped; the generic tag store stays their record of truth.
func (s *VPCServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	merge := tagmirror.MergeTagsMut(input)
	for _, res := range input.Resources {
		if res == nil {
			continue
		}
		if err := s.updateRecordTags(context.Background(), accountID, *res, merge); err != nil {
			return err
		}
	}
	return nil
}

// RemoveRecordTags mirrors DeleteTags into the owning subnet/vpc KV record.
// Empty input.Tags clears all tags; a tag with a value deletes only on a value
// match (AWS-faithful), a nil value deletes unconditionally.
func (s *VPCServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	remove := tagmirror.RemoveTagsMut(input)
	for _, res := range input.Resources {
		if res == nil {
			continue
		}
		if err := s.updateRecordTags(context.Background(), accountID, *res, remove); err != nil {
			return err
		}
	}
	return nil
}

// projectRecordTags writes a create path's tags into the central tag store, the
// create-direction counterpart to updateRecordTags, so DescribeTags agrees with
// the resource's own describe from birth. A write failure is logged and
// swallowed: failing the create over a tag index would be worse than the
// divergence it repairs.
func (s *VPCServiceImpl) projectRecordTags(ctx context.Context, accountID, resourceID string, tags map[string]string) {
	if s.centralTags == nil || len(tags) == 0 {
		return
	}
	if err := s.centralTags.PutResourceTags(ctx, accountID, resourceID, tags); err != nil {
		slog.ErrorContext(ctx, "central tag store write failed", "resourceId", resourceID, "err", err)
	}
}

// clearRecordTags drops a deleted resource's entry from the central tag store,
// the delete-direction counterpart to projectRecordTags. On AWS a resource's
// tags go with it; without this the index answers DescribeTags for resources
// the caller can no longer describe, and a recycled id inherits them.
//
// Call it only once the record delete has succeeded. Clearing first would strip
// the tags from a resource that then fails to delete and stays live. A failure
// is logged and swallowed for the same reason the write side swallows one: the
// resource is already gone, and failing the delete over the index would leave
// the caller unable to retry something that has happened.
func (s *VPCServiceImpl) clearRecordTags(ctx context.Context, accountID, resourceID string) {
	if s.centralTags == nil {
		return
	}
	if err := s.centralTags.DeleteAllTags(ctx, accountID, resourceID); err != nil {
		slog.ErrorContext(ctx, "central tag store clear failed", "resourceId", resourceID, "err", err)
	}
}

// updateRecordTags applies mut to the tag map of the subnet-, vpc-, sg-, sgr-,
// or eni-scoped record identified by resourceID. Other resource ids are a
// no-op.
func (s *VPCServiceImpl) updateRecordTags(ctx context.Context, accountID, resourceID string, mut func(map[string]string)) error {
	switch {
	case strings.HasPrefix(resourceID, "sgr-"):
		return s.updateSGRuleTags(ctx, accountID, resourceID, mut)
	case strings.HasPrefix(resourceID, "subnet-"):
		return tagmirror.UpdateKVRecordTags(ctx, s.subnetKV, accountID, resourceID, func(r *SubnetRecord) {
			if r.Tags == nil {
				r.Tags = map[string]string{}
			}
			mut(r.Tags)
		})
	case strings.HasPrefix(resourceID, "vpc-"):
		return tagmirror.UpdateKVRecordTags(ctx, s.vpcKV, accountID, resourceID, func(r *VPCRecord) {
			if r.Tags == nil {
				r.Tags = map[string]string{}
			}
			mut(r.Tags)
		})
	case strings.HasPrefix(resourceID, "sg-"):
		return tagmirror.UpdateKVRecordTags(ctx, s.sgKV, accountID, resourceID, func(r *SecurityGroupRecord) {
			if r.Tags == nil {
				r.Tags = map[string]string{}
			}
			mut(r.Tags)
		})
	case strings.HasPrefix(resourceID, "eni-"):
		return tagmirror.UpdateKVRecordTags(ctx, s.eniKV, accountID, resourceID, func(r *ENIRecord) {
			if r.Tags == nil {
				r.Tags = map[string]string{}
			}
			mut(r.Tags)
		})
	}
	return nil
}

// vpcMatchesFilters checks whether a VPCRecord satisfies all parsed awsfilters.
func vpcMatchesFilters(record *VPCRecord, accountID string, filters map[string][]string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}

		var field string
		switch name {
		case "vpc-id":
			field = record.VpcId
		case "state":
			field = record.State
		case "cidr-block", "cidr":
			field = record.CidrBlock
		case "cidr-block-association.cidr-block":
			// VPCRecord stores only the primary CIDR; the association set is
			// synthesised per-request, so this can only ever match it.
			field = record.CidrBlock
		case "is-default", "isDefault":
			field = strconv.FormatBool(record.IsDefault)
		case "owner-id":
			field = accountID
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	return awsfilters.MatchesTags(filters, record.Tags)
}

var describeVpcsPaging = paging.EC2{
	MaxResults: 1000,
	TooLarge:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value smaller than or equal to 1000.",
	TooSmall:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value greater than or equal to 5.",
	WithIDs:    "The parameter VpcIds cannot be used with the parameter MaxResults",
}

var describeSubnetsPaging = paging.EC2{
	MaxResults: 1000,
	TooLarge:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value smaller than or equal to 1000.",
	TooSmall:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value greater than or equal to 5.",
	WithIDs:    "The parameter SubnetIds cannot be used with the parameter MaxResults",
}

// describeSubnetsValidFilters defines the set of filter names accepted by DescribeSubnets.
var describeSubnetsValidFilters = map[string]bool{
	"subnet-id":            true,
	"vpc-id":               true,
	"availability-zone":    true,
	"availability-zone-id": true,
	"cidr-block":           true,
	"state":                true,
	"default-for-az":       true,
	"tag-key":              true,
	"tag-value":            true,
}

// subnetMatchesFilters checks whether a SubnetRecord satisfies all parsed awsfilters.
func subnetMatchesFilters(record *SubnetRecord, filters map[string][]string, zoneID string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}

		var field string
		switch name {
		case "subnet-id":
			field = record.SubnetId
		case "vpc-id":
			field = record.VpcId
		case "availability-zone":
			field = record.AvailabilityZone
		case "availability-zone-id":
			field = zoneID
		case "cidr-block":
			field = record.CidrBlock
		case "state":
			field = record.State
		case "default-for-az":
			field = strconv.FormatBool(record.IsDefault)
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	return awsfilters.MatchesTags(filters, record.Tags)
}

func (s *VPCServiceImpl) vpcRecordToEC2(record *VPCRecord, accountID string) *ec2.Vpc {
	vpc := &ec2.Vpc{
		VpcId:     aws.String(record.VpcId),
		CidrBlock: aws.String(record.CidrBlock),
		State:     aws.String(record.State),
		IsDefault: aws.Bool(record.IsDefault),
		OwnerId:   aws.String(accountID),
		CidrBlockAssociationSet: []*ec2.VpcCidrBlockAssociation{
			{
				CidrBlock: aws.String(record.CidrBlock),
				CidrBlockState: &ec2.VpcCidrBlockState{
					State: aws.String("associated"),
				},
				AssociationId: aws.String(fmt.Sprintf("vpc-cidr-assoc-%s", record.VpcId[4:])),
			},
		},
		DhcpOptionsId:   aws.String("dopt-default"),
		InstanceTenancy: aws.String("default"),
	}

	vpc.Tags = awstags.MapToEC2(record.Tags)

	return vpc
}

// zoneIDFor returns the stored zone ID for az, pinning it if needed. It is nil when there is no source or no zone name.
func (s *VPCServiceImpl) zoneIDFor(ctx context.Context, az string) (*string, error) {
	if s.zoneIDs == nil || az == "" {
		return nil, nil
	}
	id, err := s.zoneIDs.ZoneID(ctx, az)
	if err != nil {
		return nil, err
	}
	return aws.String(id), nil
}

func (s *VPCServiceImpl) subnetRecordToEC2(record *SubnetRecord, availableIPs int, accountID string, zoneID *string) *ec2.Subnet {
	subnet := &ec2.Subnet{
		SubnetId:                aws.String(record.SubnetId),
		VpcId:                   aws.String(record.VpcId),
		CidrBlock:               aws.String(record.CidrBlock),
		AvailabilityZone:        aws.String(record.AvailabilityZone),
		AvailabilityZoneId:      zoneID,
		State:                   aws.String(record.State),
		DefaultForAz:            aws.Bool(record.IsDefault),
		AvailableIpAddressCount: aws.Int64(int64(availableIPs)),
		OwnerId:                 aws.String(accountID),
		MapPublicIpOnLaunch:     aws.Bool(record.MapPublicIpOnLaunch),
		SubnetArn:               aws.String(arn.FormatEC2(arn.EC2Subnet, s.region(), accountID, record.SubnetId)),
		// Spinifex subnets are IPv4-only with no customer-owned pool, and
		// instances are named ip-<a-b-c-d> with no resource-name records.
		AssignIpv6AddressOnCreation: aws.Bool(false),
		EnableDns64:                 aws.Bool(false),
		Ipv6Native:                  aws.Bool(false),
		MapCustomerOwnedIpOnLaunch:  aws.Bool(false),
		PrivateDnsNameOptionsOnLaunch: &ec2.PrivateDnsNameOptionsOnLaunch{
			HostnameType:                    aws.String(ec2.HostnameTypeIpName),
			EnableResourceNameDnsARecord:    aws.Bool(false),
			EnableResourceNameDnsAAAARecord: aws.Bool(false),
		},
	}

	subnet.Tags = awstags.MapToEC2(record.Tags)

	return subnet
}

// ModifySubnetAttribute modifies a subnet's attributes (e.g. MapPublicIpOnLaunch).
func (s *VPCServiceImpl) ModifySubnetAttribute(ctx context.Context, input *ec2.ModifySubnetAttributeInput, accountID string) (*ec2.ModifySubnetAttributeOutput, error) {
	if input.SubnetId == nil || *input.SubnetId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	subnetID := *input.SubnetId
	key := kvstore.AccountKey(accountID, subnetID)

	entry, err := s.subnetKV.Get(ctx, key)
	if err != nil {
		return nil, kvReadError(err, errors.New(awserrors.ErrorInvalidSubnetIDNotFound))
	}

	var record SubnetRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if input.MapPublicIpOnLaunch != nil && input.MapPublicIpOnLaunch.Value != nil {
		record.MapPublicIpOnLaunch = *input.MapPublicIpOnLaunch.Value
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal subnet record: %w", err)
	}
	if _, err := s.subnetKV.Update(ctx, key, data, entry.Revision()); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifySubnetAttribute completed", "subnetId", subnetID, "mapPublicIpOnLaunch", record.MapPublicIpOnLaunch, "accountID", accountID)

	return &ec2.ModifySubnetAttributeOutput{}, nil
}

// ModifyVpcAttribute modifies a VPC's DNS attributes.
func (s *VPCServiceImpl) ModifyVpcAttribute(ctx context.Context, input *ec2.ModifyVpcAttributeInput, accountID string) (*ec2.ModifyVpcAttributeOutput, error) {
	if input.VpcId == nil || *input.VpcId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	var set []string
	if input.EnableDnsSupport != nil {
		set = append(set, "enableDnsSupport")
	}
	if input.EnableDnsHostnames != nil {
		set = append(set, "enableDnsHostnames")
	}
	if input.EnableNetworkAddressUsageMetrics != nil {
		set = append(set, "enableNetworkAddressUsageMetrics")
	}
	if len(set) == 0 {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if len(set) > 1 {
		return nil, multipleAttributesError(set)
	}

	vpcID := *input.VpcId
	key := kvstore.AccountKey(accountID, vpcID)

	entry, err := s.vpcKV.Get(ctx, key)
	if err != nil {
		return nil, kvReadError(err, vpcNotFoundError(vpcID))
	}

	var record VPCRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		slog.ErrorContext(ctx, "ModifyVpcAttribute: corrupted VPC record", "vpcId", vpcID, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if input.EnableDnsHostnames != nil && input.EnableDnsHostnames.Value != nil {
		record.EnableDnsHostnames = *input.EnableDnsHostnames.Value
	}
	if input.EnableDnsSupport != nil && input.EnableDnsSupport.Value != nil {
		record.EnableDnsSupport = *input.EnableDnsSupport.Value
	}
	if input.EnableNetworkAddressUsageMetrics != nil && input.EnableNetworkAddressUsageMetrics.Value != nil {
		record.EnableNetworkAddressUsageMetrics = *input.EnableNetworkAddressUsageMetrics.Value
	}

	data, err := json.Marshal(record)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyVpcAttribute: failed to marshal VPC record", "vpcId", vpcID, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if _, err := s.vpcKV.Update(ctx, key, data, entry.Revision()); err != nil {
		slog.ErrorContext(ctx, "ModifyVpcAttribute: KV update failed", "vpcId", vpcID, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifyVpcAttribute completed", "vpcId", vpcID, "accountID", accountID)

	return &ec2.ModifyVpcAttributeOutput{}, nil
}

// DescribeVpcAttribute returns a single VPC attribute per call (AWS behavior).
func (s *VPCServiceImpl) DescribeVpcAttribute(ctx context.Context, input *ec2.DescribeVpcAttributeInput, accountID string) (*ec2.DescribeVpcAttributeOutput, error) {
	if input.VpcId == nil || *input.VpcId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if input.Attribute == nil || *input.Attribute == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	vpcID := *input.VpcId
	key := kvstore.AccountKey(accountID, vpcID)

	entry, err := s.vpcKV.Get(ctx, key)
	if err != nil {
		return nil, kvReadError(err, vpcNotFoundError(vpcID))
	}

	var record VPCRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		slog.ErrorContext(ctx, "DescribeVpcAttribute: corrupted VPC record", "vpcId", vpcID, "accountID", accountID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	output := &ec2.DescribeVpcAttributeOutput{
		VpcId: aws.String(vpcID),
	}

	switch *input.Attribute {
	case ec2.VpcAttributeNameEnableDnsHostnames:
		output.EnableDnsHostnames = &ec2.AttributeBooleanValue{Value: aws.Bool(record.EnableDnsHostnames)}
	case ec2.VpcAttributeNameEnableDnsSupport:
		output.EnableDnsSupport = &ec2.AttributeBooleanValue{Value: aws.Bool(record.EnableDnsSupport)}
	case ec2.VpcAttributeNameEnableNetworkAddressUsageMetrics:
		output.EnableNetworkAddressUsageMetrics = &ec2.AttributeBooleanValue{Value: aws.Bool(record.EnableNetworkAddressUsageMetrics)}
	default:
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"Value (%s) for parameter attribute is invalid. Unknown attribute.", *input.Attribute)
	}

	return output, nil
}

// Default VPC constants matching AWS defaults.
const (
	DefaultVPCCidr    = "172.31.0.0/16"
	DefaultSubnetCidr = "172.31.0.0/20"
)

// createMainRouteTable writes a main route table record directly to the route
// table KV bucket, avoiding a circular import. A no-op when the VPC already has one.
func (s *VPCServiceImpl) createMainRouteTable(ctx context.Context, accountID, vpcID, vpcCidr string) error {
	if existing, err := s.findMainRouteTableID(ctx, accountID, vpcID); err != nil {
		return fmt.Errorf("check existing main route table: %w", err)
	} else if existing != "" {
		slog.InfoContext(ctx, "Main route table already exists for VPC, skipping creation",
			"routeTableId", existing, "vpcId", vpcID, "accountID", accountID)
		return nil
	}
	_, err := s.writeMainRouteTable(ctx, accountID, vpcID, vpcCidr, awsidentifiers.GenerateResourceID("rtb"))
	return err
}

// writeMainRouteTable creates the main route table rtbID for vpcID. It never
// overwrites: created is false when the record already exists.
func (s *VPCServiceImpl) writeMainRouteTable(ctx context.Context, accountID, vpcID, vpcCidr, rtbID string) (created bool, err error) {
	type rtbRecord struct {
		RouteTableId string `json:"route_table_id"`
		VpcId        string `json:"vpc_id"`
		AccountID    string `json:"account_id"`
		IsMain       bool   `json:"is_main"`
		Routes       []struct {
			DestinationCidrBlock string `json:"destination_cidr_block"`
			GatewayId            string `json:"gateway_id,omitempty"`
			State                string `json:"state"`
			Origin               string `json:"origin"`
		} `json:"routes"`
		Associations []struct {
			AssociationId string `json:"association_id"`
			Main          bool   `json:"main"`
		} `json:"associations"`
		Tags      map[string]string `json:"tags"`
		CreatedAt time.Time         `json:"created_at"`
	}

	record := rtbRecord{
		RouteTableId: rtbID,
		VpcId:        vpcID,
		AccountID:    accountID,
		IsMain:       true,
		Routes: []struct {
			DestinationCidrBlock string `json:"destination_cidr_block"`
			GatewayId            string `json:"gateway_id,omitempty"`
			State                string `json:"state"`
			Origin               string `json:"origin"`
		}{
			{DestinationCidrBlock: vpcCidr, GatewayId: "local", State: "active", Origin: "CreateRouteTable"},
		},
		Associations: []struct {
			AssociationId string `json:"association_id"`
			Main          bool   `json:"main"`
		}{
			{AssociationId: awsidentifiers.GenerateResourceID("rtbassoc"), Main: true},
		},
		Tags:      make(map[string]string),
		CreatedAt: time.Now(),
	}

	data, err := json.Marshal(record)
	if err != nil {
		return false, fmt.Errorf("marshal main route table: %w", err)
	}
	if _, err := s.rtbKV.Create(ctx, kvstore.AccountKey(accountID, rtbID), data); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return false, nil
		}
		return false, fmt.Errorf("store main route table: %w", err)
	}

	slog.InfoContext(ctx, "Created main route table for VPC", "routeTableId", rtbID, "vpcId", vpcID, "accountID", accountID)
	return true, nil
}

// findMainRouteTableID returns the rtb-ID of the main route table for vpcID
// in accountID, or "" if none exists. Partial unmarshal — only the fields
// needed to identify a main RT, so this stays cheap on hot KV scans.
func (s *VPCServiceImpl) findMainRouteTableID(ctx context.Context, accountID, vpcID string) (string, error) {
	prefix := accountID + "."
	keys, err := s.rtbKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return "", nil
		}
		return "", fmt.Errorf("list rtb keys: %w", err)
	}
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.rtbKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return "", fmt.Errorf("read rtb %s: %w", key, err)
		}
		var rt struct {
			RouteTableId string `json:"route_table_id"`
			VpcId        string `json:"vpc_id"`
			IsMain       bool   `json:"is_main"`
		}
		if err := json.Unmarshal(entry.Value(), &rt); err != nil {
			continue
		}
		if rt.VpcId == vpcID && rt.IsMain {
			return rt.RouteTableId, nil
		}
	}
	return "", nil
}

// GetDefaultSubnet returns the default subnet for RunInstances when no SubnetId is specified.
func (s *VPCServiceImpl) GetDefaultSubnet(accountID string) (*SubnetRecord, error) {
	return s.getDefaultSubnet(context.Background(), accountID)
}

func (s *VPCServiceImpl) getDefaultSubnet(ctx context.Context, accountID string) (*SubnetRecord, error) {
	prefix := accountID + "."
	keys, err := s.subnetKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, fmt.Errorf("no default subnet found")
		}
		return nil, fmt.Errorf("list subnets: %w", err)
	}

	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, key)
		if err != nil {
			continue
		}
		var record SubnetRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			continue
		}
		if record.IsDefault {
			return &record, nil
		}
	}

	return nil, fmt.Errorf("no default subnet found")
}

// GetSubnet looks up a SubnetRecord by ID.
func (s *VPCServiceImpl) GetSubnet(accountID, subnetId string) (*SubnetRecord, error) {
	return s.getSubnet(context.Background(), accountID, subnetId)
}

func (s *VPCServiceImpl) getSubnet(ctx context.Context, accountID, subnetId string) (*SubnetRecord, error) {
	key := kvstore.AccountKey(accountID, subnetId)
	entry, err := s.subnetKV.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("subnet %s not found: %w", subnetId, err)
	}
	var record SubnetRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return nil, fmt.Errorf("unmarshal subnet record: %w", err)
	}
	return &record, nil
}

// publishVPCEvent publishes a VPC lifecycle event to NATS for vpcd consumption.
// This is fire-and-forget; errors are logged but do not fail the API response.
func (s *VPCServiceImpl) publishVPCEvent(topic, vpcId, cidrBlock string, vni int64) {
	evt := networkv1.VPCEvent{VpcId: vpcId, CidrBlock: cidrBlock, VNI: vni}
	client := projection.New(s.natsConn)
	if topic == networkv1.VPCDeleteSubject {
		client.DeleteVPC(evt)
		return
	}
	client.CreateVPC(evt)
}

// publishSubnetEvent publishes a subnet lifecycle event to NATS for vpcd consumption.
func (s *VPCServiceImpl) publishSubnetEvent(topic, subnetId, vpcId, cidrBlock string) {
	evt := networkv1.SubnetEvent{SubnetId: subnetId, VpcId: vpcId, CidrBlock: cidrBlock}
	client := projection.New(s.natsConn)
	if topic == networkv1.SubnetDeleteSubject {
		client.DeleteSubnet(evt)
		return
	}
	client.CreateSubnet(evt)
}

// SubnetAvailabilityZones returns the distinct zone names held by subnet records of every account, sorted.
func (s *VPCServiceImpl) SubnetAvailabilityZones(ctx context.Context) ([]string, error) {
	keys, err := s.subnetKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list subnets: %w", err)
	}
	seen := map[string]struct{}{}
	for _, k := range keys {
		if k == kvstore.VersionKey {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read subnet %s: %w", k, err)
		}
		var rec SubnetRecord
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			return nil, fmt.Errorf("decode subnet %s: %w", k, err)
		}
		if rec.AvailabilityZone != "" {
			seen[rec.AvailabilityZone] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}
