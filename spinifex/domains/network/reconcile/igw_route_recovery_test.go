//test:in-package — sets the reconciler's unexported reloadIntent and localPorts
// hooks, so a drift pass reads intent from a real JetStream the way vpcd does.

package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// An internet gateway route stored on a main table is realised by reconcile
// alone: a partial pass applies nothing, and the pass after the repair installs
// the implicit subnet's reroute and removes its drop gate.
func TestDriftPassRealisesAMainTableIGWRouteAfterRepair(t *testing.T) {
	t.Parallel()
	js := startKV(t)
	f := twoVPCFixture(t)
	f.set(ec2igw.KVBucketIGW, "acct.igw-a", mustJSON(t, ec2igw.IGWRecord{InternetGatewayId: "igw-a", VpcId: "vpc-a", State: "available"}))
	f.set(ec2routetable.KVBucketRouteTables, "acct.rtb-a", mustJSON(t, ec2routetable.RouteTableRecord{RouteTableId: "rtb-a", VpcId: "vpc-a", IsMain: true}))
	f.set(ec2vpc.KVBucketSubnets, "acct.subnet-x", mustJSON(t, ec2vpc.SubnetRecord{SubnetId: "subnet-x", VpcId: "vpc-a", CidrBlock: "10.0.2.0/24", AvailabilityZone: "us-east-1a"}))
	f.set(ec2routetable.KVBucketRouteTables, "acct.rtb-x", mustJSON(t, ec2routetable.RouteTableRecord{
		RouteTableId: "rtb-x", VpcId: "vpc-a",
		Associations: []ec2routetable.AssociationRecord{{AssociationId: "rtbassoc-x", SubnetId: "subnet-x"}},
	}))
	f.seed(t, js)
	r, m := newTestReconciler(t)
	r.reloadIntent = kvLoader(js)
	r.localPorts = noLocalTaps
	convergeFromKV(t, r, js)
	// count is the number of policies at priority on the implicit subnet-a.
	count := func(priority int) int {
		return countPolicies(t, m, priority, "subnet-a")
	}
	explicitGated := func() bool { return countPolicies(t, m, policy.SubnetEgressPriorityDrop, "subnet-x") == 1 }
	if !explicitGated() {
		t.Fatalf("explicitly associated subnet-x has no drop gate before the route")
	}
	if count(policy.SubnetEgressPriorityDrop) != 1 || count(policy.SubnetEgressPriorityIGW) != 0 {
		t.Fatalf("before the route: drop=%d reroute=%d, want 1 and 0",
			count(policy.SubnetEgressPriorityDrop), count(policy.SubnetEgressPriorityIGW))
	}

	putRaw(t, js, ec2routetable.KVBucketRouteTables, "acct.rtb-a", mustJSON(t, ec2routetable.RouteTableRecord{
		RouteTableId: "rtb-a", VpcId: "vpc-a", IsMain: true,
		Routes: []ec2routetable.RouteRecord{{DestinationCidrBlock: "0.0.0.0/0", GatewayId: "igw-a", State: "active"}},
	}))
	eniB := f[ec2vpc.KVBucketENIs]["acct.eni-b"]
	putRaw(t, js, ec2vpc.KVBucketENIs, "acct.eni-b", poison)
	intent, err := LoadIntentFromKV(t.Context(), js, "us-east-1a")
	if err != nil {
		t.Fatalf("LoadIntentFromKV: %v", err)
	}
	if err := r.Reconcile(t.Context(), intent); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("partial Reconcile = %v, want ErrPassIncomplete", err)
	}
	if count(policy.SubnetEgressPriorityDrop) != 1 || count(policy.SubnetEgressPriorityIGW) != 0 {
		t.Fatalf("partial pass changed egress: drop=%d reroute=%d, want 1 and 0",
			count(policy.SubnetEgressPriorityDrop), count(policy.SubnetEgressPriorityIGW))
	}

	putRaw(t, js, ec2vpc.KVBucketENIs, "acct.eni-b", eniB)
	convergeFromKV(t, r, js)
	if count(policy.SubnetEgressPriorityDrop) != 0 || count(policy.SubnetEgressPriorityIGW) != 1 {
		t.Errorf("after repair: drop=%d reroute=%d, want 0 and 1",
			count(policy.SubnetEgressPriorityDrop), count(policy.SubnetEgressPriorityIGW))
	}
	if !explicitGated() || countPolicies(t, m, policy.SubnetEgressPriorityIGW, "subnet-x") != 0 {
		t.Errorf("the main table's route reached subnet-x, which is explicitly associated with rtb-x")
	}
}

func countPolicies(t *testing.T, m interface {
	ListLogicalRouterPolicies(context.Context, string) ([]nbdb.LogicalRouterPolicy, error)
}, priority int, subnetID string) int {
	t.Helper()
	policies, err := m.ListLogicalRouterPolicies(t.Context(), topology.VPCRouter("vpc-a"))
	if err != nil {
		t.Fatalf("ListLogicalRouterPolicies: %v", err)
	}
	n := 0
	for _, p := range policies {
		if p.Priority == priority && strings.Contains(p.Match, fmt.Sprintf("inport == %q", topology.SubnetRouterPort(subnetID))) {
			n++
		}
	}
	return n
}
