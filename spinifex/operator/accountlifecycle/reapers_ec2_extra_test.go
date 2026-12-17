package accountlifecycle

//test:in-package — the reapers and the states they choose to skip are
// unexported, and which states they skip is the substance of them.

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2eigw "github.com/mulgadc/spinifex/spinifex/domains/ec2/eigw"
	ec2natgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	ec2vpcpeering "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcpeering"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeNatGateways struct {
	ec2natgw.NatGatewayService

	gateways []*ec2.NatGateway
	deleted  []string
	err      error
}

func (f *fakeNatGateways) DescribeNatGateways(_ context.Context, _ *ec2.DescribeNatGatewaysInput, _ string) (*ec2.DescribeNatGatewaysOutput, error) {
	return &ec2.DescribeNatGatewaysOutput{NatGateways: f.gateways}, nil
}

func (f *fakeNatGateways) DeleteNatGateway(_ context.Context, in *ec2.DeleteNatGatewayInput, _ string) (*ec2.DeleteNatGatewayOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.deleted = append(f.deleted, aws.StringValue(in.NatGatewayId))
	return &ec2.DeleteNatGatewayOutput{}, nil
}

type fakeEgressGateways struct {
	ec2eigw.EgressOnlyIGWService

	gateways []*ec2.EgressOnlyInternetGateway
	deleted  []string
	err      error
}

func (f *fakeEgressGateways) DescribeEgressOnlyInternetGateways(_ context.Context, _ *ec2.DescribeEgressOnlyInternetGatewaysInput, _ string) (*ec2.DescribeEgressOnlyInternetGatewaysOutput, error) {
	return &ec2.DescribeEgressOnlyInternetGatewaysOutput{EgressOnlyInternetGateways: f.gateways}, nil
}

func (f *fakeEgressGateways) DeleteEgressOnlyInternetGateway(_ context.Context, in *ec2.DeleteEgressOnlyInternetGatewayInput, _ string) (*ec2.DeleteEgressOnlyInternetGatewayOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.deleted = append(f.deleted, aws.StringValue(in.EgressOnlyInternetGatewayId))
	return &ec2.DeleteEgressOnlyInternetGatewayOutput{}, nil
}

// A deleting gateway still holds its address and its subnet, so it has to keep
// listing until it is actually gone or the address reaper runs too early.
func TestNatGatewayReaperKeepsDeletingGateways(t *testing.T) {
	svc := &fakeNatGateways{gateways: []*ec2.NatGateway{
		{NatGatewayId: aws.String("nat-live"), State: aws.String("available"), SubnetId: aws.String("subnet-a")},
		{NatGatewayId: aws.String("nat-going"), State: aws.String("deleting"), SubnetId: aws.String("subnet-b")},
		{NatGatewayId: aws.String("nat-done"), State: aws.String("deleted"), SubnetId: aws.String("subnet-c")},
	}}
	reaper := &natGatewayReaper{svc: svc}

	assert.Equal(t, StageNetwork, reaper.Stage())

	found, err := reaper.List(t.Context(), "000000000002")
	require.NoError(t, err)
	require.Len(t, found, 2)
	assert.Equal(t, "nat-live", found[0].ID)
	assert.Equal(t, "available in subnet-a", found[0].Detail)
	assert.Equal(t, "nat-going", found[1].ID)

	require.NoError(t, reaper.Delete(t.Context(), "000000000002", found[0], false))
	assert.Equal(t, []string{"nat-live"}, svc.deleted)
}

func TestNatGatewayReaperTreatsAMissingGatewayAsDeleted(t *testing.T) {
	for _, code := range []string{awserrors.ErrorNatGatewayNotFound, "InvalidNatGatewayID.NotFound"} {
		t.Run(code, func(t *testing.T) {
			svc := &fakeNatGateways{err: errors.New(code + ": no such gateway")}
			reaper := &natGatewayReaper{svc: svc}

			assert.NoError(t, reaper.Delete(t.Context(), "000000000002", Resource{ID: "nat-gone"}, false))
		})
	}
}

func TestEgressOnlyIGWReaperCarriesItsVPC(t *testing.T) {
	svc := &fakeEgressGateways{gateways: []*ec2.EgressOnlyInternetGateway{
		{
			EgressOnlyInternetGatewayId: aws.String("eigw-a"),
			Attachments:                 []*ec2.InternetGatewayAttachment{{VpcId: aws.String("vpc-1")}},
		},
		{EgressOnlyInternetGatewayId: aws.String("eigw-detached")},
	}}
	reaper := &egressOnlyIGWReaper{svc: svc}

	assert.Equal(t, StageNetwork, reaper.Stage())

	found, err := reaper.List(t.Context(), "000000000002")
	require.NoError(t, err)
	require.Len(t, found, 2)
	assert.Equal(t, "vpc-1", found[0].Detail)
	assert.Empty(t, found[1].Detail)

	require.NoError(t, reaper.Delete(t.Context(), "000000000002", found[0], false))
	assert.Equal(t, []string{"eigw-a"}, svc.deleted)
}

