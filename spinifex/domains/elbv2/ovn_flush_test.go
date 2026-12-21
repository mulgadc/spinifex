package elbv2

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// flushWatch collects the flush requests published on the test connection.
type flushWatch struct {
	sub *nats.Subscription
	nc  *nats.Conn
}

func watchFlushes(t *testing.T, e *intentEnv) *flushWatch {
	t.Helper()
	sub, err := e.svc.nc.SubscribeSync(networkv1.NLBFlushSubject)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return &flushWatch{sub: sub, nc: e.svc.nc}
}

// take returns every message published since the last call.
func (w *flushWatch) take(t *testing.T) []networkv1.NLBFlush {
	t.Helper()
	require.NoError(t, w.nc.Flush())
	var out []networkv1.NLBFlush
	for {
		n, _, err := w.sub.Pending()
		require.NoError(t, err)
		if n == 0 {
			return out
		}
		msg, err := w.sub.NextMsg(time.Second)
		require.NoError(t, err)
		f, err := networkv1.DecodeNLBFlush(msg.Data)
		require.NoError(t, err)
		out = append(out, f)
	}
}

func (e *intentEnv) putAppliedFor(t *testing.T, lbID, vpcID string, gen uint64, nbCfg int64) {
	t.Helper()
	data, err := json.Marshal(networkv1.NLBApplied{
		FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: lbID, VpcID: vpcID, Generation: gen, NbCfg: nbCfg,
	})
	require.NoError(t, err)
	_, err = e.svc.store.appliedKV.Put(context.Background(), lbID, data)
	require.NoError(t, err)
}

func (e *intentEnv) pendingFlushes(t *testing.T) []storedFlushPending {
	t.Helper()
	got, err := e.rec.listFlushPendings(context.Background(), KeyPrefixNLBFlush)
	require.NoError(t, err)
	return got
}

func (e *intentEnv) setGroupAttr(t *testing.T, tgID, key, val string) {
	t.Helper()
	_, err := e.svc.store.UpdateTargetGroup(context.Background(), tgID, func(tg *TargetGroupRecord) (bool, error) {
		if tg.Attributes == nil {
			tg.Attributes = map[string]string{}
		}
		tg.Attributes[key] = val
		return true, nil
	})
	require.NoError(t, err)
}

func flowsTo(ip string, port int, vips ...string) []networkv1.NLBFlushFlow {
	var out []networkv1.NLBFlushFlow
	for _, v := range vips {
		out = append(out, networkv1.NLBFlushFlow{VIP: v, Port: 443, Protocol: "tcp", TargetIP: ip, TargetPort: port})
	}
	return out
}

// newFlushDrain is a drain environment whose group terminates connections on
// deregistration (when on) and whose mappings have addresses.
func newFlushDrain(t *testing.T, delay string, on bool) (*drainEnv, *flushWatch) {
	t.Helper()
	e := newDrainEnv(t, delay)
	e.rec.vips = &fakeVIPs{}
	if on {
		e.setGroupAttr(t, "tg1", attrDeregistrationTermination, "true")
	}
	return e, watchFlushes(t, e.intentEnv)
}

// Verifies: ADR-0020:S9
// A drained target is flushed only after vpcd has applied a generation without it.
func TestADR0020S9_FlushWaitsForTheAppliedGeneration(t *testing.T) {
	e, w := newFlushDrain(t, "300", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.now = drainEpoch.Add(300 * time.Second)
	e.rec.pass(ctx)

	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	assert.Equal(t, flushReasonDeregistered, pend[0].Reason)
	assert.Equal(t, uint64(2), pend[0].Generation)

	e.rec.pass(ctx)
	assert.Empty(t, w.take(t), "vpcd has applied nothing")
	e.putAppliedFor(t, "lb1", "vpc-1", 1, 5)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t), "the applied generation still holds the target")
	e.putAppliedFor(t, "lb1", "vpc-1", 2, 0)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t), "no nb_cfg is recorded yet")

	e.putAppliedFor(t, "lb1", "vpc-1", 2, 7)
	e.rec.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, int64(7), got[0].NbCfg)
	assert.Equal(t, "vpc-1", got[0].VpcID)
	assert.Equal(t, "lb1", got[0].LoadBalancerID)
	assert.Equal(t, flowsTo("10.0.1.5", 80, "10.0.1.4", "10.0.2.5"), got[0].Flows)
	assert.Empty(t, e.pendingFlushes(t))

	e.rec.pass(ctx)
	assert.Empty(t, w.take(t), "a sent flush is not sent again")
}

