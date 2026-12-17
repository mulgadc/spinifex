package routetable

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2natgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/migrate"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Ensure RouteTableServiceImpl implements RouteTableService.
var _ RouteTableService = (*RouteTableServiceImpl)(nil)

// RouteTableServiceImpl implements Route Table operations with NATS JetStream persistence.
type RouteTableServiceImpl struct {
	config      *config.Config
	rtbKV       jetstream.KeyValue
	vpcKV       jetstream.KeyValue
	igwKV       jetstream.KeyValue
	subnetKV    jetstream.KeyValue
	natgwKV     jetstream.KeyValue
	natsConn    *nats.Conn
	peering     PeeringLookup
	endpoints   EndpointLookup
	tgws        TransitGatewayLookup
	tgwAdmit    Admission
	enis        InterfaceLookup
	instances   InstanceStateLookup
	eniAdmit    Admission
	vpceTargets EndpointTargets
	vpceAdmit   Admission
}

// NewRouteTableServiceImplWithNATS creates a Route Table service with NATS JetStream for persistence.
func NewRouteTableServiceImplWithNATS(ctx context.Context, cfg *config.Config, natsConn *nats.Conn) (*RouteTableServiceImpl, error) {
	js, err := jetstream.New(natsConn)
	if err != nil {
		return nil, fmt.Errorf("failed to get JetStream context: %w", err)
	}

	rtbKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketRouteTables, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketRouteTables, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketRouteTables, rtbKV, KVBucketRouteTablesVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketRouteTables, err)
	}

	vpcKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2vpc.KVBucketVPCs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get VPC KV bucket: %w", err)
	}

	igwKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2igw.KVBucketIGW, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get IGW KV bucket: %w", err)
	}

	subnetKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2vpc.KVBucketSubnets, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get subnet KV bucket: %w", err)
	}

	natgwKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2natgw.KVBucketNatGateways, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get NAT Gateway KV bucket: %w", err)
	}

	eniKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2vpc.KVBucketENIs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get ENI KV bucket: %w", err)
	}

	slog.Info("RouteTable service initialized with JetStream KV", "bucket", KVBucketRouteTables)

	return &RouteTableServiceImpl{
		config:   cfg,
		rtbKV:    rtbKV,
		vpcKV:    vpcKV,
		igwKV:    igwKV,
		subnetKV: subnetKV,
		natgwKV:  natgwKV,
		natsConn: natsConn,
		enis:     NewENIStore(eniKV),
	}, nil
}

// getRouteTable retrieves a route table record from KV.
func (s *RouteTableServiceImpl) getRouteTable(ctx context.Context, accountID, rtbID string) (*RouteTableRecord, error) {
	entry, err := s.rtbKV.Get(ctx, kvstore.AccountKey(accountID, rtbID))
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, rtbNotFoundError(rtbID)
		}
		slog.ErrorContext(ctx, "Failed to read route table from KV", "routeTableId", rtbID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	var record RouteTableRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		slog.ErrorContext(ctx, "Corrupt route table record in KV", "routeTableId", rtbID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return &record, nil
}

// putRouteTable stores a route table record to KV.
func (s *RouteTableServiceImpl) putRouteTable(ctx context.Context, accountID string, record *RouteTableRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to marshal route table record", "routeTableId", record.RouteTableId, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if _, err := s.rtbKV.Put(ctx, kvstore.AccountKey(accountID, record.RouteTableId), data); err != nil {
		slog.ErrorContext(ctx, "Failed to write route table to KV", "routeTableId", record.RouteTableId, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// rtbCASMaxRetries bounds optimistic-concurrency retries when a concurrent
// writer wins the CAS race on a route table record. High enough to absorb the
// parallel AssociateRouteTable calls Terraform fans out per route table.
const rtbCASMaxRetries = 16

// errRTBAbsent and errRTBContended mark the two kvstore outcomes that map to
// specific AWS errors rather than a generic internal failure. Neither
// escapes this file.
var (
	errRTBAbsent    = errors.New("routetable: record absent")
	errRTBContended = errors.New("routetable: CAS retries exhausted")
)

// mutateRouteTableCAS applies mutate to a route table under optimistic
// concurrency. A blind read-modify-Put loses updates when callers associate
// several subnets with one route table at once. mutate reports whether
// it changed the record; a false return commits nothing.
func (s *RouteTableServiceImpl) mutateRouteTableCAS(ctx context.Context, accountID, rtbID string, mutate func(*RouteTableRecord) (bool, error)) error {
	_, err := kvstore.Update(ctx, s.rtbKV, kvstore.AccountKey(accountID, rtbID), kvstore.CASConfig{
		Attempts:  rtbCASMaxRetries,
		NotFound:  errRTBAbsent,
		Exhausted: func(string, int) error { return errRTBContended },
	}, mutate)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errRTBAbsent):
		return rtbNotFoundError(rtbID)
	case errors.Is(err, errRTBContended):
		// Contended rather than broken.
		slog.ErrorContext(ctx, "Route table CAS retries exhausted under contention",
			"routeTableId", rtbID, "attempts", rtbCASMaxRetries)
	case errors.Is(err, kvstore.ErrRead):
		slog.ErrorContext(ctx, "Failed to read route table from KV", "routeTableId", rtbID, "err", err)
	case errors.Is(err, kvstore.ErrDecode):
		slog.ErrorContext(ctx, "Corrupt route table record in KV", "routeTableId", rtbID, "err", err)
	case errors.Is(err, kvstore.ErrEncode):
		slog.ErrorContext(ctx, "Failed to marshal route table record", "routeTableId", rtbID, "err", err)
	case errors.Is(err, kvstore.ErrWrite):
		slog.ErrorContext(ctx, "Failed to write route table to KV", "routeTableId", rtbID, "err", err)
	default:
		return err
	}
	return errors.New(awserrors.ErrorServerInternal)
}

// getVPCCidr looks up a VPC's CIDR block from the VPC KV bucket.
func (s *RouteTableServiceImpl) getVPCCidr(ctx context.Context, accountID, vpcID string) (string, error) {
	entry, err := s.vpcKV.Get(ctx, kvstore.AccountKey(accountID, vpcID))
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
			return "", awserrors.IDNotFound(awserrors.ErrorInvalidVpcIDNotFound, "vpc", vpcID)
		}
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	var vpcRecord ec2vpc.VPCRecord
	if err := json.Unmarshal(entry.Value(), &vpcRecord); err != nil {
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	return vpcRecord.CidrBlock, nil
}

// mainRouteTable returns the VPC's main route table, or (nil, nil) if none exists.
// Applies AWS implicit-main semantics; deterministic across duplicate IsMain=true
// records via preferMain.
func (s *RouteTableServiceImpl) mainRouteTable(ctx context.Context, accountID, vpcID string) (*RouteTableRecord, error) {
	rts, err := s.allRouteTablesForVPC(ctx, accountID, vpcID)
	if err != nil {
		return nil, err
	}
	var main *RouteTableRecord
	for i := range rts {
		if rts[i].IsMain && preferMain(main, &rts[i]) {
			main = &rts[i]
		}
	}
	return main, nil
}

// subnetsImplicitlyOnMainRT returns SubnetIds in vpcID that have no explicit
// non-main association on any RT — they inherit the main RT's routes per AWS
// semantics, so main-RT route events must fan out to them.
func (s *RouteTableServiceImpl) subnetsImplicitlyOnMainRT(ctx context.Context, accountID, vpcID string) ([]string, error) {
	rts, err := s.allRouteTablesForVPC(ctx, accountID, vpcID)
	if err != nil {
		return nil, err
	}
	explicit := map[string]bool{}
	for _, rt := range rts {
		for _, assoc := range rt.Associations {
			if assoc.SubnetId == "" || assoc.Main {
				continue
			}
			explicit[assoc.SubnetId] = true
		}
	}

	prefix := accountID + "."
	keys, err := s.subnetKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list subnet keys: %w", err)
	}
	var implicit []string
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return nil, fmt.Errorf("read subnet %s: %w", key, err)
		}
		var subnet ec2vpc.SubnetRecord
		if err := json.Unmarshal(entry.Value(), &subnet); err != nil {
			slog.WarnContext(ctx, "subnetsImplicitlyOnMainRT: corrupt subnet record", "key", key, "err", err)
			continue
		}
		if subnet.VpcId != vpcID || subnet.SubnetId == "" {
			continue
		}
		if explicit[subnet.SubnetId] {
			continue
		}
		implicit = append(implicit, subnet.SubnetId)
	}
	return implicit, nil
}

