package vpcd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

const (
	flushVPC  = "vpc-a"
	twinVPC   = "vpc-b"
	flushVIP  = "10.0.0.50"
	flushTIP  = "10.0.1.4"
	bridgeCmd = "ovs-vsctl --if-exists get Open_vSwitch . external_ids:ovn-bridge"
	ifaceCmd  = "ovs-vsctl --format=json --columns=name,external_ids list Interface"
	zonesCmd  = "ovn-appctl -t ovn-controller ct-zone-list"
)

// flushHost is a fake node: local OVS interfaces, ct zones and the bridge
// nb_cfg, which rises by one on each read until it reaches nbCfgMax.
type flushHost struct {
	mu       sync.Mutex
	bridge   string
	nbCfg    int64
	nbCfgMax int64
	ifaces   []string
	zones    string
	calls    []string
}

var _ host.Runner = (*flushHost)(nil)

func (h *flushHost) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	h.calls = append(h.calls, line)
	switch {
	case line == bridgeCmd:
		if h.bridge == "" {
			return nil, nil
		}
		return []byte(`"` + h.bridge + `"` + "\n"), nil
	case strings.HasPrefix(line, "ovs-vsctl --if-exists get Bridge "):
		br := strings.Fields(line)[4]
		want := h.bridge
		if want == "" {
			want = "br-int"
		}
		if br != want {
			return nil, fmt.Errorf("no bridge %s", br)
		}
		v := h.nbCfg
		if h.nbCfg < h.nbCfgMax {
			h.nbCfg++
		}
		return fmt.Appendf(nil, "\"%d\"\n", v), nil
	case line == ifaceCmd:
		var rows []string
		for _, id := range h.ifaces {
			rows = append(rows, fmt.Sprintf(`["tap-%s",["map",[["iface-id","%s"]]]]`, id, id))
		}
		return []byte(`{"data":[` + strings.Join(rows, ",") + `],"headings":["name","external_ids"]}`), nil
	case line == zonesCmd:
		return []byte(h.zones), nil
	case strings.HasPrefix(line, "ovs-appctl dpctl/flush-conntrack"):
		return nil, nil
	}
	return nil, errors.New("unexpected command: " + line)
}

func (h *flushHost) flushes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, c := range h.calls {
		if strings.HasPrefix(c, "ovs-appctl ") {
			out = append(out, c)
		}
	}
	return out
}

type flushNB map[string]nbdb.LogicalSwitchPort

func (n flushNB) GetLogicalSwitchPort(_ context.Context, name string) (*nbdb.LogicalSwitchPort, error) {
	p, ok := n[name]
	if !ok {
		return nil, fmt.Errorf("logical switch port %q not found", name)
	}
	return &p, nil
}

func lsp(vpc string, addrs ...string) nbdb.LogicalSwitchPort {
	return nbdb.LogicalSwitchPort{Addresses: addrs, ExternalIDs: map[string]string{ovn.ExternalIDVPCID: vpc}}
}

// newFlushEnv: client port-eni-c (zone 3) and target port-eni-t (zone 5) in
// flushVPC, a twin VPC port with the same target address (zone 7), a port not
// on this host (zone 9) and a router datapath zone.
func newFlushEnv(nbCfg, nbCfgMax int64) (*nlbFlusher, *flushHost, *time.Time) {
	h := &flushHost{
		nbCfg:    nbCfg,
		nbCfgMax: nbCfgMax,
		ifaces:   []string{"port-eni-c", "port-eni-t", "port-eni-twin", "imi-x"},
		zones:    "port-eni-c 3\nport-eni-t 5\nport-eni-twin 7\nport-eni-remote 9\n0d6b1a2c-1111-2222-3333-444455556666_dnat 11\n",
	}
	nb := flushNB{
		"port-eni-c":      lsp(flushVPC, "02:00:00:00:00:01 10.0.1.9"),
		"port-eni-t":      lsp(flushVPC, "02:00:00:00:00:02 "+flushTIP),
		"port-eni-twin":   lsp(twinVPC, "02:00:00:00:00:03 "+flushTIP),
		"port-eni-remote": lsp(flushVPC, "02:00:00:00:00:04 10.0.1.20"),
	}
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	f := newNLBFlusher(h, nb)
	f.now = func() time.Time { return now }
	f.after = func(d time.Duration) <-chan time.Time {
		now = now.Add(d)
		c := make(chan time.Time, 1)
		c <- now
		return c
	}
	return f, h, &now
}

