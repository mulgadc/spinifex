package vpcendpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	svc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
)

// TypeGatewayLoadBalancer is the endpoint type of a gateway load balancer service.
const TypeGatewayLoadBalancer = ec2.VpcEndpointTypeGatewayLoadBalancer

// stateShownDeleting is shown for an endpoint whose removal is in progress.
const stateShownDeleting = "deleting"

// tokenTTL is how long a ClientToken resolves to the endpoint it created.
const tokenTTL = 24 * time.Hour

// GatewayServices is the endpoint service capability a gateway load balancer
// endpoint needs.
type GatewayServices interface {
	ServiceForEndpoint(ctx context.Context, consumer, principal, name string) (*svc.ServiceRecord, error)
	Connect(ctx context.Context, c *svc.ConnectionRecord) (*svc.ConnectionRecord, error)
	Connection(ctx context.Context, serviceID, endpointID string) (*svc.ConnectionRecord, error)
	VisibleServices(ctx context.Context, accountID, principal string, names []string) ([]*ec2.ServiceDetail, error)
	LoadBalancerConnections(ctx context.Context, lbArn string) ([]*svc.ConnectionRecord, error)
	MarkConnectionAvailable(ctx context.Context, serviceID, endpointID string) error
	Disconnect(ctx context.Context, serviceID, endpointID string) error
}

// EndpointInterfaces places and creates the interface of an endpoint.
type EndpointInterfaces interface {
	// SubnetPlacement returns the VPC and zone of accountID's subnet, or "" when absent.
	SubnetPlacement(ctx context.Context, accountID, subnetID string) (vpcID, zone string, err error)
	// CreateEndpointInterface creates the interface eniID once; a repeat returns it.
	CreateEndpointInterface(ctx context.Context, accountID, subnetID, eniID, endpointID, attachmentID string) error
	// EndpointInterface returns the interface and its subnet's CIDR, or nil when absent.
	EndpointInterface(ctx context.Context, accountID, eniID string) (*ec2vpc.EndpointInterfaceInfo, error)
	// DeleteEndpointInterface deletes the interface while it carries attachmentID.
	DeleteEndpointInterface(ctx context.Context, accountID, eniID, attachmentID string) error
}

// EndpointRoutes reports whether a route names an endpoint.
type EndpointRoutes interface {
	EndpointRouted(ctx context.Context, accountID, vpcID, endpointID string) (bool, error)
}

// SetGatewayLoadBalancerEndpoints installs what gateway load balancer
// endpoints need. Without it the type is not offered.
func (s *ServiceImpl) SetGatewayLoadBalancerEndpoints(admit Admission, services GatewayServices, enis EndpointInterfaces, routes EndpointRoutes) {
	s.gwlbAdmit, s.gwlbServices, s.gwlbENIs, s.gwlbRoutes = admit, services, enis, routes
}

// isGWLB reports a gateway load balancer endpoint record.
func (r *EndpointRecord) isGWLB() bool { return r.Type == TypeGatewayLoadBalancer }

// AttachmentID is the attachment an endpoint's interface carries for a
// connection; the node binds only an interface whose attachment matches.
func AttachmentID(connectionID string) string {
	sum := sha256.Sum256([]byte(connectionID))
	return "ela-attach-" + hex.EncodeToString(sum[:])[:17]
}

// tokenRecord pins the endpoint a ClientToken created.
type tokenRecord struct {
	VpceID    string    `json:"vpce_id"`
	CreatedAt time.Time `json:"created_at"`
}

func tokenKey(accountID, token string) string {
	sum := sha256.Sum256([]byte(token))
	return "token." + accountID + "." + hex.EncodeToString(sum[:16])
}

// isGWLBRequest reports a create that names a gateway load balancer service.
func isGWLBRequest(in *ec2.CreateVpcEndpointInput) bool {
	return aws.StringValue(in.VpcEndpointType) == TypeGatewayLoadBalancer ||
		strings.HasPrefix(aws.StringValue(in.ServiceName), "com.amazonaws.vpce.")
}

