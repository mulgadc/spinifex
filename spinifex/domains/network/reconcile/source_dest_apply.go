package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// errGuardHeld keeps a guard that intent no longer needs while a port of its
// VPC still has only its MAC lock; the port stage restores the lock first.
var errGuardHeld = errors.New("a port still has only its MAC lock; the guard stays until its address lock returns")

// applySourceDestGuards gives each local VPC router the source/destination
// guard while one of its interfaces has the check disabled, and removes it
// otherwise. An incomplete intent can hide such an interface, so it never
// removes a guard. It returns the VPCs whose guard is in place after this pass.
func (r *reconciler) applySourceDestGuards(ctx context.Context, intent IntentState, actual ActualState, res *passResult) map[string]bool {
	disabled := map[string]bool{}
	for _, p := range intent.Ports {
		if p.SourceDestCheckDisabled {
			disabled[p.VPCID] = true
		}
	}
	guarded := map[string]bool{}
	var relaxed map[string]bool
	var relaxedErr error
	for _, vpcID := range slices.Sorted(maps.Keys(intent.VPCs)) {
		if _, ok := actual.Routers[topology.VPCRouter(vpcID)]; !ok {
			continue
		}
		if !disabled[vpcID] && intent.TopologyIncomplete != nil {
			continue
		}
		if !disabled[vpcID] {
			if relaxed == nil && relaxedErr == nil {
				relaxed, relaxedErr = r.relaxedPortVPCs(ctx)
			}
			if relaxedErr != nil {
				slog.Error("reconcile/apply: port list failed; source/destination guard kept", "vpc_id", vpcID, "err", relaxedErr)
				res.fail(classSDGuard, vpcID, relaxedErr)
				continue
			}
			if relaxed[vpcID] {
				slog.Info("reconcile/apply: source/destination guard kept until port locks return", "vpc_id", vpcID)
				res.fail(classSDGuard, vpcID, errGuardHeld)
				continue
			}
		}
		var want []nbdb.LogicalRouterPolicy
		if disabled[vpcID] {
			want = []nbdb.LogicalRouterPolicy{policy.SourceDestGuard(intent.VPCs[vpcID])}
		}
		err := r.peeringRoutes.SyncSourceDestGuard(ctx, vpcID, want)
		if errors.Is(err, ovn.ErrLogicalRouterNotFound) {
			slog.Debug("reconcile/apply: source/destination guard sync skipped, router gone", "vpc_id", vpcID, "err", err)
			continue
		}
		if err != nil {
			slog.Error("reconcile/apply: source/destination guard sync failed", "vpc_id", vpcID, "err", err)
			res.fail(classSDGuard, vpcID, err)
			continue
		}
		guarded[vpcID] = disabled[vpcID]
	}
	return guarded
}

// relaxedPortVPCs returns the VPCs that have an interface port whose
// port_security is its MAC only, read live from OVN.
func (r *reconciler) relaxedPortVPCs(ctx context.Context) (map[string]bool, error) {
	lsps, err := r.ovn.ListLogicalSwitchPorts(ctx)
	if err != nil {
		return nil, err
	}
	relaxed := map[string]bool{}
	for _, lsp := range lsps {
		if vpcID := lsp.ExternalIDs["spinifex:vpc_id"]; vpcID != "" && macLockOnly(lsp) {
			relaxed[vpcID] = true
		}
	}
	return relaxed, nil
}

// macLockOnly reports an interface port whose port_security is its MAC only.
func macLockOnly(lsp nbdb.LogicalSwitchPort) bool {
	return lsp.ExternalIDs["spinifex:eni_id"] != "" &&
		len(lsp.PortSecurity) == 1 && len(strings.Fields(lsp.PortSecurity[0])) == 1
}
