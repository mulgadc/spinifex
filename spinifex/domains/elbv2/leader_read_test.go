package elbv2

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failLeaderReads makes each leader read of a key with prefix fail, as a
// stream with no leader does.
func failLeaderReads(svc *ELBv2ServiceImpl, prefix string) {
	get := svc.store.leaderGet
	svc.store.leaderGet = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		if strings.HasPrefix(key, prefix) {
			return nil, errors.New("no stream leader")
		}
		return get(ctx, key)
	}
}

// A leader read that fails is a server error. It is never a not-found answer,
// and no listener is stored.
func TestCreateListener_FailedLeaderReadIsAServerError(t *testing.T) {
	svc := setupTestService(t)
	ctx := t.Context()
	tgOut, err := svc.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{Name: aws.String("err-tg")}, testAccountID)
	require.NoError(t, err)
	lbOut, err := svc.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{Name: aws.String("err-lb")}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	failLeaderReads(svc, KeyPrefixLB)
	_, err = svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lbArn, Protocol: aws.String("HTTP"), Port: aws.Int64(80), DefaultActions: forwardTo(tgOut.TargetGroups[0].TargetGroupArn),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServerInternal)
	assert.Equal(t, 500, awserrors.HTTPStatusForError(err))

	listeners, err := svc.store.ListListenersByLB(ctx, *lbArn)
	require.NoError(t, err)
	assert.Empty(t, listeners)
}

// A config rebuild that cannot read a target group fails and leaves the stored
// config, so the agent never gets a config with no backends for a live listener.
func TestUpdateStoredConfig_FailedTargetGroupReadKeepsTheStoredConfig(t *testing.T) {
	svc := setupRerender(t, "lb-keep")
	ctx := t.Context()
	before, err := svc.store.GetLoadBalancer(ctx, "lb-keep")
	require.NoError(t, err)
	require.Contains(t, before.ConfigText, "10.0.1.10", "the stored config has the backend")

	failLeaderReads(svc, KeyPrefixTG)
	require.Error(t, svc.updateStoredConfig(ctx, before))

	after, err := svc.store.GetLoadBalancer(ctx, "lb-keep")
	require.NoError(t, err)
	assert.Equal(t, before.ConfigHash, after.ConfigHash)
	assert.Equal(t, before.ConfigText, after.ConfigText)
}

// The re-render that follows a target group change scans every load balancer.
// It keeps its replica reads: it stores the new config with no leader read.
func TestReRenderForTargetGroups_SendsNoLeaderRead(t *testing.T) {
	svc := setupRerender(t, "lb-scan-a", "lb-scan-b")
	ctx := t.Context()
	_, err := svc.store.UpdateTargetGroup(ctx, "tg-rr", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets[1].HealthState = TargetHealthUnhealthy
		return true, nil
	})
	require.NoError(t, err)
	before, err := svc.store.GetLoadBalancer(ctx, "lb-scan-a")
	require.NoError(t, err)

	subjects := elbv2APISubjects(t, svc.nc, func() { svc.reRenderForTargetGroups(ctx, []string{"tg-rr"}) })
	assert.NotEmpty(t, subjects)
	assert.NotContains(t, subjects, elbv2LeaderGet)

	after, err := svc.store.GetLoadBalancer(ctx, "lb-scan-a")
	require.NoError(t, err)
	assert.NotEqual(t, before.ConfigHash, after.ConfigHash, "the re-render stored the new config")
}
