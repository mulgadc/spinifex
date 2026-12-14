package mock

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

// ReplaceACLs must no-op on an unchanged set (stable ACL UUIDs) and swap on a
// changed set, mirroring LiveClient.
func TestMockReplaceACLs_IdempotentNoChurn(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if _, _, err := m.EnsurePortGroup(ctx, "pg-acl", nil); err != nil {
		t.Fatalf("EnsurePortGroup: %v", err)
	}
	specs := []ovn.ACLSpec{
		{Direction: "to-lport", Priority: 1001, Match: "ip4", Action: "allow-related"},
		{Direction: "from-lport", Priority: 1002, Match: "ip4", Action: "allow-related"},
	}

	if err := m.ReplaceACLs(ctx, "pg-acl", specs); err != nil {
		t.Fatalf("ReplaceACLs #1: %v", err)
	}
	before := append([]string(nil), m.PortGroups["pg-acl"].ACLs...)

	if err := m.ReplaceACLs(ctx, "pg-acl", specs); err != nil {
		t.Fatalf("ReplaceACLs #2 (identical): %v", err)
	}
	after := m.PortGroups["pg-acl"].ACLs
	if len(before) != len(after) {
		t.Fatalf("ACL count changed on identical ReplaceACLs: %d → %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("identical ReplaceACLs churned ACL UUID: %q → %q", before[i], after[i])
		}
	}

	if err := m.ReplaceACLs(ctx, "pg-acl", specs[:1]); err != nil {
		t.Fatalf("ReplaceACLs #3 (changed): %v", err)
	}
	if got := len(m.PortGroups["pg-acl"].ACLs); got != 1 {
		t.Fatalf("changed ReplaceACLs: ACL count = %d, want 1", got)
	}
}

func TestClient_DeleteAllNATsByExternalIP(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	_ = m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{
		Name:        "vpc-r1",
		ExternalIDs: map[string]string{"spinifex:vpc_id": "r1"},
	})
	_ = m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{
		Name:        "vpc-r2",
		ExternalIDs: map[string]string{"spinifex:vpc_id": "r2"},
	})

	_ = m.AddNAT(ctx, "vpc-r1", &nbdb.NAT{
		Type: "dnat_and_snat", ExternalIP: "192.168.1.50", LogicalIP: "10.0.0.1",
	})
	_ = m.AddNAT(ctx, "vpc-r2", &nbdb.NAT{
		Type: "dnat_and_snat", ExternalIP: "192.168.1.50", LogicalIP: "10.200.0.1",
	})
	// Unrelated NAT on r1 that should be untouched.
	_ = m.AddNAT(ctx, "vpc-r1", &nbdb.NAT{
		Type: "dnat_and_snat", ExternalIP: "192.168.1.99", LogicalIP: "10.0.0.2",
	})

	removed, err := m.DeleteAllNATsByExternalIP(ctx, "dnat_and_snat", "192.168.1.50")
	if err != nil {
		t.Fatalf("DeleteAllNATsByExternalIP: %v", err)
	}
	if removed != 2 {
		t.Errorf("expected 2 removed, got %d", removed)
	}

	r1, _ := m.GetLogicalRouter(ctx, "vpc-r1")
	if len(r1.NAT) != 1 {
		t.Errorf("r1 should retain 1 unrelated NAT, got %d", len(r1.NAT))
	}

	r2, _ := m.GetLogicalRouter(ctx, "vpc-r2")
	if len(r2.NAT) != 0 {
		t.Errorf("r2 should have 0 NAT rules, got %d", len(r2.NAT))
	}

	removed, err = m.DeleteAllNATsByExternalIP(ctx, "dnat_and_snat", "192.168.1.50")
	if err != nil {
		t.Fatalf("second DeleteAllNATsByExternalIP: %v", err)
	}
	if removed != 0 {
		t.Errorf("expected 0 removed on second call, got %d", removed)
	}
}

