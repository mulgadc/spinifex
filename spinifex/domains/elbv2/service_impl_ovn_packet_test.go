//test:in-package — the packet qualification drives the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift publication cases.

package elbv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SPINIFEX_OVN_NLB_HANDOFF names a directory where the packet case posts each
// stage and waits for the live observer's acknowledgement. Without it the
// case is a dry run that observes the fixture's own Northbound rows.
const nlbHandoffEnv = "SPINIFEX_OVN_NLB_HANDOFF"

// SPINIFEX_OVN_NLB_ACK_WAIT is how long the packet case waits for each
// acknowledgement, as a Go duration. The default is 30m.
const nlbAckWaitEnv = "SPINIFEX_OVN_NLB_ACK_WAIT"

// SPINIFEX_OVN_NLB_SNAT is "chassis,external/len,witness": the ordinary SNAT
// gateway of the fixture VPC and the witness port on its external switch.
const nlbSNATEnv = "SPINIFEX_OVN_NLB_SNAT"

// The routed client is in its own subnet, apart from the mapped and backend
// subnets, and reaches the VIP through the tenant router. witnessMAC is the
// fixed MAC of the SNAT witness port, an ordinary VIF on the external switch.
const (
	routedClientMAC  = "0a:00:00:00:54:31"
	routedClientIP   = "10.81.3.31"
	routedPrefixLen  = "/24"
	routedGatewayMAC = "0a:00:00:00:54:01"
	routedGatewayIP  = "10.81.3.1"
	witnessMAC       = "0a:00:00:00:53:fe"
)

// packetPolicyID ties an observation to one candidate and its policy rows.
type packetPolicyID struct {
	Scope           string `json:"scope"`
	AllocationToken string `json:"allocation_token"`
	OwnerRevision   uint64 `json:"owner_revision"`
	Digest          string `json:"digest"`
	Policy          string `json:"policy"`
}

// packetRow is one installed row that the observer must find compiled and
// installed. Role is the chassis that must hold it: gateway or target.
type packetRow struct {
	Table     string `json:"table"`
	Datapath  string `json:"datapath"`
	Direction string `json:"direction,omitempty"`
	Priority  int    `json:"priority"`
	Match     string `json:"match"`
	Action    string `json:"action"`
	Role      string `json:"role"`
}

// packetAck is the observer's answer to one stage. Observed echoes the
// policy identity of the observe stage.
type packetAck struct {
	Stage    string          `json:"stage"`
	OK       bool            `json:"ok"`
	Evidence []string        `json:"evidence"`
	Observed *packetPolicyID `json:"observed,omitempty"`
}

// observationFromAck accepts an observe acknowledgement only for the exact
// candidate and policy digest that was posted, with installed-flow evidence.
func observationFromAck(want packetPolicyID, ack packetAck) (*reconcile.NLBPolicyObservation, error) {
	switch {
	case ack.Stage != "observe":
		return nil, fmt.Errorf("acknowledgement is for stage %q, not observe", ack.Stage)
	case !ack.OK:
		return nil, fmt.Errorf("observer refused: %v", ack.Evidence)
	case len(ack.Evidence) == 0:
		return nil, errors.New("acknowledgement has no installed-flow evidence")
	case ack.Observed == nil:
		return nil, errors.New("acknowledgement names no observed policy")
	case *ack.Observed != want:
		return nil, fmt.Errorf("observer saw %+v, not the posted %+v", *ack.Observed, want)
	}
	return &reconcile.NLBPolicyObservation{Scope: want.Scope, AllocationToken: want.AllocationToken,
		OwnerRevision: want.OwnerRevision, Digest: want.Digest, Policy: want.Policy}, nil
}

// packetHandoff posts stages to the live observer and waits for each answer.
type packetHandoff struct {
	t    *testing.T
	dir  string
	wait time.Duration
}

func newPacketHandoff(t *testing.T) *packetHandoff {
	h := &packetHandoff{t: t, dir: os.Getenv(nlbHandoffEnv), wait: 30 * time.Minute}
	if v := os.Getenv(nlbAckWaitEnv); v != "" {
		d, err := time.ParseDuration(v)
		require.NoError(t, err, nlbAckWaitEnv)
		h.wait = d
	}
	if os.Getenv(nlbGatewayEnv) != "" && h.dir == "" {
		t.Fatal(nlbGatewayEnv + " names real chassis, so the run needs " + nlbHandoffEnv + " for installed-flow evidence")
	}
	return h
}

func (p *packetHandoff) live() bool { return p.dir != "" }

// post writes <stage>.json atomically. A dry run only logs the stage.
func (p *packetHandoff) post(stage string, v any) {
	p.t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	require.NoError(p.t, err)
	if !p.live() {
		p.t.Logf("dry run stage %s: %d bytes", stage, len(b))
		return
	}
	path := filepath.Join(p.dir, stage+".json")
	require.NoError(p.t, os.WriteFile(path+".tmp", append(b, '\n'), 0o600))
	require.NoError(p.t, os.Rename(path+".tmp", path))
	p.t.Logf("posted %s", path)
}