// effectiveRouteTable returns the route table whose routes apply to subnetID per AWS
// semantics: explicit non-main association if present, otherwise the VPC's main RT.
// Returns (nil, nil) when neither is present. Main-RT ties broken via preferMain.
func (s *RouteTableServiceImpl) effectiveRouteTable(ctx context.Context, accountID, vpcID, subnetID string) (*RouteTableRecord, error) {
	rts, err := s.allRouteTablesForVPC(ctx, accountID, vpcID)
	if err != nil {
		return nil, err
	}
	var main *RouteTableRecord
	for i := range rts {
		for _, assoc := range rts[i].Associations {
			if assoc.SubnetId == subnetID && !assoc.Main {
				return &rts[i], nil
			}
		}
		if rts[i].IsMain && preferMain(main, &rts[i]) {
			main = &rts[i]
		}
	}
	return main, nil
}

// preferMain reports whether candidate should replace current as the chosen main RT.
// Tiebreakers: (1) more routes, (2) oldest CreatedAt, (3) smaller RouteTableId —
// giving a deterministic total order across duplicate IsMain=true records.
func preferMain(current, candidate *RouteTableRecord) bool {
	if current == nil {
		return true
	}
	if len(candidate.Routes) != len(current.Routes) {
		return len(candidate.Routes) > len(current.Routes)
	}
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.Before(current.CreatedAt)
	}
	return candidate.RouteTableId < current.RouteTableId
}

// subnetHasDefaultEgress reports whether subnetID's effective RT carries a destCidr
// route pointing at an IGW or NAT GW; false means the subnet must be gated with a DROP policy.
func (s *RouteTableServiceImpl) subnetHasDefaultEgress(ctx context.Context, accountID, vpcID, subnetID, destCidr string) (bool, error) {
	rt, err := s.effectiveRouteTable(ctx, accountID, vpcID, subnetID)
	if err != nil {
		return false, err
	}
	if rt == nil {
		return false, nil
	}
	for _, r := range rt.Routes {
		if r.DestinationCidrBlock != destCidr {
			continue
		}
		if r.GatewayId != "" && strings.HasPrefix(r.GatewayId, "igw-") {
			return true, nil
		}
		if r.NatGatewayId != "" {
			return true, nil
		}
	}
	return false, nil
}

// publishSubnetEgressGateDecision emits vpc.gate-subnet-egress or vpc.ungate-subnet-egress
// for one subnet+destCidr based on whether the effective RT has an internet-bound route.
// Side-effect only; errors are logged.
func (s *RouteTableServiceImpl) publishSubnetEgressGateDecision(ctx context.Context, accountID, vpcID, subnetID, destCidr string) {
	if s.natsConn == nil || subnetID == "" || vpcID == "" {
		return
	}
	if destCidr == "" {
		destCidr = "0.0.0.0/0"
	}
	hasEgress, err := s.subnetHasDefaultEgress(ctx, accountID, vpcID, subnetID, destCidr)
	if err != nil {
		slog.WarnContext(ctx, "subnet egress gate: effective RT lookup failed",
			"vpcId", vpcID, "subnetId", subnetID, "err", err)
		return
	}
	client := projection.New(s.natsConn)
	topic := networkv1.SubnetEgressGateSubject
	if hasEgress {
		topic = networkv1.SubnetEgressUngateSubject
		client.UngateSubnetEgress(networkv1.SubnetEgressUngateEvent{
			VpcId: vpcID, SubnetId: subnetID, DestinationCidr: destCidr,
		})
	} else {
		client.GateSubnetEgress(networkv1.SubnetEgressGateEvent{
			VpcId: vpcID, SubnetId: subnetID, DestinationCidr: destCidr,
		})
	}
	slog.InfoContext(ctx, "subnet egress gate decision published",
		"topic", topic, "vpcId", vpcID, "subnetId", subnetID, "destinationCidr", destCidr)
}

// PublishGateDecisionsForVPC recomputes gate/ungate for every subnet in vpcID against
// destCidr, resolving each subnet's effective RT. Called on IGW Attach/Detach.
// destCidr defaults to 0.0.0.0/0.
func (s *RouteTableServiceImpl) PublishGateDecisionsForVPC(accountID, vpcID, destCidr string) {
	s.publishGateDecisionsForVPC(context.Background(), accountID, vpcID, destCidr)
}

func (s *RouteTableServiceImpl) publishGateDecisionsForVPC(ctx context.Context, accountID, vpcID, destCidr string) {
	if s.natsConn == nil || vpcID == "" {
		return
	}
	if destCidr == "" {
		destCidr = "0.0.0.0/0"
	}
	subnets, err := s.allSubnetsForVPC(ctx, accountID, vpcID)
	if err != nil {
		slog.WarnContext(ctx, "PublishGateDecisionsForVPC: enumerate subnets failed",
			"vpcId", vpcID, "err", err)
		return
	}
	for _, subnetID := range subnets {
		s.publishSubnetEgressGateDecision(ctx, accountID, vpcID, subnetID, destCidr)
	}
}

// allSubnetsForVPC returns every SubnetId in vpcID by scanning the subnet KV.
// Order is unspecified.
func (s *RouteTableServiceImpl) allSubnetsForVPC(ctx context.Context, accountID, vpcID string) ([]string, error) {
	prefix := accountID + "."
	keys, err := s.subnetKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list subnet keys: %w", err)
	}
	var subnets []string
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return nil, fmt.Errorf("read subnet %s: %w", key, err)
		}
		var subnet ec2vpc.SubnetRecord
		if err := json.Unmarshal(entry.Value(), &subnet); err != nil {
			slog.Warn("allSubnetsForVPC: corrupt subnet record", "key", key, "err", err)
			continue
		}
		if subnet.VpcId != vpcID || subnet.SubnetId == "" {
			continue
		}
		subnets = append(subnets, subnet.SubnetId)
	}
	return subnets, nil
}

// publishSubnetEgressGateDecisionForRT recomputes gate/ungate per subnet in a
// route table (explicit associations + implicit-main subnets if the RT is
// main). destCidr is the route prefix whose presence/absence drove the call.
func (s *RouteTableServiceImpl) publishSubnetEgressGateDecisionForRT(ctx context.Context, accountID string, record *RouteTableRecord, destCidr string) {
	if s.natsConn == nil || record == nil {
		return
	}
	seen := map[string]bool{}
	for _, assoc := range record.Associations {
		if assoc.SubnetId == "" || assoc.Main || seen[assoc.SubnetId] {
			continue
		}
		seen[assoc.SubnetId] = true
		s.publishSubnetEgressGateDecision(ctx, accountID, record.VpcId, assoc.SubnetId, destCidr)
	}
	if !record.IsMain {
		return
	}
	implicit, err := s.subnetsImplicitlyOnMainRT(ctx, accountID, record.VpcId)
	if err != nil {
		slog.WarnContext(ctx, "subnet egress gate: enumerate implicit main-RT subnets failed",
			"vpcId", record.VpcId, "err", err)
		return
	}
	for _, subnetID := range implicit {
		if seen[subnetID] {
			continue
		}
		s.publishSubnetEgressGateDecision(ctx, accountID, record.VpcId, subnetID, destCidr)
	}
}

// allRouteTablesForVPC returns all route tables belonging to a VPC.
func (s *RouteTableServiceImpl) allRouteTablesForVPC(ctx context.Context, accountID, vpcID string) ([]RouteTableRecord, error) {
	prefix := accountID + "."
	keys, err := s.rtbKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var results []RouteTableRecord
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.rtbKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue // deleted between Keys() and Get()
			}
			slog.ErrorContext(ctx, "Failed to read route table during VPC scan", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		var record RouteTableRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.ErrorContext(ctx, "Corrupt route table record", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		if record.VpcId == vpcID {
			results = append(results, record)
		}
	}
	return results, nil
}

// CreateRouteTableForVPC creates a route table with the local route pre-populated.
// Exported for use by VPC service when creating default VPCs.
func (s *RouteTableServiceImpl) CreateRouteTableForVPC(vpcID, vpcCidr, accountID string, isMain bool, rtbID string) (*RouteTableRecord, error) {
	if rtbID == "" {
		rtbID = awsidentifiers.GenerateResourceID("rtb")
	}

	record := RouteTableRecord{
		RouteTableId: rtbID,
		VpcId:        vpcID,
		AccountID:    accountID,
		IsMain:       isMain,
		Routes: []RouteRecord{
			{
				DestinationCidrBlock: vpcCidr,
				GatewayId:            "local",
				State:                "active",
				Origin:               "CreateRouteTable",
			},
		},
		Tags:      make(map[string]string),
		CreatedAt: time.Now(),
	}

	if isMain {
		record.Associations = []AssociationRecord{
			{
				AssociationId: awsidentifiers.GenerateResourceID("rtbassoc"),
				Main:          true,
			},
		}
	}

	if err := s.putRouteTable(context.Background(), accountID, &record); err != nil {
		return nil, err
	}

	slog.Info("Created route table", "routeTableId", rtbID, "vpcId", vpcID, "isMain", isMain, "accountID", accountID)
	return &record, nil
}

