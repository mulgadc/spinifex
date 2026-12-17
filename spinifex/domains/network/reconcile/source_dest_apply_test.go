package reconcile

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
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

	// The pass that restores the port lock keeps the guard, and the next
	// pass removes it.
	port.SourceDestCheckDisabled = false
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile re-enabled = %v, want ErrPassIncomplete", err)
	}
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 1 {
		t.Errorf("guards while the port lock is restored = %d, want 1", len(got))
	}
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile after the lock returned: %v", err)
	}
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 0 {
		t.Errorf("guard after the check is enabled again = %v, want none", got)
	}
}

// failingPortUpdates fails every port update, as a lost OVN write would.
type failingPortUpdates struct {
	ovn.Client
}

func (failingPortUpdates) UpdateLogicalSwitchPort(context.Context, *nbdb.LogicalSwitchPort) error {
	return errors.New("ovsdb transact failed")
}

// While the address lock of a port cannot be restored, its VPC keeps the guard.
func TestApplySourceDestGuards_HeldWhileLockRestoreFails(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	router := topology.VPCRouter("vpc-a")
	intent := freshIntent(t)
	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile disabled: %v", err)
	}

	port.SourceDestCheckDisabled = false
	intent.Ports["eni-a"] = port
	live := rec.ovn
	rec.ovn = failingPortUpdates{Client: live}
	for range 2 {
		if err := rec.Reconcile(ctx, intent); !errors.Is(err, ErrPassIncomplete) {
			t.Fatalf("Reconcile with a failing port update = %v, want ErrPassIncomplete", err)
		}
	}
	if got := portLSP(t, m, "eni-a").PortSecurity; !slices.Equal(got, []string{"02:00:00:00:00:01"}) {
		t.Fatalf("port_security = %v, want the MAC only", got)
	}
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 1 {
		t.Errorf("guards while the lock cannot return = %d, want 1", len(got))
	}

	rec.ovn = live
	_ = rec.Reconcile(ctx, intent)
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile after the lock returned: %v", err)
	}
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 0 {
		t.Errorf("guard after the lock returned = %v, want none", got)
	}
}

// An incomplete intent can hide the disabled interface, so the guard stays.
func TestApplySourceDestGuards_IncompleteIntentKeepsGuard(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	router := topology.VPCRouter("vpc-a")
	intent := freshIntent(t)
	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile disabled: %v", err)
	}
	delete(intent.Ports, "eni-a")
	intent.TopologyIncomplete = errors.New("1 topology record(s) unusable")
	actual, err := scanActual(ctx, rec.ovn)
	if err != nil {
		t.Fatalf("scanActual: %v", err)
	}
	rec.applySourceDestGuards(ctx, intent, actual, &passResult{})
	if got := policiesWith(t, m, router, policy.SourceDestGuardRole); len(got) != 1 {
		t.Errorf("guards after an incomplete read = %d, want 1", len(got))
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

func portLSP(t *testing.T, m *mock.Client, portID string) *nbdb.LogicalSwitchPort {
	t.Helper()
	lsp, err := m.GetLogicalSwitchPort(context.Background(), topology.Port(portID))
	if err != nil {
		t.Fatalf("GetLogicalSwitchPort %s: %v", portID, err)
	}
	return lsp
}

// An existing port drops its address lock when the check is disabled, keeps
// its MAC lock and its addresses, and gets the full lock back when enabled.
func TestApplyPorts_PortSecurityConvergesBothWays(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	intent := freshIntent(t)
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	full := []string{"02:00:00:00:00:01 10.0.1.10"}
	if got := portLSP(t, m, "eni-a").PortSecurity; !slices.Equal(got, full) {
		t.Fatalf("port_security = %v, want %v", got, full)
	}

	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile disabled: %v", err)
	}
	lsp := portLSP(t, m, "eni-a")
	if !slices.Equal(lsp.PortSecurity, []string{"02:00:00:00:00:01"}) {
		t.Errorf("disabled port_security = %v, want the MAC only", lsp.PortSecurity)
	}
	if !slices.Equal(lsp.Addresses, full) {
		t.Errorf("disabled addresses = %v, want %v", lsp.Addresses, full)
	}

	port.SourceDestCheckDisabled = false
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(ctx, intent); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile enabled = %v, want ErrPassIncomplete while the guard is held", err)
	}
	if got := portLSP(t, m, "eni-a").PortSecurity; !slices.Equal(got, full) {
		t.Errorf("re-enabled port_security = %v, want %v", got, full)
	}
}

// A port created with the check disabled gets the MAC lock in the same pass,
// because the guard stage runs first.
func TestApplyPorts_CreateDisabledPortAfterGuard(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	intent := freshIntent(t)
	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	if err := rec.Reconcile(context.Background(), intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := portLSP(t, m, "eni-a").PortSecurity; !slices.Equal(got, []string{"02:00:00:00:00:01"}) {
		t.Errorf("port_security = %v, want the MAC only", got)
	}
	if got := policiesWith(t, m, topology.VPCRouter("vpc-a"), policy.SourceDestGuardRole); len(got) != 1 {
		t.Errorf("guards = %d, want 1", len(got))
	}
}

// Without the guard a disabled port keeps the full lock, and the pass fails
// so that it is retried.
func TestApplyPorts_NoGuardKeepsAddressLock(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	intent := freshIntent(t)
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	rec.peeringRoutes = failingPeeringRoutes{err: errors.New("ovsdb transact failed")}
	if err := rec.Reconcile(ctx, intent); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile = %v, want ErrPassIncomplete", err)
	}
	if got := portLSP(t, m, "eni-a").PortSecurity; !slices.Equal(got, []string{"02:00:00:00:00:01 10.0.1.10"}) {
		t.Errorf("port_security without the guard = %v, want the full lock", got)
	}
}
