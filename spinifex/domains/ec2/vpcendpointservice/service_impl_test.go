package vpcendpointservice

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	owner    = "111111111111"
	consumer = "222222222222"
	lbA      = "arn:aws:elasticloadbalancing:ap-southeast-2:111111111111:loadbalancer/gwy/a/1"
	lbB      = "arn:aws:elasticloadbalancing:ap-southeast-2:111111111111:loadbalancer/gwy/b/2"
)

// fakeLBs holds claims the way the ELBv2 record does: one service per ARN.
type fakeLBs struct {
	zones  map[string]map[string]string
	claims map[string]string
	fail   map[string]error
}

func (f *fakeLBs) ClaimGateway(_ context.Context, _, arn, serviceID string) (map[string]string, error) {
	if err := f.fail[arn]; err != nil {
		return nil, err
	}
	if held := f.claims[arn]; held != "" && held != serviceID {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "LBs are already associated with another VPC Endpoint Service Configuration: %s", arn)
	}
	f.claims[arn] = serviceID
	return f.zones[arn], nil
}

func (f *fakeLBs) ReleaseGateway(_ context.Context, _, arn, serviceID string) error {
	if f.claims[arn] == serviceID {
		delete(f.claims, arn)
	}
	return nil
}

type gate struct{ closed bool }

func (g *gate) admit(context.Context) (func(), bool, error) { return func() {}, !g.closed, nil }
func (g *gate) offered(context.Context) (bool, error)       { return !g.closed, nil }

func newTestService(t *testing.T) (*ServiceImpl, *fakeLBs, *gate) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	store, err := OpenStore(t.Context(), js)
	require.NoError(t, err)
	s := NewServiceImpl(store, "ap-southeast-2")
	s.now = func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	lbs := &fakeLBs{zones: map[string]map[string]string{lbA: {"ap-southeast-2a": "subnet-a"}, lbB: {"ap-southeast-2b": "subnet-b", "ap-southeast-2a": "subnet-c"}},
		claims: map[string]string{}, fail: map[string]error{}}
	g := &gate{}
	s.SetGatewayLoadBalancers(lbs)
	s.SetActivation(g.admit, g.offered)
	return s, lbs, g
}

func create(t *testing.T, s *ServiceImpl, arns ...string) *ec2.ServiceConfiguration {
	t.Helper()
	out, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice(arns), AcceptanceRequired: aws.Bool(true)}, owner)
	require.NoError(t, err)
	return out.ServiceConfiguration
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	require.Error(t, err)
	got, _, _ := awserrors.ResolveErrorDetail(err)
	assert.Equal(t, code, got, err.Error())
}

func TestBelowFeatureLevelActionsDoNotExist(t *testing.T) {
	s, _, g := newTestService(t)
	g.closed = true
	_, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice([]string{lbA})}, owner)
	requireCode(t, err, awserrors.ErrorInvalidAction)
	_, err = s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{}, owner)
	requireCode(t, err, awserrors.ErrorInvalidAction)
	vis, err := s.VisibleServices(t.Context(), owner, "", nil)
	require.NoError(t, err)
	assert.Empty(t, vis)
}

func TestCreateClaimsGatewaysAndProjectsConfiguration(t *testing.T) {
	s, lbs, _ := newTestService(t)
	cfg := create(t, s, lbB, lbA, lbA)
	id := aws.StringValue(cfg.ServiceId)
	assert.Regexp(t, `^vpce-svc-[0-9a-f]{17}$`, id)
	assert.Equal(t, "com.amazonaws.vpce.ap-southeast-2."+id, aws.StringValue(cfg.ServiceName))
	assert.Equal(t, []string{lbA, lbB}, aws.StringValueSlice(cfg.GatewayLoadBalancerArns))
	assert.Equal(t, []string{"ap-southeast-2a", "ap-southeast-2b"}, aws.StringValueSlice(cfg.AvailabilityZones))
	assert.Equal(t, "GatewayLoadBalancer", aws.StringValue(cfg.ServiceType[0].ServiceType))
	assert.Equal(t, "Available", aws.StringValue(cfg.ServiceState))
	assert.True(t, aws.BoolValue(cfg.AcceptanceRequired))
	assert.Equal(t, map[string]string{lbA: id, lbB: id}, lbs.claims)

	out, err := s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{}, owner)
	require.NoError(t, err)
	require.Len(t, out.ServiceConfigurations, 1)
	assert.Equal(t, cfg, out.ServiceConfigurations[0])

	other, err := s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{}, consumer)
	require.NoError(t, err)
	assert.Empty(t, other.ServiceConfigurations)
	_, err = s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{ServiceIds: aws.StringSlice([]string{id})}, consumer)
	requireCode(t, err, awserrors.ErrorInvalidVpcEndpointServiceIdNotFound)
}