func TestClient_DeleteNAT_RemovesAllMatches(t *testing.T) {
	m := New()
	ctx := context.Background()

	_ = m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-r1"})
	_ = m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-r2"})

	// Two duplicate snat rows for the same subnet on r1 (the leak shape), plus an
	// unrelated rule on r1 and the same CIDR on r2 (cross-router isolation).
	_ = m.AddNAT(ctx, "vpc-r1", &nbdb.NAT{Type: "snat", ExternalIP: "9.9.9.9", LogicalIP: "172.31.16.0/20"})
	_ = m.AddNAT(ctx, "vpc-r1", &nbdb.NAT{Type: "snat", ExternalIP: "9.9.9.9", LogicalIP: "172.31.16.0/20"})
	_ = m.AddNAT(ctx, "vpc-r1", &nbdb.NAT{Type: "snat", ExternalIP: "9.9.9.9", LogicalIP: "172.31.0.0/20"})
	_ = m.AddNAT(ctx, "vpc-r2", &nbdb.NAT{Type: "snat", ExternalIP: "8.8.8.8", LogicalIP: "172.31.16.0/20"})

	if err := m.DeleteNAT(ctx, "vpc-r1", "snat", "172.31.16.0/20"); err != nil {
		t.Fatalf("DeleteNAT: %v", err)
	}

	r1, _ := m.GetLogicalRouter(ctx, "vpc-r1")
	if len(r1.NAT) != 1 {
		t.Errorf("r1 should retain 1 unrelated NAT, got %d", len(r1.NAT))
	}
	r2, _ := m.GetLogicalRouter(ctx, "vpc-r2")
	if len(r2.NAT) != 1 {
		t.Errorf("r2 NAT must be untouched, got %d", len(r2.NAT))
	}

	if err := m.DeleteNAT(ctx, "vpc-r1", "snat", "172.31.16.0/20"); err == nil {
		t.Errorf("second DeleteNAT must return ErrNATNotFound")
	}
}

func TestSetGatewayChassis_Idempotent(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-A"}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	if err := m.CreateLogicalRouterPort(ctx, "vpc-A", &nbdb.LogicalRouterPort{Name: "gw-A"}); err != nil {
		t.Fatalf("CreateLogicalRouterPort: %v", err)
	}

	if err := m.SetGatewayChassis(ctx, "gw-A", "chassis-1", 20); err != nil {
		t.Fatalf("SetGatewayChassis (1): %v", err)
	}
	if err := m.SetGatewayChassis(ctx, "gw-A", "chassis-1", 20); err != nil {
		t.Fatalf("SetGatewayChassis (2): %v", err)
	}

	rows, err := m.ListGatewayChassis(ctx)
	if err != nil {
		t.Fatalf("ListGatewayChassis: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d (%v)", len(rows), rows)
	}
	if m.SetGatewayChassisCalls != 1 {
		t.Errorf("expected 1 create call, got %d", m.SetGatewayChassisCalls)
	}
	if m.UpdateGatewayChassisPriorityCalls != 0 {
		t.Errorf("expected 0 priority updates, got %d", m.UpdateGatewayChassisPriorityCalls)
	}
}

func TestSetGatewayChassis_UpdatesPriority(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-A"}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	if err := m.CreateLogicalRouterPort(ctx, "vpc-A", &nbdb.LogicalRouterPort{Name: "gw-A"}); err != nil {
		t.Fatalf("CreateLogicalRouterPort: %v", err)
	}

	if err := m.SetGatewayChassis(ctx, "gw-A", "chassis-1", 20); err != nil {
		t.Fatalf("SetGatewayChassis at 20: %v", err)
	}
	if err := m.SetGatewayChassis(ctx, "gw-A", "chassis-1", 15); err != nil {
		t.Fatalf("SetGatewayChassis at 15: %v", err)
	}

	rows, err := m.ListGatewayChassis(ctx)
	if err != nil {
		t.Fatalf("ListGatewayChassis: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row (mutated, not duplicated), got %d", len(rows))
	}
	if rows[0].Priority != 15 {
		t.Errorf("expected priority 15 after update, got %d", rows[0].Priority)
	}
	if m.UpdateGatewayChassisPriorityCalls != 1 {
		t.Errorf("expected 1 priority update, got %d", m.UpdateGatewayChassisPriorityCalls)
	}
}