// Verifies: ADR-0020:S9
// With a delay of zero the flush still follows the applied generation.
func TestADR0020S9_FlushAfterZeroDelayDeregistration(t *testing.T) {
	e, w := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t))
	e.putAppliedFor(t, "lb1", "vpc-1", 2, 4)
	e.rec.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, int64(4), got[0].NbCfg)
}

// Verifies: ADR-0020:S9
// A group that does not ask for connection termination records and sends nothing.
func TestADR0020S9_NoFlushWithoutConnectionTermination(t *testing.T) {
	e, w := newFlushDrain(t, "0", false)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	e.putAppliedFor(t, "lb1", "vpc-1", 2, 4)
	e.rec.pass(ctx)
	assert.Empty(t, e.pendingFlushes(t))
	assert.Empty(t, w.take(t))
}

// Verifies: ADR-0020:S9
// A pending flush stored by one leader is sent by the next.
func TestADR0020S9_NewLeaderSendsThePendingFlush(t *testing.T) {
	e, w := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	require.Len(t, e.pendingFlushes(t), 1)

	next := &nlbIntentReconciler{svc: e.svc, subnets: e.subnets, vips: e.rec.vips, confirm: func(context.Context) error { return nil }}
	next.pass(ctx)
	assert.Empty(t, w.take(t))
	e.putAppliedFor(t, "lb1", "vpc-1", 2, 6)
	next.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, int64(6), got[0].NbCfg)
}

// Verifies: ADR-0020:S9
// A leader that lost the lease sends nothing and keeps the pending flush.
func TestADR0020S9_LeaseLossKeepsThePendingFlush(t *testing.T) {
	e, w := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	e.putAppliedFor(t, "lb1", "vpc-1", 2, 6)

	e.lease = assert.AnError
	e.rec.pass(ctx)
	e.rec.publishFlushes(ctx, map[string]bool{"lb1": true})
	assert.Empty(t, w.take(t))
	assert.Len(t, e.pendingFlushes(t), 1)

	e.lease = nil
	e.rec.pass(ctx)
	assert.Len(t, w.take(t), 1)
}

// Verifies: ADR-0020:S9
// Two load balancers with equal addresses in two VPCs each get a flush that names only their own VPC and load balancer.
func TestADR0020S9_TwinVPCFlushesStayApart(t *testing.T) {
	e := newIntentEnv(t)
	e.addSecondNLB(t, func(*TargetGroupRecord) {})
	ctx := context.Background()
	_, err := e.svc.store.UpdateLoadBalancer(ctx, "lb2", func(lb *LoadBalancerRecord) (bool, error) {
		lb.VpcId = "vpc-2"
		return true, nil
	})
	require.NoError(t, err)
	e.rec.vips = &fakeVIPs{byToken: map[string]string{
		"lb1/subnet-a": "10.0.1.9", "lb2/subnet-a": "10.0.1.9", "lb1/subnet-b": "10.0.2.9", "lb2/subnet-b": "10.0.2.9",
	}}
	e.svc.clock = func() time.Time { return drainEpoch }
	for _, id := range []string{"tg1", "tg2"} {
		e.setGroupAttr(t, id, attrDeregistrationTermination, "true")
		e.setGroupAttr(t, id, attrDeregistrationDelay, "0")
		e.setGroupAttr(t, id, AttrCrossZone, "true")
	}
	e.rec.pass(ctx)
	for _, id := range []string{"tg1", "tg2"} {
		_, err := e.svc.store.UpdateTargetGroup(ctx, id, func(tg *TargetGroupRecord) (bool, error) {
			tg.Targets[0].HealthState = TargetHealthDraining
			tg.Targets[0].DeregisteredAt = drainEpoch
			return true, nil
		})
		require.NoError(t, err)
	}
	w := watchFlushes(t, e)
	e.rec.pass(ctx)
	require.Len(t, e.pendingFlushes(t), 2)

	e.putAppliedFor(t, "lb1", "vpc-1", 2, 3)
	e.rec.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, "lb1", got[0].LoadBalancerID)
	assert.Equal(t, "vpc-1", got[0].VpcID)
	assert.Equal(t, flowsTo("10.0.1.5", 80, "10.0.1.9", "10.0.2.9"), got[0].Flows)

	e.putAppliedFor(t, "lb2", "vpc-2", 2, 5)
	e.rec.pass(ctx)
	got = w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, "lb2", got[0].LoadBalancerID)
	assert.Equal(t, "vpc-2", got[0].VpcID)
	assert.Equal(t, int64(5), got[0].NbCfg)
}