// CreateRouteTable creates a new custom (non-main) route table for a VPC.
func (s *RouteTableServiceImpl) CreateRouteTable(ctx context.Context, input *ec2.CreateRouteTableInput, accountID string) (*ec2.CreateRouteTableOutput, error) {
	if input.VpcId == nil || *input.VpcId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	vpcID := *input.VpcId
	vpcCidr, err := s.getVPCCidr(ctx, accountID, vpcID)
	if err != nil {
		return nil, err
	}

	record, err := s.CreateRouteTableForVPC(vpcID, vpcCidr, accountID, false, "")
	if err != nil {
		return nil, err
	}

	// Persist tags from the create spec so tag-filtered describes (and the
	// tag-driven CP-VPC teardown that reclaims the NAT-GW EIP) can find this
	// route table.
	if tags := awstags.Extract(input.TagSpecifications, ec2.ResourceTypeRouteTable); len(tags) > 0 {
		record.Tags = tags
		if err := s.putRouteTable(ctx, accountID, record); err != nil {
			return nil, err
		}
	}

	return &ec2.CreateRouteTableOutput{
		RouteTable:  recordToEC2(record),
		ClientToken: input.ClientToken,
	}, nil
}

// DeleteRouteTable deletes a route table (must not be main, must have no subnet associations).
func (s *RouteTableServiceImpl) DeleteRouteTable(ctx context.Context, input *ec2.DeleteRouteTableInput, accountID string) (*ec2.DeleteRouteTableOutput, error) {
	if input.RouteTableId == nil || *input.RouteTableId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	rtbID := *input.RouteTableId
	// AWS-faithful: getRouteTable maps an absent route table to NotFound (the
	// provider tolerates it on destroy); destroy orchestration tolerates it too.
	record, err := s.getRouteTable(ctx, accountID, rtbID)
	if err != nil {
		return nil, err
	}

	if record.IsMain {
		return nil, awserrors.HasDependencies("routeTable", rtbID)
	}

	// Check for non-main associations (subnets still using this table)
	for _, assoc := range record.Associations {
		if !assoc.Main && (assoc.SubnetId != "" || assoc.GatewayId != "") {
			return nil, awserrors.HasDependencies("routeTable", rtbID)
		}
	}

	if err := s.rtbKV.Delete(ctx, kvstore.AccountKey(accountID, rtbID)); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "DeleteRouteTable completed", "routeTableId", rtbID, "accountID", accountID)
	return &ec2.DeleteRouteTableOutput{}, nil
}

var describeRouteTablesPaging = paging.EC2{
	MaxResults: 100,
	TooLarge:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value smaller than or equal to 100.",
	TooSmall:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value greater than or equal to 5.",
	WithIDs:    "The parameter RouteTableIds cannot be used with the parameter MaxResults",
}

var describeRouteTablesValidFilters = map[string]bool{
	"vpc-id":                                 true,
	"route-table-id":                         true,
	"association.main":                       true,
	"association.route-table-association-id": true,
	"association.subnet-id":                  true,
	"association.gateway-id":                 true,
	"route.destination-cidr-block":           true,
	"route.destination-prefix-list-id":       true,
	"route.gateway-id":                       true,
	"route.nat-gateway-id":                   true,
	"route.vpc-peering-connection-id":        true,
	"route.transit-gateway-id":               true,
	"route.state":                            true,
	"route.origin":                           true,
	"owner-id":                               true,
	"tag-key":                                true,
	"tag-value":                              true,
}

