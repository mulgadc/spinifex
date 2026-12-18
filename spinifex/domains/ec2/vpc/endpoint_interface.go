package vpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// endpointInstanceOwner is the owner AWS shows on a gateway load balancer
// endpoint's attachment.
const endpointInstanceOwner = "amazon-aws"

// SubnetPlacement returns the VPC and zone of accountID's subnet, or "" when absent.
func (s *VPCServiceImpl) SubnetPlacement(ctx context.Context, accountID, subnetID string) (string, string, error) {
	entry, err := s.subnetKV.Get(ctx, kvstore.AccountKey(accountID, subnetID))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read subnet %s: %w", subnetID, err)
	}
	var rec SubnetRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return "", "", fmt.Errorf("decode subnet %s: %w", subnetID, err)
	}
	return rec.VpcId, rec.AvailabilityZone, nil
}

// CreateEndpointInterface creates a gateway load balancer endpoint's interface
// with the ID eniID, once. Its attachment names the connection, and its port
// is the child port that the network reconciler builds.
func (s *VPCServiceImpl) CreateEndpointInterface(ctx context.Context, accountID, subnetID, eniID, endpointID, attachmentID string) error {
	_, err := s.CreateManagedNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetID),
		Description: aws.String("VPC Endpoint Interface " + endpointID),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("network-interface"),
			Tags:         []*ec2.Tag{{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByVPCEndpoint)}},
		}},
	}, accountID, ManagedInterface{
		InterfaceType:           InterfaceTypeGatewayLoadBalancerEndpoint,
		SourceDestCheckDisabled: true,
		ID:                      eniID,
		ChildPort:               true,
		Attachment:              &ManagedAttachment{ID: attachmentID, DeviceIndex: 1, InstanceOwnerID: endpointInstanceOwner},
	})
	return err
}

// EndpointInterfaceInfo is what a gateway load balancer node needs to answer
// as an endpoint interface on its trunk.
type EndpointInterfaceInfo struct {
	MAC          string
	IP           string
	AttachmentID string
	SubnetID     string
	SubnetCIDR   string
	// RouterMAC and RouterIP are the subnet router; RouterIP is empty when
	// the subnet CIDR does not parse.
	RouterMAC string
	RouterIP  string
}

// EndpointInterface returns accountID's interface eniID and its subnet's CIDR,
// or nil when either is absent.
func (s *VPCServiceImpl) EndpointInterface(ctx context.Context, accountID, eniID string) (*EndpointInterfaceInfo, error) {
	var eni ENIRecord
	if ok, err := readRecord(ctx, s.eniKV, kvstore.AccountKey(accountID, eniID), &eni); !ok || err != nil {
		return nil, err
	}
	var subnet SubnetRecord
	if ok, err := readRecord(ctx, s.subnetKV, kvstore.AccountKey(accountID, eni.SubnetId), &subnet); !ok || err != nil {
		return nil, err
	}
	info := &EndpointInterfaceInfo{
		MAC: eni.MacAddress, IP: eni.PrivateIpAddress, AttachmentID: eni.AttachmentId,
		SubnetID: eni.SubnetId, SubnetCIDR: subnet.CidrBlock, RouterMAC: networkids.HashMAC(eni.SubnetId),
	}
	if prefix, err := netip.ParsePrefix(subnet.CidrBlock); err == nil {
		if gw, _, err := topology.SubnetGatewayCIDR(prefix); err == nil {
			info.RouterIP = gw
		}
	}
	return info, nil
}

// readRecord decodes key into v; an absent key is (false, nil).
func readRecord(ctx context.Context, kv jetstream.KeyValue, key string, v any) (bool, error) {
	entry, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", key, err)
	}
	if err := json.Unmarshal(entry.Value(), v); err != nil {
		return false, fmt.Errorf("decode %s: %w", key, err)
	}
	return true, nil
}

// DeleteEndpointInterface deletes an endpoint's interface while it still
// carries attachmentID, so a reused ID is never removed. An absent one is done.
func (s *VPCServiceImpl) DeleteEndpointInterface(ctx context.Context, accountID, eniID, attachmentID string) error {
	_, err := s.DeleteENIIf(ctx, accountID, eniID, func(r *ENIRecord) bool { return r.AttachmentId == attachmentID })
	if err != nil && !awserrors.IsErrorCode(err, awserrors.ErrorInvalidNetworkInterfaceIDNotFound) {
		return err
	}
	return nil
}
