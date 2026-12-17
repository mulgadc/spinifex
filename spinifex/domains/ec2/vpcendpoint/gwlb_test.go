package vpcendpoint

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	svc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gwlbArnA  = "arn:aws:elasticloadbalancing:ap-southeast-2:210987654321:loadbalancer/gwy/a/1"
	subnetA   = "subnet-0a000000000000001"
	subnetA2  = "subnet-0a000000000000002"
	subnetB   = "subnet-0b000000000000001"
	zoneA     = "ap-southeast-2a"
	zoneB     = "ap-southeast-2b"
	gwlbAdmin = otherAccount
)

type fakeLBs struct{}

func (fakeLBs) ClaimGateway(context.Context, string, string, string) (map[string]string, error) {
	return map[string]string{zoneA: "subnet-0000000000000a0b0"}, nil
}
func (fakeLBs) ReleaseGateway(context.Context, string, string, string) error { return nil }

// fakeInterfaces places subnets and creates each interface once, as the VPC
// service does for a pinned ID.
type fakeInterfaces struct {
	mu      sync.Mutex
	subnets map[string][2]string
	created map[string]string // eni ID to attachment ID
	subnet  map[string]string // eni ID to subnet ID
	calls   int
	fail    error
}

func (f *fakeInterfaces) SubnetPlacement(_ context.Context, accountID, subnetID string) (string, string, error) {
	p := f.subnets[accountID+"/"+subnetID]
	return p[0], p[1], nil
}

func (f *fakeInterfaces) CreateEndpointInterface(_ context.Context, _, subnetID, eniID, _, attachmentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return f.fail
	}
	if _, ok := f.created[eniID]; !ok {
		f.created[eniID] = attachmentID
		f.subnet[eniID] = subnetID
	}
	return nil
}

func (f *fakeInterfaces) DeleteEndpointInterface(_ context.Context, _, eniID, attachmentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.created[eniID] == attachmentID {
		delete(f.created, eniID)
	}
	return nil
}

func (f *fakeInterfaces) EndpointInterface(_ context.Context, _, eniID string) (*ec2vpc.EndpointInterfaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	att, ok := f.created[eniID]
	if !ok {
		return nil, nil
	}
	return &ec2vpc.EndpointInterfaceInfo{MAC: "02:00:00:00:00:0e", IP: "10.0.1.20", AttachmentID: att,
		SubnetID: f.subnet[eniID], SubnetCIDR: "10.0.1.0/24", RouterMAC: networkids.HashMAC(f.subnet[eniID]), RouterIP: "10.0.1.1"}, nil
}

type fakeRoutes struct{ routed map[string]bool }

func (f *fakeRoutes) EndpointRouted(_ context.Context, _, _, id string) (bool, error) {
	return f.routed[id], nil
}

type gwlbFixture struct {
	*fixture

	services *svc.ServiceImpl
	enis     *fakeInterfaces
	routes   *fakeRoutes
	gwlbGate *fakeGate
	name     string
	svcID    string
}

func newGWLBFixture(t *testing.T, acceptance bool) *gwlbFixture {
	t.Helper()
	f := newFixture(t)
	store, err := svc.OpenStore(t.Context(), f.js)
	require.NoError(t, err)
	services := svc.NewServiceImpl(store, testRegion)
	gate := &fakeGate{}
	services.SetActivation(gate.admit, gate.offered)
	services.SetGatewayLoadBalancers(fakeLBs{})
	out, err := services.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice([]string{gwlbArnA}), AcceptanceRequired: aws.Bool(acceptance)}, gwlbAdmin)
	require.NoError(t, err)
	_, err = services.ModifyVpcEndpointServicePermissions(t.Context(), &ec2.ModifyVpcEndpointServicePermissionsInput{
		ServiceId: out.ServiceConfiguration.ServiceId, AddAllowedPrincipals: aws.StringSlice([]string{"arn:aws:iam::" + testAccount + ":root"})}, gwlbAdmin)
	require.NoError(t, err)
	enis := &fakeInterfaces{created: map[string]string{}, subnet: map[string]string{}, subnets: map[string][2]string{
		testAccount + "/" + subnetA: {vpcA, zoneA}, testAccount + "/" + subnetA2: {vpcA, zoneA}, testAccount + "/" + subnetB: {vpcA, zoneB},
	}}
	routes := &fakeRoutes{routed: map[string]bool{}}
	f.svc.SetGatewayLoadBalancerEndpoints(gate.admit, services, enis, routes)
	return &gwlbFixture{fixture: f, services: services, enis: enis, routes: routes, gwlbGate: gate,
		name: aws.StringValue(out.ServiceConfiguration.ServiceName), svcID: aws.StringValue(out.ServiceConfiguration.ServiceId)}
}

