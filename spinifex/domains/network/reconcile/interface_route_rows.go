package reconcile

import (
	"context"
	"errors"
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
)

// ErrPassRunning refuses a row count while a reconcile pass holds the lease;
// that pass can still write rows from intent it loaded before the count.
var ErrPassRunning = errors.New("a network reconcile pass is running; run the rollback again")

// InterfaceRouteRows are the NB rows that interface routes and disabled
// source/destination checks leave, which a release below the level cannot remove.
type InterfaceRouteRows struct {
	// Routes are the router policies and static routes of interface routes.
	Routes int
	Guards int
	// Relaxed are interface ports whose port_security is their MAC only.
	Relaxed int
}

// CountInterfaceRouteRows counts the rows under the reconcile lease, so no
// pass that loaded intent before the count writes after it, and releases it.
func CountInterfaceRouteRows(ctx context.Context, lease *kvsync.Lease, nb ovn.Client) (InterfaceRouteRows, error) {
	var rows InterfaceRouteRows
	tok, err := lease.TryLock(ctx)
	if _, held := errors.AsType[*kvsync.HeldError](err); held {
		return rows, fmt.Errorf("%w: %w", ErrPassRunning, err)
	}
	if err != nil {
		return rows, fmt.Errorf("take the reconcile lease: %w", err)
	}
	defer lease.Unlock(context.WithoutCancel(ctx), tok)

	routers, err := nb.ListLogicalRouters(ctx)
	if err != nil {
		return rows, fmt.Errorf("list routers: %w", err)
	}
	for _, lr := range routers {
		policies, err := nb.ListLogicalRouterPolicies(ctx, lr.Name)
		if err != nil {
			return rows, fmt.Errorf("list policies of %s: %w", lr.Name, err)
		}
		for _, p := range policies {
			switch {
			case isInterfaceRoutePolicy(p):
				rows.Routes++
			case p.ExternalIDs[ovn.ExternalIDRole] == policy.SourceDestGuardRole:
				rows.Guards++
			}
		}
		routes, err := nb.ListStaticRoutes(ctx, lr.Name)
		if err != nil {
			return rows, fmt.Errorf("list static routes of %s: %w", lr.Name, err)
		}
		for _, r := range routes {
			if r.ExternalIDs[ovn.ExternalIDENIRouteVPC] != "" {
				rows.Routes++
			}
		}
	}
	lsps, err := nb.ListLogicalSwitchPorts(ctx)
	if err != nil {
		return rows, fmt.Errorf("list ports: %w", err)
	}
	for _, lsp := range lsps {
		if lsp.ExternalIDs["spinifex:vpc_id"] != "" && macLockOnly(lsp) {
			rows.Relaxed++
		}
	}
	return rows, nil
}

func isInterfaceRoutePolicy(p nbdb.LogicalRouterPolicy) bool {
	switch p.ExternalIDs[ovn.ExternalIDRole] {
	case policy.InterfaceRouteDropRole, policy.InterfaceRerouteRole, policy.InterfaceNoRouteRole:
		return true
	}
	return false
}
