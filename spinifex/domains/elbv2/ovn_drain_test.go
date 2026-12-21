package elbv2

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var drainEpoch = time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)

type drainEnv struct {
	*intentEnv

	now time.Time
}

// newDrainEnv builds an OVN load balancer whose listener forwards to an ip
// target group with two healthy targets, with the drain delay in seconds.
func newDrainEnv(t *testing.T, delay string) *drainEnv {
	t.Helper()
	e := &drainEnv{intentEnv: newIntentEnv(t), now: drainEpoch}
	e.svc.clock = func() time.Time { return e.now }
	ctx := context.Background()
	tg := intentTG(intentTGArn, map[string]string{AttrCrossZone: "true", attrDeregistrationDelay: delay},
		intentTarget("10.0.1.5", 80), intentTarget("10.0.1.6", 80))
	tg.TargetType = "ip"
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, tg))
	require.NoError(t, e.svc.store.PutDependencyKeys(ctx, "l1", dependencyTargetGroup, []string{tg.TargetGroupID}))
	return e
}

func (e *drainEnv) deregister(t *testing.T, ip string) {
	t.Helper()
	_, err := e.svc.DeregisterTargets(context.Background(), &elbv2.DeregisterTargetsInput{
		TargetGroupArn: aws.String(intentTGArn),
		Targets:        []*elbv2.TargetDescription{{Id: aws.String(ip), Port: aws.Int64(80)}},
	}, testAccountID)
	require.NoError(t, err)
}

func (e *drainEnv) health(t *testing.T) map[string]string {
	t.Helper()
	out, err := e.svc.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(intentTGArn)}, testAccountID)
	require.NoError(t, err)
	got := map[string]string{}
	for _, d := range out.TargetHealthDescriptions {
		got[aws.StringValue(d.Target.Id)] = aws.StringValue(d.TargetHealth.State) + "/" + aws.StringValue(d.TargetHealth.Reason)
	}
	return got
}

// Verifies: ADR-0020:S9
// A deregistered target leaves the serving rows at once and stays draining until the delay has passed.
func TestADR0020S9_DeregisteredTargetDrainsForTheDelay(t *testing.T) {
	e := newDrainEnv(t, "300")
	ctx := context.Background()
	e.rec.pass(ctx)
	require.Equal(t, []string{"10.0.1.5", "10.0.1.6"}, e.backends(t, 443))

	e.deregister(t, "10.0.1.5")
	assert.Equal(t, "draining/Target.DeregistrationInProgress", e.health(t)["10.0.1.5"])
	e.rec.pass(ctx)
	assert.Equal(t, []string{"10.0.1.6"}, e.backends(t, 443), "a draining target takes no new flow")

	e.now = drainEpoch.Add(300*time.Second - time.Second)
	e.rec.pass(ctx)
	assert.Equal(t, "draining/Target.DeregistrationInProgress", e.health(t)["10.0.1.5"], "the target drains for the whole delay")

	e.now = drainEpoch.Add(300 * time.Second)
	e.rec.pass(ctx)
	assert.NotContains(t, e.health(t), "10.0.1.5")
	assert.Contains(t, e.health(t), "10.0.1.6")
}

// Verifies: ADR-0020:S9
// The drain start is stored on the target, so a new leader removes it at the same time.
func TestADR0020S9_NewLeaderKeepsTheDrainDeadline(t *testing.T) {
	e := newDrainEnv(t, "60")
	ctx := context.Background()
	e.deregister(t, "10.0.1.5")

	next := &nlbIntentReconciler{svc: e.svc, subnets: e.subnets, confirm: func(context.Context) error { return nil }}
	e.now = drainEpoch.Add(59 * time.Second)
	next.pass(ctx)
	assert.Contains(t, e.health(t), "10.0.1.5")
	e.now = drainEpoch.Add(60 * time.Second)
	next.pass(ctx)
	assert.NotContains(t, e.health(t), "10.0.1.5")
}

func TestNLBDrain_ZeroDelayRemovesAtTheNextPass(t *testing.T) {
	e := newDrainEnv(t, "0")
	e.deregister(t, "10.0.1.5")
	assert.Equal(t, "draining/Target.DeregistrationInProgress", e.health(t)["10.0.1.5"], "the leader removes the target, not the request")
	e.rec.pass(context.Background())
	assert.NotContains(t, e.health(t), "10.0.1.5")
}

func TestNLBDrain_LeaseLossKeepsTheTarget(t *testing.T) {
	e := newDrainEnv(t, "0")
	e.deregister(t, "10.0.1.5")
	e.lease = assert.AnError
	e.rec.pass(context.Background())
	assert.Contains(t, e.health(t), "10.0.1.5")
}