func (g *gwlbFixture) input(subnets ...string) *ec2.CreateVpcEndpointInput {
	return &ec2.CreateVpcEndpointInput{VpcId: aws.String(vpcA), ServiceName: aws.String(g.name),
		VpcEndpointType: aws.String(TypeGatewayLoadBalancer), SubnetIds: aws.StringSlice(subnets)}
}

func (g *gwlbFixture) createGWLB(t *testing.T, in *ec2.CreateVpcEndpointInput) *ec2.VpcEndpoint {
	t.Helper()
	out, err := g.svc.CreateVpcEndpoint(t.Context(), in, testAccount)
	require.NoError(t, err)
	return out.VpcEndpoint
}

func (g *gwlbFixture) connection(t *testing.T, id string) *svc.ConnectionRecord {
	t.Helper()
	c, err := g.services.Connection(t.Context(), g.svcID, id)
	require.NoError(t, err)
	return c
}

func TestGWLBEndpoint_BelowFeatureLevelServiceDoesNotExist(t *testing.T) {
	g := newGWLBFixture(t, true)
	g.gwlbGate.closed = true
	_, err := g.svc.CreateVpcEndpoint(t.Context(), g.input(subnetA), testAccount)
	requireCode(t, err, awserrors.ErrorInvalidServiceName, "The Vpc Endpoint Service '"+g.name+"' does not exist")
}

func TestGWLBEndpoint_CreateWaitsForAcceptance(t *testing.T) {
	g := newGWLBFixture(t, true)
	e := g.createGWLB(t, g.input(subnetA))
	id := aws.StringValue(e.VpcEndpointId)
	_, ok := awsidentifiers.ResourceID64(id, "vpce")
	assert.True(t, ok, "the endpoint ID fits a GENEVE option: %s", id)
	assert.Equal(t, "pendingAcceptance", aws.StringValue(e.State))
	assert.Equal(t, TypeGatewayLoadBalancer, aws.StringValue(e.VpcEndpointType))
	assert.Equal(t, []string{subnetA}, aws.StringValueSlice(e.SubnetIds))
	require.Len(t, e.NetworkInterfaceIds, 1)
	assert.Empty(t, e.Groups)
	assert.Nil(t, e.PolicyDocument)

	conn := g.connection(t, id)
	require.NotNil(t, conn)
	eni := aws.StringValue(e.NetworkInterfaceIds[0])
	assert.Equal(t, AttachmentID(conn.ConnectionID), g.enis.created[eni], "the interface's attachment names the connection")
	assert.Equal(t, []string{gwlbArnA}, conn.GatewayLoadBalancerArns)
	assert.Equal(t, eni, conn.NetworkInterfaceID)
	assert.Equal(t, testAccount, conn.EndpointOwner)

	acc, err := g.services.AcceptVpcEndpointConnections(t.Context(), &ec2.AcceptVpcEndpointConnectionsInput{
		ServiceId: aws.String(g.svcID), VpcEndpointIds: aws.StringSlice([]string{id})}, gwlbAdmin)
	require.NoError(t, err)
	assert.Empty(t, acc.Unsuccessful)
	assert.Equal(t, "pending", aws.StringValue(g.describe(t, id).State))
}

func TestGWLBEndpoint_NoAcceptanceStartsPending(t *testing.T) {
	g := newGWLBFixture(t, false)
	e := g.createGWLB(t, g.input(subnetA))
	assert.Equal(t, "pending", aws.StringValue(e.State))
}

// AWS accepts an endpoint with no subnet and a second one in the same subnet.
func TestGWLBEndpoint_NoSubnetAndSameSubnetTwice(t *testing.T) {
	g := newGWLBFixture(t, true)
	bare := g.createGWLB(t, g.input())
	assert.Empty(t, bare.NetworkInterfaceIds)
	assert.Empty(t, g.connection(t, aws.StringValue(bare.VpcEndpointId)).GatewayLoadBalancerArns)

	first := g.createGWLB(t, g.input(subnetA))
	second := g.createGWLB(t, g.input(subnetA))
	assert.NotEqual(t, first.NetworkInterfaceIds[0], second.NetworkInterfaceIds[0])
}

