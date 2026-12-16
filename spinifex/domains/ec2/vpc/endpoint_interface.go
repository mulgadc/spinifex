package vpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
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
	_, err := s.createNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{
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