func TestNLBDrain_ReRegisterDuringDrainStartsAtInitial(t *testing.T) {
	e := newDrainEnv(t, "300")
	ctx := context.Background()
	e.deregister(t, "10.0.1.5")
	e.now = drainEpoch.Add(10 * time.Second)
	_, err := e.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{
		TargetGroupArn: aws.String(intentTGArn),
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("10.0.1.5"), Port: aws.Int64(80)}},
	}, testAccountID)
	require.NoError(t, err)

	tg, err := e.svc.store.GetTargetGroupByArn(ctx, intentTGArn)
	require.NoError(t, err)
	for _, tgt := range tg.Targets {
		if tgt.Id == "10.0.1.5" {
			assert.Equal(t, TargetHealthInitial, tgt.HealthState)
			assert.True(t, tgt.DeregisteredAt.IsZero(), "a registered target has no drain start")
			assert.False(t, tgt.RegisteredAt.IsZero())
		}
	}
	e.now = drainEpoch.Add(300 * time.Second)
	e.rec.pass(ctx)
	assert.Contains(t, e.health(t), "10.0.1.5", "a registered target is not removed at the old deadline")
}

func TestNLBDrain_TargetGroupOfNoOVNLoadBalancerRemovesAtOnce(t *testing.T) {
	e := newDrainEnv(t, "300")
	ctx := context.Background()
	require.NoError(t, e.svc.store.kv.Delete(ctx, dependencyKey(dependencyTargetGroup, "tg1", "l1")))
	require.NoError(t, e.svc.store.DeleteListener(ctx, "l1"))
	e.deregister(t, "10.0.1.5")
	assert.NotContains(t, e.health(t), "10.0.1.5")
}

// scanBlockingKV fails every full key listing of the ELBv2 bucket.
type scanBlockingKV struct {
	jetstream.KeyValue
}

func (scanBlockingKV) Keys(context.Context, ...jetstream.WatchOpt) ([]string, error) {
	return nil, errors.New("full listing blocked")
}

func (scanBlockingKV) ListKeys(context.Context, ...jetstream.WatchOpt) (jetstream.KeyLister, error) {
	return nil, errors.New("full listing blocked")
}

// Verifies: ADR-0003:S8
// Deregistration from a group that an OVN load balancer uses records the drain
// and returns without the listener and rule inventory of the VM configuration.
func TestNLBDrain_DeregisterRecordsTheDrainWithoutTheConfigFanOut(t *testing.T) {
	e := newDrainEnv(t, "300")
	e.svc.store.kv = scanBlockingKV{KeyValue: e.svc.store.kv}
	e.deregister(t, "10.0.1.5")
	tg, err := e.svc.store.GetTargetGroup(context.Background(), "tg1")
	require.NoError(t, err)
	var states []string
	for _, tt := range tg.Targets {
		states = append(states, tt.Id+"/"+tt.HealthState)
	}
	assert.Equal(t, []string{"10.0.1.5/" + TargetHealthDraining, "10.0.1.6/" + TargetHealthHealthy}, states)
}

// countingLister passes keys on one at a time and counts the keys taken.
type countingLister struct {
	keys  chan string
	stop  chan struct{}
	taken *atomic.Int64
}

func (l *countingLister) Keys() <-chan string { return l.keys }
func (l *countingLister) Stop() error {
	select {
	case <-l.stop:
	default:
		close(l.stop)
	}
	return nil
}

// listerCountingKV wraps filtered key listings in a countingLister.
type listerCountingKV struct {
	jetstream.KeyValue

	taken atomic.Int64
}

func (k *listerCountingKV) ListKeysFiltered(ctx context.Context, filters ...string) (jetstream.KeyLister, error) {
	in, err := k.KeyValue.ListKeysFiltered(ctx, filters...)
	if err != nil {
		return nil, err
	}
	out := &countingLister{keys: make(chan string), stop: make(chan struct{}), taken: &k.taken}
	go func() {
		defer close(out.keys)
		defer func() { _ = in.Stop() }()
		for key := range in.Keys() {
			select {
			case out.keys <- key:
				out.taken.Add(1)
			case <-out.stop:
				return
			}
		}
	}()
	return out, nil
}

// Deregistration decides the drain from the first index key that names a
// listener of an OVN load balancer, and reads no further key.
func TestNLBDrain_DeregisterStopsAtTheFirstConfirmedHolder(t *testing.T) {
	e := newDrainEnv(t, "300")
	ctx := context.Background()
	for i, id := range []string{"l2", "l3", "l4", "l5"} {
		require.NoError(t, e.svc.store.PutListener(ctx, intentListener(id, ProtocolTCP, 444+int64(i), intentTGArn)))
		require.NoError(t, e.svc.store.PutDependencyKeys(ctx, id, dependencyTargetGroup, []string{"tg1"}))
	}
	kv := &listerCountingKV{KeyValue: e.svc.store.kv}
	e.svc.store.kv = kv
	e.deregister(t, "10.0.1.5")
	assert.Equal(t, int64(1), kv.taken.Load())
	assert.Equal(t, "draining/Target.DeregistrationInProgress", e.health(t)["10.0.1.5"])
}