// gwlbFieldErrors refuses what a gateway load balancer endpoint cannot have,
// in AWS's order.
func gwlbFieldErrors(in *ec2.CreateVpcEndpointInput) error {
	switch {
	case len(in.SubnetIds) > 1:
		return awserrors.Errorf(awserrors.ErrorInvalidParameter, "Only one subnet can be specified for GatewayLoadBalancer type VPC Endpoint.")
	case len(in.SecurityGroupIds) > 0:
		return awserrors.Errorf(awserrors.ErrorInvalidParameter, "Security Group IDs are only supported for Interface type VPC Endpoint.")
	case aws.BoolValue(in.PrivateDnsEnabled):
		return awserrors.Errorf(awserrors.ErrorInvalidParameter, "Private DNS is only supported for Interface type VPC Endpoint.")
	case in.PolicyDocument != nil:
		return awserrors.Errorf(awserrors.ErrorInvalidParameter, "Endpoint Policy is only supported for Interface and Gateway VPC Endpoint types.")
	case len(in.RouteTableIds) > 0:
		return awserrors.Errorf(awserrors.ErrorInvalidParameter, "Route Table IDs are only supported for Gateway type VPC Endpoint.")
	case len(in.SubnetConfigurations) > 0:
		return awserrors.Errorf(awserrors.ErrorInvalidParameter, "SubnetConfigurations are only supported for Interface type VPC Endpoint.")
	}
	return checkIPAddressType("IpAddressType", aws.StringValue(in.IpAddressType))
}