func TestCreateRefusesWhatGatewayServicesCannotOffer(t *testing.T) {
	s, lbs, _ := newTestService(t)
	for name, in := range map[string]*ec2.CreateVpcEndpointServiceConfigurationInput{
		"network load balancer": {NetworkLoadBalancerArns: aws.StringSlice([]string{"arn:nlb"})},
		"private dns":           {GatewayLoadBalancerArns: aws.StringSlice([]string{lbA}), PrivateDnsName: aws.String("x.example.com")},
		"ipv6":                  {GatewayLoadBalancerArns: aws.StringSlice([]string{lbA}), SupportedIpAddressTypes: aws.StringSlice([]string{"ipv6"})},
		"no load balancer":      {},
	} {
		_, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), in, owner)
		requireCode(t, err, awserrors.ErrorInvalidParameter)
		assert.Empty(t, lbs.claims, name)
	}
}

// A failed claim releases the claims taken before it and writes no service.
func TestCreateReleasesClaimsWhenOneFails(t *testing.T) {
	s, lbs, _ := newTestService(t)
	lbs.fail[lbB] = awserrors.Errorf(awserrors.ErrorInvalidParameter, "Gateway Load Balancer '%s' is not active.", lbB)
	_, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice([]string{lbA, lbB})}, owner)
	requireCode(t, err, awserrors.ErrorInvalidParameter)
	assert.Empty(t, lbs.claims)
	all, err := s.store.ListServices(t.Context())
	require.NoError(t, err)
	assert.Empty(t, all)
}

func TestSecondServiceForSameGatewayIsRefused(t *testing.T) {
	s, _, _ := newTestService(t)
	create(t, s, lbA)
	_, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice([]string{lbA})}, owner)
	requireCode(t, err, awserrors.ErrorInvalidParameter)
	assert.ErrorContains(t, err, "LBs are already associated with another VPC Endpoint Service Configuration: "+lbA)
}

func connect(t *testing.T, s *ServiceImpl, serviceID, endpointID, state string) {
	t.Helper()
	require.NoError(t, s.store.PutConnection(t.Context(), &ConnectionRecord{ServiceID: serviceID, EndpointID: endpointID,
		EndpointOwner: consumer, State: state, ConnectionID: "vpce-con-" + endpointID}))
}

func TestDeleteKeepsServiceWithActiveConnections(t *testing.T) {
	s, lbs, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA).ServiceId)
	connect(t, s, id, "vpce-1", ConnectionPendingAcceptance)
	out, err := s.DeleteVpcEndpointServiceConfigurations(t.Context(), &ec2.DeleteVpcEndpointServiceConfigurationsInput{ServiceIds: aws.StringSlice([]string{id})}, owner)
	require.NoError(t, err)
	require.Len(t, out.Unsuccessful, 1)
	assert.Equal(t, awserrors.ErrorExistingVpcEndpointConnections, aws.StringValue(out.Unsuccessful[0].Error.Code))
	assert.Equal(t, "Service has existing active VPC Endpoint connections!", aws.StringValue(out.Unsuccessful[0].Error.Message))
	rec, err := s.store.GetService(t.Context(), id)
	require.NoError(t, err)
	assert.NotNil(t, rec)
	assert.Equal(t, id, lbs.claims[lbA])
}

