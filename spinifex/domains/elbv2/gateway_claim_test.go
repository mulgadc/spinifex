package elbv2

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claimableGateway creates a gateway in subnet and marks it active.
func claimableGateway(t *testing.T, svc *ELBv2ServiceImpl, name, subnet string) string {
	t.Helper()
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput(name, subnet), testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)
	_, err = svc.store.UpdateLoadBalancer(context.Background(), arn[strings.LastIndex(arn, "/")+1:], func(r *LoadBalancerRecord) (bool, error) {
		r.State = StateActive
		return true, nil
	})
	require.NoError(t, err)
	return arn
}

func TestClaimGateway_OneServicePerGateway(t *testing.T) {
	t.Parallel()
	svc, _, _, subA1, _, _ := setupGatewayService(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc.claimClock = func() time.Time { return now }
	live := map[string]bool{"vpce-svc-1": true}
	svc.SetEndpointServiceLookup(func(_ context.Context, id string) (bool, error) { return live[id], nil })
	arn := claimableGateway(t, svc, "gw", subA1)

	zones, err := svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"us-east-1a": subA1}, zones)
	_, err = svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-1")
	require.NoError(t, err, "a repeated claim by the holder is accepted")

	_, err = svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-2")
	requireAWSError(t, err, awserrors.ErrorInvalidParameter, "LBs are already associated with another VPC Endpoint Service Configuration: "+arn)

	require.NoError(t, svc.ReleaseGateway(context.Background(), testAccountID, arn, "vpce-svc-2"))
	_, err = svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-2")
	require.Error(t, err, "a release by another service leaves the claim")

	// A claim whose service no longer exists holds nothing after the grace.
	live["vpce-svc-1"] = false
	now = now.Add(GatewayClaimGrace)
	_, err = svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-2")
	require.NoError(t, err)
}

func TestClaimGateway_Refusals(t *testing.T) {
	t.Parallel()
	svc, _, _, subA1, subA2, _ := setupGatewayService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("prov", subA1), testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	provisioning := aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)
	active := claimableGateway(t, svc, "gw", subA2)

	_, err = svc.ClaimGateway(context.Background(), testAccountID, provisioning, "vpce-svc-1")
	requireAWSError(t, err, awserrors.ErrorInvalidParameter, "Gateway Load Balancer '"+provisioning+"' is not active.")
	_, err = svc.ClaimGateway(context.Background(), "999999999999", active, "vpce-svc-1")
	requireAWSError(t, err, awserrors.ErrorInvalidParameter, "Gateway Load Balancer '"+active+"' was not found.")
}

// A gateway held by a live endpoint service cannot be deleted; once the
// service is gone the delete goes on.
func TestDeleteLoadBalancer_GatewayHeldByEndpointService(t *testing.T) {
	t.Parallel()
	svc, _, _, subA1, _, _ := setupGatewayService(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc.claimClock = func() time.Time { return now }
	live := map[string]bool{"vpce-svc-1": true}
	svc.SetEndpointServiceLookup(func(_ context.Context, id string) (bool, error) { return live[id], nil })
	arn := claimableGateway(t, svc, "gw", subA1)
	_, err := svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-1")
	require.NoError(t, err)

	_, err = svc.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(arn)}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorELBv2ResourceInUse,
		"Load balancer '"+arn+"' cannot be deleted because it is currently associated with another service")
	assert.NotNil(t, describeLB(t, svc, arn))

	live["vpce-svc-1"] = false
	now = now.Add(GatewayClaimGrace)
	_, err = svc.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(arn)}, testAccountID)
	require.NoError(t, err)
}

// A claim whose service is not written yet holds through the grace, so a
// concurrent create cannot take the load balancer; after it, the claim is stale.
func TestClaimGateway_UnpublishedClaimHoldsThroughTheGrace(t *testing.T) {
	t.Parallel()
	svc, _, _, subA1, _, _ := setupGatewayService(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc.claimClock = func() time.Time { return now }
	svc.SetEndpointServiceLookup(func(context.Context, string) (bool, error) { return false, nil })
	arn := claimableGateway(t, svc, "gw", subA1)

	_, err := svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-1")
	require.NoError(t, err)
	_, err = svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-2")
	requireAWSError(t, err, awserrors.ErrorInvalidParameter, "LBs are already associated with another VPC Endpoint Service Configuration: "+arn)
	_, err = svc.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(arn)}, testAccountID)
	require.Error(t, err, "a claim inside the grace also holds the load balancer")

	now = now.Add(GatewayClaimGrace)
	_, err = svc.ClaimGateway(context.Background(), testAccountID, arn, "vpce-svc-2")
	require.NoError(t, err)
}