func flushReq(nbCfg int64) networkv1.NLBFlush {
	return networkv1.NLBFlush{
		FormatVersion: networkv1.NLBFlushFormatVersion, VpcID: flushVPC, LoadBalancerID: "nlb-1", NbCfg: nbCfg,
		Flows: []networkv1.NLBFlushFlow{{VIP: flushVIP, Port: 80, Protocol: "tcp", TargetIP: flushTIP, TargetPort: 8080}},
	}
}

var wantFlushes = []string{
	"ovs-appctl dpctl/flush-conntrack zone=3 ct_nw_dst=10.0.0.50,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
	"ovs-appctl dpctl/flush-conntrack zone=5 ct_nw_dst=10.0.0.50,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
}

func TestNLBFlush_AtNBCfgFlushesOnlyThatVPCsLocalZones(t *testing.T) {
	f, h, _ := newFlushEnv(7, 7)
	f.handle(context.Background(), flushReq(7))
	if got := h.flushes(); !slices.Equal(got, wantFlushes) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, wantFlushes)
	}
}

func TestNLBFlush_AboveNBCfgFlushes(t *testing.T) {
	f, h, _ := newFlushEnv(9, 9)
	f.handle(context.Background(), flushReq(7))
	if got := h.flushes(); !slices.Equal(got, wantFlushes) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, wantFlushes)
	}
}

func TestNLBFlush_WaitsBelowNBCfgThenFlushes(t *testing.T) {
	f, h, now := newFlushEnv(4, 10)
	start := *now
	f.handle(context.Background(), flushReq(7))
	if got := h.flushes(); !slices.Equal(got, wantFlushes) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, wantFlushes)
	}
	if waited := now.Sub(start); waited != 3*nlbFlushPollInterval {
		t.Fatalf("waited %v, want 3 polls", waited)
	}
	var reads []int
	for i, c := range h.calls {
		if strings.HasPrefix(c, "ovs-vsctl --if-exists get Bridge") {
			reads = append(reads, i)
		}
		if strings.HasPrefix(c, "ovs-appctl ") && len(reads) != 4 {
			t.Fatalf("flushed after %d nb_cfg reads, want 4 (4, 5, 6 below, 7 at)", len(reads))
		}
	}
}

func TestNLBFlush_DropsAtTheBoundWithoutFlushing(t *testing.T) {
	f, h, now := newFlushEnv(6, 6)
	start := *now
	f.handle(context.Background(), flushReq(7))
	if got := h.flushes(); len(got) != 0 {
		t.Fatalf("flushed below nb_cfg: %q", got)
	}
	if waited := now.Sub(start); waited != nlbFlushWaitBound {
		t.Fatalf("waited %v, want the bound %v", waited, nlbFlushWaitBound)
	}
	for _, c := range h.calls {
		if c == zonesCmd {
			t.Fatal("read zones for a dropped request")
		}
	}
}

func TestNLBFlush_ReadsTheConfiguredIntegrationBridge(t *testing.T) {
	f, h, _ := newFlushEnv(7, 7)
	h.bridge = "br-ovn"
	f.handle(context.Background(), flushReq(7))
	if got := h.flushes(); !slices.Equal(got, wantFlushes) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, wantFlushes)
	}
	if !slices.Contains(h.calls, "ovs-vsctl --if-exists get Bridge br-ovn external_ids:ovn-nb-cfg") {
		t.Fatalf("did not read br-ovn: %q", h.calls)
	}
}

func TestNLBFlush_TwinVPCWithEqualAddressesIsNotTouched(t *testing.T) {
	f, h, _ := newFlushEnv(7, 7)
	req := flushReq(7)
	req.VpcID = twinVPC
	f.handle(context.Background(), req)
	want := []string{
		"ovs-appctl dpctl/flush-conntrack zone=7 ct_nw_dst=10.0.0.50,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
	}
	if got := h.flushes(); !slices.Equal(got, want) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, want)
	}
}