// createGWLB creates a gateway load balancer endpoint: the record, its
// interface and its connection, each written once so a retry or a redelivery
// of the same ClientToken returns the same endpoint.
func (s *ServiceImpl) createGWLB(ctx context.Context, in *ec2.CreateVpcEndpointInput, accountID string) (*ec2.CreateVpcEndpointOutput, error) {
	const op = "CreateVpcEndpoint"
	name := aws.StringValue(in.ServiceName)
	if s.gwlbAdmit == nil {
		return nil, unknownService(name)
	}
	done, ok, err := s.gwlbAdmit(ctx)
	defer done()
	if err != nil {
		return nil, internalError(ctx, op, err)
	}
	if !ok {
		return nil, unknownService(name)
	}
	vpcID := aws.StringValue(in.VpcId)
	vpc, err := s.vpcRecord(ctx, accountID, vpcID)
	if err != nil {
		return nil, internalError(ctx, op, err)
	}
	if vpc == nil {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidVpcIdNotFound, "The Vpc Id %s does not exist", vpcID)
	}
	service, err := s.gwlbServices.ServiceForEndpoint(ctx, accountID, Caller(ctx), name)
	if err != nil {
		return nil, internalError(ctx, op, err)
	}
	if service == nil {
		return nil, unknownService(name)
	}
	if typ := aws.StringValue(in.VpcEndpointType); typ != TypeGatewayLoadBalancer {
		if typ == "" {
			typ = TypeGateway
		}
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter,
			"Endpoint type (%s) does not match available service types ([GatewayLoadBalancer]).", typ)
	}
	if err := gwlbFieldErrors(in); err != nil {
		return nil, err
	}
	var subnet, zone string
	if len(in.SubnetIds) == 1 {
		subnet = aws.StringValue(in.SubnetIds[0])
		subnetVpc, z, err := s.gwlbENIs.SubnetPlacement(ctx, accountID, subnet)
		if err != nil {
			return nil, internalError(ctx, op, err)
		}
		if subnetVpc == "" {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidSubnetIDNotFound, "The subnet ID '%s' does not exist", subnet)
		}
		if subnetVpc != vpcID {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "%s is not in %s", subnet, vpcID)
		}
		if arn, _ := svc.LoadBalancerFor(service, z); arn == "" {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter,
				"The VPC endpoint service %s does not support the availability zone of the subnet: %s.", name, subnet)
		}
		zone = z
	}

	id, rec, err := s.pinEndpoint(ctx, accountID, aws.StringValue(in.ClientToken))
	if err != nil {
		return nil, internalError(ctx, op, err)
	}
	if rec == nil {
		if over, err := s.overLimit(ctx, accountID); err != nil {
			return nil, internalError(ctx, op, err)
		} else if over {
			return nil, awserrors.Errorf(awserrors.ErrorVpcEndpointLimitExceeded, "The maximum number of VPC endpoints has been reached.")
		}
		rec = &EndpointRecord{
			ID: id, AccountID: accountID, VpcID: vpcID, ServiceName: name, Type: TypeGatewayLoadBalancer,
			RouteTableIds: []string{}, State: StateAvailable, Generation: 1,
			Tags:      awstags.Extract(in.TagSpecifications, ec2.ResourceTypeVpcEndpoint),
			CreatedAt: s.now().UTC(),
			ServiceID: service.ServiceID, ServiceOwner: service.AccountID, PrincipalARN: Caller(ctx),
			ConnectionID: awsidentifiers.GenerateResourceID("vpce-con"),
			SubnetID:     subnet, AvailabilityZone: zone,
		}
		if subnet != "" {
			rec.NetworkInterfaceID = awsidentifiers.GenerateResourceID("eni")
		}
		if _, err := writeJSON(ctx, s.kv, recordKey(accountID, id), rec, 0); err != nil {
			if !errors.Is(err, errConflict) {
				return nil, internalError(ctx, op, err)
			}
			// A concurrent request of the same token wrote it first.
			if rec, _, err = s.load(ctx, accountID, id); err != nil || rec == nil {
				return nil, internalError(ctx, op, errors.Join(err, errConflict))
			}
		}
	}
	if rec.VpcID != vpcID || rec.ServiceName != name || rec.SubnetID != subnet {
		return nil, awserrors.Errorf(awserrors.ErrorIdempotentParameterMismatch,
			"The client token you have provided is associated with a resource that is already deleted or has different parameters.")
	}
	var conn *svc.ConnectionRecord
	if rec.State == StateDeleting {
		// A replay must not rebuild what the delete is taking down.
		if conn, err = s.gwlbServices.Connection(ctx, rec.ServiceID, rec.ID); err != nil {
			return nil, internalError(ctx, op, err)
		}
	} else if conn, err = s.finishGWLB(ctx, rec, service); err != nil {
		return nil, internalError(ctx, op, err)
	}
	s.projectTags(ctx, accountID, rec.ID, rec.Tags)
	out := gwlbRecordToEC2(rec, conn)
	if len(rec.Tags) == 0 {
		out.Tags = nil
	}
	return &ec2.CreateVpcEndpointOutput{VpcEndpoint: out, ClientToken: in.ClientToken}, nil
}

// pinEndpoint returns the endpoint ID a ClientToken names, pinning a new one
// on first use, and the record if a create of it was written.
func (s *ServiceImpl) pinEndpoint(ctx context.Context, accountID, token string) (string, *EndpointRecord, error) {
	id := awsidentifiers.GenerateResourceID64("vpce")
	if token == "" {
		return id, nil, nil
	}
	key := tokenKey(accountID, token)
	_, err := writeJSON(ctx, s.kv, key, tokenRecord{VpceID: id, CreatedAt: s.now().UTC()}, 0)
	if err == nil {
		return id, nil, nil
	}
	if !errors.Is(err, errConflict) {
		return "", nil, err
	}
	pinned, _, err := getJSON[tokenRecord](ctx, s.kv, key)
	if err != nil || pinned == nil {
		return "", nil, errors.Join(err, fmt.Errorf("token %s: %w", key, errConflict))
	}
	rec, _, err := s.load(ctx, accountID, pinned.VpceID)
	if err != nil {
		return "", nil, err
	}
	return pinned.VpceID, rec, nil
}

