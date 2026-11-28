package elbv2

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/query"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func engineBeat(t *testing.T, svc *ELBv2ServiceImpl, instanceID string, running *bool) {
	t.Helper()
	_, err := svc.LBAgentHeartbeat(context.Background(), &LBAgentHeartbeatInput{
		LBID:          aws.String(healthLBID),
		InstanceID:    aws.String(instanceID),
		EngineRunning: running,
	}, testAccountID)
	require.NoError(t, err)
}

func describeCode(t *testing.T, svc *ELBv2ServiceImpl, lb *LoadBalancerRecord) string {
	t.Helper()
	out, err := svc.DescribeLoadBalancers(context.Background(), &elbv2.DescribeLoadBalancersInput{
		LoadBalancerArns: []*string{aws.String(lb.LoadBalancerArn)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	return aws.StringValue(out.LoadBalancers[0].State.Code)
}

func engineRevision(t *testing.T, svc *ELBv2ServiceImpl) uint64 {
	t.Helper()
	entry, err := svc.store.kv.Get(context.Background(), KeyPrefixLBEngine+healthLBID)
	require.NoError(t, err)
	return entry.Revision()
}

func TestLBAgentHeartbeatInput_DecodesEngineRunning(t *testing.T) {
	t.Parallel()
	var in LBAgentHeartbeatInput
	require.NoError(t, query.QueryParamsToStruct(map[string]string{
		"LBID": "lb-abc123", "InstanceID": "i-1", "EngineRunning": "false",
	}, &in))
	require.NotNil(t, in.EngineRunning)
	assert.False(t, *in.EngineRunning)

	var old LBAgentHeartbeatInput
	require.NoError(t, query.QueryParamsToStruct(map[string]string{"LBID": "lb-abc123"}, &old))
	assert.Nil(t, old.EngineRunning, "an older agent reports no engine state")
}

// The values are the ones the agent's reproduction test sends while the
// listener refuses connections and after it accepts again.
func TestLBEngine_DescribeShowsImpairedWhileTheEngineIsDown(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb := seedHealthLB(t, svc)

	engineBeat(t, svc, healthInst, aws.Bool(true))
	assert.Equal(t, StateActive, describeCode(t, svc, lb))

	engineBeat(t, svc, healthInst, aws.Bool(false))
	assert.Equal(t, StateActiveImpaired, describeCode(t, svc, lb))

	engineBeat(t, svc, healthInst, aws.Bool(true))
	assert.Equal(t, StateActive, describeCode(t, svc, lb), "active again once the engine runs")
}

func TestLBEngine_OnlyTheCurrentVMCounts(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb := seedHealthLB(t, svc)

	engineBeat(t, svc, "i-oldvm", aws.Bool(false))
	rec, err := svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	assert.Nil(t, rec, "a heartbeat from a VM the LB does not name writes nothing")

	engineBeat(t, svc, healthInst, aws.Bool(false))
	require.Equal(t, StateActiveImpaired, describeCode(t, svc, lb))

	// A relaunch names a new VM, so the old VM's down state no longer counts.
	_, err = svc.store.UpdateLoadBalancer(context.Background(), healthLBID, func(r *LoadBalancerRecord) (bool, error) {
		r.InstanceID = "i-newvm"
		return true, nil
	})
	require.NoError(t, err)
	assert.Equal(t, StateActive, describeCode(t, svc, lb))

	// An older agent sends no engine state, which changes nothing.
	engineBeat(t, svc, "i-newvm", nil)
	rec, err = svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	assert.Equal(t, healthInst, rec.InstanceID)
}

func TestLBEngine_StaleHeartbeatFromTheOldVMKeepsTheNewVMsState(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb := seedHealthLB(t, svc)
	stale := *lb // what an old-VM heartbeat read before the relaunch
	stale.InstanceID = "i-oldvm"

	engineBeat(t, svc, healthInst, aws.Bool(false)) // the current VM reports down
	svc.recordEngineState(context.Background(), &stale, &LBAgentHeartbeatInput{
		LBID: aws.String(healthLBID), InstanceID: aws.String("i-oldvm"), EngineRunning: aws.Bool(false),
	})

	rec, err := svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	assert.Equal(t, healthInst, rec.InstanceID, "the stale heartbeat must not take the record")
	assert.Equal(t, StateActiveImpaired, describeCode(t, svc, lb))
}

func TestLBEngine_WritesOnlyOnChange(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	seedHealthLB(t, svc)

	for range 3 {
		engineBeat(t, svc, healthInst, aws.Bool(true))
	}
	rec, err := svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	assert.Nil(t, rec, "a running engine with no earlier outage writes nothing")

	engineBeat(t, svc, healthInst, aws.Bool(false))
	rev := engineRevision(t, svc)
	first, err := svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	for range 3 {
		engineBeat(t, svc, healthInst, aws.Bool(false))
	}
	assert.Equal(t, rev, engineRevision(t, svc), "steady down heartbeats write nothing")
	again, err := svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	assert.Equal(t, first.DownSince, again.DownSince, "DownSince is the first report")
}

// An older daemon rewrites the whole lbhealth record without the engine state.
func TestLBEngine_LBHealthWriteLeavesEngineStateIntact(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb := seedHealthLB(t, svc)
	engineBeat(t, svc, healthInst, aws.Bool(false))

	_, err := svc.store.UpdateLBHealth(context.Background(), healthLBID, func(r *LBDataPathRecord) (bool, error) {
		*r = LBDataPathRecord{InstanceID: healthInst}
		return true, nil
	})
	require.NoError(t, err)
	assert.Equal(t, StateActiveImpaired, describeCode(t, svc, lb))
}

func TestLBEngine_DeleteLoadBalancerRemovesTheKey(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb := seedHealthLB(t, svc)
	engineBeat(t, svc, healthInst, aws.Bool(false))

	_, err := svc.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{
		LoadBalancerArn: aws.String(lb.LoadBalancerArn),
	}, testAccountID)
	require.NoError(t, err)

	rec, err := svc.store.GetLBEngine(context.Background(), healthLBID)
	require.NoError(t, err)
	assert.Nil(t, rec)
}

// Verifies: ADR-0003:S7. An engine that is down never starts a repair.
func TestS7_LBRepairIgnoresEngineDown(t *testing.T) {
	t.Parallel()
	e := newRepairEnv(t)
	lb := e.seed("lbeng1", false)
	_, err := e.svc.store.UpdateLBEngine(context.Background(), lb.LoadBalancerID, func(r *LBEngineRecord) (bool, error) {
		r.InstanceID = lb.InstanceID
		r.DownSince = e.clock.Add(-time.Hour)
		return true, nil
	})
	require.NoError(t, err)
	e.pass()
	e.pass()
	assert.Empty(t, e.reboots())
	e.launcher.mu.Lock()
	defer e.launcher.mu.Unlock()
	assert.Empty(t, e.launcher.terminateCalls)
	assert.Empty(t, e.launcher.launchCalls)
}
