package policy

import (
	"context"
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

const (
	// SourceDestGuardPriority is above the IGW and NAT reroutes, the drop gate,
	// the system-instance allow and the no-route drops, and below every route
	// row, so a route that claims a packet reroutes it first.
	SourceDestGuardPriority = 1260

	// SourceDestGuardRole is the role of a VPC's source/destination guard.
	SourceDestGuardRole = "source-dest-guard"
)

// SourceDestGuard drops a packet that would leave vpc's gateway with a source
// outside the VPC. A VPC gets it while one of its interfaces has the
// source/destination check disabled.
func SourceDestGuard(vpc topology.VPCSpec) nbdb.LogicalRouterPolicy {
	return nbdb.LogicalRouterPolicy{
		Priority: SourceDestGuardPriority,
		Match:    fmt.Sprintf(`outport == %q && ip4.src != %s`, topology.GatewayRouterPort(vpc.VPCID), vpc.CIDR),
		Action:   "drop",
		Options:  map[string]string{},
		ExternalIDs: map[string]string{
			"spinifex:vpc_id":  vpc.VPCID,
			ovn.ExternalIDRole: SourceDestGuardRole,
		},
	}
}

func isSourceDestGuardRow(p *nbdb.LogicalRouterPolicy) bool {
	return p.ExternalIDs[ovn.ExternalIDRole] == SourceDestGuardRole
}

func (m *peeringRouteManager) SyncSourceDestGuard(ctx context.Context, vpcID string, want []nbdb.LogicalRouterPolicy) error {
	return m.syncRouteRows(ctx, vpcID, want, isSourceDestGuardRow)
}
