package natgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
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

var _ NatGatewayService = (*NatGatewayServiceImpl)(nil)

// NatGatewayServiceImpl implements NAT Gateway operations with NATS JetStream persistence.
type NatGatewayServiceImpl struct {
	natgwKV        jetstream.KeyValue
	deletedNatgwKV jetstream.KeyValue
	natgwIdxKV     jetstream.KeyValue
	eipKV          jetstream.KeyValue
	subnetKV       jetstream.KeyValue
	vpcKV          jetstream.KeyValue
	// CreateNatGateway decides that its subnet and its address exist from these.
	subnetLeader leaderRead
	eipLeader    leaderRead
	natsConn     *nats.Conn
	// publicRefusal, when set, refuses public gateways: the cluster has no public IP pool.
	publicRefusal error
}

// RefusePublic makes CreateNatGateway return err; the gateway already refuses private ones.
// Call it before the service serves requests.
func (s *NatGatewayServiceImpl) RefusePublic(err error) { s.publicRefusal = err }

// NewNatGatewayServiceImplWithNATS creates a NAT Gateway service.
func NewNatGatewayServiceImplWithNATS(ctx context.Context, natsConn *nats.Conn) (*NatGatewayServiceImpl, error) {
	js, err := jetstream.New(natsConn)
	if err != nil {
		return nil, fmt.Errorf("failed to get JetStream context: %w", err)
	}

	natgwKV, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketNatGateways, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketNatGateways, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketNatGateways, natgwKV, KVBucketNatGatewaysVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketNatGateways, err)
	}

	deletedKV, err := getOrCreateDeletedBucket(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketDeletedNatGateways, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketDeletedNatGateways, deletedKV, KVBucketDeletedNatGatewaysVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketDeletedNatGateways, err)
	}

	natgwIdxKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2vpc.KVBucketSubnetNatGateways, ec2vpc.KVBucketSubnetNatGatewaysHistory)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", ec2vpc.KVBucketSubnetNatGateways, err)
	}
	// Before any request is served, so DeleteSubnet sees gateways stored before
	// the index existed, or by a node that did not yet write it.
	if err := backfillSubnetIndex(ctx, natgwKV, natgwIdxKV); err != nil {
		return nil, fmt.Errorf("backfill %s: %w", ec2vpc.KVBucketSubnetNatGateways, err)
	}

	eipKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2eip.KVBucketEIPs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get EIP KV bucket: %w", err)
	}

	subnetKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2vpc.KVBucketSubnets, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get subnet KV bucket: %w", err)
	}

	vpcKV, err := kvstore.GetOrCreateBucket(ctx, js, ec2vpc.KVBucketVPCs, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to get VPC KV bucket: %w", err)
	}

	slog.Info("NatGateway service initialized with JetStream KV", "bucket", KVBucketNatGateways)

	return &NatGatewayServiceImpl{
		natgwKV:        natgwKV,
		deletedNatgwKV: deletedKV,
		natgwIdxKV:     natgwIdxKV,
		eipKV:          eipKV,
		subnetKV:       subnetKV,
		vpcKV:          vpcKV,
		subnetLeader:   leaderReadOf(js, ec2vpc.KVBucketSubnets),
		eipLeader:      leaderReadOf(js, ec2eip.KVBucketEIPs),
		natsConn:       natsConn,
	}, nil
}

// getOrCreateDeletedBucket creates the expiring bucket that records a deletion
// for as long as a client may still ask about it.
func getOrCreateDeletedBucket(ctx context.Context, js jetstream.KeyValueManager) (jetstream.KeyValue, error) {
	// Terraform polls DescribeNatGateways after delete and expects state=deleted.
	return kvstore.GetOrCreateBucketWithOptions(ctx, js, kvstore.BucketOptions{
		Name:        KVBucketDeletedNatGateways,
		Description: "Deleted NAT Gateways (auto-expire after 1 hour)",
		History:     1,
		TTL:         time.Hour,
	})
}