func TestDeleteRemovesServiceThenReleasesClaims(t *testing.T) {
	s, lbs, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA, lbB).ServiceId)
	connect(t, s, id, "vpce-1", ConnectionRejected)
	out, err := s.DeleteVpcEndpointServiceConfigurations(t.Context(), &ec2.DeleteVpcEndpointServiceConfigurationsInput{
		ServiceIds: aws.StringSlice([]string{id, "vpce-svc-00000000000000000"})}, owner)
	require.NoError(t, err)
	require.Len(t, out.Unsuccessful, 1)
	assert.Equal(t, "vpce-svc-00000000000000000", aws.StringValue(out.Unsuccessful[0].ResourceId))
	assert.Equal(t, awserrors.ErrorInvalidVpcEndpointServiceIdNotFound, aws.StringValue(out.Unsuccessful[0].Error.Code))
	exists, err := s.ServiceExists(t.Context(), id)
	require.NoError(t, err)
	assert.False(t, exists)
	assert.Empty(t, lbs.claims)
}

// A provider that rejects its consumers and deletes the service leaves each
// connection, so each consumer endpoint stays rejected until it is deleted.
func TestDeleteKeepsRejectedConnectionUntilConsumerDeletes(t *testing.T) {
	s, _, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA).ServiceId)
	connect(t, s, id, "vpce-1", ConnectionAvailable)
	connect(t, s, id, "vpce-2", ConnectionDeleting)
	rej, err := s.RejectVpcEndpointConnections(t.Context(), &ec2.RejectVpcEndpointConnectionsInput{ServiceId: aws.String(id),
		VpcEndpointIds: aws.StringSlice([]string{"vpce-1"})}, owner)
	require.NoError(t, err)
	require.Empty(t, rej.Unsuccessful)

	out, err := s.DeleteVpcEndpointServiceConfigurations(t.Context(), &ec2.DeleteVpcEndpointServiceConfigurationsInput{ServiceIds: aws.StringSlice([]string{id})}, owner)
	require.NoError(t, err)
	require.Empty(t, out.Unsuccessful)
	c, err := s.Connection(t.Context(), id, "vpce-1")
	require.NoError(t, err)
	require.NotNil(t, c)
	assert.Equal(t, ConnectionRejected, c.State)

	require.NoError(t, s.Disconnect(t.Context(), id, "vpce-1"))
	require.NoError(t, s.Disconnect(t.Context(), id, "vpce-2"))
	conns, err := s.store.ListConnections(t.Context(), id)
	require.NoError(t, err)
	assert.Empty(t, conns)
}

// A load balancer that carries a live connection cannot leave its service:
// its node would stop serving an endpoint that still shows available.
func TestModifyKeepsALoadBalancerWithLiveConnections(t *testing.T) {
	s, lbs, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA, lbB).ServiceId)
	require.NoError(t, s.store.PutConnection(t.Context(), &ConnectionRecord{ServiceID: id, EndpointID: "vpce-1",
		EndpointOwner: consumer, State: ConnectionAvailable, ConnectionID: "vpce-con-1", GatewayLoadBalancerArns: []string{lbA}}))
	_, err := s.ModifyVpcEndpointServiceConfiguration(t.Context(), &ec2.ModifyVpcEndpointServiceConfigurationInput{ServiceId: aws.String(id),
		RemoveGatewayLoadBalancerArns: aws.StringSlice([]string{lbA})}, owner)
	requireCode(t, err, awserrors.ErrorExistingVpcEndpointConnections)
	assert.Equal(t, id, lbs.claims[lbA])

	_, err = s.ModifyVpcEndpointServiceConfiguration(t.Context(), &ec2.ModifyVpcEndpointServiceConfigurationInput{ServiceId: aws.String(id),
		RemoveGatewayLoadBalancerArns: aws.StringSlice([]string{lbB})}, owner)
	require.NoError(t, err)
	assert.NotContains(t, lbs.claims, lbB)
}