// finishGWLB writes what follows the record: the interface, then the
// connection. Each write is once only, so it is safe to repeat.
func (s *ServiceImpl) finishGWLB(ctx context.Context, rec *EndpointRecord, service *svc.ServiceRecord) (*svc.ConnectionRecord, error) {
	if rec.NetworkInterfaceID != "" {
		if err := s.gwlbENIs.CreateEndpointInterface(ctx, rec.AccountID, rec.SubnetID, rec.NetworkInterfaceID, rec.ID, AttachmentID(rec.ConnectionID)); err != nil {
			return nil, fmt.Errorf("create interface %s: %w", rec.NetworkInterfaceID, err)
		}
	}
	state := svc.ConnectionPending
	if service.AcceptanceRequired {
		state = svc.ConnectionPendingAcceptance
	}
	c := &svc.ConnectionRecord{
		ConnectionID: rec.ConnectionID, ServiceID: rec.ServiceID, EndpointID: rec.ID, EndpointOwner: rec.AccountID,
		State: state, CreatedAt: rec.CreatedAt,
		NetworkInterfaceID: rec.NetworkInterfaceID, SubnetID: rec.SubnetID, AvailabilityZone: rec.AvailabilityZone,
	}
	if rec.AvailabilityZone != "" {
		arn, subnet := svc.LoadBalancerFor(service, rec.AvailabilityZone)
		c.GatewayLoadBalancerArns, c.LoadBalancerSubnet = []string{arn}, subnet
	}
	return s.gwlbServices.Connect(ctx, c)
}

// gwlbState is the state AWS shows: the connection's, or deleting.
func gwlbState(rec *EndpointRecord, conn *svc.ConnectionRecord) string {
	switch {
	case rec.State == StateDeleting:
		return stateShownDeleting
	case conn == nil:
		return svc.ConnectionPending
	}
	return conn.State
}

// gwlbRecordToEC2 renders a gateway load balancer endpoint as AWS does.
func gwlbRecordToEC2(rec *EndpointRecord, conn *svc.ConnectionRecord) *ec2.VpcEndpoint {
	subnets, enis := []*string{}, []*string{}
	if rec.SubnetID != "" {
		subnets = append(subnets, aws.String(rec.SubnetID))
	}
	if rec.NetworkInterfaceID != "" {
		enis = append(enis, aws.String(rec.NetworkInterfaceID))
	}
	return &ec2.VpcEndpoint{
		CreationTimestamp:   aws.Time(rec.CreatedAt),
		DnsEntries:          []*ec2.DnsEntry{},
		Groups:              []*ec2.SecurityGroupIdentifier{},
		IpAddressType:       aws.String(ec2.IpAddressTypeIpv4),
		NetworkInterfaceIds: enis,
		OwnerId:             aws.String(rec.AccountID),
		PrivateDnsEnabled:   aws.Bool(false),
		RequesterManaged:    aws.Bool(false),
		RouteTableIds:       []*string{},
		ServiceName:         aws.String(rec.ServiceName),
		State:               aws.String(gwlbState(rec, conn)),
		SubnetIds:           subnets,
		Tags:                tagsToEC2(rec.Tags),
		VpcEndpointId:       aws.String(rec.ID),
		VpcEndpointType:     aws.String(TypeGatewayLoadBalancer),
		VpcId:               aws.String(rec.VpcID),
	}
}

// gwlbConnection reads rec's connection; a read failure is the caller's.
func (s *ServiceImpl) gwlbConnection(ctx context.Context, rec *EndpointRecord) (*svc.ConnectionRecord, error) {
	if s.gwlbServices == nil {
		return nil, nil
	}
	return s.gwlbServices.Connection(ctx, rec.ServiceID, rec.ID)
}

// errRouted reports an endpoint that a route still names.
var errRouted = errors.New("vpcendpoint: endpoint routed")

