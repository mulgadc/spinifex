package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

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
	for _, vpcID := range slices.Sorted(maps.Keys(intent.VPCs)) {
		if _, ok := actual.Routers[topology.VPCRouter(vpcID)]; !ok {
			continue
		}
		if !disabled[vpcID] && intent.TopologyIncomplete != nil {
			continue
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