// DescribeRouteTables lists route tables, optionally filtered.
func (s *RouteTableServiceImpl) DescribeRouteTables(ctx context.Context, input *ec2.DescribeRouteTablesInput, accountID string) (*ec2.DescribeRouteTablesOutput, error) {
	pageReq, err := describeRouteTablesPaging.Parse("DescribeRouteTables", input.MaxResults, input.NextToken, len(input.RouteTableIds))
	if err != nil {
		return nil, err
	}

	rtbIDs := awsidentifiers.Set(input.RouteTableIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeRouteTablesValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeRouteTables: invalid filter", "err", err)
		return nil, err
	}

	prefix := accountID + "."
	keys, err := s.rtbKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var records []*RouteTableRecord
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}

		entry, err := s.rtbKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.ErrorContext(ctx, "Failed to read route table during describe", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record RouteTableRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.ErrorContext(ctx, "Corrupt route table record", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		if len(rtbIDs) > 0 && !rtbIDs[record.RouteTableId] {
			continue
		}
		records = append(records, &record)
	}

	if err := s.derivePeeringStates(ctx, records); err != nil {
		slog.ErrorContext(ctx, "DescribeRouteTables: peering route state lookup failed", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.deriveTransitGatewayStates(ctx, accountID, records); err != nil {
		slog.ErrorContext(ctx, "DescribeRouteTables: Transit Gateway route state lookup failed", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.deriveEndpointRoutes(ctx, records); err != nil {
		slog.ErrorContext(ctx, "DescribeRouteTables: endpoint route lookup failed", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Interface route states are read only for the tables a reply can hold:
	// after the other filters, and after paging unless route.state needs them.
	stateFilter, byState := parsedFilters["route.state"]
	others := maps.Clone(parsedFilters)
	delete(others, "route.state")
	kept := slices.DeleteFunc(records, func(r *RouteTableRecord) bool { return !rtbMatchesFilters(r, others) })
	if byState {
		if err := s.deriveInterfaceStates(ctx, accountID, kept); err != nil {
			slog.ErrorContext(ctx, "DescribeRouteTables: interface route state lookup failed", "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		state := map[string][]string{"route.state": stateFilter}
		kept = slices.DeleteFunc(kept, func(r *RouteTableRecord) bool { return !rtbMatchesFilters(r, state) })
	}

	// Return error if specific IDs were requested but not found
	foundIDs := make(map[string]bool, len(kept))
	for _, record := range kept {
		foundIDs[record.RouteTableId] = true
	}
	for _, id := range input.RouteTableIds {
		if id != nil && !foundIDs[*id] {
			return nil, rtbNotFoundError(*id)
		}
	}

	page, nextToken := paging.EC2Page(kept, func(r *RouteTableRecord) string { return r.RouteTableId }, pageReq)
	if !byState {
		if err := s.deriveInterfaceStates(ctx, accountID, page); err != nil {
			slog.ErrorContext(ctx, "DescribeRouteTables: interface route state lookup failed", "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}
	var routeTables []*ec2.RouteTable
	for _, record := range page {
		routeTables = append(routeTables, recordToEC2(record))
	}

	return &ec2.DescribeRouteTablesOutput{
		RouteTables: routeTables,
		NextToken:   nextToken,
	}, nil
}

// CreateRoute adds a route to a route table.
// gatewayNotFoundError is AWS's answer to a route naming a gateway that does
// not exist, whatever the gateway's type.
// checkRouteOutsideVPC rejects a gateway route whose destination is, or lies
// inside, one of the VPC's CIDR blocks (the table's local routes). AWS allows
// only an interface or instance there, which Spinifex does not route to.
func checkRouteOutsideVPC(record *RouteTableRecord, destCidr string) error {
	dest, err := validDestination(destCidr)
	if err != nil {
		return err
	}
	for _, r := range record.Routes {
		if r.GatewayId != "local" {
			continue
		}
		vpc, err := netip.ParsePrefix(r.DestinationCidrBlock)
		if err != nil {
			continue
		}
		if dest.Bits() >= vpc.Bits() && vpc.Contains(dest.Addr()) {
			return awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"The destination CIDR block %s is equal to or more specific than one of this VPC's CIDR blocks. This route can target only an interface or an instance.", destCidr)
		}
	}
	return nil
}

// validDestination parses a route destination, which must be an IPv4 CIDR. A
// stored one that does not parse matches nothing in the network loader.
func validDestination(destCidr string) (netip.Prefix, error) {
	dest, err := netip.ParsePrefix(destCidr)
	if err != nil || !dest.Addr().Is4() {
		return netip.Prefix{}, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"Value (%s) for parameter destinationCidrBlock is invalid. This is not a valid CIDR block.", destCidr)
	}
	return dest, nil
}

// canonicalDestination is a route destination masked to its prefix, as AWS
// stores it, so 192.0.2.1/24 and 192.0.2.0/24 name one route.
func canonicalDestination(destCidr string) (string, error) {
	dest, err := validDestination(destCidr)
	if err != nil {
		return "", err
	}
	return dest.Masked().String(), nil
}

// sameDestination reports whether a stored destination names canonical. A
// stored destination that does not parse matches only its own text.
func sameDestination(stored, canonical string) bool {
	if p, err := netip.ParsePrefix(stored); err == nil {
		return p.Masked().String() == canonical
	}
	return stored == canonical
}

const (
	createRouteTargets  = "The request must contain exactly one of gatewayId, localGatewayId, carrierGatewayId, natGatewayId, networkInterfaceId, vpcPeeringConnectionId, egressOnlyInternetGatewayId, transitGatewayId, vpcEndpointId, coreNetworkArn or instanceId"
	replaceRouteTargets = createRouteTargets + ", or must have localTarget set to true"
	routeDestinations   = "The request must contain exactly one of destinationCidrBlock, destinationIpv6CidrBlock or destinationPrefixListId"
)

// checkOneTarget refuses a request that names more than one route target, or
// more than one destination.
func checkOneTarget(msg string, local bool, targets ...*string) error {
	n := 0
	if local {
		n++
	}
	for _, t := range targets {
		if aws.StringValue(t) != "" {
			n++
		}
	}
	if n > 1 {
		return awserrors.Errorf(awserrors.ErrorInvalidParameterCombination, "%s", msg)
	}
	return nil
}

func rtbNotFoundError(id string) error {
	return awserrors.IDNotFound(awserrors.ErrorInvalidRouteTableIDNotFound, "routeTable", id)
}

func associationNotFoundError(id string) error {
	return awserrors.IDNotFound(awserrors.ErrorInvalidAssociationIDNotFound, "association", id)
}

func gatewayNotFoundError(id string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidGatewayIDNotFound, "The gateway ID '%s' does not exist", id)
}

func (s *RouteTableServiceImpl) CreateRoute(ctx context.Context, input *ec2.CreateRouteInput, accountID string) (*ec2.CreateRouteOutput, error) {
	if input.RouteTableId == nil || *input.RouteTableId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if err := checkOneTarget(createRouteTargets, false, input.GatewayId, input.LocalGatewayId, input.CarrierGatewayId,
		input.NatGatewayId, input.NetworkInterfaceId, input.VpcPeeringConnectionId, input.EgressOnlyInternetGatewayId,
		input.TransitGatewayId, input.VpcEndpointId, input.CoreNetworkArn, input.InstanceId); err != nil {
		return nil, err
	}
	if err := s.endpointRouteWrite(input.DestinationPrefixListId, input.GatewayId, input.VpcEndpointId); err != nil {
		return nil, err
	}
	if err := checkOneTarget(routeDestinations, false, input.DestinationCidrBlock, input.DestinationIpv6CidrBlock, input.DestinationPrefixListId); err != nil {
		return nil, err
	}
	if input.DestinationCidrBlock == nil || *input.DestinationCidrBlock == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	rtbID := *input.RouteTableId
	destCidr := *input.DestinationCidrBlock

	record, err := s.getRouteTable(ctx, accountID, rtbID)
	if err != nil {
		return nil, err
	}

	// AWS validates the target, then the destination, then looks for an
	// existing route, so events are held back until all three pass.
	var route RouteRecord
	var publish func(*RouteTableRecord)

	switch {
	case input.GatewayId != nil && *input.GatewayId != "":
		igwID := *input.GatewayId
		// Verify IGW exists and is attached to the same VPC
		igwEntry, err := s.igwKV.Get(ctx, kvstore.AccountKey(accountID, igwID))
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
				return nil, gatewayNotFoundError(igwID)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		var igwRecord ec2igw.IGWRecord
		if err := json.Unmarshal(igwEntry.Value(), &igwRecord); err != nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		// AWS rejects a route to an internet gateway that is not attached to the
		// route table's VPC (unattached, or attached to a different VPC) with
		// Gateway.NotAttached — not a bare InvalidParameterValue.
		if igwRecord.VpcId != record.VpcId {
			return nil, errors.New(awserrors.ErrorGatewayNotAttached)
		}
		route = RouteRecord{
			DestinationCidrBlock: destCidr,
			GatewayId:            igwID,
			State:                "active",
			Origin:               "CreateRoute",
		}

		// Reconcile installs each subnet's reroute and lifts its drop gate from
		// the stored table, so the request does no per-subnet work.
		publish = func(*RouteTableRecord) {}

	case input.NatGatewayId != nil && *input.NatGatewayId != "":
		natgwID := *input.NatGatewayId
		// Verify NAT GW exists and belongs to the same VPC
		natgwEntry, err := s.natgwKV.Get(ctx, kvstore.AccountKey(accountID, natgwID))
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
				return nil, errors.New(awserrors.ErrorInvalidNatGatewayIDNotFound)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		var natgwRecord struct {
			NatGatewayId string `json:"nat_gateway_id"`
			VpcId        string `json:"vpc_id"`
			PublicIp     string `json:"public_ip"`
		}
		if err := json.Unmarshal(natgwEntry.Value(), &natgwRecord); err != nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		if natgwRecord.VpcId != record.VpcId {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		route = RouteRecord{
			DestinationCidrBlock: destCidr,
			NatGatewayId:         natgwID,
			State:                "active",
			Origin:               "CreateRoute",
		}

		// Publish vpc.add-nat-gateway events for each subnet associated with this route table
		publish = func(rec *RouteTableRecord) {
			s.publishNatGatewayEvents(ctx, accountID, rec, natgwRecord.VpcId, natgwID, natgwRecord.PublicIp, destCidr)
		}

	case input.VpcPeeringConnectionId != nil && *input.VpcPeeringConnectionId != "":
		route, err = s.peeringRoute(ctx, accountID, record, destCidr, *input.VpcPeeringConnectionId)
		if err != nil {
			return nil, err
		}
		publish = func(*RouteTableRecord) {}

	case input.TransitGatewayId != nil && *input.TransitGatewayId != "":
		var done func()
		route, done, err = s.transitGatewayRoute(ctx, accountID, record, destCidr, *input.TransitGatewayId)
		defer done()
		if err != nil {
			return nil, err
		}
		publish = func(*RouteTableRecord) {}

	case input.NetworkInterfaceId != nil && *input.NetworkInterfaceId != "":
		var done func()
		route, done, err = s.interfaceRoute(ctx, accountID, record, *input.NetworkInterfaceId)
		defer done()
		if err != nil {
			return nil, err
		}
		publish = func(*RouteTableRecord) {}

	case input.VpcEndpointId != nil && *input.VpcEndpointId != "":
		var done func()
		route, done, err = s.endpointRoute(ctx, accountID, record, *input.VpcEndpointId)
		defer done()
		if err != nil {
			return nil, err
		}
		publish = func(*RouteTableRecord) {}

	default:
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if err := s.checkEdgeRoute(ctx, accountID, record, EdgeGateway(record), route, destCidr); err != nil {
		return nil, err
	}
	// Only a route to an interface or an endpoint may be as specific as a
	// subnet of the VPC.
	toInterface := route.NetworkInterfaceId != "" || route.VpcEndpointId != ""
	if !toInterface {
		if err := checkRouteOutsideVPC(record, destCidr); err != nil {
			return nil, err
		}
	}
	canonical, err := canonicalDestination(destCidr)
	if err != nil {
		return nil, err
	}
	destCidr = canonical
	route.DestinationCidrBlock = canonical
	if toInterface {
		if err := s.checkInterfaceDestination(ctx, accountID, record, netip.MustParsePrefix(canonical)); err != nil {
			return nil, err
		}
	}

	published, exists := false, false
	err = s.mutateRouteTableCAS(ctx, accountID, rtbID, func(rec *RouteTableRecord) (bool, error) {
		// AWS answers a repeated gateway route with success; a repeated NAT
		// gateway route, or any other target, is a conflict.
		for _, r := range rec.Routes {
			if !sameDestination(r.DestinationCidrBlock, destCidr) {
				continue
			}
			if route.GatewayId != "" && r.GatewayId == route.GatewayId && r.NatGatewayId == "" {
				exists = true
				return false, nil
			}
			if route.NetworkInterfaceId != "" && r.NetworkInterfaceId == route.NetworkInterfaceId {
				exists = true
				return false, nil
			}
			if route.VpcEndpointId != "" && r.VpcEndpointId == route.VpcEndpointId {
				exists = true
				return false, nil
			}
			return false, awserrors.Errorf(awserrors.ErrorRouteAlreadyExists, "The route identified by %s already exists.", destCidr)
		}
		// Publish once, ahead of the write; a CAS retry does not repeat it.
		if !published {
			publish(rec)
			published = true
		}
		rec.Routes = append(rec.Routes, route)
		record = rec
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if exists {
		return &ec2.CreateRouteOutput{Return: aws.Bool(true)}, nil
	}

	// Re-evaluate per-subnet gate decision now that the new route is in KV.
	// An interface route outranks the gate, so reconcile alone writes it.
	if destCidr == "0.0.0.0/0" && !strings.HasPrefix(route.GatewayId, "igw-") && !toInterface {
		s.publishSubnetEgressGateDecisionForRT(ctx, accountID, record, destCidr)
	}

	slog.InfoContext(ctx, "CreateRoute completed", "routeTableId", rtbID, "destination", destCidr, "accountID", accountID)

	return &ec2.CreateRouteOutput{
		Return: aws.Bool(true),
	}, nil
}

// DeleteRoute removes a route from a route table (cannot delete local route).
func (s *RouteTableServiceImpl) DeleteRoute(ctx context.Context, input *ec2.DeleteRouteInput, accountID string) (*ec2.DeleteRouteOutput, error) {
	if input.RouteTableId == nil || *input.RouteTableId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if pl := aws.StringValue(input.DestinationPrefixListId); pl != "" && pl == s.s3PrefixList() {
		if _, err := s.getRouteTable(ctx, accountID, *input.RouteTableId); err != nil {
			return nil, err
		}
		return nil, s.endpointRouteDelete(ctx, *input.RouteTableId)
	}
	if input.DestinationCidrBlock == nil || *input.DestinationCidrBlock == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	rtbID := *input.RouteTableId
	destCidr := *input.DestinationCidrBlock
	match := destCidr
	if canonical, err := canonicalDestination(destCidr); err == nil {
		match = canonical
	}

	var record *RouteTableRecord
	var departing RouteRecord
	err := s.mutateRouteTableCAS(ctx, accountID, rtbID, func(rec *RouteTableRecord) (bool, error) {
		idx := -1
		for i, r := range rec.Routes {
			if sameDestination(r.DestinationCidrBlock, match) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return false, awserrors.Errorf(awserrors.ErrorInvalidRouteNotFound, "no route with destination-cidr-block %s in route table %s", destCidr, rtbID)
		}
		if rec.Routes[idx].GatewayId == "local" {
			return false, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"cannot remove local route %s in route table %s", destCidr, rtbID)
		}
		departing = rec.Routes[idx]
		rec.Routes = append(rec.Routes[:idx], rec.Routes[idx+1:]...)
		record = rec
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	if departing.GatewayId != "" && strings.HasPrefix(departing.GatewayId, "igw-") {
		s.publishIGWRouteEvents(ctx, accountID, networkv1.IGWRouteDeleteSubject, record, record.VpcId, departing.GatewayId, departing.DestinationCidrBlock)
	}

	if departing.NatGatewayId != "" {
		s.publishNatGatewayDeleteEvents(ctx, accountID, record, departing.NatGatewayId, departing.DestinationCidrBlock)
	}

	// Re-evaluate gate decision: if the deleted route was 0.0.0.0/0 and no
	// other egress target remains in the effective RT, subnets that were
	// allowed now need a drop policy installed.
	if departing.DestinationCidrBlock == "0.0.0.0/0" && departing.NetworkInterfaceId == "" && departing.VpcEndpointId == "" {
		s.publishSubnetEgressGateDecisionForRT(ctx, accountID, record, departing.DestinationCidrBlock)
	}

	slog.InfoContext(ctx, "DeleteRoute completed", "routeTableId", rtbID, "destination", destCidr, "accountID", accountID)

	return &ec2.DeleteRouteOutput{}, nil
}

// ReplaceRoute atomically replaces the target of an existing route.
func (s *RouteTableServiceImpl) ReplaceRoute(ctx context.Context, input *ec2.ReplaceRouteInput, accountID string) (*ec2.ReplaceRouteOutput, error) {
	if input.RouteTableId == nil || *input.RouteTableId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if err := checkOneTarget(replaceRouteTargets, aws.BoolValue(input.LocalTarget), input.GatewayId, input.LocalGatewayId,
		input.CarrierGatewayId, input.NatGatewayId, input.NetworkInterfaceId, input.VpcPeeringConnectionId,
		input.EgressOnlyInternetGatewayId, input.TransitGatewayId, input.VpcEndpointId, input.CoreNetworkArn, input.InstanceId); err != nil {
		return nil, err
	}
	if err := s.endpointRouteWrite(input.DestinationPrefixListId, input.GatewayId, input.VpcEndpointId); err != nil {
		return nil, err
	}
	if err := checkOneTarget(routeDestinations, false, input.DestinationCidrBlock, input.DestinationIpv6CidrBlock, input.DestinationPrefixListId); err != nil {
		return nil, err
	}
	if input.DestinationCidrBlock == nil || *input.DestinationCidrBlock == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	rtbID := *input.RouteTableId
	destCidr := *input.DestinationCidrBlock

	record, err := s.getRouteTable(ctx, accountID, rtbID)
	if err != nil {
		return nil, err
	}

	// Targets: GatewayId (internet gateway), VpcPeeringConnectionId,
	// TransitGatewayId or NetworkInterfaceId.
	var replacement RouteRecord
	var igwRecord ec2igw.IGWRecord
	switch {
	case input.GatewayId != nil && *input.GatewayId != "":
		igwID := *input.GatewayId
		// AWS reports a missing gateway ahead of a missing route.
		igwEntry, err := s.igwKV.Get(ctx, kvstore.AccountKey(accountID, igwID))
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
				return nil, gatewayNotFoundError(igwID)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		if err := json.Unmarshal(igwEntry.Value(), &igwRecord); err != nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		replacement = RouteRecord{GatewayId: igwID, State: ec2.RouteStateActive}
	case input.VpcPeeringConnectionId != nil && *input.VpcPeeringConnectionId != "":
		replacement, err = s.peeringRoute(ctx, accountID, record, destCidr, *input.VpcPeeringConnectionId)
		if err != nil {
			return nil, err
		}
	case input.TransitGatewayId != nil && *input.TransitGatewayId != "":
		var done func()
		replacement, done, err = s.transitGatewayRoute(ctx, accountID, record, destCidr, *input.TransitGatewayId)
		defer done()
		if err != nil {
			return nil, err
		}
	case input.NetworkInterfaceId != nil && *input.NetworkInterfaceId != "":
		var done func()
		replacement, done, err = s.interfaceRoute(ctx, accountID, record, *input.NetworkInterfaceId)
		defer done()
		if err != nil {
			return nil, err
		}
	case input.VpcEndpointId != nil && *input.VpcEndpointId != "":
		var done func()
		replacement, done, err = s.endpointRoute(ctx, accountID, record, *input.VpcEndpointId)
		defer done()
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if err := s.checkEdgeRoute(ctx, accountID, record, EdgeGateway(record), replacement, destCidr); err != nil {
		return nil, err
	}
	// An interface route at a subnet CIDR cannot take another target.
	if replacement.NetworkInterfaceId == "" && replacement.VpcEndpointId == "" {
		if err := checkRouteOutsideVPC(record, destCidr); err != nil {
			return nil, err
		}
	}
	canonical, err := canonicalDestination(destCidr)
	if err != nil {
		return nil, err
	}

	err = s.mutateRouteTableCAS(ctx, accountID, rtbID, func(rec *RouteTableRecord) (bool, error) {
		idx := -1
		for i, r := range rec.Routes {
			if sameDestination(r.DestinationCidrBlock, canonical) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return false, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"There is no route defined for '%s' in the route table. Use CreateRoute instead.", destCidr)
		}
		if rec.Routes[idx].GatewayId == "local" {
			return false, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		if replacement.GatewayId != "" && igwRecord.VpcId != rec.VpcId {
			return false, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		rec.Routes[idx].GatewayId = replacement.GatewayId
		rec.Routes[idx].NatGatewayId = ""
		rec.Routes[idx].VpcPeeringConnectionId = replacement.VpcPeeringConnectionId
		rec.Routes[idx].TransitGatewayId = replacement.TransitGatewayId
		rec.Routes[idx].NetworkInterfaceId = replacement.NetworkInterfaceId
		rec.Routes[idx].VpcEndpointId = replacement.VpcEndpointId
		rec.Routes[idx].State = replacement.State
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "ReplaceRoute completed", "routeTableId", rtbID, "destination", destCidr,
		"gatewayId", replacement.GatewayId, "vpcPeeringConnectionId", replacement.VpcPeeringConnectionId,
		"transitGatewayId", replacement.TransitGatewayId, "networkInterfaceId", replacement.NetworkInterfaceId, "accountID", accountID)

	return &ec2.ReplaceRouteOutput{}, nil
}

// AssociateRouteTable associates a subnet with a route table.
func (s *RouteTableServiceImpl) AssociateRouteTable(ctx context.Context, input *ec2.AssociateRouteTableInput, accountID string) (*ec2.AssociateRouteTableOutput, error) {
	if input.RouteTableId == nil || *input.RouteTableId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if aws.StringValue(input.SubnetId) == "" && aws.StringValue(input.GatewayId) != "" && s.vpceAdmit != nil {
		return s.associateGateway(ctx, accountID, *input.RouteTableId, *input.GatewayId)
	}
	if input.SubnetId == nil || *input.SubnetId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	rtbID := *input.RouteTableId
	subnetID := *input.SubnetId

	record, err := s.getRouteTable(ctx, accountID, rtbID)
	if err != nil {
		return nil, err
	}

	// Verify subnet exists and belongs to the same VPC
	subnetEntry, err := s.subnetKV.Get(ctx, kvstore.AccountKey(accountID, subnetID))
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
			return nil, errors.New(awserrors.ErrorInvalidSubnetIDNotFound)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	var subnetRecord ec2vpc.SubnetRecord
	if err := json.Unmarshal(subnetEntry.Value(), &subnetRecord); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if subnetRecord.VpcId != record.VpcId {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// Check the subnet doesn't already have an explicit association in any route table
	allTables, err := s.allRouteTablesForVPC(ctx, accountID, record.VpcId)
	if err != nil {
		return nil, err
	}
	for _, table := range allTables {
		for _, assoc := range table.Associations {
			if assoc.SubnetId == subnetID && !assoc.Main {
				return nil, errors.New(awserrors.ErrorResourceAlreadyAssociated)
			}
		}
	}

	assocID := awsidentifiers.GenerateResourceID("rtbassoc")
	if err := s.mutateRouteTableCAS(ctx, accountID, rtbID, func(rec *RouteTableRecord) (bool, error) {
		// Re-check same-table association under the fresh read: a concurrent
		// associate for this subnet may have landed since the precheck.
		for _, assoc := range rec.Associations {
			if assoc.SubnetId == subnetID && !assoc.Main {
				return false, errors.New(awserrors.ErrorResourceAlreadyAssociated)
			}
		}
		rec.Associations = append(rec.Associations, AssociationRecord{
			AssociationId: assocID,
			SubnetId:      subnetID,
			Main:          false,
		})
		return true, nil
	}); err != nil {
		return nil, err
	}

	// Subnet leaves implicit main-RT membership: tear down main RT's per-subnet rules
	// before the explicit RT's rules take effect.
	if !record.IsMain {
		if mainRT, err := s.mainRouteTable(ctx, accountID, record.VpcId); err != nil {
			slog.WarnContext(ctx, "AssociateRouteTable: main RT lookup failed", "vpcId", record.VpcId, "err", err)
		} else if mainRT != nil {
			s.publishNatGatewayEventsForAssociation(ctx, accountID, networkv1.NATGatewayDeleteSubject, mainRT, subnetID)
			s.publishIGWRouteEventsForAssociation(ctx, accountID, networkv1.IGWRouteDeleteSubject, mainRT, subnetID)
		}
	}

	// Terraform commonly creates the route table + NAT GW route before associating
	// subnets. CreateRoute runs against a table with zero associations so no SNAT
	// events fire, so we must emit them here once the subnet joins.
	s.publishNatGatewayEventsForAssociation(ctx, accountID, networkv1.NATGatewayAddSubject, record, subnetID)
	s.publishIGWRouteEventsForAssociation(ctx, accountID, networkv1.IGWRouteAddSubject, record, subnetID)

	// Subnet's effective RT just changed — recompute gate decision.
	s.publishSubnetEgressGateDecision(ctx, accountID, record.VpcId, subnetID, "0.0.0.0/0")

	slog.InfoContext(ctx, "AssociateRouteTable completed", "routeTableId", rtbID, "subnetId", subnetID, "associationId", assocID, "accountID", accountID)

	return &ec2.AssociateRouteTableOutput{
		AssociationId: aws.String(assocID),
		AssociationState: &ec2.RouteTableAssociationState{
			State: aws.String("associated"),
		},
	}, nil
}

// DisassociateRouteTable removes a subnet association (cannot disassociate main).
func (s *RouteTableServiceImpl) DisassociateRouteTable(ctx context.Context, input *ec2.DisassociateRouteTableInput, accountID string) (*ec2.DisassociateRouteTableOutput, error) {
	if input.AssociationId == nil || *input.AssociationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	assocID := *input.AssociationId

	// Search all route tables for this account to find the association
	prefix := accountID + "."
	keys, err := s.rtbKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, associationNotFoundError(assocID)
		}
		slog.ErrorContext(ctx, "Failed to list route table keys", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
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
			slog.ErrorContext(ctx, "Failed to read route table during disassociate scan", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record RouteTableRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.ErrorContext(ctx, "Corrupt route table record", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		for _, assoc := range record.Associations {
			if assoc.AssociationId == assocID {
				if assoc.Main {
					return nil, errors.New(awserrors.ErrorInvalidParameterValue)
				}
				if assoc.GatewayId != "" {
					return s.disassociateGateway(ctx, accountID, record.RouteTableId, assocID)
				}
				departingSubnetID := assoc.SubnetId
				if err := s.mutateRouteTableCAS(ctx, accountID, record.RouteTableId, func(rec *RouteTableRecord) (bool, error) {
					for j, a := range rec.Associations {
						if a.AssociationId == assocID {
							rec.Associations = append(rec.Associations[:j], rec.Associations[j+1:]...)
							return true, nil
						}
					}
					return false, nil // already removed by a concurrent writer — idempotent
				}); err != nil {
					return nil, err
				}

				// Tear down per-subnet SNAT rules for any NAT GW routes on this table.
				s.publishNatGatewayEventsForAssociation(ctx, accountID, networkv1.NATGatewayDeleteSubject, &record, departingSubnetID)
				s.publishIGWRouteEventsForAssociation(ctx, accountID, networkv1.IGWRouteDeleteSubject, &record, departingSubnetID)

				// Subnet falls back to implicit main-RT membership: re-install main RT's per-subnet rules.
				if mainRT, err := s.mainRouteTable(ctx, accountID, record.VpcId); err != nil {
					slog.WarnContext(ctx, "DisassociateRouteTable: main RT lookup failed", "vpcId", record.VpcId, "err", err)
				} else if mainRT != nil && mainRT.RouteTableId != record.RouteTableId {
					s.publishNatGatewayEventsForAssociation(ctx, accountID, networkv1.NATGatewayAddSubject, mainRT, departingSubnetID)
					s.publishIGWRouteEventsForAssociation(ctx, accountID, networkv1.IGWRouteAddSubject, mainRT, departingSubnetID)
				}

				// Subnet's effective RT just changed — recompute gate decision.
				s.publishSubnetEgressGateDecision(ctx, accountID, record.VpcId, departingSubnetID, "0.0.0.0/0")

				slog.InfoContext(ctx, "DisassociateRouteTable completed", "associationId", assocID, "routeTableId", record.RouteTableId, "accountID", accountID)
				return &ec2.DisassociateRouteTableOutput{}, nil
			}
		}
	}

	return nil, associationNotFoundError(assocID)
}

// ReplaceRouteTableAssociation atomically moves a subnet from one route table to another.
func (s *RouteTableServiceImpl) ReplaceRouteTableAssociation(ctx context.Context, input *ec2.ReplaceRouteTableAssociationInput, accountID string) (*ec2.ReplaceRouteTableAssociationOutput, error) {
	if input.AssociationId == nil || *input.AssociationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if input.RouteTableId == nil || *input.RouteTableId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	assocID := *input.AssociationId
	newRtbID := *input.RouteTableId

	// Verify the new route table exists
	newRecord, err := s.getRouteTable(ctx, accountID, newRtbID)
	if err != nil {
		return nil, err
	}

	// Find and remove the association from its current route table
	prefix := accountID + "."
	keys, err := s.rtbKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, associationNotFoundError(assocID)
		}
		slog.ErrorContext(ctx, "Failed to list route table keys", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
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
			slog.ErrorContext(ctx, "Failed to read route table during replace scan", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var oldRecord RouteTableRecord
		if err := json.Unmarshal(entry.Value(), &oldRecord); err != nil {
			slog.ErrorContext(ctx, "Corrupt route table record", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		for i, assoc := range oldRecord.Associations {
			if assoc.AssociationId != assocID {
				continue
			}
			// Moving an internet gateway association is not supported.
			if assoc.GatewayId != "" {
				return nil, errors.New(awserrors.ErrorInvalidParameterValue)
			}

			// If replacing a main association, swap main table for the VPC
			if assoc.Main {
				// New table becomes main, old table loses main status
				newRecord.IsMain = true
				oldRecord.IsMain = false
			}

			// Remove from old table
			oldRecord.Associations = append(oldRecord.Associations[:i], oldRecord.Associations[i+1:]...)
			if err := s.putRouteTable(ctx, accountID, &oldRecord); err != nil {
				return nil, err
			}

			// Tear down SNAT for any NAT GW routes on the old table — the
			// subnet is leaving so its per-CIDR rules must be removed before
			// the new table's rules take effect.
			s.publishNatGatewayEventsForAssociation(ctx, accountID, networkv1.NATGatewayDeleteSubject, &oldRecord, assoc.SubnetId)
			s.publishIGWRouteEventsForAssociation(ctx, accountID, networkv1.IGWRouteDeleteSubject, &oldRecord, assoc.SubnetId)

			// Add to new table with new ID
			newAssocID := awsidentifiers.GenerateResourceID("rtbassoc")
			newRecord.Associations = append(newRecord.Associations, AssociationRecord{
				AssociationId: newAssocID,
				SubnetId:      assoc.SubnetId,
				Main:          assoc.Main,
			})
			if err := s.putRouteTable(ctx, accountID, newRecord); err != nil {
				// Restore the old association even when the request context caused the
				// failed write, otherwise cancellation turns a rollback into a no-op.
				oldRecord.Associations = append(oldRecord.Associations, assoc)
				restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				restoreErr := s.putRouteTable(restoreCtx, accountID, &oldRecord)
				cancel()
				if restoreErr != nil {
					slog.ErrorContext(ctx, "CRITICAL: ReplaceRouteTableAssociation partial failure, association lost",
						"associationId", assocID, "oldRouteTableId", oldRecord.RouteTableId,
						"newRouteTableId", newRtbID, "restoreErr", restoreErr, "originalErr", err)
				}
				return nil, err
			}

			// Install SNAT for any NAT GW routes on the new table.
			s.publishNatGatewayEventsForAssociation(ctx, accountID, networkv1.NATGatewayAddSubject, newRecord, assoc.SubnetId)
			s.publishIGWRouteEventsForAssociation(ctx, accountID, networkv1.IGWRouteAddSubject, newRecord, assoc.SubnetId)

			// Subnet's effective RT just changed — recompute gate decision.
			s.publishSubnetEgressGateDecision(ctx, accountID, newRecord.VpcId, assoc.SubnetId, "0.0.0.0/0")

			slog.InfoContext(ctx, "ReplaceRouteTableAssociation completed",
				"oldAssociationId", assocID, "newAssociationId", newAssocID,
				"newRouteTableId", newRtbID, "accountID", accountID)

			return &ec2.ReplaceRouteTableAssociationOutput{
				NewAssociationId: aws.String(newAssocID),
				AssociationState: &ec2.RouteTableAssociationState{
					State: aws.String("associated"),
				},
			}, nil
		}
	}

	return nil, associationNotFoundError(assocID)
}

// rtbMatchesFilters checks if a route table record matches all parsed awsfilters.
func rtbMatchesFilters(record *RouteTableRecord, filters map[string][]string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}
		switch name {
		case "vpc-id":
			if !awsfilters.MatchesAny(values, record.VpcId) {
				return false
			}
		case "route-table-id":
			if !awsfilters.MatchesAny(values, record.RouteTableId) {
				return false
			}
		case "association.main":
			hasMain := slices.ContainsFunc(record.Associations, func(a AssociationRecord) bool {
				return a.Main
			})
			wantMain := awsfilters.MatchesAny(values, "true")
			if wantMain != hasMain {
				return false
			}
		case "association.route-table-association-id":
			if !slices.ContainsFunc(record.Associations, func(a AssociationRecord) bool {
				return awsfilters.MatchesAny(values, a.AssociationId)
			}) {
				return false
			}
		case "association.subnet-id":
			if !slices.ContainsFunc(record.Associations, func(a AssociationRecord) bool {
				return awsfilters.MatchesAny(values, a.SubnetId)
			}) {
				return false
			}
		case "association.gateway-id":
			if !slices.ContainsFunc(record.Associations, func(a AssociationRecord) bool {
				return a.GatewayId != "" && awsfilters.MatchesAny(values, a.GatewayId)
			}) {
				return false
			}
		case "owner-id":
			if !awsfilters.MatchesAny(values, record.AccountID) {
				return false
			}
		default:
			field, ok := routeFilterFields[name]
			if !ok || !slices.ContainsFunc(record.Routes, func(r RouteRecord) bool {
				return awsfilters.MatchesAny(values, field(r))
			}) {
				return false
			}
		}
	}
	return awsfilters.MatchesTags(filters, record.Tags)
}

// routeFilterFields reads the route member each route.* filter matches; a
// table matches when any of its routes does.
var routeFilterFields = map[string]func(RouteRecord) string{
	"route.destination-cidr-block":     func(r RouteRecord) string { return r.DestinationCidrBlock },
	"route.destination-prefix-list-id": func(r RouteRecord) string { return r.DestinationPrefixListId },
	"route.gateway-id":                 func(r RouteRecord) string { return cmp.Or(r.GatewayId, r.VpcEndpointId) },
	"route.nat-gateway-id":             func(r RouteRecord) string { return r.NatGatewayId },
	"route.vpc-peering-connection-id":  func(r RouteRecord) string { return r.VpcPeeringConnectionId },
	"route.transit-gateway-id":         func(r RouteRecord) string { return r.TransitGatewayId },
	"route.state":                      func(r RouteRecord) string { return r.State },
	"route.origin":                     func(r RouteRecord) string { return r.Origin },
}

// publishNatGatewayEvents publishes vpc.add-nat-gateway for each associated subnet
// so vpcd creates the SNAT rules.
func (s *RouteTableServiceImpl) publishNatGatewayEvents(ctx context.Context, accountID string, record *RouteTableRecord, vpcID, natgwID, publicIp, destCidr string) {
	if s.natsConn == nil {
		return
	}
	seen := map[string]bool{}
	for _, assoc := range record.Associations {
		if assoc.SubnetId == "" || assoc.Main || seen[assoc.SubnetId] {
			continue
		}
		seen[assoc.SubnetId] = true
		s.publishNatGatewayEventForSubnet(ctx, accountID, networkv1.NATGatewayAddSubject, assoc.SubnetId, vpcID, natgwID, publicIp, destCidr)
	}
	if !record.IsMain {
		return
	}
	implicit, err := s.subnetsImplicitlyOnMainRT(ctx, accountID, vpcID)
	if err != nil {
		slog.WarnContext(ctx, "NAT GW event: enumerate implicit main-RT subnets failed", "topic", networkv1.NATGatewayAddSubject, "vpcId", vpcID, "err", err)
		return
	}
	for _, subnetID := range implicit {
		if seen[subnetID] {
			continue
		}
		s.publishNatGatewayEventForSubnet(ctx, accountID, networkv1.NATGatewayAddSubject, subnetID, vpcID, natgwID, publicIp, destCidr)
	}
}

// publishNatGatewayDeleteEvents fans vpc.delete-nat-gateway out to every
// associated subnet so each per-subnet SNAT rule + egress policy is removed
// when CreateRoute's NATGW route is deleted (mirror of publishNatGatewayEvents).
func (s *RouteTableServiceImpl) publishNatGatewayDeleteEvents(ctx context.Context, accountID string, record *RouteTableRecord, natgwID, destCidr string) {
	if s.natsConn == nil {
		return
	}
	natgwEntry, err := s.natgwKV.Get(ctx, kvstore.AccountKey(accountID, natgwID))
	if err != nil {
		slog.WarnContext(ctx, "NAT GW event: natgw lookup failed", "topic", networkv1.NATGatewayDeleteSubject, "natGatewayId", natgwID, "err", err)
		return
	}
	var natgw struct {
		NatGatewayId string `json:"nat_gateway_id"`
		VpcId        string `json:"vpc_id"`
		PublicIp     string `json:"public_ip"`
	}
	if err := json.Unmarshal(natgwEntry.Value(), &natgw); err != nil {
		slog.WarnContext(ctx, "NAT GW event: natgw unmarshal failed", "topic", networkv1.NATGatewayDeleteSubject, "natGatewayId", natgwID, "err", err)
		return
	}
	seen := map[string]bool{}
	for _, assoc := range record.Associations {
		if assoc.SubnetId == "" || assoc.Main || seen[assoc.SubnetId] {
			continue
		}
		seen[assoc.SubnetId] = true
		s.publishNatGatewayEventForSubnet(ctx, accountID, networkv1.NATGatewayDeleteSubject, assoc.SubnetId, natgw.VpcId, natgw.NatGatewayId, natgw.PublicIp, destCidr)
	}
	if !record.IsMain {
		return
	}
	implicit, err := s.subnetsImplicitlyOnMainRT(ctx, accountID, natgw.VpcId)
	if err != nil {
		slog.WarnContext(ctx, "NAT GW event: enumerate implicit main-RT subnets failed", "topic", networkv1.NATGatewayDeleteSubject, "vpcId", natgw.VpcId, "err", err)
		return
	}
	for _, subnetID := range implicit {
		if seen[subnetID] {
			continue
		}
		s.publishNatGatewayEventForSubnet(ctx, accountID, networkv1.NATGatewayDeleteSubject, subnetID, natgw.VpcId, natgw.NatGatewayId, natgw.PublicIp, destCidr)
	}
}

// publishNatGatewayEventsForAssociation emits one NAT GW SNAT event per NAT GW route
// on the table, scoped to a single subnet joining or leaving the table.
func (s *RouteTableServiceImpl) publishNatGatewayEventsForAssociation(ctx context.Context, accountID, topic string, record *RouteTableRecord, subnetID string) {
	if s.natsConn == nil || subnetID == "" {
		return
	}
	for _, r := range record.Routes {
		if r.NatGatewayId == "" {
			continue
		}
		natgwEntry, err := s.natgwKV.Get(ctx, kvstore.AccountKey(accountID, r.NatGatewayId))
		if err != nil {
			slog.WarnContext(ctx, "NAT GW event: natgw lookup failed", "topic", topic, "natGatewayId", r.NatGatewayId, "err", err)
			continue
		}
		var natgw struct {
			NatGatewayId string `json:"nat_gateway_id"`
			VpcId        string `json:"vpc_id"`
			PublicIp     string `json:"public_ip"`
		}
		if err := json.Unmarshal(natgwEntry.Value(), &natgw); err != nil {
			slog.WarnContext(ctx, "NAT GW event: natgw unmarshal failed", "topic", topic, "natGatewayId", r.NatGatewayId, "err", err)
			continue
		}
		s.publishNatGatewayEventForSubnet(ctx, accountID, topic, subnetID, natgw.VpcId, natgw.NatGatewayId, natgw.PublicIp, r.DestinationCidrBlock)
	}
}

// publishNatGatewayEventForSubnet publishes a single vpc.{add,delete}-nat-gateway
// event for the given subnet. Side-effect only — logs and swallows errors so a
// missing subnet record doesn't fail the caller's API response.
func (s *RouteTableServiceImpl) publishNatGatewayEventForSubnet(ctx context.Context, accountID, topic, subnetID, vpcID, natgwID, publicIp, destCidr string) {
	if s.natsConn == nil {
		return
	}
	subnetEntry, err := s.subnetKV.Get(ctx, kvstore.AccountKey(accountID, subnetID))
	if err != nil {
		slog.WarnContext(ctx, "NAT GW event: subnet lookup failed", "topic", topic, "subnetId", subnetID, "err", err)
		return
	}
	var subnet ec2vpc.SubnetRecord
	if err := json.Unmarshal(subnetEntry.Value(), &subnet); err != nil {
		slog.WarnContext(ctx, "NAT GW event: subnet unmarshal failed", "topic", topic, "subnetId", subnetID, "err", err)
		return
	}
	evt := networkv1.NATGatewayEvent{
		VpcId:           vpcID,
		NatGatewayId:    natgwID,
		PublicIp:        publicIp,
		SubnetCidr:      subnet.CidrBlock,
		SubnetId:        subnetID,
		DestinationCidr: destCidr,
	}
	client := projection.New(s.natsConn)
	if topic == networkv1.NATGatewayDeleteSubject {
		client.RemoveNATGateway(evt)
	} else {
		client.AddNATGateway(evt)
	}
	slog.InfoContext(ctx, "NAT GW event published", "topic", topic, "subnetCidr", subnet.CidrBlock, "publicIp", publicIp, "subnetId", subnetID, "destinationCidr", destCidr)
}

// publishIGWRouteEvents emits one vpc.{add,delete}-igw-route event per associated
// subnet when an IGW route is added or removed from a table.
func (s *RouteTableServiceImpl) publishIGWRouteEvents(ctx context.Context, accountID, topic string, record *RouteTableRecord, vpcID, igwID, destCidr string) {
	if s.natsConn == nil {
		return
	}
	seen := map[string]bool{}
	for _, assoc := range record.Associations {
		if assoc.SubnetId == "" || assoc.Main || seen[assoc.SubnetId] {
			continue
		}
		seen[assoc.SubnetId] = true
		s.publishIGWRouteEventForSubnet(ctx, topic, assoc.SubnetId, vpcID, igwID, destCidr)
	}
	if !record.IsMain {
		return
	}
	implicit, err := s.subnetsImplicitlyOnMainRT(ctx, accountID, vpcID)
	if err != nil {
		slog.WarnContext(ctx, "IGW route event: enumerate implicit main-RT subnets failed", "topic", topic, "vpcId", vpcID, "err", err)
		return
	}
	for _, subnetID := range implicit {
		if seen[subnetID] {
			continue
		}
		s.publishIGWRouteEventForSubnet(ctx, topic, subnetID, vpcID, igwID, destCidr)
	}
}

// publishIGWRouteEventsForAssociation emits one IGW route event per IGW route on the
// table, scoped to a single subnet joining or leaving the table.
func (s *RouteTableServiceImpl) publishIGWRouteEventsForAssociation(ctx context.Context, accountID, topic string, record *RouteTableRecord, subnetID string) {
	if s.natsConn == nil || subnetID == "" {
		return
	}
	for _, r := range record.Routes {
		if r.GatewayId == "" || !strings.HasPrefix(r.GatewayId, "igw-") {
			continue
		}
		s.publishIGWRouteEventForSubnet(ctx, topic, subnetID, record.VpcId, r.GatewayId, r.DestinationCidrBlock)
	}
}

// publishIGWRouteEventForSubnet publishes a single vpc.{add,delete}-igw-route event.
// Side-effect only — logs and swallows errors so a publish failure doesn't fail the caller.
func (s *RouteTableServiceImpl) publishIGWRouteEventForSubnet(ctx context.Context, topic, subnetID, vpcID, igwID, destCidr string) {
	if s.natsConn == nil {
		return
	}
	evt := networkv1.IGWRouteEvent{
		VpcId:             vpcID,
		SubnetId:          subnetID,
		DestinationCidr:   destCidr,
		InternetGatewayId: igwID,
	}
	client := projection.New(s.natsConn)
	if topic == networkv1.IGWRouteDeleteSubject {
		client.RemoveIGWRoute(evt)
	} else {
		client.AddIGWRoute(evt)
	}
	slog.InfoContext(ctx, "IGW route event published", "topic", topic, "subnetId", subnetID, "destinationCidr", destCidr, "igwId", igwID)
}

// recordToEC2 converts an internal record to an AWS SDK RouteTable struct.
func recordToEC2(record *RouteTableRecord) *ec2.RouteTable {
	rtb := &ec2.RouteTable{
		RouteTableId: aws.String(record.RouteTableId),
		VpcId:        aws.String(record.VpcId),
		OwnerId:      aws.String(record.AccountID),
	}

	for _, r := range record.Routes {
		route := &ec2.Route{
			State:  aws.String(r.State),
			Origin: aws.String(r.Origin),
		}
		if r.DestinationCidrBlock != "" {
			route.DestinationCidrBlock = aws.String(r.DestinationCidrBlock)
		}
		if r.DestinationPrefixListId != "" {
			route.DestinationPrefixListId = aws.String(r.DestinationPrefixListId)
		}
		// AWS shows a gateway load balancer endpoint as the route's gateway.
		if gw := cmp.Or(r.GatewayId, r.VpcEndpointId); gw != "" {
			route.GatewayId = aws.String(gw)
		}
		if r.NatGatewayId != "" {
			route.NatGatewayId = aws.String(r.NatGatewayId)
		}
		if r.VpcPeeringConnectionId != "" {
			route.VpcPeeringConnectionId = aws.String(r.VpcPeeringConnectionId)
		}
		if r.TransitGatewayId != "" {
			route.TransitGatewayId = aws.String(r.TransitGatewayId)
		}
		if r.NetworkInterfaceId != "" {
			route.NetworkInterfaceId = aws.String(r.NetworkInterfaceId)
		}
		if r.instanceID != "" {
			route.InstanceId = aws.String(r.instanceID)
			route.InstanceOwnerId = aws.String(r.instanceOwnerID)
		}
		rtb.Routes = append(rtb.Routes, route)
	}

	for _, a := range record.Associations {
		assoc := &ec2.RouteTableAssociation{
			RouteTableAssociationId: aws.String(a.AssociationId),
			RouteTableId:            aws.String(record.RouteTableId),
			Main:                    aws.Bool(a.Main),
			AssociationState: &ec2.RouteTableAssociationState{
				State: aws.String("associated"),
			},
		}
		if a.SubnetId != "" {
			assoc.SubnetId = aws.String(a.SubnetId)
		}
		if a.GatewayId != "" {
			assoc.GatewayId = aws.String(a.GatewayId)
		}
		rtb.Associations = append(rtb.Associations, assoc)
	}

	rtb.Tags = awstags.MapToEC2(record.Tags)

	return rtb
}

// ApplyRecordTags mirrors CreateTags into the owning route-table KV record so
// tag-filtered describes observe tags added after create. Resource ids this
// service does not own are skipped; absent records are a no-op.
func (s *RouteTableServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return tagmirror.MirrorKVRecordTags(context.Background(), s.rtbKV, accountID, "rtb-", input.Resources,
		func(r *RouteTableRecord) *map[string]string { return &r.Tags },
		tagmirror.MergeTagsMut(input))
}

// RemoveRecordTags mirrors DeleteTags into the owning route-table KV record
// with AWS-faithful delete semantics.
func (s *RouteTableServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return tagmirror.MirrorKVRecordTags(context.Background(), s.rtbKV, accountID, "rtb-", input.Resources,
		func(r *RouteTableRecord) *map[string]string { return &r.Tags },
		tagmirror.RemoveTagsMut(input))
}
