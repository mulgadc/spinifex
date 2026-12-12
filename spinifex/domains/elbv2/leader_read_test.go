package elbv2

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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
	get := svc.store.pointGet
	svc.store.pointGet = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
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

// A config rebuild reads one record for each stored relationship, so it keeps
// its replica reads: each fan-out stores the new config with no leader read.
func TestConfigRebuildFanOuts_SendNoLeaderRead(t *testing.T) {
	fanOuts := map[string]func(ctx context.Context, svc *ELBv2ServiceImpl) error{
		"health change": func(ctx context.Context, svc *ELBv2ServiceImpl) error {
			svc.reRenderForTargetGroups(ctx, []string{"tg-rr"})
			return nil
		},
		"target change": func(ctx context.Context, svc *ELBv2ServiceImpl) error {
			return svc.updateStoredConfigForTargetGroup(ctx, rerenderTGArn)
		},
	}
	for name, fanOut := range fanOuts {
		t.Run(name, func(t *testing.T) {
			svc := setupRerender(t, "lb-scan-a", "lb-scan-b")
			ctx := t.Context()
			_, err := svc.store.UpdateTargetGroup(ctx, "tg-rr", func(tg *TargetGroupRecord) (bool, error) {
				tg.Targets[1].HealthState = TargetHealthUnhealthy
				return true, nil
			})
			require.NoError(t, err)
			before, err := svc.store.GetLoadBalancer(ctx, "lb-scan-a")
			require.NoError(t, err)

			subjects := elbv2APISubjects(t, svc.nc, func() { require.NoError(t, fanOut(ctx, svc)) })
			assert.NotEmpty(t, subjects)
			assert.NotContains(t, subjects, elbv2LeaderGet)

			after, err := svc.store.GetLoadBalancer(ctx, "lb-scan-a")
			require.NoError(t, err)
			assert.NotEqual(t, before.ConfigHash, after.ConfigHash, "the rebuild stored the new config")
		})
	}
}

// A call that has stored its change finds the load balancer to rebuild with
// replica reads, so a stream with no leader cannot skip the rebuild.
func TestPostChangeReloads_SendNoLeaderReadAfterTheChange(t *testing.T) {
	calls := map[string]func(ctx context.Context, svc *ELBv2ServiceImpl, listener, rule *string) error{
		"DeleteListener": func(ctx context.Context, svc *ELBv2ServiceImpl, listener, _ *string) error {
			_, err := svc.DeleteListener(ctx, &elbv2.DeleteListenerInput{ListenerArn: listener}, testAccountID)
			return err
		},
		"SetRulePriorities": func(ctx context.Context, svc *ELBv2ServiceImpl, _, rule *string) error {
			_, err := svc.SetRulePriorities(ctx, &elbv2.SetRulePrioritiesInput{
				RulePriorities: []*elbv2.RulePriorityPair{{RuleArn: rule, Priority: aws.Int64(20)}},
			}, testAccountID)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			svc := setupTestService(t)
			ctx := t.Context()
			tgOut, err := svc.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{Name: aws.String("post-tg")}, testAccountID)
			require.NoError(t, err)
			lbOut, err := svc.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{Name: aws.String("post-lb")}, testAccountID)
			require.NoError(t, err)
			actions := forwardTo(tgOut.TargetGroups[0].TargetGroupArn)
			lOut, err := svc.CreateListener(ctx, &elbv2.CreateListenerInput{
				LoadBalancerArn: lbOut.LoadBalancers[0].LoadBalancerArn, Protocol: aws.String("HTTP"), Port: aws.Int64(80), DefaultActions: actions,
			}, testAccountID)
			require.NoError(t, err)
			rOut, err := svc.CreateRule(ctx, &elbv2.CreateRuleInput{
				ListenerArn: lOut.Listeners[0].ListenerArn,
				Priority:    aws.Int64(10),
				Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: []*string{aws.String("/a/*")}}},
				Actions:     actions,
			}, testAccountID)
			require.NoError(t, err)

			sub, err := svc.nc.SubscribeSync(">")
			require.NoError(t, err)
			defer func() { _ = sub.Unsubscribe() }()
			require.NoError(t, svc.nc.Flush())
			require.NoError(t, call(ctx, svc, lOut.Listeners[0].ListenerArn, rOut.Rules[0].RuleArn))
			require.NoError(t, svc.nc.Flush())

			n, _, err := sub.Pending()
			require.NoError(t, err)
			wrote, readsAfter := false, 0
			for range n {
				msg, err := sub.NextMsg(time.Second)
				require.NoError(t, err)
				switch {
				case strings.HasPrefix(msg.Subject, "$KV."+KVBucketELBv2+"."):
					wrote = true
				case wrote && strings.HasPrefix(msg.Subject, "$JS.API.DIRECT.GET.KV_"+KVBucketELBv2):
					readsAfter++
				case wrote:
					assert.NotEqual(t, elbv2LeaderGet, msg.Subject, "a leader read follows the stored change")
				}
			}
			require.True(t, wrote, "the call stored a change")
			assert.Positive(t, readsAfter, "the reload read its records after the change")
		})
	}
}