type recordedLog struct {
	level slog.Level
	msg   string
}

type logCapture struct {
	mu   *sync.Mutex
	recs *[]recordedLog
}

func (logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h logCapture) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.recs = append(*h.recs, recordedLog{level: r.Level, msg: r.Message})
	return nil
}
func (h logCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h logCapture) WithGroup(string) slog.Handler      { return h }

// captureBoundLogs returns a function that lists the levels of the logs about
// a flush dropped at the bound.
func captureBoundLogs(t *testing.T) func() []slog.Level {
	t.Helper()
	var mu sync.Mutex
	var recs []recordedLog
	prev := slog.Default()
	slog.SetDefault(slog.New(logCapture{mu: &mu, recs: &recs}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []slog.Level {
		mu.Lock()
		defer mu.Unlock()
		var out []slog.Level
		for _, r := range recs {
			if r.msg == "ELBv2 NLB pending flush dropped at the bound" {
				out = append(out, r.level)
			}
		}
		return out
	}
}

// Verifies: ADR-0020:S9
// A pending flush older than the bound is dropped with a warning and nothing is sent.
func TestADR0020S9_PendingFlushIsDroppedAtTheBound(t *testing.T) {
	e, w := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	require.Len(t, e.pendingFlushes(t), 1)
	levels := captureBoundLogs(t)

	e.now = drainEpoch.Add(nlbFlushBound - time.Second)
	e.rec.pass(ctx)
	assert.Len(t, e.pendingFlushes(t), 1)
	e.now = drainEpoch.Add(nlbFlushBound)
	e.rec.pass(ctx)
	assert.Empty(t, e.pendingFlushes(t))
	assert.Empty(t, w.take(t))
	assert.Equal(t, []slog.Level{slog.LevelWarn}, levels())
}

// Verifies: ADR-0020:S9
// An applied generation recorded without nb_cfg never releases the flush; it
// stays pending and is dropped at the bound with a warning.
func TestADR0020S9_AppliedGenerationWithoutNBCfgHoldsTheFlushToTheBound(t *testing.T) {
	e, w := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	e.putAppliedFor(t, "lb1", "vpc-1", pend[0].Generation, 0)
	levels := captureBoundLogs(t)

	e.now = drainEpoch.Add(nlbFlushBound - time.Second)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t))
	assert.Len(t, e.pendingFlushes(t), 1)
	e.now = drainEpoch.Add(nlbFlushBound)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t))
	assert.Empty(t, e.pendingFlushes(t))
	assert.Equal(t, []slog.Level{slog.LevelWarn}, levels())
}

// --- unhealthy targets ---

func statusFlushEnv(t *testing.T, targets ...Target) (*intentEnv, *flushWatch) {
	t.Helper()
	e := newStatusEnv(t, targets...)
	e.rec.vips = &fakeVIPs{}
	e.svc.clock = func() time.Time { return drainEpoch }
	return e, watchFlushes(t, e)
}