func TestGWLBEndpoint_Refusals(t *testing.T) {
	g := newGWLBFixture(t, true)
	for _, tc := range []struct {
		name   string
		mutate func(*ec2.CreateVpcEndpointInput)
		msg    string
	}{
		{"two subnets", func(in *ec2.CreateVpcEndpointInput) { in.SubnetIds = aws.StringSlice([]string{subnetA, subnetA2}) },
			"Only one subnet can be specified for GatewayLoadBalancer type VPC Endpoint."},
		{"security group", func(in *ec2.CreateVpcEndpointInput) { in.SecurityGroupIds = aws.StringSlice([]string{"sg-1"}) },
			"Security Group IDs are only supported for Interface type VPC Endpoint."},
		{"private dns", func(in *ec2.CreateVpcEndpointInput) { in.PrivateDnsEnabled = aws.Bool(true) },
			"Private DNS is only supported for Interface type VPC Endpoint."},
		{"policy", func(in *ec2.CreateVpcEndpointInput) { in.PolicyDocument = aws.String("{}") },
			"Endpoint Policy is only supported for Interface and Gateway VPC Endpoint types."},
		{"zone", func(in *ec2.CreateVpcEndpointInput) { in.SubnetIds = aws.StringSlice([]string{subnetB}) },
			"The VPC endpoint service " + g.name + " does not support the availability zone of the subnet: " + subnetB + "."},
		{"interface type", func(in *ec2.CreateVpcEndpointInput) { in.VpcEndpointType = aws.String("Interface") },
			"Endpoint type (Interface) does not match available service types ([GatewayLoadBalancer])."},
	} {
		in := g.input(subnetA)
		tc.mutate(in)
		_, err := g.svc.CreateVpcEndpoint(t.Context(), in, testAccount)
		requireCode(t, err, awserrors.ErrorInvalidParameter, tc.msg)
	}
	assert.Zero(t, g.enis.calls, "no refusal creates an interface")
}

// A service the caller is not allowed to see does not exist for it.
func TestGWLBEndpoint_UnallowedAccountSeesNoService(t *testing.T) {
	g := newGWLBFixture(t, true)
	g.putVPC(t, "333333333333", vpcA)
	_, err := g.svc.CreateVpcEndpoint(t.Context(), g.input(), "333333333333")
	requireCode(t, err, awserrors.ErrorInvalidServiceName, "")

	out, err := g.svc.DescribeVpcEndpointServices(t.Context(), &ec2.DescribeVpcEndpointServicesInput{}, testAccount)
	require.NoError(t, err)
	assert.Contains(t, aws.StringValueSlice(out.ServiceNames), g.name)
	out, err = g.svc.DescribeVpcEndpointServices(t.Context(), &ec2.DescribeVpcEndpointServicesInput{}, "333333333333")
	require.NoError(t, err)
	assert.NotContains(t, aws.StringValueSlice(out.ServiceNames), g.name)
}

// A role grant admits that role only; another principal of the same account
// does not see the service as one it may connect to.
func TestGWLBEndpoint_RoleGrantAdmitsOnlyThatRole(t *testing.T) {
	g := newGWLBFixture(t, true)
	role := "arn:aws:iam::" + testAccount + ":role/inspect"
	_, err := g.services.ModifyVpcEndpointServicePermissions(t.Context(), &ec2.ModifyVpcEndpointServicePermissionsInput{
		ServiceId:               aws.String(g.svcID),
		RemoveAllowedPrincipals: aws.StringSlice([]string{"arn:aws:iam::" + testAccount + ":root"}),
		AddAllowedPrincipals:    aws.StringSlice([]string{role}),
	}, gwlbAdmin)
	require.NoError(t, err)

	other := WithCaller(t.Context(), "arn:aws:iam::"+testAccount+":user/dev")
	_, err = g.svc.CreateVpcEndpoint(other, g.input(subnetA), testAccount)
	requireCode(t, err, awserrors.ErrorInvalidServiceName, "")
	_, err = g.svc.CreateVpcEndpoint(t.Context(), g.input(subnetA), testAccount)
	requireCode(t, err, awserrors.ErrorInvalidServiceName, "")

	seen, err := g.svc.DescribeVpcEndpointServices(other, &ec2.DescribeVpcEndpointServicesInput{}, testAccount)
	require.NoError(t, err)
	assert.NotContains(t, aws.StringValueSlice(seen.ServiceNames), g.name)
	seen, err = g.svc.DescribeVpcEndpointServices(WithCaller(t.Context(), role), &ec2.DescribeVpcEndpointServicesInput{}, testAccount)
	require.NoError(t, err)
	assert.Contains(t, aws.StringValueSlice(seen.ServiceNames), g.name)

	out, err := g.svc.CreateVpcEndpoint(WithCaller(t.Context(), role), g.input(subnetA), testAccount)
	require.NoError(t, err)
	assert.Equal(t, "pendingAcceptance", aws.StringValue(out.VpcEndpoint.State))
}