// await reads <stage>.ack.json. A dry run returns dry as the answer.
func (p *packetHandoff) await(stage string, dry packetAck) packetAck {
	p.t.Helper()
	if !p.live() {
		return dry
	}
	path := filepath.Join(p.dir, stage+".ack.json")
	deadline := time.Now().Add(p.wait)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			var ack packetAck
			require.NoError(p.t, json.Unmarshal(b, &ack), path)
			p.t.Logf("acknowledged %s: ok=%v evidence=%v", stage, ack.OK, ack.Evidence)
			return ack
		}
		require.ErrorIs(p.t, err, fs.ErrNotExist)
		if time.Now().After(deadline) {
			p.t.Fatalf("no acknowledgement of %s at %s within %s", stage, path, p.wait)
		}
		<-tick.C
	}
}

// awaitOK fails the case unless the observer accepted the stage.
func (p *packetHandoff) awaitOK(stage string) {
	p.t.Helper()
	ack := p.await(stage, packetAck{Stage: stage, OK: true, Evidence: []string{"dry run"}})
	require.Equal(p.t, stage, ack.Stage)
	require.True(p.t, ack.OK, "the observer refused %s: %v", stage, ack.Evidence)
	require.NotEmpty(p.t, ack.Evidence, "the observer gave no evidence for %s", stage)
}

// packetSNAT is the ordinary SNAT gateway of the fixture VPC.
type packetSNAT struct {
	Chassis  string `json:"chassis"`
	External string `json:"external"`
	Witness  string `json:"witness"`
}

func packetSNATFromEnv(t *testing.T) packetSNAT {
	v := os.Getenv(nlbSNATEnv)
	if v == "" {
		v = "nlbfx-snat-1,198.51.100.10/24,198.51.100.1"
	}
	f := strings.Split(v, ",")
	require.Len(t, f, 3, nlbSNATEnv)
	s := packetSNAT{Chassis: f[0], External: f[1], Witness: f[2]}
	ext := netip.MustParsePrefix(s.External)
	require.True(t, ext.Contains(netip.MustParseAddr(s.Witness)), "the witness is on the external network")
	return s
}

// packetFixture is the names the observer needs to bind ports and probe.
type packetFixture struct {
	VPC           string     `json:"vpc"`
	MappedSubnet  string     `json:"mapped_subnet"`
	BackendSubnet string     `json:"backend_subnet"`
	VIP           string     `json:"vip"`
	Listener      int        `json:"listener"`
	Backend       string     `json:"backend"`
	Scope         string     `json:"scope"`
	Control       string     `json:"control"`
	Tenant        string     `json:"tenant"`
	Gateway       string     `json:"gateway_chassis"`
	TargetENI     string     `json:"target_eni"`
	TargetPort    string     `json:"target_port"`
	TargetGroup   string     `json:"target_group"`
	MappedClient  string     `json:"mapped_client"`
	RoutedClient  string     `json:"routed_client"`
	RoutedSwitch  string     `json:"routed_switch"`
	RoutedRouter  string     `json:"routed_router_port"`
	RoutedMAC     string     `json:"routed_mac"`
	RoutedIP      string     `json:"routed_ip"`
	RoutedGateway string     `json:"routed_gateway"`
	ExternalSW    string     `json:"external_switch"`
	SNATPort      string     `json:"snat_port"`
	WitnessPort   string     `json:"witness_port"`
	SNAT          packetSNAT `json:"snat"`
}

// markers are the names that make a Northbound row part of this fixture.
func (f packetFixture) markers() []string {
	return []string{f.Scope, f.Control, f.VPC, f.MappedSubnet, f.BackendSubnet, f.TargetENI,
		strings.TrimPrefix(f.TargetGroup, "sg-"), f.RoutedClient, f.RoutedSwitch, f.RoutedRouter, f.ExternalSW, f.SNATPort, f.WitnessPort}
}

// packetFixture is the identity of the rows that this run writes, from the
// names that seed and seedPolicy record before each transaction. Names of a
// stage that has not started are empty.
func (l *nlbLab) packetFixture(c *reconcile.NLBCandidate, snat packetSNAT) packetFixture {
	f := packetFixture{VPC: c.VpcID, MappedSubnet: c.SubnetID, BackendSubnet: l.topo.TargetSubnetID, VIP: c.VIP, Listener: 80,
		Scope: l.scope, Control: l.control, Tenant: l.tenant, Gateway: l.topo.GatewayChassis, SNAT: snat}
	if f.Scope != "" {
		f.MappedClient = "nlbfx-port-" + c.SubnetID
	}
	if eni := l.policy.eni; eni != "" {
		suffix := strings.TrimPrefix(eni, "eni-nlbfx")
		f.TargetENI, f.TargetPort, f.TargetGroup = eni, topology.Port(eni), l.policy.group
		f.RoutedClient, f.ExternalSW, f.SNATPort = "nlbfx-client-"+suffix, "nlbfx-ext-"+suffix, "nlbfx-gw-"+suffix
		f.WitnessPort = "nlbfx-wit-" + suffix
		f.RoutedSwitch, f.RoutedRouter = "nlbfx-routed-"+suffix, "nlbfx-rtr-"+suffix
		f.RoutedMAC, f.RoutedIP, f.RoutedGateway = routedClientMAC, routedClientIP+routedPrefixLen, routedGatewayIP
	}
	return f
}