// Verifies: ADR-0020:S9
// A target that turns unhealthy is flushed once its group no longer serves it.
func TestADR0020S9_UnhealthyTargetFlushAfterTheAppliedGeneration(t *testing.T) {
	e, w := statusFlushEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline})
	e.rec.pass(ctx)

	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	assert.Equal(t, flushReasonUnhealthy, pend[0].Reason)
	assert.Equal(t, "10.0.1.6", pend[0].TargetIP)
	assert.Empty(t, w.take(t))

	e.putAppliedFor(t, "lb1", "vpc-1", 1, 9)
	e.rec.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, int64(9), got[0].NbCfg)
	assert.Equal(t, flowsTo("10.0.1.6", 80, "10.0.1.4", "10.0.2.5"), got[0].Flows)
}

// Verifies: ADR-0020:S9
// A group that turns the unhealthy flush off records nothing.
func TestADR0020S9_UnhealthyFlushOffRecordsNothing(t *testing.T) {
	e, w := statusFlushEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	ctx := context.Background()
	e.setGroupAttr(t, "tg1", attrUnhealthyTermination, "false")
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline})
	e.rec.pass(ctx)
	e.putAppliedFor(t, "lb1", "vpc-1", 1, 9)
	e.rec.pass(ctx)
	assert.Empty(t, e.pendingFlushes(t))
	assert.Empty(t, w.take(t))
}

// Verifies: ADR-0020:S9
// While fail open serves unhealthy targets nothing is flushed; when one target recovers, the others are flushed and the recovered one is not.
func TestADR0020S9_FailOpenTargetsAreFlushedWhenFailOpenEnds(t *testing.T) {
	e, w := statusFlushEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"), initialTarget("10.0.1.7"))
	ctx := context.Background()
	all := map[string]string{"10.0.1.5": networkv1.NLBTargetOffline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetOffline}
	e.putStatus(t, statusEpoch, all)
	e.rec.pass(ctx)
	e.putAppliedFor(t, "lb1", "vpc-1", 1, 9)
	e.rec.pass(ctx)

	pend := e.pendingFlushes(t)
	require.Len(t, pend, 3)
	for _, p := range pend {
		assert.True(t, p.Served, p.TargetIP)
		assert.Zero(t, p.Generation, p.TargetIP)
	}
	assert.Empty(t, w.take(t), "fail open serves every target")

	all["10.0.1.5"] = networkv1.NLBTargetOnline
	e.putStatus(t, statusEpoch.Add(time.Second), all)
	e.rec.pass(ctx)
	pend = e.pendingFlushes(t)
	require.Len(t, pend, 2, "the recovered target has no pending flush")
	assert.Empty(t, w.take(t), "the new generation is not applied yet")

	e.putAppliedFor(t, "lb1", "vpc-1", 2, 12)
	e.rec.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, int64(12), got[0].NbCfg)
	want := []networkv1.NLBFlushFlow{
		flowsTo("10.0.1.6", 80, "10.0.1.4")[0], flowsTo("10.0.1.7", 80, "10.0.1.4")[0],
		flowsTo("10.0.1.6", 80, "10.0.2.5")[0], flowsTo("10.0.1.7", 80, "10.0.2.5")[0],
	}
	assert.Equal(t, want, got[0].Flows)
	assert.Empty(t, e.pendingFlushes(t))
}

// Verifies: ADR-0020:S9
// A target that fail open kept and that turns healthy again is never flushed.
func TestADR0020S9_RecoveredFailOpenTargetsAreNotFlushed(t *testing.T) {
	e, w := statusFlushEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOffline, "10.0.1.6": networkv1.NLBTargetOffline})
	e.rec.pass(ctx)
	require.Len(t, e.pendingFlushes(t), 2)

	e.putStatus(t, statusEpoch.Add(time.Second), map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOnline})
	e.rec.pass(ctx)
	assert.Empty(t, e.pendingFlushes(t))
	e.putAppliedFor(t, "lb1", "vpc-1", 2, 12)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t))
}