// MaxResults pages the services, and the token resumes at the next one.
func TestGWLBEndpoint_DescribeServicesPages(t *testing.T) {
	g := newGWLBFixture(t, true)
	all, err := g.svc.DescribeVpcEndpointServices(t.Context(), &ec2.DescribeVpcEndpointServicesInput{}, testAccount)
	require.NoError(t, err)
	require.Len(t, all.ServiceNames, 2)
	assert.Nil(t, all.NextToken)

	var names []string
	in := &ec2.DescribeVpcEndpointServicesInput{MaxResults: aws.Int64(1)}
	for range 3 {
		page, err := g.svc.DescribeVpcEndpointServices(t.Context(), in, testAccount)
		require.NoError(t, err)
		require.Len(t, page.ServiceNames, 1)
		names = append(names, aws.StringValueSlice(page.ServiceNames)...)
		if page.NextToken == nil {
			break
		}
		in.NextToken = page.NextToken
	}
	assert.ElementsMatch(t, aws.StringValueSlice(all.ServiceNames), names)
}

// A retry with the same ClientToken returns the same endpoint, also after a
// failure between the record and the interface and connection writes.
func TestGWLBEndpoint_ClientTokenReplay(t *testing.T) {
	g := newGWLBFixture(t, true)
	in := g.input(subnetA)
	in.ClientToken = aws.String("tok-1")

	g.enis.fail = errors.New("node lost")
	_, err := g.svc.CreateVpcEndpoint(t.Context(), in, testAccount)
	require.Error(t, err)

	g.enis.fail = nil
	first := g.createGWLB(t, in)
	again := g.createGWLB(t, in)
	id := aws.StringValue(first.VpcEndpointId)
	assert.Equal(t, id, aws.StringValue(again.VpcEndpointId))
	assert.Equal(t, first.NetworkInterfaceIds, again.NetworkInterfaceIds)
	assert.Len(t, g.enis.created, 1)
	require.NotNil(t, g.connection(t, id))

	out, err := g.svc.DescribeVpcEndpoints(t.Context(), &ec2.DescribeVpcEndpointsInput{}, testAccount)
	require.NoError(t, err)
	assert.Len(t, out.VpcEndpoints, 1)

	g.clock.advance(25 * time.Hour)
	g.sweep(t)
	fresh := g.createGWLB(t, in)
	assert.NotEqual(t, id, aws.StringValue(fresh.VpcEndpointId), "a token past its lifetime creates a new endpoint")
}

// A token replayed with other parameters is refused, and a replay while the
// endpoint is deleting returns it without building its interface again.
func TestGWLBEndpoint_ClientTokenReplayChecksParametersAndDelete(t *testing.T) {
	g := newGWLBFixture(t, true)
	in := g.input(subnetA)
	in.ClientToken = aws.String("tok-2")
	id := aws.StringValue(g.createGWLB(t, in).VpcEndpointId)

	other := g.input()
	other.ClientToken = in.ClientToken
	_, err := g.svc.CreateVpcEndpoint(t.Context(), other, testAccount)
	requireCode(t, err, awserrors.ErrorIdempotentParameterMismatch, "")

	del, err := g.svc.DeleteVpcEndpoints(t.Context(), &ec2.DeleteVpcEndpointsInput{VpcEndpointIds: aws.StringSlice([]string{id})}, testAccount)
	require.NoError(t, err)
	require.Empty(t, del.Unsuccessful)
	calls := g.enis.calls
	again, err := g.svc.CreateVpcEndpoint(t.Context(), in, testAccount)
	require.NoError(t, err)
	assert.Equal(t, id, aws.StringValue(again.VpcEndpoint.VpcEndpointId))
	assert.Equal(t, "deleting", aws.StringValue(again.VpcEndpoint.State))
	assert.Equal(t, calls, g.enis.calls, "a replay does not rebuild a deleting endpoint")
}

