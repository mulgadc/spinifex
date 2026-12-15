package reconcile

import (
	"context"
	"errors"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// The guard is on the VPC router only while one of its interfaces has the
// check disabled, and goes when the last one is enabled again.
func TestApplySourceDestGuards_FollowsDisabledInterfaces(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	router := topology.VPCRouter("vpc-a")

	intent := freshIntent(t)
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile enabled: %v", err)
	}
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 0 {
		t.Fatalf("guard with every check enabled = %v, want none", got)
	}

	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile disabled: %v", err)
	}
	got := policiesWith(t, m, router, policy.SourceDestGuardRole)
	if len(got) != 1 {
		t.Fatalf("guards = %d, want 1", len(got))
	}
	if g := got[0]; g.Priority != 1260 || g.Action != "drop" || g.Match != `outport == "gw-vpc-a" && ip4.src != 10.0.0.0/16` {
		t.Errorf("guard = %d %s %q", g.Priority, g.Action, g.Match)
	}

	port.SourceDestCheckDisabled = false
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile re-enabled: %v", err)
	}
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 0 {
		t.Errorf("guard after the check is enabled again = %v, want none", got)
	}
}

// A failed guard sync fails the pass and leaves the VPC out of the guarded set.
func TestApplySourceDestGuards_SyncFailureIsNotGuarded(t *testing.T) {
	t.Parallel()
	rec, _ := newTestReconciler(t)
	ctx := context.Background()
	intent := freshIntent(t)
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	rec.peeringRoutes = failingPeeringRoutes{err: errors.New("ovsdb transact failed")}
	actual, err := scanActual(ctx, rec.ovn)
	if err != nil {
		t.Fatalf("scanActual: %v", err)
	}
	res := &passResult{}
	if guarded := rec.applySourceDestGuards(ctx, intent, actual, res); guarded["vpc-a"] {
		t.Error("vpc-a reads as guarded after a failed sync")
	}
	if len(res.failures) == 0 {
		t.Error("a failed guard sync recorded no failure")
	}
}
