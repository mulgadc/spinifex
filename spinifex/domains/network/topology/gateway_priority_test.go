package topology

import (
	"fmt"
	"testing"
)

func priorityVPCs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("vpc-%017x", 0x5eed0000+i*7919)
	}
	return ids
}

// active returns the chassis OVN makes active from the per-VPC map a writer
// sends it: the highest priority wins.
func active(vpcID string, chassis []string) string {
	best, bestPrio := "", 0
	for c, p := range GatewayChassisPriorities(vpcID, chassis, true) {
		if p > bestPrio || (p == bestPrio && c < best) {
			best, bestPrio = c, p
		}
	}
	return best
}

func TestGatewayChassisPriority_InOVNRangeAndStable(t *testing.T) {
	for _, vpc := range priorityVPCs(200) {
		for _, c := range []string{"node1", "node2", "node3", "node4", "a", ""} {
			p := GatewayChassisPriority(vpc, c)
			if p < 1 || p > 32767 {
				t.Fatalf("priority %d for %s/%s is outside OVN's 1..32767", p, vpc, c)
			}
			if p != GatewayChassisPriority(vpc, c) {
				t.Fatalf("priority for %s/%s is not stable", vpc, c)
			}
		}
	}
}

// OVN picks one of two chassis that tie, so a tie in the fixed set would make
// the placement test depend on OVN's choice.
func TestGatewayChassisPriority_NoTiesInFixedSet(t *testing.T) {
	chassis := []string{"node1", "node2", "node3", "node4", "node5"}
	for _, vpc := range priorityVPCs(100) {
		seen := map[int]string{}
		for _, c := range chassis {
			p := GatewayChassisPriority(vpc, c)
			if other, ok := seen[p]; ok {
				t.Fatalf("%s: %s and %s tie at %d", vpc, other, c, p)
			}
			seen[p] = c
		}
	}
}

// A new chassis takes only the gateways it wins; every other gateway keeps its
// active chassis, so adding a host does not move unrelated tenants.
func TestGatewayChassisPriority_AddingChassisMovesOnlyItsWins(t *testing.T) {
	four := []string{"node1", "node2", "node3", "node4"}
	five := append(append([]string{}, four...), "node5")
	moved, won := 0, 0
	for _, vpc := range priorityVPCs(100) {
		before, after := active(vpc, four), active(vpc, five)
		if after == "node5" {
			won++
			continue
		}
		if before != after {
			moved++
			t.Errorf("%s moved %s -> %s without node5 winning", vpc, before, after)
		}
	}
	if won == 0 {
		t.Fatalf("node5 won no gateway out of 100")
	}
	if moved != 0 {
		t.Fatalf("%d gateways moved that node5 did not win", moved)
	}
}

// Removing a chassis moves only the gateways it held.
func TestGatewayChassisPriority_RemovingChassisMovesOnlyItsGateways(t *testing.T) {
	four := []string{"node1", "node2", "node3", "node4"}
	three := []string{"node1", "node2", "node3"}
	for _, vpc := range priorityVPCs(100) {
		before, after := active(vpc, four), active(vpc, three)
		if before != "node4" && before != after {
			t.Errorf("%s moved %s -> %s although node4 did not hold it", vpc, before, after)
		}
	}
}

// Below level 4 the order is the legacy one an older build writes, so mixed
// versions agree; at level 4 each chassis gets its per-VPC priority.
func TestGatewayChassisPriorities_LegacyOrSpread(t *testing.T) {
	chassis := []string{"node4", "node2", "node3", "node1", "node5"}
	legacy := GatewayChassisPriorities("vpc-a", chassis, false)
	want := map[string]int{"node4": 20, "node2": 15, "node3": 10, "node1": 5, "node5": 1}
	for c, p := range want {
		if legacy[c] != p {
			t.Errorf("legacy %s = %d, want %d", c, legacy[c], p)
		}
	}
	spread := GatewayChassisPriorities("vpc-a", chassis, true)
	for _, c := range chassis {
		if spread[c] != GatewayChassisPriority("vpc-a", c) {
			t.Errorf("spread %s = %d, want its per-VPC priority", c, spread[c])
		}
	}
}

// A nil fence writes the legacy order; a fence passes its own view through.
func TestGatewayFence_Run(t *testing.T) {
	var got []bool
	record := func(s bool) error { got = append(got, s); return nil }
	if err := GatewayFence(nil).Run(record); err != nil {
		t.Fatal(err)
	}
	if err := GatewayFence(func(w func(bool) error) error { return w(true) }).Run(record); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] || !got[1] {
		t.Errorf("fence views = %v, want [false true]", got)
	}
}