// seedPacket adds the routed client on its own switch behind a tenant router
// port, and the ordinary SNAT gateway of the tenant router on its own chassis.
// The external switch has only the witness port and no localnet port, so no
// frame leaves OVN.
func (l *nlbLab) seedPacket(c *reconcile.NLBCandidate, snat packetSNAT) packetFixture {
	t := l.h.t
	t.Helper()
	require.NotEqual(t, l.topo.GatewayChassis, snat.Chassis, "the SNAT gateway is on the other chassis")
	require.NotEmpty(t, l.policy.eni, "seedPolicy runs first")
	f := l.packetFixture(c, snat)
	f.Backend = l.policyBackend()
	owner := map[string]string{"owner": l.control}
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, tenant, 1)

	ops := l.create(&nbdb.LogicalSwitchPort{UUID: "client", Name: f.RoutedClient, Addresses: []string{routedClientMAC + " " + routedClientIP},
		ExternalIDs: owner})
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "routed_lrp", Name: f.RoutedRouter, MAC: routedGatewayMAC,
		Networks: []string{routedGatewayIP + routedPrefixLen}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "routed_rp", Name: f.RoutedRouter + "-sw", Type: "router", Addresses: []string{"router"},
		Options: map[string]string{"router-port": f.RoutedRouter}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "routed_sw", Name: f.RoutedSwitch, Ports: []string{"routed_rp", "client"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.GatewayChassis{UUID: "snat_gc", Name: f.SNATPort + "-" + snat.Chassis, ChassisName: snat.Chassis, Priority: 1,
		ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "snat_lrp", Name: f.SNATPort, MAC: "0a:00:00:00:53:01",
		Networks: []string{snat.External}, GatewayChassis: []string{"snat_gc"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "snat_rp", Name: f.SNATPort + "-sw", Type: "router", Addresses: []string{"router"},
		Options: map[string]string{"router-port": f.SNATPort}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "witness", Name: f.WitnessPort, Addresses: []string{witnessMAC + " " + snat.Witness},
		ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "snat_sw", Name: f.ExternalSW, Ports: []string{"snat_rp", "witness"}, ExternalIDs: owner})...)
	ops = append(ops,
		ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "NAT", UUIDName: "snat", Row: ovsdb.Row{"type": "snat",
			"external_ip": netip.MustParsePrefix(snat.External).Addr().String(), "logical_ip": "10.81.0.0/16",
			"gateway_port": ovsdb.UUID{GoUUID: "snat_lrp"}, "external_ids": ovsdb.OvsMap{GoMap: map[any]any{"owner": l.control}}}},
		ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Router",
			Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: tenant[0]["_uuid"]}},
			Mutations: []ovsdb.Mutation{
				{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "snat_lrp"}, ovsdb.UUID{GoUUID: "routed_lrp"}}}},
				{Column: "nat", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "snat"}}}},
			}})
	l.must(ops...)
	return f
}

// policyRequest is the identity and expected rows of the installed policy of
// c, with the load balancer's translation, for the live observer.
func (l *nlbLab) policyRequest(c *reconcile.NLBCandidate, s labState) (packetPolicyID, []packetRow) {
	t := l.h.t
	t.Helper()
	digest, err := reconcile.NLBPolicyDigest(s.Graph)
	require.NoError(t, err)
	id := packetPolicyID{Scope: l.scope, AllocationToken: c.AllocationToken, OwnerRevision: c.OwnerRevision, Digest: c.Digest, Policy: digest}
	require.Len(t, s.Graph.Switches, 1)
	transit := s.Graph.Switches[0]
	var rows []packetRow
	for _, a := range s.Graph.ACLs {
		r := packetRow{Table: "ACL", Datapath: l.target, Direction: a.Direction, Priority: a.Priority, Match: a.Match, Action: a.Action, Role: "target"}
		if slices.Contains(transit.ACLs, a.UUID) {
			r.Datapath, r.Role = transit.Name, "gateway"
		}
		rows = append(rows, r)
	}
	for _, q := range s.Graph.QoS {
		rows = append(rows, packetRow{Table: "QoS", Datapath: l.target, Direction: q.Direction, Priority: q.Priority, Match: q.Match,
			Action: fmt.Sprintf("pkt.mark = %d", q.Action["mark"]), Role: "target"})
	}
	for _, p := range s.Graph.Policies {
		rows = append(rows, packetRow{Table: "Logical_Router_Policy", Datapath: l.tenant, Priority: p.Priority, Match: p.Match,
			Action: p.Action, Role: "target"})
	}
	require.Len(t, s.LBs, 1)
	for vip, backends := range s.LBs[0].Vips {
		addr, port, ok := strings.Cut(vip, ":")
		require.True(t, ok)
		rows = append(rows, packetRow{Table: "Load_Balancer", Datapath: l.scope, Priority: 120,
			Match: fmt.Sprintf("ip4.dst == %s && tcp && tcp.dst == %s", addr, port), Action: "ct_lb_mark(backends=" + backends + ")", Role: "gateway"})
	}
	return id, rows
}

// withoutStatus clears the switch port status that ovn-northd sets, so that a
// comparison holds only the configuration of the rows.
func withoutStatus(s labState) labState {
	s.Graph.SwitchPorts = slices.Clone(s.Graph.SwitchPorts)
	for i := range s.Graph.SwitchPorts {
		s.Graph.SwitchPorts[i].Up = nil
	}
	return s
}

// nbRow is one Northbound row in a canonical text form and the rows it references.
type nbRow struct {
	Text string   `json:"text"`
	Refs []string `json:"refs,omitempty"`
}

// nbContent is every row of every Northbound table, by table and UUID.
type nbContent map[string]map[string]nbRow

// changes is every row change since before, scoped or not.
func (c nbContent) changes(before nbContent) []nbChange {
	_, all := diffContent(before, c, nil)
	return all
}