func TestModifyMovesGatewaysAndKeepsOne(t *testing.T) {
	s, lbs, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA).ServiceId)
	_, err := s.ModifyVpcEndpointServiceConfiguration(t.Context(), &ec2.ModifyVpcEndpointServiceConfigurationInput{ServiceId: aws.String(id),
		AddGatewayLoadBalancerArns: aws.StringSlice([]string{lbB}), RemoveGatewayLoadBalancerArns: aws.StringSlice([]string{lbA}),
		AcceptanceRequired: aws.Bool(false)}, owner)
	require.NoError(t, err)
	rec, err := s.store.GetService(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []string{lbB}, rec.GatewayLoadBalancerArns)
	assert.False(t, rec.AcceptanceRequired)
	assert.Equal(t, map[string]string{lbB: id}, lbs.claims)

	_, err = s.ModifyVpcEndpointServiceConfiguration(t.Context(), &ec2.ModifyVpcEndpointServiceConfigurationInput{ServiceId: aws.String(id),
		RemoveGatewayLoadBalancerArns: aws.StringSlice([]string{lbB})}, owner)
	requireCode(t, err, awserrors.ErrorInvalidParameter)
	assert.Equal(t, map[string]string{lbB: id}, lbs.claims)

	_, err = s.ModifyVpcEndpointServiceConfiguration(t.Context(), &ec2.ModifyVpcEndpointServiceConfigurationInput{ServiceId: aws.String(id)}, consumer)
	requireCode(t, err, awserrors.ErrorInvalidVpcEndpointServiceIdNotFound)
}

func TestPermissionsAllowPrincipalsToSeeService(t *testing.T) {
	s, _, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA).ServiceId)
	vis, err := s.VisibleServices(t.Context(), consumer, "", nil)
	require.NoError(t, err)
	assert.Empty(t, vis)

	principal := "arn:aws:iam::" + consumer + ":root"
	out, err := s.ModifyVpcEndpointServicePermissions(t.Context(), &ec2.ModifyVpcEndpointServicePermissionsInput{ServiceId: aws.String(id),
		AddAllowedPrincipals: aws.StringSlice([]string{principal})}, owner)
	require.NoError(t, err)
	require.Len(t, out.AddedPrincipals, 1)
	assert.Equal(t, "Account", aws.StringValue(out.AddedPrincipals[0].PrincipalType))
	assert.Regexp(t, `^vpce-spn-[0-9a-f]{17}$`, aws.StringValue(out.AddedPrincipals[0].ServicePermissionId))

	again, err := s.ModifyVpcEndpointServicePermissions(t.Context(), &ec2.ModifyVpcEndpointServicePermissionsInput{ServiceId: aws.String(id),
		AddAllowedPrincipals: aws.StringSlice([]string{principal})}, owner)
	require.NoError(t, err)
	assert.Empty(t, again.AddedPrincipals)

	perms, err := s.DescribeVpcEndpointServicePermissions(t.Context(), &ec2.DescribeVpcEndpointServicePermissionsInput{ServiceId: aws.String(id)}, owner)
	require.NoError(t, err)
	require.Len(t, perms.AllowedPrincipals, 1)
	assert.Equal(t, out.AddedPrincipals[0].ServicePermissionId, perms.AllowedPrincipals[0].ServicePermissionId)

	vis, err = s.VisibleServices(t.Context(), consumer, "", nil)
	require.NoError(t, err)
	require.Len(t, vis, 1)
	assert.Equal(t, owner, aws.StringValue(vis[0].Owner))
	assert.Equal(t, id, aws.StringValue(vis[0].ServiceId))
	vis, err = s.VisibleServices(t.Context(), "333333333333", "", nil)
	require.NoError(t, err)
	assert.Empty(t, vis)
	name := aws.StringValue(serviceNameOf(t, s, id))
	vis, err = s.VisibleServices(t.Context(), consumer, "", []string{name, name + "x"})
	require.NoError(t, err)
	require.Len(t, vis, 1)
	assert.Equal(t, id, aws.StringValue(vis[0].ServiceId))
	vis, err = s.VisibleServices(t.Context(), "333333333333", "", []string{name})
	require.NoError(t, err)
	assert.Empty(t, vis)

	_, err = s.ModifyVpcEndpointServicePermissions(t.Context(), &ec2.ModifyVpcEndpointServicePermissionsInput{ServiceId: aws.String(id),
		RemoveAllowedPrincipals: aws.StringSlice([]string{principal})}, owner)
	require.NoError(t, err)
	vis, err = s.VisibleServices(t.Context(), consumer, "", nil)
	require.NoError(t, err)
	assert.Empty(t, vis)
}

