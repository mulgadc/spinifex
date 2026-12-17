package accountlifecycle

import (
	ec2routetableapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/routetable"
	"context"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2eigw "github.com/mulgadc/spinifex/spinifex/domains/ec2/eigw"
	ec2natgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	ec2vpcpeering "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcpeering"
	"github.com/nats-io/nats.go"
)

// EC2ExtraReapers returns the EC2 reapers that hang off the VPC rather than off
// an instance.
//
// Spot requests are not here: the EC2 compute cleanup cancels them before it
// terminates anything, so none can launch a replacement.
func EC2ExtraReapers(nc *nats.Conn) []Reaper {
	return []Reaper{
		&natGatewayReaper{svc: ec2natgw.NewNATSNatGatewayService(nc)},
		&egressOnlyIGWReaper{svc: ec2eigw.NewNATSEgressOnlyIGWService(nc)},
		&vpcPeeringReaper{svc: ec2vpcpeering.NewNATSVpcPeeringService(nc)},
		&vpcEndpointReaper{svc: ec2vpcendpoint.NewNATSVpcEndpointService(nc), routes: natsEndpointRoutes{nc: nc}},
	}
}

// deletedNatGatewayStates are the states a NAT gateway has already released its
// address and its subnet placement in.
var deletedNatGatewayStates = map[string]bool{"deleted": true}

type natGatewayReaper struct {
	svc ec2natgw.NatGatewayService
}

func (r *natGatewayReaper) Kind() string { return "nat-gateway" }
func (r *natGatewayReaper) Stage() Stage { return StageNetwork }

// List keeps a gateway that is merely deleting, because it still holds its EIP
// and its place in the subnet until it is actually gone — and those are the two
// things the reapers after it are waiting on.
func (r *natGatewayReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	out, err := r.svc.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{}, accountID)
	if err != nil {
		return nil, err
	}

	var found []Resource
	for _, gateway := range out.NatGateways {
		if gateway == nil || gateway.NatGatewayId == nil {
			continue
		}
		state := aws.StringValue(gateway.State)
		if deletedNatGatewayStates[state] {
			continue
		}
		found = append(found, Resource{
			Kind:   r.Kind(),
			ID:     aws.StringValue(gateway.NatGatewayId),
			Detail: natGatewayDetail(gateway, state),
		})
	}
	return found, nil
}

// natGatewayDetail names the subnet, because a subnet that will not delete with
// a NAT gateway still in it is the case an operator has to be able to read.
func natGatewayDetail(gateway *ec2.NatGateway, state string) string {
	subnet := aws.StringValue(gateway.SubnetId)
	if subnet == "" {
		return state
	}
	return state + " in " + subnet
}

func (r *natGatewayReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	_, err := r.svc.DeleteNatGateway(ctx, &ec2.DeleteNatGatewayInput{
		NatGatewayId: aws.String(resource.ID),
	}, accountID)
	return ignoreAlreadyGone(err)
}

type egressOnlyIGWReaper struct {
	svc ec2eigw.EgressOnlyIGWService
}

func (r *egressOnlyIGWReaper) Kind() string { return "egress-only-internet-gateway" }
func (r *egressOnlyIGWReaper) Stage() Stage { return StageNetwork }

func (r *egressOnlyIGWReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	out, err := r.svc.DescribeEgressOnlyInternetGateways(ctx, &ec2.DescribeEgressOnlyInternetGatewaysInput{}, accountID)
	if err != nil {
		return nil, err
	}

	var found []Resource
	for _, gateway := range out.EgressOnlyInternetGateways {
		if gateway == nil || gateway.EgressOnlyInternetGatewayId == nil {
			continue
		}
		resource := Resource{Kind: r.Kind(), ID: aws.StringValue(gateway.EgressOnlyInternetGatewayId)}
		for _, attachment := range gateway.Attachments {
			if attachment != nil && aws.StringValue(attachment.VpcId) != "" {
				resource.Detail = aws.StringValue(attachment.VpcId)
				break
			}
		}
		found = append(found, resource)
	}
	return found, nil
}

func (r *egressOnlyIGWReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	_, err := r.svc.DeleteEgressOnlyInternetGateway(ctx, &ec2.DeleteEgressOnlyInternetGatewayInput{
		EgressOnlyInternetGatewayId: aws.String(resource.ID),
	}, accountID)
	return ignoreAlreadyGone(err)
}

// endedPeeringStates are the states a connection has already left the live
// lifecycle in. A deleted one may still await the reconciler; that is not ours.
var endedPeeringStates = map[string]bool{
	ec2vpcpeering.StateDeleted: true, ec2vpcpeering.StateRejected: true, ec2vpcpeering.StateFailed: true, ec2vpcpeering.StateExpired: true,
}

type vpcPeeringReaper struct {
	svc ec2vpcpeering.VpcPeeringService
}

func (r *vpcPeeringReaper) Kind() string { return "vpc-peering-connection" }
func (r *vpcPeeringReaper) Stage() Stage { return StageNetwork }