// content selects every row of every table of the server's schema in one transaction.
func (l *nlbLab) content(ctx context.Context) nbContent {
	t := l.h.t
	t.Helper()
	tables := make([]string, 0, len(l.raw.Schema().Tables))
	for name := range l.raw.Schema().Tables {
		tables = append(tables, name)
	}
	slices.Sort(tables)
	ops := make([]ovsdb.Operation, len(tables))
	for i, name := range tables {
		ops[i] = ovsdb.Operation{Op: ovsdb.OperationSelect, Table: name}
	}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	require.NoError(t, err)
	out := nbContent{}
	for i, name := range tables {
		out[name] = map[string]nbRow{}
		for _, row := range res[i].Rows {
			id := row["_uuid"].(ovsdb.UUID).GoUUID
			delete(row, "_uuid")
			delete(row, "_version")
			var refs []string
			b, err := json.Marshal(canonValue(map[string]any(row), &refs))
			require.NoError(t, err)
			slices.Sort(refs)
			out[name][id] = nbRow{Text: string(b), Refs: slices.Compact(refs)}
		}
	}
	return out
}

// canonValue orders the elements of each set and collects every referenced UUID.
func canonValue(v any, refs *[]string) any {
	switch x := v.(type) {
	case ovsdb.UUID:
		*refs = append(*refs, x.GoUUID)
		return "uuid:" + x.GoUUID
	case ovsdb.OvsSet:
		var out []string
		for _, e := range x.GoSet {
			b, _ := json.Marshal(canonValue(e, refs))
			out = append(out, string(b))
		}
		slices.Sort(out)
		return out
	case ovsdb.OvsMap:
		out := map[string]any{}
		for k, e := range x.GoMap {
			out[fmt.Sprint(canonValue(k, refs))] = canonValue(e, refs)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = canonValue(e, refs)
		}
		return out
	default:
		return v
	}
}

// nbChange is one row that differs between two contents.
type nbChange struct {
	Table string `json:"table"`
	UUID  string `json:"uuid"`
	Kind  string `json:"kind"`
}

// diffContent returns the changed rows, split into rows of the fixture and
// unrelated rows. A row is of the fixture when it holds a marker, or when a
// row of the fixture references it, in either content.
func diffContent(before, after nbContent, markers []string) (scoped, unrelated []nbChange) {
	in := map[string]bool{}
	var queue []string
	visit := func(c nbContent) {
		for _, rows := range c {
			for id, r := range rows {
				if !in[id] && slices.ContainsFunc(markers, func(m string) bool { return m != "" && strings.Contains(r.Text, m) }) {
					in[id] = true
					queue = append(queue, id)
				}
			}
		}
	}
	visit(before)
	visit(after)
	refs := func(id string) []string {
		var out []string
		for _, c := range []nbContent{before, after} {
			for _, rows := range c {
				out = append(out, rows[id].Refs...)
			}
		}
		return out
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, ref := range refs(id) {
			if !in[ref] {
				in[ref] = true
				queue = append(queue, ref)
			}
		}
	}
	var tables []string
	for name := range before {
		tables = append(tables, name)
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			tables = append(tables, name)
		}
	}
	slices.Sort(tables)
	for _, name := range tables {
		var ids []string
		for id := range before[name] {
			ids = append(ids, id)
		}
		for id := range after[name] {
			if _, ok := before[name][id]; !ok {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		for _, id := range ids {
			b, inBefore := before[name][id]
			a, inAfter := after[name][id]
			var kind string
			switch {
			case !inBefore:
				kind = "added"
			case !inAfter:
				kind = "removed"
			case a.Text != b.Text:
				kind = "changed"
			default:
				continue
			}
			ch := nbChange{Table: name, UUID: id, Kind: kind}
			if in[id] {
				scoped = append(scoped, ch)
			} else {
				unrelated = append(unrelated, ch)
			}
		}
	}
	return scoped, unrelated
}

// compare records the scoped and unrelated changes since baseline. A dry run
// on the disposable server requires no unrelated change.
func (p *packetHandoff) compare(label string, baseline, now nbContent, f packetFixture) []nbChange {
	p.t.Helper()
	scoped, unrelated := diffContent(baseline, now, f.markers())
	p.t.Logf("%s: %d scoped and %d unrelated Northbound changes since the baseline", label, len(scoped), len(unrelated))
	p.post("compare-"+label, map[string]any{"scoped": scoped, "unrelated": unrelated})
	if !p.live() {
		require.Empty(p.t, unrelated, "%s: the dry run changes only fixture rows", label)
	}
	return scoped
}

// selectRows selects the rows of table where column matches value.
func (l *nlbLab) selectRows(ctx context.Context, table, column string, fn ovsdb.ConditionFunction, value any) ([]ovsdb.Row, error) {
	op := ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{{Column: column, Function: fn, Value: value}}}
	res, err := l.raw.Transact(ctx, op)
	if err == nil && res[0].Error != "" {
		err = fmt.Errorf("%s: %s", res[0].Error, res[0].Details)
	}
	if err != nil {
		return nil, fmt.Errorf("select %s %s: %w", table, column, err)
	}
	return res[0].Rows, nil
}

// holders returns the switches that hold a port with the given name.
func (l *nlbLab) holders(ctx context.Context, name string) ([]string, error) {
	ports, err := l.selectRows(ctx, "Logical_Switch_Port", "name", ovsdb.ConditionEqual, name)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range ports {
		parents, err := l.selectRows(ctx, "Logical_Switch", "ports", ovsdb.ConditionIncludes, ovsdb.OvsSet{GoSet: []any{p["_uuid"]}})
		if err != nil {
			return nil, err
		}
		for _, sw := range parents {
			out = append(out, sw["name"].(string))
		}
	}
	return out, nil
}