func TestEgressOnlyIGWReaperTreatsAMissingGatewayAsDeleted(t *testing.T) {
	svc := &fakeEgressGateways{err: errors.New("InvalidGatewayID.NotFound: no such gateway")}
	reaper := &egressOnlyIGWReaper{svc: svc}

	assert.NoError(t, reaper.Delete(t.Context(), "000000000002", Resource{ID: "eigw-gone"}, false))
}

type fakePeering struct {
	ec2vpcpeering.VpcPeeringService

	conns    map[string]*ec2.VpcPeeringConnection
	deleted  []string
	rejected []string
}

func (f *fakePeering) DescribeVpcPeeringConnections(_ context.Context, in *ec2.DescribeVpcPeeringConnectionsInput, _ string) (*ec2.DescribeVpcPeeringConnectionsOutput, error) {
	out := &ec2.DescribeVpcPeeringConnectionsOutput{}
	if len(in.VpcPeeringConnectionIds) == 0 {
		for _, c := range f.conns {
			out.VpcPeeringConnections = append(out.VpcPeeringConnections, c)
		}
		return out, nil
	}
	c, ok := f.conns[aws.StringValue(in.VpcPeeringConnectionIds[0])]
	if !ok {
		return nil, errors.New("InvalidVpcPeeringConnectionID.NotFound")
	}
	out.VpcPeeringConnections = []*ec2.VpcPeeringConnection{c}
	return out, nil
}

func (f *fakePeering) DeleteVpcPeeringConnection(_ context.Context, in *ec2.DeleteVpcPeeringConnectionInput, _ string) (*ec2.DeleteVpcPeeringConnectionOutput, error) {
	f.deleted = append(f.deleted, aws.StringValue(in.VpcPeeringConnectionId))
	return &ec2.DeleteVpcPeeringConnectionOutput{Return: aws.Bool(true)}, nil
}

func (f *fakePeering) RejectVpcPeeringConnection(_ context.Context, in *ec2.RejectVpcPeeringConnectionInput, _ string) (*ec2.RejectVpcPeeringConnectionOutput, error) {
	f.rejected = append(f.rejected, aws.StringValue(in.VpcPeeringConnectionId))
	return &ec2.RejectVpcPeeringConnectionOutput{Return: aws.Bool(true)}, nil
}

func peeringConn(id, state, requester string) *ec2.VpcPeeringConnection {
	return &ec2.VpcPeeringConnection{
		VpcPeeringConnectionId: aws.String(id),
		Status:                 &ec2.VpcPeeringConnectionStateReason{Code: aws.String(state)},
		RequesterVpcInfo:       &ec2.VpcPeeringConnectionVpcInfo{OwnerId: aws.String(requester)},
	}
}

// Termination lists only live connections, deletes what the account requested
// or has linked, and rejects a request pending against it.
func TestVPCPeeringReaper(t *testing.T) {
	const acct, other = "000000000001", "000000000002"
	f := &fakePeering{conns: map[string]*ec2.VpcPeeringConnection{
		"pcx-own-pending":  peeringConn("pcx-own-pending", "pending-acceptance", acct),
		"pcx-incoming":     peeringConn("pcx-incoming", "pending-acceptance", other),
		"pcx-active":       peeringConn("pcx-active", "active", other),
		"pcx-provisioning": peeringConn("pcx-provisioning", "provisioning", acct),
		"pcx-deleted":      peeringConn("pcx-deleted", "deleted", acct),
		"pcx-rejected":     peeringConn("pcx-rejected", "rejected", acct),
		"pcx-expired":      peeringConn("pcx-expired", "expired", acct),
	}}
	r := &vpcPeeringReaper{svc: f}
	found, err := r.List(t.Context(), acct)
	require.NoError(t, err)
	var ids []string
	for _, res := range found {
		ids = append(ids, res.ID)
		require.NoError(t, r.Delete(t.Context(), acct, res, false))
	}
	assert.ElementsMatch(t, []string{"pcx-own-pending", "pcx-incoming", "pcx-active", "pcx-provisioning"}, ids)
	assert.ElementsMatch(t, []string{"pcx-own-pending", "pcx-active", "pcx-provisioning"}, f.deleted)
	assert.Equal(t, []string{"pcx-incoming"}, f.rejected)

	require.NoError(t, r.Delete(t.Context(), acct, Resource{Kind: r.Kind(), ID: "pcx-gone"}, false), "a connection already gone is done")
}

// fakeVpcEndpoints serves one account's endpoints and records the deletes.
type fakeVpcEndpoints struct {
	ec2vpcendpoint.VpcEndpointService

	ids     []string
	refuse  map[string]string
	deleted []string
}

