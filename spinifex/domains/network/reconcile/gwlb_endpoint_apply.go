package reconcile

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// External IDs of the ports this pass owns. They are not spinifex:eni_id,
// whose sweep removes every port that is not a guest interface.
const (
	extIDGWLBTrunk    = "spinifex:gwlb_trunk"
	extIDGWLBEndpoint = "spinifex:gwlb_endpoint"
	extIDConnection   = "spinifex:vpce_connection_id"
	extIDSubnet       = "spinifex:subnet_id"
)

// desiredGWLBPort is one port this pass owns and the switch that holds it.
type desiredGWLBPort struct {
	switchName string
	lsp        nbdb.LogicalSwitchPort
}

// gwlbPorts compiles the trunk and child ports intent names, by port name.
func gwlbPorts(intent IntentState) map[string]desiredGWLBPort {
	want := map[string]desiredGWLBPort{}
	for _, t := range intent.Trunks {
		want[topology.TrunkPort(t.LBID)] = desiredGWLBPort{
			switchName: topology.SubnetSwitch(t.SubnetID),
			lsp: nbdb.LogicalSwitchPort{
				Name: topology.TrunkPort(t.LBID), Addresses: []string{t.MAC}, PortSecurity: []string{t.MAC},
				ExternalIDs: map[string]string{extIDGWLBTrunk: t.LBID, extIDSubnet: t.SubnetID},
			},
		}
	}
	for _, e := range intent.GWLBEndpoints {
		parent, tag := topology.TrunkPort(e.LBID), e.VLAN
		want[topology.Port(e.ENIID)] = desiredGWLBPort{
			switchName: topology.SubnetSwitch(e.SubnetID),
			lsp: nbdb.LogicalSwitchPort{
				Name:         topology.Port(e.ENIID),
				Addresses:    []string{e.MAC + " " + e.IP.String()},
				PortSecurity: []string{e.MAC},
				ParentName:   &parent,
				TagRequest:   &tag,
				ExternalIDs: map[string]string{
					extIDGWLBEndpoint: e.EndpointID, extIDConnection: e.ConnectionID, extIDSubnet: e.SubnetID,
				},
			},
		}
	}
	return want
}

// applyGWLBPorts makes the trunk and endpoint child ports exactly what intent
// names. A port whose connection is gone or rejected is removed, so its tag
// cannot carry traffic; an incomplete intent removes nothing.
func (r *reconciler) applyGWLBPorts(ctx context.Context, intent IntentState, actual ActualState, res *passResult) {
	lsps, err := r.ovn.ListLogicalSwitchPorts(ctx)
	if err != nil {
		res.fail(classGWLBPort, "list", err)
		return
	}
	have := map[string]nbdb.LogicalSwitchPort{}
	for _, lsp := range lsps {
		if lsp.ExternalIDs[extIDGWLBTrunk] != "" || lsp.ExternalIDs[extIDGWLBEndpoint] != "" {
			have[lsp.Name] = lsp
		}
	}
	want := gwlbPorts(intent)
	// Trunks first, so a child port never names a parent that does not exist.
	names := slices.SortedFunc(maps.Keys(want), func(a, b string) int {
		return compareTrunkFirst(want[a].lsp, want[b].lsp, a, b)
	})
	for _, name := range names {
		d := want[name]
		if _, ok := actual.Switches[d.switchName]; !ok {
			continue
		}
		cur, exists := have[name]
		switch {
		case !exists:
			lsp := d.lsp
			if err := r.ovn.CreateLogicalSwitchPort(ctx, d.switchName, &lsp); err != nil {
				slog.Warn("reconcile/apply: gateway load balancer port create failed", "port", name, "err", err)
				res.fail(classGWLBPort, name, err)
			}
		case !sameGWLBPort(cur, d.lsp):
			lsp := d.lsp
			lsp.UUID = cur.UUID
			if err := r.ovn.UpdateLogicalSwitchPort(ctx, &lsp); err != nil {
				slog.Warn("reconcile/apply: gateway load balancer port update failed", "port", name, "err", err)
				res.fail(classGWLBPort, name, err)
			}
		}
	}
	if intent.TopologyIncomplete != nil {
		return
	}
	// Children first, so a trunk is never removed under a child port.
	stale := slices.SortedFunc(maps.Keys(have), func(a, b string) int {
		return -compareTrunkFirst(have[a], have[b], a, b)
	})
	removed := map[string]bool{}
	for _, name := range stale {
		if _, ok := want[name]; ok {
			continue
		}
		subnet := have[name].ExternalIDs[extIDSubnet]
		// Another AZ's subnet is its own reconciler's to sweep.
		if _, ok := intent.Subnets[subnet]; !ok {
			continue
		}
		if err := r.ovn.DeleteLogicalSwitchPort(ctx, topology.SubnetSwitch(subnet), name); err != nil {
			slog.Warn("reconcile/apply: gateway load balancer port delete failed", "port", name, "err", err)
			res.fail(classGWLBPort, name, err)
			continue
		}
		removed[name] = true
	}
	r.confirmRetiredGWLBPorts(ctx, intent, have, removed, res)
}

// confirmRetiredGWLBPorts tells EC2 that each deleting endpoint in a local
// subnet has no child port, so the reaper may release its ENI and VLAN.
func (r *reconciler) confirmRetiredGWLBPorts(ctx context.Context, intent IntentState, have map[string]nbdb.LogicalSwitchPort, removed map[string]bool, res *passResult) {
	if r.markGWLBPortReleased == nil {
		return
	}
	for _, e := range intent.GWLBRetiring {
		if _, ok := intent.Subnets[e.SubnetID]; !ok {
			continue
		}
		name := topology.Port(e.ENIID)
		if _, exists := have[name]; exists && !removed[name] {
			continue
		}
		if err := r.markGWLBPortReleased(ctx, e.AccountID, e.EndpointID); err != nil {
			slog.Warn("reconcile/apply: marking endpoint port released failed", "vpcEndpointId", e.EndpointID, "err", err)
			res.fail(classGWLBPort, e.EndpointID, err)
		}
	}
}

// compareTrunkFirst orders trunk ports before child ports, then by name.
func compareTrunkFirst(a, b nbdb.LogicalSwitchPort, an, bn string) int {
	at, bt := a.ParentName == nil, b.ParentName == nil
	switch {
	case at && !bt:
		return -1
	case !at && bt:
		return 1
	case an < bn:
		return -1
	case an > bn:
		return 1
	}
	return 0
}

func sameGWLBPort(cur, want nbdb.LogicalSwitchPort) bool {
	return slices.Equal(cur.Addresses, want.Addresses) && slices.Equal(cur.PortSecurity, want.PortSecurity) &&
		equalPtr(cur.ParentName, want.ParentName) && equalPtr(cur.TagRequest, want.TagRequest) &&
		maps.Equal(cur.ExternalIDs, want.ExternalIDs)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