// removeEndpoint detaches one test-owned endpoint port from its switch and
// deletes the row explicitly, in its own transaction, and checks that the
// port and every reference to it are gone.
func (l *nlbLab) removeEndpoint(ctx context.Context, name string) error {
	ports, err := l.selectRows(ctx, "Logical_Switch_Port", "name", ovsdb.ConditionEqual, name)
	if err != nil || len(ports) == 0 {
		return err
	}
	if len(ports) != 1 {
		return fmt.Errorf("endpoint %s: %d ports have the name", name, len(ports))
	}
	id := ports[0]["_uuid"]
	held := ovsdb.OvsSet{GoSet: []any{id}}
	parents, err := l.selectRows(ctx, "Logical_Switch", "ports", ovsdb.ConditionIncludes, held)
	if err != nil {
		return err
	}
	if len(parents) != 1 {
		return fmt.Errorf("endpoint %s: %d switches hold the port", name, len(parents))
	}
	ops := []ovsdb.Operation{{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
		Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: parents[0]["_uuid"]}},
		Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: held}}},
		{Op: ovsdb.OperationDelete, Table: "Logical_Switch_Port", Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}}}}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	if err != nil {
		return fmt.Errorf("endpoint %s: %w", name, err)
	}
	if res[1].Count != 1 {
		return fmt.Errorf("endpoint %s: the delete removed %d rows", name, res[1].Count)
	}
	for _, chk := range []struct{ table, column string }{{"Logical_Switch_Port", "name"}, {"Logical_Switch", "ports"}, {"Port_Group", "ports"}} {
		var value any = held
		fn := ovsdb.ConditionIncludes
		if chk.column == "name" {
			value, fn = name, ovsdb.ConditionEqual
		}
		left, err := l.selectRows(ctx, chk.table, chk.column, fn, value)
		if err != nil {
			return err
		}
		if len(left) != 0 {
			return fmt.Errorf("endpoint %s: %d %s rows still hold it", name, len(left), chk.table)
		}
	}
	l.h.t.Logf("teardown: deleted endpoint %s from %s", name, parents[0]["name"])
	return nil
}

// ownedRoot is one root row that the fixture owns, found by a column value.
type ownedRoot struct {
	table, column string
	value         any
	fn            ovsdb.ConditionFunction
}

func (f packetFixture) roots() []ownedRoot {
	var out []ownedRoot
	byName := func(table, name string) {
		if name != "" {
			out = append(out, ownedRoot{table, "name", name, ovsdb.ConditionEqual})
		}
	}
	byName("Logical_Router", f.Scope)
	byName("Logical_Router", f.Tenant)
	byName("Logical_Router", f.Control)
	if f.Scope != "" {
		byName("Logical_Switch", topology.NLBTransitSwitch(f.Scope))
		byName("Logical_Switch", topology.SubnetSwitch(f.MappedSubnet))
		out = append(out, ownedRoot{"Load_Balancer", "external_ids", ovsdb.OvsMap{GoMap: map[any]any{"spinifex:nlb_scope": f.Scope}}, ovsdb.ConditionIncludes})
	}
	if f.BackendSubnet != "" {
		byName("Logical_Switch", topology.SubnetSwitch(f.BackendSubnet))
	}
	byName("Logical_Switch", f.RoutedSwitch)
	byName("Logical_Switch", f.ExternalSW)
	if f.TargetGroup != "" {
		byName("Port_Group", topology.SecurityGroupPortGroup(f.TargetGroup))
	}
	byName("Load_Balancer", f.Control)
	return out
}

// owned lists the endpoint ports and root rows of f that the server still holds.
func (l *nlbLab) owned(ctx context.Context, f packetFixture) ([]string, error) {
	var left []string
	for _, name := range f.endpoints() {
		rows, err := l.selectRows(ctx, "Logical_Switch_Port", "name", ovsdb.ConditionEqual, name)
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			left = append(left, "Logical_Switch_Port "+name)
		}
	}
	for _, r := range f.roots() {
		rows, err := l.selectRows(ctx, r.table, r.column, r.fn, r.value)
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			left = append(left, fmt.Sprintf("%s %v", r.table, r.value))
		}
	}
	return left, nil
}

func (f packetFixture) endpoints() []string {
	return slices.DeleteFunc([]string{f.TargetPort, f.MappedClient, f.RoutedClient, f.WitnessPort}, func(s string) bool { return s == "" })
}