// Verifies: ADR-0020:S9
// A pending flush that fail open still serves is dropped at the bound with an informational log, and nothing is sent.
func TestADR0020S9_ServedPendingFlushIsDroppedQuietlyAtTheBound(t *testing.T) {
	e, w := statusFlushEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOffline, "10.0.1.6": networkv1.NLBTargetOffline})
	e.rec.pass(ctx)
	require.Len(t, e.pendingFlushes(t), 2)
	levels := captureBoundLogs(t)

	e.svc.clock = func() time.Time { return drainEpoch.Add(nlbFlushBound) }
	e.rec.pass(ctx)
	assert.Empty(t, e.pendingFlushes(t))
	assert.Empty(t, w.take(t))
	assert.Equal(t, []slog.Level{slog.LevelInfo, slog.LevelInfo}, levels())
}

// countLogs returns a function that counts the logs with message msg.
func countLogs(t *testing.T, msg string) func() int {
	t.Helper()
	var mu sync.Mutex
	var recs []recordedLog
	prev := slog.Default()
	slog.SetDefault(slog.New(logCapture{mu: &mu, recs: &recs}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, r := range recs {
			if r.msg == msg {
				n++
			}
		}
		return n
	}
}

// moveListener points listener l1 at the target group arn.
func (e *intentEnv) moveListener(t *testing.T, arn string) {
	t.Helper()
	require.NoError(t, e.svc.store.PutListener(context.Background(), intentListener("l1", ProtocolTCP, 443, arn)))
}

// Verifies: ADR-0020:S9
// A listener that moves to another group during the delay does not drop the
// flush: it goes out after the delay with the flows the target had.
func TestADR0020S9_ListenerMovedDuringTheDelayKeepsTheOldFlows(t *testing.T) {
	e, w := newFlushDrain(t, "300", true)
	ctx := context.Background()
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, intentTG(intentTG2Arn, nil, intentTarget("10.0.1.7", 80))))
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.moveListener(t, intentTG2Arn)
	e.rec.pass(ctx)

	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	assert.Equal(t, drainEpoch.Add(300*time.Second), pend[0].NotBefore)
	assert.Zero(t, pend[0].Generation)
	in, _, _ := e.stored(t)
	e.putAppliedFor(t, "lb1", "vpc-1", in.Generation, 5)
	e.now = drainEpoch.Add(300*time.Second - time.Second)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t), "nothing is flushed before the delay ends")

	e.now = drainEpoch.Add(300 * time.Second)
	e.rec.pass(ctx)
	in, _, _ = e.stored(t)
	e.putAppliedFor(t, "lb1", "vpc-1", in.Generation, 6)
	e.rec.pass(ctx)
	got := w.take(t)
	require.Len(t, got, 1)
	assert.Equal(t, flowsTo("10.0.1.5", 80, "10.0.1.4", "10.0.2.5"), got[0].Flows)
	assert.Empty(t, e.pendingFlushes(t))
}

// A pending flush that cannot be written keeps the stored intent and the
// target, so the next pass still has the flows to record.
func TestNLBDrainFlush_FailedPendingWriteKeepsTheStoredIntent(t *testing.T) {
	e, _ := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	before, rev, _ := e.stored(t)
	e.deregister(t, "10.0.1.5")

	e.rec.putFlush = func(context.Context, string, []byte) error { return assert.AnError }
	e.rec.pass(ctx)
	_, again, _ := e.stored(t)
	assert.Equal(t, rev, again, "the stored intent is kept")
	assert.Contains(t, e.health(t), "10.0.1.5", "the drained target is kept")
	assert.Empty(t, e.pendingFlushes(t))

	e.rec.putFlush = nil
	e.rec.pass(ctx)
	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	assert.Equal(t, before.Generation+1, pend[0].Generation)
	assert.Equal(t, flowsTo("10.0.1.5", 80, "10.0.1.4", "10.0.2.5"), pend[0].Flows)
	assert.NotContains(t, e.health(t), "10.0.1.5")
}