// N concurrent EnsureLogicalRouter calls for the same Name must converge to
// a single row.
func TestEnsureLogicalRouter_ConcurrentSingleSurvivor(t *testing.T) {
	const callers = 50
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	uuids := make([]string, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			lr, _, err := m.EnsureLogicalRouter(ctx, &nbdb.LogicalRouter{
				Name:        "vpc-vpc-X",
				ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-X"},
			})
			if err != nil {
				t.Errorf("EnsureLogicalRouter[%d]: %v", i, err)
				return
			}
			uuids[i] = lr.UUID
		}(i)
	}
	close(start)
	wg.Wait()

	first := uuids[0]
	if first == "" {
		t.Fatalf("caller 0 got empty UUID")
	}
	for i, u := range uuids {
		if u != first {
			t.Errorf("caller %d UUID mismatch: %q vs %q", i, u, first)
		}
	}

	rows, err := m.ListLogicalRouters(ctx)
	if err != nil {
		t.Fatalf("ListLogicalRouters: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 router after concurrent EnsureLogicalRouter, got %d", len(rows))
	}
}

// Sequential second EnsureLogicalRouter for an existing Name returns the
// pre-existing row.
func TestEnsureLogicalRouter_ReturnsExistingOnSecondCall(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	first, created, err := m.EnsureLogicalRouter(ctx, &nbdb.LogicalRouter{
		Name:        "vpc-vpc-Y",
		ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-Y", "spinifex:cidr": ""},
	})
	if err != nil {
		t.Fatalf("EnsureLogicalRouter first call: %v", err)
	}
	if !created {
		t.Errorf("first call should report created=true")
	}
	second, created, err := m.EnsureLogicalRouter(ctx, &nbdb.LogicalRouter{
		Name:        "vpc-vpc-Y",
		ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-Y", "spinifex:cidr": "10.0.0.0/16"},
	})
	if err != nil {
		t.Fatalf("EnsureLogicalRouter second call: %v", err)
	}
	if created {
		t.Errorf("second call should report created=false")
	}
	if first.UUID != second.UUID {
		t.Errorf("second call returned different UUID: %q vs %q", second.UUID, first.UUID)
	}
}

func TestEnsureLogicalSwitch_ConcurrentSingleSurvivor(t *testing.T) {
	const callers = 30
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	uuids := make([]string, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ls, _, err := m.EnsureLogicalSwitch(ctx, &nbdb.LogicalSwitch{
				Name:        "subnet-subnet-Z",
				ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-Z"},
			})
			if err != nil {
				t.Errorf("EnsureLogicalSwitch[%d]: %v", i, err)
				return
			}
			uuids[i] = ls.UUID
		}(i)
	}
	close(start)
	wg.Wait()

	first := uuids[0]
	for i, u := range uuids {
		if u != first {
			t.Errorf("caller %d UUID mismatch: %q vs %q", i, u, first)
		}
	}
	rows, err := m.ListLogicalSwitches(ctx)
	if err != nil {
		t.Fatalf("ListLogicalSwitches: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 switch, got %d", len(rows))
	}
}

func TestEnsurePortGroup_ConcurrentSingleSurvivor(t *testing.T) {
	const callers = 30
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	uuids := make([]string, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			pg, _, err := m.EnsurePortGroup(ctx, "sg-pg-A", nil)
			if err != nil {
				t.Errorf("EnsurePortGroup[%d]: %v", i, err)
				return
			}
			uuids[i] = pg.UUID
		}(i)
	}
	close(start)
	wg.Wait()

	first := uuids[0]
	for i, u := range uuids {
		if u != first {
			t.Errorf("caller %d UUID mismatch: %q vs %q", i, u, first)
		}
	}
	rows, err := m.ListPortGroups(ctx)
	if err != nil {
		t.Fatalf("ListPortGroups: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 port group, got %d", len(rows))
	}
}

func TestLogicalRouterPolicies_RouterMissing(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if err := m.AddLogicalRouterPolicy(ctx, "vpc-missing", &nbdb.LogicalRouterPolicy{
		Priority: 1000, Match: "inport == \"x\"", Action: "reroute",
	}); err == nil {
		t.Fatal("AddLogicalRouterPolicy: expected error for missing router")
	}

	if _, err := m.FindLogicalRouterPolicy(ctx, "vpc-missing", 1000, "x"); err == nil {
		t.Fatal("FindLogicalRouterPolicy: expected error for missing router")
	}

	if _, err := m.ListLogicalRouterPolicies(ctx, "vpc-missing"); err == nil {
		t.Fatal("ListLogicalRouterPolicies: expected error for missing router")
	}

	if err := m.DeleteLogicalRouterPolicy(ctx, "vpc-missing", 1000, "x"); err == nil {
		t.Fatal("DeleteLogicalRouterPolicy: expected error for missing router")
	}
}