func TestNLBFlush_NoLocalZoneInTheVPCIsANoOp(t *testing.T) {
	f, h, _ := newFlushEnv(7, 7)
	req := flushReq(7)
	req.VpcID = "vpc-elsewhere"
	f.handle(context.Background(), req)
	if got := h.flushes(); len(got) != 0 {
		t.Fatalf("flushed with no local zone: %q", got)
	}
}

func TestNLBFlush_RepeatedRequestRunsTheSameCommands(t *testing.T) {
	f, h, _ := newFlushEnv(7, 7)
	f.handle(context.Background(), flushReq(7))
	f.handle(context.Background(), flushReq(7))
	want := append(slices.Clone(wantFlushes), wantFlushes...)
	if got := h.flushes(); !slices.Equal(got, want) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, want)
	}
}

func TestNLBFlushCommand_UDPAndIPv6(t *testing.T) {
	udp := nlbFlushCommand(4, networkv1.NLBFlushFlow{VIP: flushVIP, Port: 53, Protocol: "udp", TargetIP: flushTIP, TargetPort: 5353})
	wantUDP := []string{"dpctl/flush-conntrack", "zone=4", "ct_nw_dst=10.0.0.50,ct_nw_proto=17,ct_tp_dst=53", "ct_nw_src=10.0.1.4,ct_tp_src=5353"}
	if !slices.Equal(udp, wantUDP) {
		t.Fatalf("udp: got %q want %q", udp, wantUDP)
	}
	v6 := nlbFlushCommand(4, networkv1.NLBFlushFlow{VIP: "fd00::50", Port: 80, Protocol: "tcp", TargetIP: "fd00::4", TargetPort: 80})
	wantV6 := []string{"dpctl/flush-conntrack", "zone=4", "ct_ipv6_dst=fd00::50,ct_nw_proto=6,ct_tp_dst=80", "ct_ipv6_src=fd00::4,ct_tp_src=80"}
	if !slices.Equal(v6, wantV6) {
		t.Fatalf("ipv6: got %q want %q", v6, wantV6)
	}
}

// Verifies: ADR-0020:S9
// The router translates a public VIP in its own DNAT zone, so the flush also
// runs there. Only the VIP tuple is flushed: a direct connection to the target
// has the target as its destination and stays. Another VPC's router is left.
func TestADR0020S9_FlushCoversTheVPCRouterDNATZone(t *testing.T) {
	f, h, _ := newFlushEnv(7, 7)
	h.zones += "vpc-" + flushVPC + "_dnat 13\nvpc-" + flushVPC + "_snat 14\nvpc-" + twinVPC + "_dnat 15\n"
	req := flushReq(7)
	req.Flows = append(req.Flows, networkv1.NLBFlushFlow{VIP: "198.51.100.7", Port: 80, Protocol: "tcp", TargetIP: flushTIP, TargetPort: 8080})
	f.handle(context.Background(), req)
	want := []string{
		"ovs-appctl dpctl/flush-conntrack zone=3 ct_nw_dst=10.0.0.50,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
		"ovs-appctl dpctl/flush-conntrack zone=5 ct_nw_dst=10.0.0.50,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
		"ovs-appctl dpctl/flush-conntrack zone=13 ct_nw_dst=10.0.0.50,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
		"ovs-appctl dpctl/flush-conntrack zone=3 ct_nw_dst=198.51.100.7,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
		"ovs-appctl dpctl/flush-conntrack zone=5 ct_nw_dst=198.51.100.7,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
		"ovs-appctl dpctl/flush-conntrack zone=13 ct_nw_dst=198.51.100.7,ct_nw_proto=6,ct_tp_dst=80 ct_nw_src=10.0.1.4,ct_tp_src=8080",
	}
	got := h.flushes()
	if !slices.Equal(got, want) {
		t.Fatalf("flush commands:\n got %q\nwant %q", got, want)
	}
	for _, c := range got {
		if strings.Contains(c, "ct_nw_dst="+flushTIP) {
			t.Fatalf("a flush matches a direct connection to the target: %q", c)
		}
	}
}