func TestAcceptAndRejectMoveConnectionStates(t *testing.T) {
	s, _, _ := newTestService(t)
	id := aws.StringValue(create(t, s, lbA).ServiceId)
	connect(t, s, id, "vpce-1", ConnectionPendingAcceptance)
	connect(t, s, id, "vpce-2", ConnectionRejected)

	acc, err := s.AcceptVpcEndpointConnections(t.Context(), &ec2.AcceptVpcEndpointConnectionsInput{ServiceId: aws.String(id),
		VpcEndpointIds: aws.StringSlice([]string{"vpce-1", "vpce-2", "vpce-9"})}, owner)
	require.NoError(t, err)
	codes := map[string]string{}
	for _, u := range acc.Unsuccessful {
		codes[aws.StringValue(u.ResourceId)] = aws.StringValue(u.Error.Code)
	}
	assert.Equal(t, map[string]string{"vpce-2": awserrors.ErrorInvalidStateTransition, "vpce-9": awserrors.ErrorInvalidVpcEndpointIdNotFound}, codes)

	rej, err := s.RejectVpcEndpointConnections(t.Context(), &ec2.RejectVpcEndpointConnectionsInput{ServiceId: aws.String(id),
		VpcEndpointIds: aws.StringSlice([]string{"vpce-2"})}, owner)
	require.NoError(t, err)
	assert.Empty(t, rej.Unsuccessful)

	out, err := s.DescribeVpcEndpointConnections(t.Context(), &ec2.DescribeVpcEndpointConnectionsInput{}, owner)
	require.NoError(t, err)
	states := map[string]string{}
	for _, c := range out.VpcEndpointConnections {
		states[aws.StringValue(c.VpcEndpointId)] = aws.StringValue(c.VpcEndpointState)
	}
	assert.Equal(t, map[string]string{"vpce-1": ConnectionPending, "vpce-2": ConnectionRejected}, states)

	filtered, err := s.DescribeVpcEndpointConnections(t.Context(), &ec2.DescribeVpcEndpointConnectionsInput{
		Filters: []*ec2.Filter{{Name: aws.String("vpc-endpoint-state"), Values: aws.StringSlice([]string{ConnectionPending})}}}, owner)
	require.NoError(t, err)
	require.Len(t, filtered.VpcEndpointConnections, 1)
	assert.Equal(t, "vpce-1", aws.StringValue(filtered.VpcEndpointConnections[0].VpcEndpointId))

	_, err = s.AcceptVpcEndpointConnections(t.Context(), &ec2.AcceptVpcEndpointConnectionsInput{ServiceId: aws.String(id),
		VpcEndpointIds: aws.StringSlice([]string{"vpce-1"})}, consumer)
	requireCode(t, err, awserrors.ErrorInvalidVpcEndpointServiceIdNotFound)
}

