package reconcile

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// eniRouteNB renders every interface route row and every 0.0.0.0/0 route on
// vpc-a's router, UUIDs included, so an unchanged render proves a pass wrote nothing.
func eniRouteNB(t *testing.T, ctx context.Context, cli ovn.Client) string {
	t.Helper()
	router := topology.VPCRouter("vpc-a")
	var lines []string
	policies, err := cli.ListLogicalRouterPolicies(ctx, router)
	if err != nil {
		t.Fatalf("ListLogicalRouterPolicies: %v", err)
	}
	for _, p := range policies {
		if strings.HasPrefix(p.ExternalIDs[ovn.ExternalIDRole], "eni-") {
			lines = append(lines, fmt.Sprintf("lrpol %s %d %s %v %s", p.UUID, p.Priority, p.Action, p.Nexthops, p.Match))
		}
	}
	routes, err := cli.ListStaticRoutes(ctx, router)
	if err != nil {
		t.Fatalf("ListStaticRoutes: %v", err)
	}
	for _, r := range routes {
		if r.ExternalIDs[ovn.ExternalIDENIRouteVPC] != "" || r.IPPrefix == "0.0.0.0/0" {
			lines = append(lines, fmt.Sprintf("route %s %s via %s", r.UUID, r.IPPrefix, r.Nexthop))
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// An interface route reconciled into a real NB gets its rows and entry route,
// a steady pass writes nothing, drift is rewritten, a route of the same prefix
// that another owner holds survives, and a deleted appliance leaves the drop.
func TestScenario_InterfaceRoute_Live(t *testing.T) {
	t.Parallel()
	rec, cli := newLiveReconciler(t)
	ctx := context.Background()
	intent := applianceIntent(t, "0.0.0.0/0")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The prune sweeps take a Transit Gateway route with no live record, so
	// the other owner here is a VPC's interface routes.
	other := "rtr-subnet-b"
	if err := cli.AddStaticRoute(ctx, topology.VPCRouter("vpc-a"), &nbdb.LogicalRouterStaticRoute{
		IPPrefix: "0.0.0.0/0", Nexthop: "10.0.2.99", OutputPort: &other,
		ExternalIDs: map[string]string{ovn.ExternalIDENIRouteVPC: "vpc-other"},
	}); err != nil {
		t.Fatalf("seed another owner's route: %v", err)
	}
	before := eniRouteNB(t, ctx, cli)
	for _, want := range []string{
		`1300 drop [] inport == "rtr-subnet-b" && ip4.dst == 0.0.0.0/0 && ip4.dst != 10.0.0.0/16`,
		`1301 reroute [10.0.1.10] inport == "rtr-subnet-b" && ip4.dst == 0.0.0.0/0 && ip4.dst != 10.0.0.0/16`,
		`1250 drop [] outport == "rtr-subnet-a" && ip4.dst != 10.0.1.0/24`,
		"0.0.0.0/0 via 10.0.1.10",
		"0.0.0.0/0 via 10.0.2.99",
	} {
		if !strings.Contains(before, want) {
			t.Errorf("NB rows lack %q:\n%s", want, before)
		}
	}

	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile steady: %v", err)
	}
	if after := eniRouteNB(t, ctx, cli); after != before {
		t.Fatalf("steady pass changed NB:\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}

	if err := cli.DeleteLogicalRouterPolicy(ctx, topology.VPCRouter("vpc-a"), 1250, `outport == "rtr-subnet-a" && ip4.dst != 10.0.1.0/24`); err != nil {
		t.Fatalf("DeleteLogicalRouterPolicy: %v", err)
	}
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile drift: %v", err)
	}
	if got := eniRouteNB(t, ctx, cli); !strings.Contains(got, `1250 drop [] outport == "rtr-subnet-a"`) {
		t.Fatalf("a deleted no-route drop is not rewritten:\n%s", got)
	}

	// The ENI delete path removes the port, then the record.
	if err := rec.topology.DeletePort(ctx, intent.Ports["eni-a"]); err != nil {
		t.Fatalf("DeletePort: %v", err)
	}
	delete(intent.Ports, "eni-a")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile without the appliance: %v", err)
	}
	gone := eniRouteNB(t, ctx, cli)
	if strings.Contains(gone, "reroute") || strings.Contains(gone, "via 10.0.1.10") || strings.Contains(gone, "1250 drop") {
		t.Errorf("rows of the deleted appliance remain:\n%s", gone)
	}
	if !strings.Contains(gone, `1300 drop [] inport == "rtr-subnet-b"`) || !strings.Contains(gone, "0.0.0.0/0 via 10.0.2.99") {
		t.Errorf("the route lost its drop, or another owner's route went:\n%s", gone)
	}
}
