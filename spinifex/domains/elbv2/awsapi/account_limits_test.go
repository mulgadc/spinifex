package awsapi_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	elbv2awsapi "github.com/mulgadc/spinifex/spinifex/domains/elbv2/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// describeLimits calls DescribeAccountLimits and requires it to succeed.
func describeLimits(t *testing.T, input *elbv2.DescribeAccountLimitsInput, loadBalancerLimit int) elbv2.DescribeAccountLimitsOutput {
	t.Helper()
	out, err := elbv2awsapi.DescribeAccountLimits(input, loadBalancerLimit)
	require.NoError(t, err)
	return *out
}

// limitsByName indexes one response so a case can assert on the entry it cares
// about without depending on the order the table is written in.
func limitsByName(t *testing.T, out elbv2.DescribeAccountLimitsOutput) map[string]*elbv2.Limit {
	t.Helper()
	byName := make(map[string]*elbv2.Limit, len(out.Limits))
	for _, limit := range out.Limits {
		require.NotNil(t, limit.Name)
		byName[*limit.Name] = limit
	}
	require.Len(t, byName, len(out.Limits), "a limit name must not be reported twice")
	return byName
}

// A caller that reads limits before provisioning must find every name AWS
// returns, because a missing entry sends it back to its own assumption.
func TestDescribeAccountLimitsReportsEveryName(t *testing.T) {
	out := describeLimits(t, &elbv2.DescribeAccountLimitsInput{}, 50)
	byName := limitsByName(t, out)

	for _, name := range []string{
		"application-load-balancers",
		"network-load-balancers",
		"target-groups",
		"target-groups-per-application-load-balancer",
		"target-groups-per-action-on-application-load-balancer",
		"target-groups-per-action-on-network-load-balancer",
		"listeners-per-application-load-balancer",
		"listeners-per-network-load-balancer",
		"rules-per-application-load-balancer",
		"condition-values-per-alb-rule",
		"condition-wildcards-per-alb-rule",
		"targets-per-application-load-balancer",
		"targets-per-network-load-balancer",
		"targets-per-availability-zone-per-network-load-balancer",
		"certificates-per-application-load-balancer",
		"certificates-per-network-load-balancer",
		"gateway-load-balancers",
		"gateway-load-balancers-per-vpc",
		"geneve-target-groups",
		"targets-per-availability-zone-per-gateway-load-balancer",
		"gateway-load-balancer-capacity-units",
	} {
		limit, ok := byName[name]
		require.True(t, ok, "limit %q is missing from the response", name)
		require.NotNil(t, limit.Max, "limit %q reports no maximum", name)
		assert.NotEmpty(t, *limit.Max)
	}
}

// The whole point of sourcing from the quota service: the reported cap is the
// one CreateLoadBalancer enforces, for every load balancer type.
func TestDescribeAccountLimitsReportsTheEnforcedCap(t *testing.T) {
	byName := limitsByName(t, describeLimits(t, &elbv2.DescribeAccountLimitsInput{}, 7))

	assert.Equal(t, "7", aws.StringValue(byName["application-load-balancers"].Max))
	assert.Equal(t, "7", aws.StringValue(byName["network-load-balancers"].Max))
	assert.Equal(t, "7", aws.StringValue(byName["gateway-load-balancers"].Max))

	// A limit with no counterpart in the quota service keeps its AWS default.
	assert.Equal(t, "3000", aws.StringValue(byName["target-groups"].Max))
	// The gateway limits AWS reported; capacity units are 0 there as well.
	assert.Equal(t, "100", aws.StringValue(byName["geneve-target-groups"].Max))
	assert.Equal(t, "300", aws.StringValue(byName["targets-per-availability-zone-per-gateway-load-balancer"].Max))
	assert.Equal(t, "0", aws.StringValue(byName["gateway-load-balancer-capacity-units"].Max))
}

// An uncapped account reports no maximum rather than a number that would cap a
// caller which has no cap.
func TestDescribeAccountLimitsOmitsMaxWhenUnlimited(t *testing.T) {
	byName := limitsByName(t, describeLimits(t, &elbv2.DescribeAccountLimitsInput{}, -1))

	assert.Nil(t, byName["application-load-balancers"].Max)
	assert.Nil(t, byName["network-load-balancers"].Max)
	assert.Equal(t, "3000", aws.StringValue(byName["target-groups"].Max))
}

// A walk by PageSize follows NextMarker to every limit exactly once.
func TestDescribeAccountLimitsPagesByMarker(t *testing.T) {
	all := describeLimits(t, &elbv2.DescribeAccountLimitsInput{}, 50)
	require.Nil(t, all.NextMarker)

	input := &elbv2.DescribeAccountLimitsInput{PageSize: aws.Int64(5)}
	var seen []string
	for range len(all.Limits) {
		out := describeLimits(t, input, 50)
		for _, limit := range out.Limits {
			seen = append(seen, aws.StringValue(limit.Name))
		}
		if out.NextMarker == nil {
			break
		}
		require.Len(t, out.Limits, 5, "every page before the last is full")
		input.Marker = out.NextMarker
	}
	assert.Len(t, seen, len(all.Limits))
	assert.ElementsMatch(t, seen, slices.Collect(maps.Keys(limitsByName(t, all))))
}

// PageSize outside 1-400 and a marker the service did not issue are refused.
func TestDescribeAccountLimitsRefusesBadPaging(t *testing.T) {
	for _, input := range []*elbv2.DescribeAccountLimitsInput{
		{PageSize: aws.Int64(0)},
		{PageSize: aws.Int64(401)},
		{Marker: aws.String("2")},
	} {
		_, err := elbv2awsapi.DescribeAccountLimits(input, 50)
		code, _, ok := awserrors.ResolveErrorDetail(err)
		require.True(t, ok, "unresolvable error %v", err)
		assert.Equal(t, awserrors.ErrorValidationError, code, input)
	}
}

// A returned pointer must not be shared across calls, or one caller's response
// could be mutated by another's.
func TestDescribeAccountLimitsDoesNotShareEntries(t *testing.T) {
	first := describeLimits(t, &elbv2.DescribeAccountLimitsInput{}, 50)
	second := describeLimits(t, &elbv2.DescribeAccountLimitsInput{}, 50)

	require.NotEmpty(t, first.Limits)
	for i := range first.Limits {
		assert.NotSame(t, first.Limits[i], second.Limits[i])
	}
}