// CreateNatGateway creates a NAT Gateway in a public subnet with an EIP.
func (s *NatGatewayServiceImpl) CreateNatGateway(ctx context.Context, input *ec2.CreateNatGatewayInput, accountID string) (*ec2.CreateNatGatewayOutput, error) {
	if s.publicRefusal != nil {
		return nil, s.publicRefusal
	}
	if input.SubnetId == nil || *input.SubnetId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if input.AllocationId == nil || *input.AllocationId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	subnetID := *input.SubnetId
	allocID := *input.AllocationId

	// Both checks read the stream leader: a replica can lack a record that the
	// caller created a moment ago, or still hold one that the caller released.
	subnetData, _, err := s.subnetLeader(ctx, kvstore.AccountKey(accountID, subnetID))
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
			return nil, errors.New(awserrors.ErrorInvalidSubnetIDNotFound)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	var subnetRecord ec2vpc.SubnetRecord
	if err := json.Unmarshal(subnetData, &subnetRecord); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Validate EIP exists and is not already associated
	eipData, eipRevision, err := s.eipLeader(ctx, kvstore.AccountKey(accountID, allocID))
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
			return nil, awserrors.IDNotFound(awserrors.ErrorInvalidElasticIpIDNotFound, "elasticIp", allocID)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	var eipRecord ec2eip.EIPRecord
	if err := json.Unmarshal(eipData, &eipRecord); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if eipRecord.AssociationId != "" {
		return nil, errors.New(awserrors.ErrorResourceAlreadyAssociated)
	}

	natgwID := awsidentifiers.GenerateResourceID("nat")
	record := NatGatewayRecord{
		NatGatewayId:  natgwID,
		VpcId:         subnetRecord.VpcId,
		SubnetId:      subnetID,
		AllocationId:  allocID,
		PublicIp:      eipRecord.PublicIp,
		AssociationId: awsidentifiers.GenerateResourceID("eipassoc"),
		State:         "available",
		AccountID:     accountID,
		Tags:          awstags.Extract(input.TagSpecifications, ec2.ResourceTypeNatgateway),
		CreatedAt:     time.Now(),
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// Indexed before the record is stored, so no stored gateway is missing from
	// DeleteSubnet's lookup. The key stays if the store fails: a failed write may
	// still have landed, and a key without a record pins nothing.
	idxKey := ec2vpc.SubnetNatGatewayKey(accountID, subnetID, natgwID)
	if _, err := s.natgwIdxKV.Put(ctx, idxKey, []byte(natgwID)); err != nil {
		slog.ErrorContext(ctx, "Failed to index NAT Gateway by subnet", "natGatewayId", natgwID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if _, err := s.natgwKV.Put(ctx, kvstore.AccountKey(accountID, natgwID), data); err != nil {
		slog.ErrorContext(ctx, "Failed to store NAT Gateway", "natGatewayId", natgwID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Mark the EIP associated to this NAT gateway (AWS parity + stops a second
	// NAT GW reusing the same allocation). Linkage is the shared AllocationId;
	// DeleteNatGateway clears it back to allocated. Non-fatal: the NAT GW is
	// already stored, so a failed mark only weakens the reuse guard until then.
	eipRecord.AssociationId = record.AssociationId
	eipRecord.NatGatewayId = natgwID
	eipRecord.VpcId = subnetRecord.VpcId
	eipRecord.State = "associated"
	if marked, err := json.Marshal(eipRecord); err == nil {
		if _, err := s.eipKV.Update(ctx, kvstore.AccountKey(accountID, allocID), marked, eipRevision); err != nil {
			slog.WarnContext(ctx, "CreateNatGateway: failed to mark EIP associated", "natGatewayId", natgwID, "allocationId", allocID, "err", err)
		}
	}

	slog.InfoContext(ctx, "CreateNatGateway completed", "natGatewayId", natgwID, "subnetId", subnetID,
		"allocationId", allocID, "publicIp", eipRecord.PublicIp, "vpcId", subnetRecord.VpcId, "accountID", accountID)

	return &ec2.CreateNatGatewayOutput{
		NatGateway: recordToEC2(&record),
	}, nil
}

// DeleteNatGateway deletes a NAT Gateway and removes OVN SNAT rules.
func (s *NatGatewayServiceImpl) DeleteNatGateway(ctx context.Context, input *ec2.DeleteNatGatewayInput, accountID string) (*ec2.DeleteNatGatewayOutput, error) {
	if input.NatGatewayId == nil || *input.NatGatewayId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	natgwID := *input.NatGatewayId
	key := kvstore.AccountKey(accountID, natgwID)

	entry, err := s.natgwKV.Get(ctx, key)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return s.deleteAlreadyDeletedNatGateway(ctx, key, natgwID)
		}
		slog.ErrorContext(ctx, "Failed to read NAT Gateway", "natGatewayId", natgwID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var record NatGatewayRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// AWS-faithful: a NAT gateway deletes even while routes still forward to it
	// (the route blackholes), so there is no route-reference dependency guard.
	// Tear down the SNAT for each subnet routed through it so egress stops.
	s.publishDeleteEventsForNatGateway(ctx, &record, accountID)

	// Move to deleted bucket (auto-expires via TTL) so DescribeNatGateways can
	// return state=deleted while Terraform polls after deletion.
	record.State = "deleted"
	deleted, err := json.Marshal(record)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if _, err := s.deletedNatgwKV.Put(ctx, key, deleted); err != nil {
		slog.ErrorContext(ctx, "Failed to write deleted NAT Gateway", "natGatewayId", natgwID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Remove from active bucket
	if err := s.natgwKV.Delete(ctx, key); err != nil {
		slog.ErrorContext(ctx, "Failed to delete NAT Gateway from active bucket", "natGatewayId", natgwID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// Only after the record is gone, so the subnet stays pinned until then.
	s.removeSubnetIndex(ctx, ec2vpc.SubnetNatGatewayKey(accountID, record.SubnetId, natgwID), natgwID)

	// Disassociate the EIP, keeping the allocation (AWS parity).
	s.disassociateEIP(ctx, &record, accountID)

	slog.InfoContext(ctx, "DeleteNatGateway completed", "natGatewayId", natgwID, "accountID", accountID)

	return &ec2.DeleteNatGatewayOutput{
		NatGatewayId: aws.String(natgwID),
	}, nil
}

// removeSubnetIndex drops a deleted gateway's subnet index key. Best-effort: a
// key whose gateway record is gone no longer pins the subnet.
func (s *NatGatewayServiceImpl) removeSubnetIndex(ctx context.Context, idxKey, natgwID string) {
	if err := s.natgwIdxKV.Delete(ctx, idxKey); err != nil {
		slog.WarnContext(ctx, "Failed to remove NAT Gateway subnet index", "natGatewayId", natgwID, "err", err)
	}
}

// backfillSubnetIndex indexes every stored gateway by subnet. Its cost grows
// with the bucket, so it runs at service start and never inside a request.
func backfillSubnetIndex(ctx context.Context, natgwKV, idxKV jetstream.KeyValue) error {
	keys, err := natgwKV.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil
		}
		return fmt.Errorf("list NAT gateways: %w", err)
	}
	indexed := 0
	for _, key := range keys {
		accountID, natgwID, ok := strings.Cut(key, ".")
		if !ok {
			continue
		}
		entry, err := natgwKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return fmt.Errorf("read NAT gateway %s: %w", key, err)
		}
		var record NatGatewayRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil || record.SubnetId == "" {
			slog.ErrorContext(ctx, "NAT gateway subnet index backfill: record has no subnet, not indexed", "key", key, "err", err)
			continue
		}
		idxKey := ec2vpc.SubnetNatGatewayKey(accountID, record.SubnetId, natgwID)
		if _, err := idxKV.Create(ctx, idxKey, []byte(natgwID)); err != nil {
			if errors.Is(err, jetstream.ErrKeyExists) {
				continue
			}
			return fmt.Errorf("index NAT gateway %s: %w", key, err)
		}
		indexed++
	}
	if indexed > 0 {
		slog.InfoContext(ctx, "NAT gateway subnet index backfilled", "indexed", indexed)
	}
	return nil
}

// deleteAlreadyDeletedNatGateway answers a repeat delete the way AWS does: a
// gateway still listed as deleted returns its ID with no side effects, and an
// ID that was never seen (or has expired) is NatGatewayNotFound.
func (s *NatGatewayServiceImpl) deleteAlreadyDeletedNatGateway(ctx context.Context, key, natgwID string) (*ec2.DeleteNatGatewayOutput, error) {
	if _, err := s.deletedNatgwKV.Get(ctx, key); err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, errors.New(awserrors.ErrorNatGatewayNotFound)
		}
		slog.ErrorContext(ctx, "Failed to read deleted NAT Gateway", "natGatewayId", natgwID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	return &ec2.DeleteNatGatewayOutput{NatGatewayId: aws.String(natgwID)}, nil
}

// kvBucketRouteTables is the route-table KV bucket. Duplicated as a literal
// (not imported from the routetable package) because routetable imports this
// package for KVBucketNatGateways — importing it back would be a cycle.
const kvBucketRouteTables = "spinifex-vpc-route-tables"

// publishDeleteEventsForNatGateway tears down the SNAT for every private subnet
// routed through this NAT gateway, by scanning route tables for routes that
// target it and publishing vpc.delete-nat-gateway per associated subnet. Called
// on delete so egress stops even though the route entry survives (blackhole).
// Best-effort: a scan error only delays SNAT teardown until the route is deleted.
func (s *NatGatewayServiceImpl) publishDeleteEventsForNatGateway(ctx context.Context, record *NatGatewayRecord, accountID string) {
	if s.natsConn == nil {
		return
	}
	js, err := jetstream.New(s.natsConn)
	if err != nil {
		slog.WarnContext(ctx, "DeleteNatGateway: JetStream setup failed, SNAT teardown deferred to route delete", "natGatewayId", record.NatGatewayId, "err", err)
		return
	}
	rtbKV, err := kvstore.GetOrCreateBucket(ctx, js, kvBucketRouteTables, 10)
	if err != nil {
		slog.WarnContext(ctx, "DeleteNatGateway: route-table scan failed, SNAT teardown deferred to route delete", "natGatewayId", record.NatGatewayId, "err", err)
		return
	}
	keys, err := rtbKV.Keys(ctx)
	if err != nil {
		return
	}
	prefix := accountID + "."
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := rtbKV.Get(ctx, key)
		if err != nil {
			continue
		}
		var rtbData struct {
			VpcId  string `json:"vpc_id"`
			Routes []struct {
				NatGatewayId string `json:"nat_gateway_id"`
			} `json:"routes"`
			Associations []struct {
				SubnetId string `json:"subnet_id"`
			} `json:"associations"`
		}
		if err := json.Unmarshal(entry.Value(), &rtbData); err != nil {
			continue
		}
		if rtbData.VpcId != record.VpcId {
			continue
		}
		hasNatRoute := false
		for _, r := range rtbData.Routes {
			if r.NatGatewayId == record.NatGatewayId {
				hasNatRoute = true
				break
			}
		}
		if !hasNatRoute {
			continue
		}
		for _, assoc := range rtbData.Associations {
			if assoc.SubnetId == "" {
				continue
			}
			subnetEntry, err := s.subnetKV.Get(ctx, kvstore.AccountKey(accountID, assoc.SubnetId))
			if err != nil {
				continue
			}
			var subnet ec2vpc.SubnetRecord
			if err := json.Unmarshal(subnetEntry.Value(), &subnet); err != nil {
				continue
			}
			s.PublishDeleteEvent(record.VpcId, record.NatGatewayId, record.PublicIp, subnet.CidrBlock)
		}
	}
}

// disassociateEIP clears the EIP's association to this NAT gateway, keeping the
// allocation (AWS parity). Idempotent and non-fatal: the NAT gateway is already
// gone, so a stale association only delays the EIP's reuse.
func (s *NatGatewayServiceImpl) disassociateEIP(ctx context.Context, record *NatGatewayRecord, accountID string) {
	if record.AllocationId == "" {
		return
	}
	key := kvstore.AccountKey(accountID, record.AllocationId)
	entry, err := s.eipKV.Get(ctx, key)
	if err != nil {
		if !errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "DeleteNatGateway: EIP read failed during disassociate", "allocationId", record.AllocationId, "err", err)
		}
		return
	}
	var eip ec2eip.EIPRecord
	if err := json.Unmarshal(entry.Value(), &eip); err != nil {
		return
	}
	if eip.AssociationId == "" && eip.State == "allocated" {
		return
	}
	eip.AssociationId = ""
	eip.ENIId = ""
	eip.InstanceId = ""
	eip.PrivateIp = ""
	eip.MacAddress = ""
	eip.VpcId = ""
	eip.NatGatewayId = ""
	eip.State = "allocated"
	data, err := json.Marshal(eip)
	if err != nil {
		return
	}
	if _, err := s.eipKV.Update(ctx, key, data, entry.Revision()); err != nil {
		slog.WarnContext(ctx, "DeleteNatGateway: failed to disassociate EIP", "allocationId", record.AllocationId, "err", err)
	}
}

var describeNatGatewaysValidFilters = map[string]bool{
	"nat-gateway-id": true,
	"subnet-id":      true,
	"vpc-id":         true,
	"state":          true,
}

// DescribeNatGateways lists NAT Gateways, optionally filtered.
func (s *NatGatewayServiceImpl) DescribeNatGateways(ctx context.Context, input *ec2.DescribeNatGatewaysInput, accountID string) (*ec2.DescribeNatGatewaysOutput, error) {
	// The gateway refuses an out-of-range MaxResults with this action's own text.
	pageReq, err := paging.EC2{}.Parse("DescribeNatGateways", nil, input.NextToken, 0)
	if err != nil {
		return nil, err
	}
	pageReq.Limit = int(aws.Int64Value(input.MaxResults))

	parsedFilters, err := awsfilters.ParseFilters(input.Filter, describeNatGatewaysValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeNatGateways: invalid filter", "err", err)
		// AWS answers InvalidParameter here, where other EC2 describes answer
		// InvalidParameterValue with the same text.
		_, msg, _ := awserrors.ResolveErrorDetail(err)
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "%s", msg)
	}

	natgwIDs := awsidentifiers.Set(input.NatGatewayIds)

	prefix := accountID + "."
	keys, err := s.natgwKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var natGateways []*ec2.NatGateway
	foundIDs := make(map[string]bool)

	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}

		entry, err := s.natgwKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			slog.ErrorContext(ctx, "Failed to read NAT Gateway", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record NatGatewayRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.ErrorContext(ctx, "Corrupt NAT Gateway record", "key", key, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		if len(natgwIDs) > 0 && !natgwIDs[record.NatGatewayId] {
			continue
		}
		if !natgwMatchesFilters(&record, parsedFilters) {
			continue
		}

		natGateways = append(natGateways, recordToEC2(&record))
		foundIDs[record.NatGatewayId] = true
	}

	// Check the deleted bucket for any requested IDs not found in the active bucket.
	for id := range natgwIDs {
		if foundIDs[id] {
			continue
		}
		key := kvstore.AccountKey(accountID, id)
		entry, err := s.deletedNatgwKV.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return nil, errors.New(awserrors.ErrorNatGatewayNotFound)
			}
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		var record NatGatewayRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		natGateways = append(natGateways, recordToEC2(&record))
	}

	natGateways, nextToken := paging.EC2Page(natGateways, func(g *ec2.NatGateway) string { return *g.NatGatewayId }, pageReq)

	return &ec2.DescribeNatGatewaysOutput{
		NatGateways: natGateways,
		NextToken:   nextToken,
	}, nil
}

// natgwMatchesFilters checks whether a NAT Gateway record matches all parsed awsfilters.
func natgwMatchesFilters(record *NatGatewayRecord, filters map[string][]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			continue
		}
		switch name {
		case "nat-gateway-id":
			if !awsfilters.MatchesAny(values, record.NatGatewayId) {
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
		case "state":
			if !awsfilters.MatchesAny(values, record.State) {
				return false
			}
		default:
			return false
		}
	}
	return awsfilters.MatchesTags(filters, record.Tags)
}

// PublishDeleteEvent publishes a vpc.delete-nat-gateway event for vpcd to remove the SNAT rule.
func (s *NatGatewayServiceImpl) PublishDeleteEvent(vpcId, natGatewayId, publicIp, subnetCidr string) {
	projection.New(s.natsConn).RemoveNATGateway(networkv1.NATGatewayEvent{
		VpcId:        vpcId,
		NatGatewayId: natGatewayId,
		PublicIp:     publicIp,
		SubnetCidr:   subnetCidr,
	})
}

func recordToEC2(record *NatGatewayRecord) *ec2.NatGateway {
	ngw := &ec2.NatGateway{
		NatGatewayId:     aws.String(record.NatGatewayId),
		VpcId:            aws.String(record.VpcId),
		SubnetId:         aws.String(record.SubnetId),
		State:            aws.String(record.State),
		ConnectivityType: aws.String("public"),
		CreateTime:       aws.Time(record.CreatedAt),
	}

	if record.PublicIp != "" {
		ngw.NatGatewayAddresses = []*ec2.NatGatewayAddress{
			{
				AllocationId: aws.String(record.AllocationId),
				PublicIp:     aws.String(record.PublicIp),
				IsPrimary:    aws.Bool(true),
				Status:       aws.String(ec2.NatGatewayAddressStatusSucceeded),
			},
		}
		if record.AssociationId != "" {
			ngw.NatGatewayAddresses[0].AssociationId = aws.String(record.AssociationId)
		}
	}

	ngw.Tags = awstags.MapToEC2(record.Tags)

	return ngw
}

// ApplyRecordTags mirrors CreateTags into the owning NAT gateway KV record so
// tag-filtered describes observe tags added after create. Resource ids this
// service does not own are skipped; absent records are a no-op.
func (s *NatGatewayServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return tagmirror.MirrorKVRecordTags(context.Background(), s.natgwKV, accountID, "nat-", input.Resources,
		func(r *NatGatewayRecord) *map[string]string { return &r.Tags },
		tagmirror.MergeTagsMut(input))
}

// RemoveRecordTags mirrors DeleteTags into the owning NAT gateway KV record
// with AWS-faithful delete semantics.
func (s *NatGatewayServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return tagmirror.MirrorKVRecordTags(context.Background(), s.natgwKV, accountID, "nat-", input.Resources,
		func(r *NatGatewayRecord) *map[string]string { return &r.Tags },
		tagmirror.RemoveTagsMut(input))
}
