package host

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestIMDSReplyTablePerTap(t *testing.T) {
	t1 := imdsReplyTable("ime-11111111")
	t2 := imdsReplyTable("ime-22222222")
	if t1 == t2 {
		t.Errorf("distinct endpoints share a reply table: %d", t1)
	}
	if t1 != imdsReplyTable("ime-11111111") {
		t.Errorf("reply table not deterministic for the same endpoint")
	}
	// Must clear the reserved tables (unspec/default/main/local) and stay in
	// iproute2's positive range.
	for _, tbl := range []int{t1, t2} {
		if tbl < 256 || tbl >= 1<<31 {
			t.Errorf("reply table %d outside [256, 2^31)", tbl)
		}
	}
}

func TestInstallTapReplyRoutingValidate(t *testing.T) {
	s := newStubRunner()
	d := testDatapath()
	d.Endpoint = ""
	if err := InstallTapReplyRouting(context.Background(), s, d); err == nil ||
		!strings.Contains(err.Error(), "Endpoint") {
		t.Fatalf("expected Endpoint validation error, got %v", err)
	}
	if len(s.calls) != 0 {
		t.Errorf("validation must fail before issuing commands; calls: %v", s.calls)
	}
}

func TestInstallTapReplyRouting(t *testing.T) {
	s := newStubRunner()
	s.expect("ip", nil, nil)

	d := testDatapath()
	if err := InstallTapReplyRouting(context.Background(), s, d); err != nil {
		t.Fatalf("InstallTapReplyRouting: %v", err)
	}
	table := strconv.Itoa(imdsReplyTable(d.Endpoint))

	want := []string{
		// Per-tap table: one onlink default route out the endpoint.
		"ip route replace default via " + imdsReplyNexthop + " dev " + d.Endpoint + " onlink table " + table,
		// Static neigh so the kernel emits without ARPing the secure bridge.
		"ip neigh replace " + imdsReplyNexthop + " lladdr " + d.GuestMAC + " dev " + d.Endpoint + " nud permanent",
		// No rule listed, so one oif rule selecting the per-tap table is added.
		"ip rule add oif " + d.Endpoint + " lookup " + table,
	}
	for _, w := range want {
		if !s.called(w) {
			t.Errorf("missing command:\n  %q\ncalls: %v", w, s.calls)
		}
	}
}

// replyRuleStub answers the route and neigh commands and lists rules.
func replyRuleStub(rules string) *stubRunner {
	s := newStubRunner()
	s.expect("ip route", nil, nil)
	s.expect("ip neigh", nil, nil)
	s.expect("ip rule show", []byte(rules), nil)
	return s
}

func TestInstallTapReplyRoutingKeepsCorrectRule(t *testing.T) {
	d := testDatapath()
	table := strconv.Itoa(imdsReplyTable(d.Endpoint))
	s := replyRuleStub("0:\tfrom all lookup local\n" +
		"32764:\tfrom all oif " + d.Endpoint + " lookup " + table + "\n" +
		"32766:\tfrom all lookup main\n")
	if err := InstallTapReplyRouting(context.Background(), s, d); err != nil {
		t.Fatalf("InstallTapReplyRouting: %v", err)
	}
	if s.called("ip rule del") || s.called("ip rule add") {
		t.Errorf("a correct reply rule must stay in place; calls: %v", s.calls)
	}
}

func TestInstallTapReplyRoutingReplacesWrongAndDuplicateRules(t *testing.T) {
	d := testDatapath()
	table := strconv.Itoa(imdsReplyTable(d.Endpoint))
	s := replyRuleStub("32762:\tfrom all oif " + d.Endpoint + " lookup 999\n" +
		"32763:\tfrom all oif " + d.Endpoint + " lookup " + table + "\n" +
		"32764:\tfrom all oif " + d.Endpoint + " lookup " + table + "\n" +
		"32765:\tfrom all oif ime-other lookup 999\n")
	s.expect("ip rule del", nil, nil)
	if err := InstallTapReplyRouting(context.Background(), s, d); err != nil {
		t.Fatalf("InstallTapReplyRouting: %v", err)
	}
	want := []string{
		"ip rule show",
		"ip rule del pref 32762 oif " + d.Endpoint,
		"ip rule del pref 32764 oif " + d.Endpoint,
	}
	got := s.calls[len(s.calls)-len(want):]
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("rule commands = %v, want %v", got, want)
	}
}

func TestInstallTapReplyRoutingAddsMissingRule(t *testing.T) {
	d := testDatapath()
	table := strconv.Itoa(imdsReplyTable(d.Endpoint))
	s := replyRuleStub("32764:\tfrom all oif " + d.Endpoint + " lookup 999\n")
	s.expect("ip rule add", nil, nil)
	s.expect("ip rule del", nil, nil)
	if err := InstallTapReplyRouting(context.Background(), s, d); err != nil {
		t.Fatalf("InstallTapReplyRouting: %v", err)
	}
	add := cmdIndex(s.calls, "ip rule add oif "+d.Endpoint+" lookup "+table)
	del := cmdIndex(s.calls, "ip rule del pref 32764 oif "+d.Endpoint)
	if add < 0 || del < 0 || add >= del {
		t.Errorf("the correct rule must be added before the stale one is deleted: add=%d del=%d; calls: %v", add, del, s.calls)
	}
}

func TestInstallTapReplyRoutingFailedAddKeepsExistingRule(t *testing.T) {
	d := testDatapath()
	s := replyRuleStub("32764:\tfrom all oif " + d.Endpoint + " lookup 999\n")
	s.expect("ip rule add", nil, errors.New("RTNETLINK answers: No buffer space available"))
	s.expect("ip rule del", nil, nil)
	err := InstallTapReplyRouting(context.Background(), s, d)
	if err == nil || !strings.Contains(err.Error(), "install IMDS reply rule") {
		t.Fatalf("expected the add failure, got %v", err)
	}
	if s.called("ip rule del") {
		t.Errorf("a failed add must not delete the existing rule; calls: %v", s.calls)
	}
}

func TestRemoveTapReplyRouting(t *testing.T) {
	s := newStubRunner()
	s.expect("ip", nil, nil)

	d := testDatapath()
	if err := RemoveTapReplyRouting(context.Background(), s, d); err != nil {
		t.Fatalf("RemoveTapReplyRouting: %v", err)
	}
	table := strconv.Itoa(imdsReplyTable(d.Endpoint))
	for _, w := range []string{
		"ip rule del oif " + d.Endpoint + " lookup " + table,
		"ip route flush table " + table,
		"ip neigh del " + imdsReplyNexthop + " dev " + d.Endpoint,
	} {
		if !s.called(w) {
			t.Errorf("missing command %q; calls: %v", w, s.calls)
		}
	}
}

// TestRemoveTapReplyRoutingBestEffort confirms teardown reports success even
// when individual ip commands fail (the endpoint delete clears most state).
func TestRemoveTapReplyRoutingBestEffort(t *testing.T) {
	s := newStubRunner()
	// No expectations registered: every ip command returns an error.
	if err := RemoveTapReplyRouting(context.Background(), s, testDatapath()); err != nil {
		t.Fatalf("RemoveTapReplyRouting must be best-effort, got: %v", err)
	}
}