// deleteOne deletes one endpoint of either type, and reports whether it exists.
func (s *ServiceImpl) deleteOne(ctx context.Context, accountID, id string) (bool, error) {
	rec, _, err := s.load(ctx, accountID, id)
	if err != nil {
		return false, err
	}
	if rec == nil || !rec.isGWLB() {
		return s.remove(ctx, accountID, id)
	}
	return s.removeGWLB(ctx, accountID, id)
}

// removeGWLB records the delete of a gateway load balancer endpoint. The
// reaper removes its interface and connection once its port is gone.
func (s *ServiceImpl) removeGWLB(ctx context.Context, accountID, id string) (bool, error) {
	for range moveAttempts {
		rec, rev, err := s.load(ctx, accountID, id)
		if err != nil || rec == nil {
			return false, err
		}
		if rec.State == StateDeleting {
			return true, nil
		}
		if s.gwlbRoutes != nil {
			routed, err := s.gwlbRoutes.EndpointRouted(ctx, rec.AccountID, rec.VpcID, rec.ID)
			if err != nil {
				return true, err
			}
			if routed {
				return true, errRouted
			}
		}
		rec.State = StateDeleting
		rec.DeletingAt = s.now().UTC()
		_, err = writeJSON(ctx, s.kv, recordKey(accountID, id), rec, rev)
		if errors.Is(err, errConflict) {
			continue
		}
		if err == nil {
			slog.InfoContext(ctx, "VPC endpoint delete recorded", "vpcEndpointId", id)
		}
		return true, err
	}
	return true, fmt.Errorf("delete %s: %w", id, errConflict)
}

// modifyGWLB accepts a modify that changes nothing: a gateway load balancer
// endpoint has no tables, policy, groups or DNS to change.
func modifyGWLB(in *ec2.ModifyVpcEndpointInput) (*ec2.ModifyVpcEndpointOutput, error) {
	switch {
	case len(in.AddSubnetIds) > 0 || len(in.RemoveSubnetIds) > 0:
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Subnets cannot be changed for GatewayLoadBalancer type VPC Endpoint.")
	case len(in.AddSecurityGroupIds) > 0 || len(in.RemoveSecurityGroupIds) > 0:
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Security Group IDs are only supported for Interface type VPC Endpoint.")
	case aws.BoolValue(in.PrivateDnsEnabled):
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Private DNS is only supported for Interface type VPC Endpoint.")
	case in.PolicyDocument != nil || aws.BoolValue(in.ResetPolicy):
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Endpoint Policy is only supported for Interface and Gateway VPC Endpoint types.")
	case len(in.AddRouteTableIds) > 0 || len(in.RemoveRouteTableIds) > 0:
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Route Table IDs are only supported for Gateway type VPC Endpoint.")
	}
	return &ec2.ModifyVpcEndpointOutput{Return: aws.Bool(true)}, nil
}

// RouteTarget is what a route reads of an endpoint it names.
type RouteTarget struct {
	GatewayLoadBalancer bool
	VpcID               string
	NetworkInterfaceID  string
	// State is the state AWS shows for the endpoint.
	State string
}

// RouteTarget returns accountID's endpoint id as a route target, or nil when
// it does not exist.
func (s *ServiceImpl) RouteTarget(ctx context.Context, accountID, id string) (*RouteTarget, error) {
	rec, _, err := s.load(ctx, accountID, id)
	if err != nil || rec == nil {
		return nil, err
	}
	if !rec.isGWLB() {
		return &RouteTarget{VpcID: rec.VpcID, State: rec.State}, nil
	}
	conn, err := s.gwlbConnection(ctx, rec)
	if err != nil {
		return nil, err
	}
	return &RouteTarget{GatewayLoadBalancer: true, VpcID: rec.VpcID, NetworkInterfaceID: rec.NetworkInterfaceID, State: gwlbState(rec, conn)}, nil
}