// teardown removes each endpoint port first, then every root row that the
// fixture owns. It keeps a switch that still holds an endpoint it could not
// remove, deletes the other roots, and then requires no other owned row.
// It runs again from cleanup after a failure, and finds nothing.
func (l *nlbLab) teardown(ctx context.Context, f packetFixture) error {
	var errs []error
	keep := map[string]bool{}
	keepAll := false
	for _, name := range f.endpoints() {
		err := l.removeEndpoint(ctx, name)
		if err == nil {
			continue
		}
		errs = append(errs, err)
		held, herr := l.holders(ctx, name)
		if herr != nil {
			errs = append(errs, herr)
			keepAll = true
		}
		for _, sw := range held {
			keep[sw] = true
		}
	}
	var ops []ovsdb.Operation
	var kept []string
	for _, r := range f.roots() {
		if r.table == "Logical_Switch" && (keepAll || keep[r.value.(string)]) {
			kept = append(kept, fmt.Sprintf("%s %v", r.table, r.value))
			continue
		}
		ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: r.table,
			Where: []ovsdb.Condition{{Column: r.column, Function: r.fn, Value: r.value}}})
	}
	if len(ops) > 0 {
		res, err := l.raw.Transact(ctx, ops...)
		if err == nil {
			_, err = ovsdb.CheckOperationResults(res, ops)
		}
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("delete owned roots: %w", err))...)
		}
		deleted := 0
		for _, r := range res[:len(ops)] {
			deleted += r.Count
		}
		l.h.t.Logf("teardown: deleted %d owned root rows, kept %v", deleted, kept)
	}
	left, err := l.owned(ctx, f)
	if err != nil {
		errs = append(errs, err)
	}
	if extra := slices.DeleteFunc(left, func(s string) bool { return slices.Contains(kept, s) }); len(extra) > 0 {
		errs = append(errs, fmt.Errorf("owned rows remain: %v", extra))
	}
	return errors.Join(errs...)
}

// cleanupPacket registers the teardown of this run before its first seed
// transaction. It reads the names that each stage recorded, so a failure or a
// lost reply at any stage still removes the rows that stage wrote.
func (l *nlbLab) cleanupPacket(c *reconcile.NLBCandidate, snat packetSNAT) {
	t := l.h.t
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := l.teardown(ctx, l.packetFixture(c, snat)); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
}

// The packet qualification of one fixed fixture with distinct mapped and
// backend subnets: ordinary SNAT, closed policy, the observation of the
// installed policy, one guarded publication, the probes, the scoped
// withdrawal and the teardown, each compared with a complete baseline.
func TestOVNFixturePacket_PublishProbeAndWithdraw(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	ho := newPacketHandoff(t)
	snat := packetSNATFromEnv(t)
	baseline := lab.content(t.Context())
	ho.post("baseline", baseline)
	enis := h.state(ec2vpc.KVBucketENIs)

	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.cleanupPacket(c, snat)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	f := lab.seedPacket(c, snat)
	ho.compare("seeded", baseline, lab.content(t.Context()), f)
	ho.post("seeded", f)
	ho.awaitOK("seeded")

	installed := lab.installed(src, c, pl)
	ho.compare("installed", baseline, lab.content(t.Context()), f)
	id, rows := lab.policyRequest(c, installed)
	ho.post("observe", map[string]any{"observe": id, "rows": rows, "fixture": f})
	dry := lab.observe(c)
	ack := ho.await("observe", packetAck{Stage: "observe", OK: true, Evidence: []string{"dry run: the fixture's Northbound rows, no installed flows"},
		Observed: &packetPolicyID{Scope: dry.Scope, AllocationToken: dry.AllocationToken, OwnerRevision: dry.OwnerRevision,
			Digest: dry.Digest, Policy: dry.Policy}})
	observed, err := observationFromAck(id, ack)
	require.NoError(t, err)

	rx := lab.receiver()
	w, a := h.observedLoop(src, rx, lab.policyInput(c, pl), observed)
	a.trigger <- struct{}{}
	res := w.await(t, intentDeadline, "the publishing pass")
	require.NoError(t, res.err)
	a.stop()
	assert.Equal(t, 1, rx.applied(), "one transaction publishes the route and the responder")
	published := lab.state(rx.NLBWriter)
	rest := lab.requirePublished(published, c, seedProxy)
	lab.requireEffect(rest, c, res.grant, lab.policyBackend())
	assert.Equal(t, withoutStatus(installed).Graph, withoutStatus(rest).Graph, "the topology and policy rows are unchanged")
	assert.Equal(t, installed.Tenant, rest.Tenant, "the tenant router gains only the VIP route")
	requireNoAppliance(h, enis)
	scoped := ho.compare("published", baseline, lab.content(t.Context()), f)
	require.NotEmpty(t, scoped)
	ho.post("published", map[string]any{"fixture": f, "observe": id})
	ho.awaitOK("published")

	ordinary := lab.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: lab.tenantRoute(installed)})
	lab.withdrawVIP(published, c)
	lab.requireClosedVIP(c)
	assert.Empty(t, lab.vipRouteRows(c), "the withdrawal leaves no route row to the VIP")
	assert.Equal(t, lab.proxyOptions(c, seedProxy), lab.mappedOptions(), "the unrelated proxy entry and the router port option stay")
	assert.Equal(t, ordinary, lab.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: lab.tenantRoute(installed)}),
		"the ordinary tenant route stays")
	withdrawn := lab.state(rx.NLBWriter)
	assert.Equal(t, published.Routers, withdrawn.Routers, "the withdrawal keeps the witness")
	withdrawn.Routers = installed.Routers
	assert.Equal(t, withoutStatus(installed), withoutStatus(withdrawn), "the withdrawal removes only the VIP route and responder")
	ho.compare("withdrawn", baseline, lab.content(t.Context()), f)
	ho.post("withdrawn", f)
	ho.awaitOK("withdrawn")

	require.NoError(t, lab.teardown(t.Context(), f))
	final := lab.content(t.Context())
	scoped = ho.compare("final", baseline, final, f)
	assert.Empty(t, scoped, "the teardown leaves no fixture row and restores every touched row")
	ho.post("done", map[string]any{"fixture": f, "scoped_changes": len(scoped)})
}