// Verifies: ADR-0020:S9
// A new leader whose first pass meets a draining target records its flush
// from the stored intent.
func TestADR0020S9_NewLeaderRecordsTheDrainFlushFromTheStoredIntent(t *testing.T) {
	e, _ := newFlushDrain(t, "300", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")

	next := &nlbIntentReconciler{svc: e.svc, subnets: e.subnets, vips: e.rec.vips, confirm: func(context.Context) error { return nil }}
	next.pass(ctx)
	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	assert.Equal(t, flowsTo("10.0.1.5", 80, "10.0.1.4", "10.0.2.5"), pend[0].Flows)
	assert.Equal(t, drainEpoch.Add(300*time.Second), pend[0].NotBefore)
}

// A draining target that the stored intent no longer serves is logged once
// and gets no pending flush.
func TestNLBDrainFlush_TargetMissingFromTheStoredIntentIsNotFlushed(t *testing.T) {
	e, w := newFlushDrain(t, "300", false)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	e.setGroupAttr(t, "tg1", attrDeregistrationTermination, "true")
	warns := countLogs(t, "ELBv2 NLB draining target is not in the stored intent; its connections are not flushed")

	e.rec.pass(ctx)
	e.rec.pass(ctx)
	assert.Equal(t, 1, warns())
	assert.Empty(t, e.pendingFlushes(t))
	e.now = drainEpoch.Add(300 * time.Second)
	e.rec.pass(ctx)
	in, _, _ := e.stored(t)
	e.putAppliedFor(t, "lb1", "vpc-1", in.Generation, 5)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t))
}

// Verifies: ADR-0020:S9
// A target registered again before vpcd applies the generation without it is
// not flushed, also when vpcd applies only the newer generation.
func TestADR0020S9_TargetServedAgainCancelsThePendingFlush(t *testing.T) {
	e, w := newFlushDrain(t, "0", true)
	ctx := context.Background()
	e.rec.pass(ctx)
	e.deregister(t, "10.0.1.5")
	e.rec.pass(ctx)
	pend := e.pendingFlushes(t)
	require.Len(t, pend, 1)
	require.NotZero(t, pend[0].Generation)

	_, err := e.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{
		TargetGroupArn: aws.String(intentTGArn),
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("10.0.1.5"), Port: aws.Int64(80)}},
	}, testAccountID)
	require.NoError(t, err)
	_, err = e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		for i := range tg.Targets {
			if tg.Targets[i].Id == "10.0.1.5" {
				tg.Targets[i].HealthState = TargetHealthHealthy
			}
		}
		return true, nil
	})
	require.NoError(t, err)
	e.rec.pass(ctx)
	in, _, _ := e.stored(t)
	require.Greater(t, in.Generation, pend[0].Generation)
	require.Contains(t, e.backends(t, 443), "10.0.1.5")
	assert.Empty(t, e.pendingFlushes(t))

	e.putAppliedFor(t, "lb1", "vpc-1", in.Generation, 8)
	e.rec.pass(ctx)
	assert.Empty(t, w.take(t))
}

// Verifies: ADR-0020:S9
// The flush of a public listener holds the private and the public VIP tuple
// of the target's group only.
func TestADR0020S9_FlushFlowsHoldThePublicVIP(t *testing.T) {
	in := networkv1.NLBIntent{Mappings: []networkv1.NLBMapping{
		{PrivateVIP: "10.0.1.10", PublicVIP: "198.51.100.7", Listeners: []networkv1.NLBListener{
			{Protocol: "tcp", Port: 80, TargetGroupID: "tg-1"},
			{Protocol: "tcp", Port: 81, TargetGroupID: "tg-2"},
		}},
		{PrivateVIP: "10.0.2.10", Listeners: []networkv1.NLBListener{{Protocol: "tcp", Port: 80, TargetGroupID: "tg-1"}}},
	}}
	got := flushFlowsFor(in, nlbFlushPending{TargetGroupID: "tg-1", TargetIP: "10.0.1.5", TargetPort: 8080})
	flow := func(vip string) networkv1.NLBFlushFlow {
		return networkv1.NLBFlushFlow{VIP: vip, Port: 80, Protocol: "tcp", TargetIP: "10.0.1.5", TargetPort: 8080}
	}
	assert.Equal(t, []networkv1.NLBFlushFlow{flow("10.0.1.10"), flow("10.0.2.10"), flow("198.51.100.7")}, got)
}
