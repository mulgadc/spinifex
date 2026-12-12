package instance

//test:in-package — uses startTestNATSServer and subscribeAsNode, the node
// stubs the DescribeInstanceTypes tests in this package share.

import (
	"context"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func twoNodeAvailability(t *testing.T, n2Reply []byte) InstanceTypeAvailability {
	t.Helper()
	_, nc := startTestNATSServer(t)
	subscribeAsNode(t, nc, "ec2.DescribeInstanceTypes", "n1", instanceTypesPayload(t, "t3.micro"))
	subscribeAsNode(t, nc, "ec2.DescribeInstanceTypes", "n2", n2Reply)
	return InstanceTypeAvailability{NATS: nc, NodeIDs: func() []string { return []string{"n1", "n2"} }}
}

func TestInstanceTypeAvailability_RunningTypesIsTheUnionOfEveryNode(t *testing.T) {
	t.Parallel()
	a := twoNodeAvailability(t, instanceTypesPayload(t, "t4g.micro", "t3.micro"))
	running, err := a.RunningTypes(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"t3.micro": true, "t4g.micro": true}, running)
}

func TestInstanceTypeAvailability_RunningTypesWithNoAnswerIsAnError(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := InstanceTypeAvailability{NATS: nc}.RunningTypes(ctx)
	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
}

func TestInstanceTypeAvailability_RunsOnAnyNode(t *testing.T) {
	t.Parallel()
	a := twoNodeAvailability(t, instanceTypesPayload(t, "t4g.micro"))
	for _, instanceType := range []string{"t3.micro", "t4g.micro"} {
		runs, err := a.Runs(context.Background(), instanceType)
		require.NoError(t, err, instanceType)
		assert.True(t, runs, instanceType)
	}
}

// Absence is confirmed only when every configured node answered.
func TestInstanceTypeAvailability_AbsentWhenEveryNodeAnswered(t *testing.T) {
	t.Parallel()
	a := twoNodeAvailability(t, instanceTypesPayload(t, "t4g.micro"))
	runs, err := a.Runs(context.Background(), "m5.large")
	require.NoError(t, err)
	assert.False(t, runs)
}

// A node that fails may run the type, so the answer stays retryable.
func TestInstanceTypeAvailability_PartialReplyIsServiceUnavailable(t *testing.T) {
	t.Parallel()
	a := twoNodeAvailability(t, awserrors.GenerateErrorPayload("InternalError"))
	_, err := a.Runs(context.Background(), "m5.large")
	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
	_, hasRetry := awserrors.ResolveRetryAfter(err)
	assert.True(t, hasRetry)
}

// With no configured node set absence cannot be proven, so it is never claimed.
func TestInstanceTypeAvailability_NoNodeSetNeverConfirmsAbsence(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)
	subscribeAsNode(t, nc, "ec2.DescribeInstanceTypes", "n1", instanceTypesPayload(t, "t3.micro"))
	_, err := InstanceTypeAvailability{NATS: nc}.Runs(context.Background(), "m5.large")
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorServiceUnavailable), "err %v", err)
}