// List names every live connection the account requested or accepted. Detail
// is the state, so a stuck one says which.
func (r *vpcPeeringReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	out, err := r.svc.DescribeVpcPeeringConnections(ctx, &ec2.DescribeVpcPeeringConnectionsInput{}, accountID)
	if err != nil {
		return nil, err
	}
	var found []Resource
	for _, conn := range out.VpcPeeringConnections {
		if conn == nil || conn.VpcPeeringConnectionId == nil || conn.Status == nil {
			continue
		}
		state := aws.StringValue(conn.Status.Code)
		if endedPeeringStates[state] {
			continue
		}
		found = append(found, Resource{Kind: r.Kind(), ID: aws.StringValue(conn.VpcPeeringConnectionId), Detail: state})
	}
	return found, nil
}

// Delete deletes a connection, except a request pending against the account,
// which AWS lets only the accepter reject.
func (r *vpcPeeringReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	out, err := r.svc.DescribeVpcPeeringConnections(ctx, &ec2.DescribeVpcPeeringConnectionsInput{
		VpcPeeringConnectionIds: []*string{aws.String(resource.ID)},
	}, accountID)
	if err != nil {
		return ignoreAlreadyGone(err)
	}
	if len(out.VpcPeeringConnections) == 0 || out.VpcPeeringConnections[0] == nil {
		return nil
	}
	conn := out.VpcPeeringConnections[0]
	if state := aws.StringValue(conn.Status.Code); endedPeeringStates[state] {
		return nil
	}
	if aws.StringValue(conn.Status.Code) == ec2vpcpeering.StatePendingAcceptance && conn.RequesterVpcInfo != nil &&
		aws.StringValue(conn.RequesterVpcInfo.OwnerId) != accountID {
		_, err = r.svc.RejectVpcPeeringConnection(ctx, &ec2.RejectVpcPeeringConnectionInput{
			VpcPeeringConnectionId: aws.String(resource.ID),
		}, accountID)
		return ignoreAlreadyGone(err)
	}
	_, err = r.svc.DeleteVpcPeeringConnection(ctx, &ec2.DeleteVpcPeeringConnectionInput{
		VpcPeeringConnectionId: aws.String(resource.ID),
	}, accountID)
	return ignoreAlreadyGone(err)
}

// vpcEndpointReaper deletes the account's endpoints, which block DeleteVpc.
type vpcEndpointReaper struct {
	svc    ec2vpcendpoint.VpcEndpointService
	routes endpointRoutes
}

// endpointRoutes lists and deletes the routes of an account. A gateway load
// balancer endpoint refuses deletion while a route names it, and a main table
// is never reaped, so the reaper removes those routes first.
type endpointRoutes interface {
	DescribeRouteTables(ctx context.Context, accountID string) ([]*ec2.RouteTable, error)
	DeleteRoute(ctx context.Context, input *ec2.DeleteRouteInput, accountID string) error
}

type natsEndpointRoutes struct{ nc *nats.Conn }

var _ endpointRoutes = natsEndpointRoutes{}

func (r natsEndpointRoutes) DescribeRouteTables(ctx context.Context, accountID string) ([]*ec2.RouteTable, error) {
	out, err := ec2routetableapi.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{}, r.nc, accountID)
	return out.RouteTables, err
}

func (r natsEndpointRoutes) DeleteRoute(ctx context.Context, input *ec2.DeleteRouteInput, accountID string) error {
	_, err := ec2routetableapi.DeleteRoute(ctx, input, r.nc, accountID)
	return err
}

// unroute deletes every route that targets endpointID.
func (r *vpcEndpointReaper) unroute(ctx context.Context, accountID, endpointID string) error {
	tables, err := r.routes.DescribeRouteTables(ctx, accountID)
	if err != nil {
		return err
	}
	for _, table := range tables {
		for _, route := range table.Routes {
			if route == nil || aws.StringValue(route.GatewayId) != endpointID {
				continue
			}
			err := r.routes.DeleteRoute(ctx, &ec2.DeleteRouteInput{
				RouteTableId:             table.RouteTableId,
				DestinationCidrBlock:     route.DestinationCidrBlock,
				DestinationIpv6CidrBlock: route.DestinationIpv6CidrBlock,
				DestinationPrefixListId:  route.DestinationPrefixListId,
			}, accountID)
			if err := ignoreAlreadyGone(err); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *vpcEndpointReaper) Kind() string { return "vpc-endpoint" }
func (r *vpcEndpointReaper) Stage() Stage { return StageNetwork }

func (r *vpcEndpointReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	out, err := r.svc.DescribeVpcEndpoints(ctx, &ec2.DescribeVpcEndpointsInput{}, accountID)
	if err != nil {
		return nil, err
	}
	var found []Resource
	for _, e := range out.VpcEndpoints {
		if e == nil || e.VpcEndpointId == nil {
			continue
		}
		found = append(found, Resource{Kind: r.Kind(), ID: aws.StringValue(e.VpcEndpointId), Detail: aws.StringValue(e.State)})
	}
	return found, nil
}

// Delete answers an endpoint already gone as done; any other refusal of the
// batch item is a failure the next pass retries.
func (r *vpcEndpointReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	if err := r.unroute(ctx, accountID, resource.ID); err != nil {
		return err
	}
	out, err := r.svc.DeleteVpcEndpoints(ctx, &ec2.DeleteVpcEndpointsInput{
		VpcEndpointIds: []*string{aws.String(resource.ID)},
	}, accountID)
	if err != nil {
		return ignoreAlreadyGone(err)
	}
	return unsuccessful(out.Unsuccessful)
}