// A run that stops after any seed stage leaves the server as it found it.
// The cleanup uses only the names recorded before each transaction, never a
// stage's return value, as after a lost reply.
func TestOVNFixturePacket_CleanupAfterPartialSeed(t *testing.T) {
	for _, stage := range []string{"seed", "policy", "packet"} {
		t.Run(stage, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.backendSubnet = h.subnet2ID
			lab := newNLBLab(h)
			snat := packetSNATFromEnv(t)
			baseline := lab.content(t.Context())
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			lab.seed(c)
			if stage != "seed" {
				lab.seedPolicy(c)
			}
			if stage == "packet" {
				lab.seedPacket(c, snat)
			}
			f := lab.packetFixture(c, snat)
			require.NotEmpty(t, lab.content(t.Context()).changes(baseline), "the stage writes rows")
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
			require.NoError(t, lab.teardown(t.Context(), f), "a second cleanup finds nothing")
		})
	}
}

// An endpoint that cannot be removed safely keeps only the switches that hold
// it. Every other endpoint and root is removed, and the cleanup reports it.
func TestOVNFixturePacket_CleanupKeepsAnUnsafeEndpoint(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	snat := packetSNATFromEnv(t)
	baseline := lab.content(t.Context())
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.cleanupPacket(c, snat)
	lab.seed(c)
	lab.seedPolicy(c)
	f := lab.seedPacket(c, snat)
	client := lab.rawRows("Logical_Switch_Port", "name", f.RoutedClient)
	ext := lab.rawRows("Logical_Switch", "name", f.ExternalSW)
	require.Len(t, client, 1)
	require.Len(t, ext, 1)
	held := ovsdb.OvsSet{GoSet: []any{client[0]["_uuid"]}}
	mutate := func(m ovsdb.Mutator) {
		lab.must(ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
			Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ext[0]["_uuid"]}},
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: m, Value: held}}})
	}
	mutate(ovsdb.MutateOperationInsert)

	err := lab.teardown(t.Context(), f)
	require.ErrorContains(t, err, "endpoint "+f.RoutedClient+": 2 switches hold the port")
	left, lerr := lab.owned(t.Context(), f)
	require.NoError(t, lerr)
	assert.ElementsMatch(t, []string{"Logical_Switch_Port " + f.RoutedClient,
		"Logical_Switch " + f.RoutedSwitch, "Logical_Switch " + f.ExternalSW}, left,
		"only the unsafe endpoint and the switches that hold it stay")

	mutate(ovsdb.MutateOperationDelete)
	require.NoError(t, lab.teardown(t.Context(), f))
	assert.Empty(t, lab.content(t.Context()).changes(baseline), "the second cleanup leaves the server as the baseline")
}

// The target's group holds the ordinary ARP allow above its unqualified
// default deny, as every security group does, and the routed client is in its
// own subnet behind a tenant router port, away from the backend's.
func TestOVNFixturePacket_SeedsOrdinaryARPAllowAndRoutedSubnet(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	snat := packetSNATFromEnv(t)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.cleanupPacket(c, snat)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	f := lab.seedPacket(c, snat)

	acl := func(id string) string {
		rows := lab.rawRows("ACL", "_uuid", ovsdb.UUID{GoUUID: id})
		require.Len(t, rows, 1)
		r := rows[0]
		return fmt.Sprintf("%v %v %v %v name=%v", r["direction"], r["priority"], r["action"], r["match"], rawSet(r["name"]))
	}
	group := lab.rawRows("Port_Group", "name", pl.pg)
	require.Len(t, group, 1)
	assert.ElementsMatch(t, []any{ovsdb.UUID{GoUUID: pl.base}, ovsdb.UUID{GoUUID: pl.arp}}, rawSet(group[0]["acls"]))
	assert.Equal(t, "to-lport 950 allow outport == @"+pl.pg+" && arp name=["+pl.pg+"-allow-arp-ingress]", acl(pl.arp),
		"the ordinary ARP allow admits ARP only")
	assert.Equal(t, "to-lport 900 drop outport == @"+pl.pg+" name=[]", acl(pl.base), "the default deny still governs IP ingress")
	want := ordinaryARPIngress(t, pl.pg)
	assert.False(t, want.Log, "the ordinary ARP allow is not logged")
	assert.Equal(t, fmt.Sprintf("%s %d %s %s name=[%s]", want.Direction, want.Priority, want.Action, want.Match, want.Name), acl(pl.arp),
		"the fixture row has the shape of the product's ARP allow")

	held, err := lab.holders(t.Context(), f.RoutedClient)
	require.NoError(t, err)
	assert.Equal(t, []string{f.RoutedSwitch}, held, "the routed client is only on its own switch")
	lrp := lab.rawRows("Logical_Router_Port", "name", f.RoutedRouter)
	require.Len(t, lrp, 1)
	tenant := lab.rawRows("Logical_Router", "name", lab.tenant)
	require.Len(t, tenant, 1)
	assert.Contains(t, rawSet(tenant[0]["ports"]), lrp[0]["_uuid"], "the tenant router connects the routed subnet")

	// The observer configures the client from these fields, so they must agree with the rows.
	client := netip.MustParsePrefix(f.RoutedIP)
	gw := netip.MustParseAddr(f.RoutedGateway)
	assert.Equal(t, []any{netip.PrefixFrom(gw, client.Bits()).String()}, rawSet(lrp[0]["networks"]))
	port := lab.rawRows("Logical_Switch_Port", "name", f.RoutedClient)
	require.Len(t, port, 1)
	assert.Equal(t, []any{f.RoutedMAC + " " + client.Addr().String()}, rawSet(port[0]["addresses"]))
	assert.True(t, client.Masked().Contains(gw), "the gateway is in the routed subnet")
	backend := netip.MustParsePrefix(lab.policyIP() + "/24").Masked()
	assert.False(t, client.Masked().Overlaps(backend), "the routed subnet %s is apart from the backend %s", client.Masked(), backend)
}