func TestLogicalRouterPolicies_Roundtrip(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-r1"}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}

	nexthop := "192.168.1.1"
	p1 := &nbdb.LogicalRouterPolicy{Priority: 1000, Match: `inport == "rtr-a"`, Action: "reroute", Nexthop: &nexthop}
	p2 := &nbdb.LogicalRouterPolicy{Priority: 900, Match: `inport == "rtr-b"`, Action: "reroute", Nexthop: &nexthop}

	if err := m.AddLogicalRouterPolicy(ctx, "vpc-r1", p1); err != nil {
		t.Fatalf("AddLogicalRouterPolicy p1: %v", err)
	}
	if err := m.AddLogicalRouterPolicy(ctx, "vpc-r1", p2); err != nil {
		t.Fatalf("AddLogicalRouterPolicy p2: %v", err)
	}

	got, err := m.FindLogicalRouterPolicy(ctx, "vpc-r1", 1000, `inport == "rtr-a"`)
	if err != nil || got == nil {
		t.Fatalf("FindLogicalRouterPolicy: %v %v", got, err)
	}
	if got.Match != `inport == "rtr-a"` {
		t.Errorf("Find match mismatch: %q", got.Match)
	}

	miss, err := m.FindLogicalRouterPolicy(ctx, "vpc-r1", 1000, `inport == "nope"`)
	if err != nil || miss != nil {
		t.Errorf("FindLogicalRouterPolicy (miss): %v %v", miss, err)
	}

	policies, err := m.ListLogicalRouterPolicies(ctx, "vpc-r1")
	if err != nil {
		t.Fatalf("ListLogicalRouterPolicies: %v", err)
	}
	if len(policies) != 2 {
		t.Fatalf("expected 2 policies, got %d", len(policies))
	}

	if err := m.DeleteLogicalRouterPolicy(ctx, "vpc-r1", 1000, `inport == "rtr-a"`); err != nil {
		t.Fatalf("DeleteLogicalRouterPolicy: %v", err)
	}
	if err := m.DeleteLogicalRouterPolicy(ctx, "vpc-r1", 1000, `inport == "rtr-a"`); err != nil {
		t.Errorf("DeleteLogicalRouterPolicy (idempotent): %v", err)
	}

	policies, _ = m.ListLogicalRouterPolicies(ctx, "vpc-r1")
	if len(policies) != 1 {
		t.Errorf("expected 1 policy after delete, got %d", len(policies))
	}
}

func TestLogicalRouterPolicies_DanglingUUIDsIgnored(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-r1"}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}

	m.Routers["vpc-r1"].Policies = []string{"missing-uuid", "also-missing"}

	if _, err := m.FindLogicalRouterPolicy(ctx, "vpc-r1", 1000, "x"); err != nil {
		t.Fatalf("Find with dangling refs: %v", err)
	}
	if err := m.DeleteLogicalRouterPolicy(ctx, "vpc-r1", 1000, "x"); err != nil {
		t.Fatalf("Delete with dangling refs: %v", err)
	}
	policies, err := m.ListLogicalRouterPolicies(ctx, "vpc-r1")
	if err != nil {
		t.Fatalf("List with dangling refs: %v", err)
	}
	if len(policies) != 0 {
		t.Fatalf("expected 0 policies, got %d", len(policies))
	}
}

// EnsureAddressSet must create on first call, keep the UUID stable, and
// converge addresses on subsequent calls (mirrors LiveClient).
func TestEnsureAddressSet_IdempotentConverge(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	uuid1, err := m.EnsureAddressSet(ctx, "spinifex_nat_exempt", []string{"100.127.0.0/24"})
	if err != nil {
		t.Fatalf("EnsureAddressSet #1: %v", err)
	}
	if uuid1 == "" {
		t.Fatal("EnsureAddressSet returned empty UUID")
	}

	uuid2, err := m.EnsureAddressSet(ctx, "spinifex_nat_exempt", []string{"100.127.0.0/24", "192.168.1.0/24"})
	if err != nil {
		t.Fatalf("EnsureAddressSet #2: %v", err)
	}
	if uuid2 != uuid1 {
		t.Fatalf("UUID changed on re-ensure: %q → %q", uuid1, uuid2)
	}

	as, err := m.GetAddressSet(ctx, "spinifex_nat_exempt")
	if err != nil {
		t.Fatalf("GetAddressSet: %v", err)
	}
	if len(as.Addresses) != 2 || as.Addresses[0] != "100.127.0.0/24" || as.Addresses[1] != "192.168.1.0/24" {
		t.Fatalf("addresses not converged: %v", as.Addresses)
	}
}