func TestGWLBEndpoint_DeleteWaitsForRoutesAndIsNeverSwept(t *testing.T) {
	g := newGWLBFixture(t, true)
	id := aws.StringValue(g.createGWLB(t, g.input(subnetA)).VpcEndpointId)
	g.routes.routed[id] = true
	out := g.del(t, id)
	require.Len(t, out.Unsuccessful, 1)
	assert.Equal(t, awserrors.ErrorInvalidParameter, aws.StringValue(out.Unsuccessful[0].Error.Code))
	assert.Equal(t, "Endpoint must be removed from route table before deletion", aws.StringValue(out.Unsuccessful[0].Error.Message))

	g.routes.routed[id] = false
	assert.Empty(t, g.del(t, id).Unsuccessful)
	assert.Equal(t, "deleting", aws.StringValue(g.describe(t, id).State))
	assert.Empty(t, g.del(t, id).Unsuccessful, "a delete in progress is accepted again")

	g.clock.advance(time.Hour)
	g.sweep(t)
	assert.Equal(t, "deleting", aws.StringValue(g.describe(t, id).State), "the sweep leaves the endpoint to its reconciler")
	blocks, err := g.svc.VpcBlocksDeletion(t.Context(), testAccount, vpcA)
	require.NoError(t, err)
	assert.True(t, blocks)
}

func TestGWLBEndpoint_ModifyRefusesWhatItCannotHave(t *testing.T) {
	g := newGWLBFixture(t, true)
	id := g.createGWLB(t, g.input(subnetA)).VpcEndpointId
	require.NoError(t, g.modify(t, &ec2.ModifyVpcEndpointInput{VpcEndpointId: id}))
	err := g.modify(t, &ec2.ModifyVpcEndpointInput{VpcEndpointId: id, AddRouteTableIds: aws.StringSlice([]string{rtbA1})})
	requireCode(t, err, awserrors.ErrorInvalidParameter, "")
}

// The node serves an accepted endpoint whose interface carries the connection,
// until it is deleted; a probe from the node makes it available.
func TestGWLBEndpoint_ServedToTheNode(t *testing.T) {
	g := newGWLBFixture(t, false)
	e := g.createGWLB(t, g.input(subnetA))
	id := aws.StringValue(e.VpcEndpointId)
	eni := aws.StringValue(e.NetworkInterfaceIds[0])
	num, _ := awsidentifiers.ResourceID64(id, "vpce")

	served, err := g.svc.ServedEndpoints(t.Context(), gwlbArnA)
	require.NoError(t, err)
	require.Len(t, served, 1)
	assert.Equal(t, ServedEndpoint{EndpointID: id, ServiceID: g.svcID, ID: num, VLAN: g.connection(t, id).VLAN,
		MAC: "02:00:00:00:00:0e", IP: "10.0.1.20", RouterMAC: networkids.HashMAC(subnetA), RouterIP: "10.0.1.1"}, served[0])
	assert.Positive(t, served[0].VLAN)
	other, err := g.svc.ServedEndpoints(t.Context(), "arn:aws:elasticloadbalancing:"+testRegion+":"+gwlbAdmin+":loadbalancer/gwy/other/1")
	require.NoError(t, err)
	assert.Empty(t, other)

	require.NoError(t, g.svc.MarkServed(t.Context(), g.svcID, id))
	served, err = g.svc.ServedEndpoints(t.Context(), gwlbArnA)
	require.NoError(t, err)
	require.Len(t, served, 1)
	assert.True(t, served[0].Available)

	g.enis.mu.Lock()
	att := g.enis.created[eni]
	g.enis.created[eni] = AttachmentID("vpce-con-other")
	g.enis.mu.Unlock()
	served, err = g.svc.ServedEndpoints(t.Context(), gwlbArnA)
	require.NoError(t, err)
	assert.Empty(t, served, "an interface that does not carry the connection is not served")
	g.enis.mu.Lock()
	g.enis.created[eni] = att
	g.enis.mu.Unlock()

	_, err = g.svc.DeleteVpcEndpoints(t.Context(), &ec2.DeleteVpcEndpointsInput{VpcEndpointIds: aws.StringSlice([]string{id})}, testAccount)
	require.NoError(t, err)
	served, err = g.svc.ServedEndpoints(t.Context(), gwlbArnA)
	require.NoError(t, err)
	assert.Empty(t, served, "a deleting endpoint is not served")
}

func (g *gwlbFixture) reap(t *testing.T) int {
	t.Helper()
	n, err := g.svc.ReapGatewayLoadBalancerEndpoints(t.Context())
	require.NoError(t, err)
	return n
}

