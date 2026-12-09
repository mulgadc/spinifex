package reconcile

import (
	"context"
	"testing"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// A start sends no NAT add for its automatic address, so the drift pass alone
// must move the interface to an Elastic IP that replaces that address. A stale
// add for the old address, which replaces the Elastic IP rule, is undone too.
func TestReconcile_AnElasticIPReplacingAnAutomaticAddressConverges(t *testing.T) {
	t.Parallel()
	const (
		auto, eip = "198.51.100.20", "203.0.113.30"
		acct, mac = "111111111111", "02:00:00:00:0a:04"
	)
	ctx := context.Background()
	js := startKV(t)
	seedOverlappingTenants(t, js, auto)

	r, m := newTestReconciler(t)
	hosts := &hostBindings{bound: map[string]struct{}{}}
	nat, err := policy.NewNATManager(m, policy.NATModeRouted, policy.WithHostEIPBinder(hosts.hooks()))
	if err != nil {
		t.Fatalf("NewNATManager: %v", err)
	}
	r.nat = nat
	r.reloadIntent = func(ctx context.Context) (IntentState, error) {
		return LoadIntentFromKV(ctx, js, "us-east-1a")
	}
	pass := func() {
		t.Helper()
		intent, err := r.reloadIntent(ctx)
		if err != nil {
			t.Fatalf("LoadIntentFromKV: %v", err)
		}
		if err := r.Reconcile(ctx, intent); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if err := r.ReconcileHostEIPs(ctx); err != nil {
			t.Fatalf("ReconcileHostEIPs: %v", err)
		}
	}
	assertOnlyEIP := func(stage string) {
		t.Helper()
		row := findNATByExternal(m, "dnat_and_snat", eip)
		if row == nil {
			t.Fatalf("%s: dnat_and_snat for the Elastic IP %s missing", stage, eip)
		}
		if got := row.ExternalIDs["spinifex:logical_port"]; got != topology.Port("eni-a") {
			t.Errorf("%s: Elastic IP row owned by %q, want %q", stage, got, topology.Port("eni-a"))
		}
		if findNATByExternal(m, "dnat_and_snat", auto) != nil {
			t.Errorf("%s: the replaced automatic address %s still has a dnat_and_snat row", stage, auto)
		}
		if _, ok := hosts.bound[auto]; ok {
			t.Errorf("%s: the replaced automatic address %s is still bound on the host", stage, auto)
		}
	}

	pass()
	if findNATByExternal(m, "dnat_and_snat", auto) == nil {
		t.Fatalf("the automatic address %s from the ENI record has no dnat_and_snat row", auto)
	}

	// AssociateAddress writes the EIP record and stamps the ENI with it.
	seedAssociatedEIP(t, js, acct, "a", eip, mac)
	seedKV(t, js, ec2vpc.KVBucketENIs, acct+".eni-a", ec2vpc.ENIRecord{
		NetworkInterfaceId: "eni-a", SubnetId: "subnet-a", VpcId: "vpc-a",
		PrivateIpAddress: "172.31.0.4", MacAddress: mac,
		SecurityGroupIds: []string{"sg-a"}, PublicIpAddress: eip,
	})
	pass()
	assertOnlyEIP("after the association")

	if err := nat.AddEIP(ctx, policy.EIPSpec{VPCID: "vpc-a", ExternalIP: auto, LogicalIP: "172.31.0.4",
		PortName: topology.Port("eni-a"), MAC: mac}); err != nil {
		t.Fatalf("stale AddEIP: %v", err)
	}
	if findNATByExternal(m, "dnat_and_snat", eip) != nil {
		t.Fatalf("the stale add left the Elastic IP row, so the pass below repairs nothing")
	}
	pass()
	assertOnlyEIP("after a stale add for the automatic address")
}