func TestGetAddressSet_NotFound(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())

	_, err := m.GetAddressSet(context.Background(), "no-such-set")
	if !errors.Is(err, ovn.ErrAddressSetNotFound) {
		t.Fatalf("err = %v, want ErrAddressSetNotFound", err)
	}
}

// SetNATExemptedExtIPs must mutate the stored NAT row in place, clear on nil,
// and return ErrNATNotFound when no rule matches.
func TestSetNATExemptedExtIPs(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()

	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-r1"}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	if err := m.AddNAT(ctx, "vpc-r1", &nbdb.NAT{
		Type: "snat", ExternalIP: "100.127.0.10", LogicalIP: "10.0.0.0/16",
	}); err != nil {
		t.Fatalf("AddNAT: %v", err)
	}

	setUUID := "as-1234"
	if err := m.SetNATExemptedExtIPs(ctx, "vpc-r1", "snat", "10.0.0.0/16", &setUUID); err != nil {
		t.Fatalf("SetNATExemptedExtIPs: %v", err)
	}
	nat, err := m.FindNATByLogicalIP(ctx, "vpc-r1", "snat", "10.0.0.0/16")
	if err != nil || nat == nil {
		t.Fatalf("FindNATByLogicalIP: nat=%v err=%v", nat, err)
	}
	if nat.ExemptedExtIps == nil || *nat.ExemptedExtIps != setUUID {
		t.Fatalf("ExemptedExtIps = %v, want %q", nat.ExemptedExtIps, setUUID)
	}

	if err := m.SetNATExemptedExtIPs(ctx, "vpc-r1", "snat", "10.0.0.0/16", nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	nat, _ = m.FindNATByLogicalIP(ctx, "vpc-r1", "snat", "10.0.0.0/16")
	if nat.ExemptedExtIps != nil {
		t.Fatalf("ExemptedExtIps not cleared: %v", *nat.ExemptedExtIps)
	}

	err = m.SetNATExemptedExtIPs(ctx, "vpc-r1", "snat", "10.99.0.0/16", &setUUID)
	if !errors.Is(err, ovn.ErrNATNotFound) {
		t.Fatalf("missing NAT: err = %v, want ErrNATNotFound", err)
	}
}

// One call writes every chassis of a port: missing rows are created and joined
// to the port, existing rows change priority in place, and an unknown port fails.
func TestSetGatewayChassisPriorities_CreatesAndUpdatesInPlace(t *testing.T) {
	m := New()
	_ = m.Connect(context.Background())
	ctx := context.Background()
	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-A"}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	if err := m.CreateLogicalRouterPort(ctx, "vpc-A", &nbdb.LogicalRouterPort{Name: "gw-A"}); err != nil {
		t.Fatalf("CreateLogicalRouterPort: %v", err)
	}
	if err := m.SetGatewayChassisPriorities(ctx, "gw-A", map[string]int{"c1": 300, "c2": 100}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := m.SetGatewayChassisPriorities(ctx, "gw-A", map[string]int{"c1": 10, "c2": 20}); err != nil {
		t.Fatalf("second write: %v", err)
	}
	rows, _ := m.ListGatewayChassis(ctx)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for _, r := range rows {
		want := map[string]int{"c1": 10, "c2": 20}[r.ChassisName]
		if r.Priority != want {
			t.Errorf("%s priority = %d, want %d", r.ChassisName, r.Priority, want)
		}
	}
	if got := len(m.RouterPorts["gw-A"].GatewayChassis); got != 2 {
		t.Errorf("port holds %d rows, want 2", got)
	}
	if m.SetGatewayChassisPrioritiesCalls != 2 {
		t.Errorf("calls = %d, want 2", m.SetGatewayChassisPrioritiesCalls)
	}
	if err := m.SetGatewayChassisPriorities(ctx, "no-port", map[string]int{"c1": 1}); err == nil {
		t.Error("an unknown port must fail")
	}
}