func (f *fakeVpcEndpoints) DescribeVpcEndpoints(context.Context, *ec2.DescribeVpcEndpointsInput, string) (*ec2.DescribeVpcEndpointsOutput, error) {
	out := &ec2.DescribeVpcEndpointsOutput{}
	for _, id := range f.ids {
		out.VpcEndpoints = append(out.VpcEndpoints, &ec2.VpcEndpoint{VpcEndpointId: aws.String(id), State: aws.String("available")})
	}
	return out, nil
}

func (f *fakeVpcEndpoints) DeleteVpcEndpoints(_ context.Context, in *ec2.DeleteVpcEndpointsInput, _ string) (*ec2.DeleteVpcEndpointsOutput, error) {
	out := &ec2.DeleteVpcEndpointsOutput{}
	for _, id := range aws.StringValueSlice(in.VpcEndpointIds) {
		if code, ok := f.refuse[id]; ok {
			out.Unsuccessful = append(out.Unsuccessful, &ec2.UnsuccessfulItem{
				ResourceId: aws.String(id), Error: &ec2.UnsuccessfulItemError{Code: aws.String(code), Message: aws.String("refused")},
			})
			continue
		}
		f.deleted = append(f.deleted, id)
	}
	return out, nil
}

// Termination deletes every endpoint before the VPC it blocks; one already gone
// is done, and any other refusal fails the pass so it is retried.
func TestVPCEndpointReaper(t *testing.T) {
	f := &fakeVpcEndpoints{
		ids:    []string{"vpce-1", "vpce-2"},
		refuse: map[string]string{"vpce-gone": "InvalidVpcEndpoint.NotFound", "vpce-stuck": "InternalError"},
	}
	r := &vpcEndpointReaper{svc: f, routes: &fakeEndpointRoutes{}}
	found, err := r.List(t.Context(), "000000000001")
	require.NoError(t, err)
	for _, res := range found {
		require.NoError(t, r.Delete(t.Context(), "000000000001", res, false))
	}
	assert.Equal(t, []string{"vpce-1", "vpce-2"}, f.deleted)

	require.NoError(t, r.Delete(t.Context(), "000000000001", Resource{Kind: r.Kind(), ID: "vpce-gone"}, false))
	require.Error(t, r.Delete(t.Context(), "000000000001", Resource{Kind: r.Kind(), ID: "vpce-stuck"}, false))
}

// fakeEndpointRoutes holds one main table; routes maps destination to target.
type fakeEndpointRoutes struct {
	routes map[string]string
}

func (f *fakeEndpointRoutes) DescribeRouteTables(context.Context, string) ([]*ec2.RouteTable, error) {
	table := &ec2.RouteTable{RouteTableId: aws.String("rtb-main"),
		Associations: []*ec2.RouteTableAssociation{{Main: aws.Bool(true)}}}
	for dest, target := range f.routes {
		table.Routes = append(table.Routes, &ec2.Route{DestinationCidrBlock: aws.String(dest), GatewayId: aws.String(target)})
	}
	return []*ec2.RouteTable{table}, nil
}

func (f *fakeEndpointRoutes) DeleteRoute(_ context.Context, in *ec2.DeleteRouteInput, _ string) error {
	delete(f.routes, aws.StringValue(in.DestinationCidrBlock))
	return nil
}

// A gateway load balancer endpoint refuses deletion while a route names it,
// and the main table that holds the route is never reaped, so the reaper
// deletes the route first and leaves the other routes alone.
func TestVPCEndpointReaper_DeletesMainTableRoutesToTheEndpoint(t *testing.T) {
	routes := &fakeEndpointRoutes{routes: map[string]string{"0.0.0.0/0": "vpce-1", "10.1.0.0/16": "igw-1"}}
	f := &routedVpcEndpoints{routes: routes}
	r := &vpcEndpointReaper{svc: f, routes: routes}
	require.NoError(t, r.Delete(t.Context(), "000000000001", Resource{Kind: r.Kind(), ID: "vpce-1"}, false))
	assert.True(t, f.deleted)
	assert.Equal(t, map[string]string{"10.1.0.0/16": "igw-1"}, routes.routes)
}

// routedVpcEndpoints refuses DeleteVpcEndpoints while a route names the endpoint, as EC2 does.
type routedVpcEndpoints struct {
	fakeVpcEndpoints

	routes  *fakeEndpointRoutes
	deleted bool
}

func (f *routedVpcEndpoints) DeleteVpcEndpoints(_ context.Context, in *ec2.DeleteVpcEndpointsInput, _ string) (*ec2.DeleteVpcEndpointsOutput, error) {
	id := aws.StringValue(in.VpcEndpointIds[0])
	for _, target := range f.routes.routes {
		if target == id {
			return &ec2.DeleteVpcEndpointsOutput{Unsuccessful: []*ec2.UnsuccessfulItem{{ResourceId: aws.String(id),
				Error: &ec2.UnsuccessfulItemError{Code: aws.String("InvalidParameter"), Message: aws.String("Endpoint must be removed from route table before deletion")}}}}, nil
		}
	}
	f.deleted = true
	return &ec2.DeleteVpcEndpointsOutput{}, nil
}