// A service-id filter reads the named services and still shows only the caller's own.
func TestDescribeConnectionsByServiceID(t *testing.T) {
	s, _, _ := newTestService(t)
	mine := aws.StringValue(create(t, s, lbA).ServiceId)
	other := aws.StringValue(create(t, s, lbB).ServiceId)
	connect(t, s, mine, "vpce-1", ConnectionAvailable)
	connect(t, s, other, "vpce-2", ConnectionAvailable)
	_, err := s.store.UpdateService(t.Context(), other, func(r *ServiceRecord) (bool, error) {
		r.AccountID = consumer
		return true, nil
	})
	require.NoError(t, err)

	byID := func(ids ...string) []string {
		out, err := s.DescribeVpcEndpointConnections(t.Context(), &ec2.DescribeVpcEndpointConnectionsInput{
			Filters: []*ec2.Filter{{Name: aws.String("service-id"), Values: aws.StringSlice(ids)}}}, owner)
		require.NoError(t, err)
		var got []string
		for _, c := range out.VpcEndpointConnections {
			got = append(got, aws.StringValue(c.VpcEndpointId))
		}
		return got
	}
	assert.Equal(t, []string{"vpce-1"}, byID(mine))
	assert.Empty(t, byID(other))
	assert.Equal(t, []string{"vpce-1"}, byID(mine, other, "vpce-svc-missing"))
}

func TestDescribeFiltersByTag(t *testing.T) {
	s, _, _ := newTestService(t)
	out, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice([]string{lbA}),
		TagSpecifications: []*ec2.TagSpecification{{ResourceType: aws.String("vpc-endpoint-service"),
			Tags: []*ec2.Tag{{Key: aws.String("team"), Value: aws.String("net")}}}}}, owner)
	require.NoError(t, err)
	create(t, s, lbB)
	got, err := s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{
		Filters: []*ec2.Filter{{Name: aws.String("tag:team"), Values: aws.StringSlice([]string{"net"})}}}, owner)
	require.NoError(t, err)
	require.Len(t, got.ServiceConfigurations, 1)
	assert.Equal(t, out.ServiceConfiguration.ServiceId, got.ServiceConfigurations[0].ServiceId)
}

// A create whose claims took past the publish budget writes no service and
// releases its claims, because another create may now take them.
func TestCreateService_SlowClaimsPublishNothing(t *testing.T) {
	s, lbs, _ := newTestService(t)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time {
		at = at.Add(claimPublishBudget)
		return at
	}
	_, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), &ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: aws.StringSlice([]string{lbA})}, owner)
	require.Error(t, err)
	assert.Empty(t, lbs.claims)
	out, err := s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{}, owner)
	require.NoError(t, err)
	assert.Empty(t, out.ServiceConfigurations)
}

// A create retried with its ClientToken after a lost reply returns the
// service the first request wrote; a changed request with the token fails.
func TestCreateService_ClientTokenReplay(t *testing.T) {
	s, lbs, _ := newTestService(t)
	in := &ec2.CreateVpcEndpointServiceConfigurationInput{GatewayLoadBalancerArns: aws.StringSlice([]string{lbA}), ClientToken: aws.String("tok-1")}
	first, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), in, owner)
	require.NoError(t, err)
	again, err := s.CreateVpcEndpointServiceConfiguration(t.Context(), in, owner)
	require.NoError(t, err)
	assert.Equal(t, first.ServiceConfiguration.ServiceId, again.ServiceConfiguration.ServiceId)
	assert.Equal(t, "tok-1", aws.StringValue(again.ClientToken))
	assert.Len(t, lbs.claims, 1)

	changed := &ec2.CreateVpcEndpointServiceConfigurationInput{GatewayLoadBalancerArns: aws.StringSlice([]string{lbA}),
		AcceptanceRequired: aws.Bool(true), ClientToken: aws.String("tok-1")}
	_, err = s.CreateVpcEndpointServiceConfiguration(t.Context(), changed, owner)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorIdempotentParameterMismatch, err.Error())

	out, err := s.DescribeVpcEndpointServiceConfigurations(t.Context(), &ec2.DescribeVpcEndpointServiceConfigurationsInput{}, owner)
	require.NoError(t, err)
	assert.Len(t, out.ServiceConfigurations, 1)
}

func serviceNameOf(t *testing.T, s *ServiceImpl, id string) *string {
	t.Helper()
	rec, err := s.store.GetService(t.Context(), id)
	require.NoError(t, err)
	return aws.String(rec.ServiceName)
}