func (g *gwlbFixture) hasInterface(eni string) bool {
	g.enis.mu.Lock()
	defer g.enis.mu.Unlock()
	_, ok := g.enis.created[eni]
	return ok
}

func (g *gwlbFixture) releasePort(t *testing.T, id string) {
	t.Helper()
	kv, err := g.js.KeyValue(t.Context(), KVBucketVpcEndpoints)
	require.NoError(t, err)
	require.NoError(t, MarkPortReleased(t.Context(), kv, testAccount, id))
}

// A deleted endpoint keeps its interface and VLAN until the grace has passed
// and network confirms its child port is gone, however long that takes; then
// the interface, the connection with its VLAN, and the record go.
func TestGWLBEndpoint_ReaperFinishesDelete(t *testing.T) {
	g := newGWLBFixture(t, false)
	e := g.createGWLB(t, g.input(subnetA))
	id, eni := aws.StringValue(e.VpcEndpointId), aws.StringValue(e.NetworkInterfaceIds[0])
	vlan := g.connection(t, id).VLAN
	assert.Empty(t, g.del(t, id).Unsuccessful)

	g.clock.advance(gwlbDeleteGrace - time.Second)
	assert.Zero(t, g.reap(t))
	assert.True(t, g.hasInterface(eni), "the interface outlives the delete for the grace")
	assert.Equal(t, "deleting", aws.StringValue(g.describe(t, id).State))

	g.clock.advance(time.Hour)
	assert.Zero(t, g.reap(t), "the child port is not confirmed gone")
	assert.True(t, g.hasInterface(eni))
	require.NotNil(t, g.connection(t, id), "the connection holds the VLAN")

	g.releasePort(t, id)
	assert.Equal(t, 1, g.reap(t))
	assert.False(t, g.hasInterface(eni))
	assert.Nil(t, g.connection(t, id))
	_, err := g.svc.DescribeVpcEndpoints(t.Context(), &ec2.DescribeVpcEndpointsInput{VpcEndpointIds: aws.StringSlice([]string{id})}, testAccount)
	requireCode(t, err, awserrors.ErrorInvalidVpcEndpointIdNotFound, "")

	next := aws.StringValue(g.createGWLB(t, g.input(subnetA)).VpcEndpointId)
	assert.Equal(t, vlan, g.connection(t, next).VLAN, "the deleted endpoint's VLAN is free again")
}

// An interface that no longer carries the endpoint's connection is not the
// reaper's to delete.
func TestGWLBEndpoint_ReaperKeepsAReusedInterface(t *testing.T) {
	g := newGWLBFixture(t, false)
	e := g.createGWLB(t, g.input(subnetA))
	id, eni := aws.StringValue(e.VpcEndpointId), aws.StringValue(e.NetworkInterfaceIds[0])
	g.enis.mu.Lock()
	g.enis.created[eni] = "ela-attach-other"
	g.enis.mu.Unlock()
	assert.Empty(t, g.del(t, id).Unsuccessful)
	g.clock.advance(gwlbDeleteGrace)
	g.releasePort(t, id)
	g.reap(t)
	assert.True(t, g.hasInterface(eni))
}

// A create that failed after its record is finished by the reaper, with the
// same interface and connection a retry would write.
func TestGWLBEndpoint_ReaperFinishesAnInterruptedCreate(t *testing.T) {
	g := newGWLBFixture(t, false)
	g.enis.fail = errors.New("injected interface failure")
	_, err := g.svc.CreateVpcEndpoint(t.Context(), g.input(subnetA), testAccount)
	require.Error(t, err)
	g.enis.fail = nil
	out, err := g.svc.DescribeVpcEndpoints(t.Context(), &ec2.DescribeVpcEndpointsInput{}, testAccount)
	require.NoError(t, err)
	require.Len(t, out.VpcEndpoints, 1)
	id, eni := aws.StringValue(out.VpcEndpoints[0].VpcEndpointId), aws.StringValue(out.VpcEndpoints[0].NetworkInterfaceIds[0])
	assert.Nil(t, g.connection(t, id))

	assert.Zero(t, g.reap(t), "a create may still be in flight inside the grace")
	g.clock.advance(claimGrace)
	assert.Equal(t, 1, g.reap(t))
	assert.True(t, g.hasInterface(eni))
	c := g.connection(t, id)
	require.NotNil(t, c)
	assert.Equal(t, svc.ConnectionPending, c.State)
	assert.Zero(t, g.reap(t), "a finished create is left alone")
}