func TestPacketObservationFromAck(t *testing.T) {
	want := packetPolicyID{Scope: "s", AllocationToken: "a", OwnerRevision: 3, Digest: "d", Policy: "p"}
	good := packetAck{Stage: "observe", OK: true, Evidence: []string{"cookie 0x1 on gateway"}, Observed: &want}
	o, err := observationFromAck(want, good)
	require.NoError(t, err)
	assert.Equal(t, &reconcile.NLBPolicyObservation{Scope: "s", AllocationToken: "a", OwnerRevision: 3, Digest: "d", Policy: "p"}, o)

	for name, edit := range map[string]func(*packetAck){
		"another stage":       func(a *packetAck) { a.Stage = "published" },
		"a refusal":           func(a *packetAck) { a.OK = false },
		"no evidence":         func(a *packetAck) { a.Evidence = nil },
		"no observed policy":  func(a *packetAck) { a.Observed = nil },
		"another scope":       func(a *packetAck) { a.Observed.Scope = "other" },
		"another allocation":  func(a *packetAck) { a.Observed.AllocationToken = "b" },
		"an earlier revision": func(a *packetAck) { a.Observed.OwnerRevision = 2 },
		"another digest":      func(a *packetAck) { a.Observed.Digest = "e" },
		"another policy":      func(a *packetAck) { a.Observed.Policy = "q" },
	} {
		ack := good
		seen := want
		ack.Observed = &seen
		ack.Evidence = slices.Clone(good.Evidence)
		edit(&ack)
		_, err := observationFromAck(want, ack)
		assert.Error(t, err, name)
	}
}

func TestPacketDiffContent(t *testing.T) {
	before := nbContent{
		"Logical_Router":              {"r1": {Text: `{"name":"vpc-x","static_routes":["uuid:s1"]}`, Refs: []string{"s1"}}, "r2": {Text: `{"name":"other"}`}},
		"Logical_Router_Static_Route": {"s1": {Text: `{"ip_prefix":"192.0.2.0/24"}`}, "s2": {Text: `{"ip_prefix":"198.51.100.0/24"}`}},
		"NB_Global":                   {"g": {Text: `{"nb_cfg":1}`}},
	}
	after := nbContent{
		"Logical_Router": {"r1": {Text: `{"name":"vpc-x","static_routes":["uuid:s1","uuid:s3"]}`, Refs: []string{"s1", "s3"}}, "r2": {Text: `{"name":"other"}`}},
		"Logical_Router_Static_Route": {"s1": {Text: `{"ip_prefix":"192.0.2.0/24"}`}, "s3": {Text: `{"ip_prefix":"10.0.0.9/32"}`},
			"s2": {Text: `{"ip_prefix":"198.51.100.0/25"}`}},
		"NB_Global": {"g": {Text: `{"nb_cfg":2}`}},
	}
	scoped, unrelated := diffContent(before, after, []string{"vpc-x"})
	assert.Equal(t, []nbChange{{"Logical_Router", "r1", "changed"}, {"Logical_Router_Static_Route", "s3", "added"}}, scoped,
		"the marked router and the route it references are the fixture's")
	assert.Equal(t, []nbChange{{"Logical_Router_Static_Route", "s2", "changed"}, {"NB_Global", "g", "changed"}}, unrelated)

	scoped, unrelated = diffContent(after, before, []string{"vpc-x"})
	assert.Equal(t, []nbChange{{"Logical_Router", "r1", "changed"}, {"Logical_Router_Static_Route", "s3", "removed"}}, scoped,
		"a removed row is the fixture's through the earlier reference")
	assert.Len(t, unrelated, 2)
	scoped, unrelated = diffContent(before, before, []string{"vpc-x"})
	assert.Empty(t, scoped)
	assert.Empty(t, unrelated)
}

// requireNoAppliance asserts that the OVN fixture, from create through its
// publication, launched and terminated no appliance, wrote no ENI record and
// left the accepted record without an appliance identity.
func requireNoAppliance(h *ovnCreateHarness, enis map[string]uint64) {
	t := h.t
	t.Helper()
	h.launcher.mu.Lock()
	launched, terminated := len(h.launcher.launchCalls), len(h.launcher.terminateCalls)
	h.launcher.mu.Unlock()
	assert.Zero(t, launched, "no appliance launch")
	assert.Zero(t, terminated, "no appliance termination")
	assert.Equal(t, enis, h.state(ec2vpc.KVBucketENIs), "no ENI record is written or changed")
	rec := h.owner("ovn-nlb").Root
	require.NotNil(t, rec)
	assert.Equal(t, realizationOVN, rec.Realization)
	assert.Empty(t, rec.InstanceID)
	assert.Empty(t, rec.ENIs)
	assert.Empty(t, rec.CrossAccountENIs)
	assert.Empty(t, rec.VPCIP)
	assert.Empty(t, rec.NodeID)
	assert.Empty(t, rec.NLBManagedSGID)
}
