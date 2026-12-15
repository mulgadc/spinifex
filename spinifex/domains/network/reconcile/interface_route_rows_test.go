package reconcile

import (
	"context"
	"errors"
	"testing"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// pausedPass stops a drift pass after it has loaded its intent, and finishes
// the pass with that intent once resume closes.
type pausedPass struct {
	Reconciler

	loaded chan IntentState
	resume chan struct{}
}

func (p *pausedPass) Reconcile(ctx context.Context, intent IntentState) error {
	p.loaded <- intent
	<-p.resume
	return p.Reconciler.Reconcile(ctx, intent)
}

// A pass that loaded an interface route before its record was deleted writes
// the route's rows from that stale intent. The count is refused while that pass
// runs and sees its rows after it, so no rollback finishes in between.
func TestCountInterfaceRouteRows_FencesAPausedPass(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	js := startKV(t)
	twoVPCFixture(t).seed(t, js)
	r, m := newTestReconciler(t)
	r.localPorts = noLocalTaps
	convergeFromKV(t, r, js)
	lease := NewLeaderLease(kvstore.OpenSyncBucket(js), KeyVPCDReconcile, "node-1")
	if rows, err := CountInterfaceRouteRows(ctx, lease, m); err != nil || rows != (InterfaceRouteRows{}) {
		t.Fatalf("count before any interface route = %+v, %v; want none", rows, err)
	}

	putRaw(t, js, ec2routetable.KVBucketRouteTables, "acct.rtb-a",
		mustJSON(t, applianceTable("rtb-a", "subnet-a", "0.0.0.0/0", "eni-a")))
	pass := &pausedPass{Reconciler: r, loaded: make(chan IntentState, 1), resume: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := runDriftCycle(ctx, pass, lease, js, "us-east-1a")
		done <- err
	}()
	if intent := <-pass.loaded; len(intent.ENIRoutes) == 0 {
		close(pass.resume)
		t.Fatalf("the paused pass loaded no interface route")
	}
	putRaw(t, js, ec2routetable.KVBucketRouteTables, "acct.rtb-a",
		mustJSON(t, ec2routetable.RouteTableRecord{RouteTableId: "rtb-a", VpcId: "vpc-a"}))

	_, err := CountInterfaceRouteRows(ctx, lease, m)
	close(pass.resume)
	if !errors.Is(err, ErrPassRunning) {
		t.Errorf("count while the pass runs = %v, want ErrPassRunning", err)
	}
	if err := <-done; err != nil && !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("paused pass: %v", err)
	}
	rows, err := CountInterfaceRouteRows(ctx, lease, m)
	if err != nil || rows.Routes == 0 {
		t.Errorf("count after the stale pass = %+v, %v; want its interface-route rows", rows, err)
	}

	if _, err := runDriftCycle(ctx, r, lease, js, "us-east-1a"); err != nil && !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("next pass: %v", err)
	}
	if rows, err := CountInterfaceRouteRows(ctx, lease, m); err != nil || rows != (InterfaceRouteRows{}) {
		t.Errorf("count after the next pass = %+v, %v; want none", rows, err)
	}
}

// Each kind of row is counted, and rows of other features are not.
func TestCountInterfaceRouteRows_CountsEachKind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	js := startKV(t)
	r, m := newTestReconciler(t)
	r.localPorts = noLocalTaps
	intent := applianceIntent(t, "0.0.0.0/0")
	if err := r.Reconcile(ctx, intent); err != nil && !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := r.Reconcile(ctx, intent); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	lease := NewLeaderLease(kvstore.OpenSyncBucket(js), KeyVPCDReconcile, "node-1")
	rows, err := CountInterfaceRouteRows(ctx, lease, m)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows.Guards != 1 || rows.Relaxed != 1 || rows.Routes == 0 {
		t.Errorf("count = %+v, want one guard, one relaxed port and the route rows", rows)
	}
}
