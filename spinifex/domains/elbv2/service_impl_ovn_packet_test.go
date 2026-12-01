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

// SPINIFEX_OVN_NLB_SNAT is "chassis,network,external/len,witness": the
// ordinary SNAT gateway of the fixture VPC and its external witness address.
const nlbSNATEnv = "SPINIFEX_OVN_NLB_SNAT"

// The routed client is in the backend subnet and reaches the VIP through the
// tenant router. witnessMAC is the fixed MAC of the external SNAT witness.
const (
	routedClientMAC = "0a:00:00:00:52:31"
	routedClientIP  = "10.81.2.31"
	witnessMAC      = "0a:00:00:00:53:fe"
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
	Network  string `json:"network"`
	External string `json:"external"`
	Witness  string `json:"witness"`
}

func packetSNATFromEnv(t *testing.T) packetSNAT {
	v := os.Getenv(nlbSNATEnv)
	if v == "" {
		v = "nlbfx-snat-1,external,198.51.100.10/24,198.51.100.1"
	}
	f := strings.Split(v, ",")
	require.Len(t, f, 4, nlbSNATEnv)
	s := packetSNAT{Chassis: f[0], Network: f[1], External: f[2], Witness: f[3]}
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
	ExternalSW    string     `json:"external_switch"`
	SNATPort      string     `json:"snat_port"`
	SNAT          packetSNAT `json:"snat"`
}

// markers are the names that make a Northbound row part of this fixture.
func (f packetFixture) markers() []string {
	return []string{f.Scope, f.Control, f.VPC, f.MappedSubnet, f.BackendSubnet, f.TargetENI,
		strings.TrimPrefix(f.TargetGroup, "sg-"), f.RoutedClient, f.ExternalSW, f.SNATPort}
}

// seedPacket adds the routed client to the backend switch and the ordinary
// SNAT gateway of the tenant router on its own chassis.
func (l *nlbLab) seedPacket(c *reconcile.NLBCandidate, pl policyLab, snat packetSNAT) packetFixture {
	t := l.h.t
	t.Helper()
	require.NotEqual(t, l.topo.GatewayChassis, snat.Chassis, "the SNAT gateway is on the other chassis")
	suffix := strings.TrimPrefix(pl.eni, "eni-nlbfx")
	f := packetFixture{VPC: c.VpcID, MappedSubnet: c.SubnetID, BackendSubnet: l.topo.TargetSubnetID, VIP: c.VIP, Listener: 80,
		Backend: l.policyBackend(), Scope: l.scope, Control: l.control, Tenant: l.tenant, Gateway: l.topo.GatewayChassis,
		TargetENI: pl.eni, TargetPort: topology.Port(pl.eni), TargetGroup: pl.group, MappedClient: "nlbfx-port-" + c.SubnetID,
		RoutedClient: "nlbfx-client-" + suffix, ExternalSW: "nlbfx-ext-" + suffix, SNATPort: "nlbfx-gw-" + suffix, SNAT: snat}
	owner := map[string]string{"owner": l.control}
	backend := l.rawRows("Logical_Switch", "name", l.target)
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, backend, 1)
	require.Len(t, tenant, 1)

	ops := l.create(&nbdb.LogicalSwitchPort{UUID: "client", Name: f.RoutedClient, Addresses: []string{routedClientMAC + " " + routedClientIP},
		ExternalIDs: owner})
	ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
		Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: backend[0]["_uuid"]}},
		Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "client"}}}}}})
	ops = append(ops, l.create(&nbdb.GatewayChassis{UUID: "snat_gc", Name: f.SNATPort + "-" + snat.Chassis, ChassisName: snat.Chassis, Priority: 1,
		ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "snat_lrp", Name: f.SNATPort, MAC: "0a:00:00:00:53:01",
		Networks: []string{snat.External}, GatewayChassis: []string{"snat_gc"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "snat_rp", Name: f.SNATPort + "-sw", Type: "router", Addresses: []string{"router"},
		Options: map[string]string{"router-port": f.SNATPort}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "snat_ln", Name: f.ExternalSW + "-ln", Type: "localnet", Addresses: []string{"unknown"},
		Options: map[string]string{"network_name": snat.Network}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "snat_sw", Name: f.ExternalSW, Ports: []string{"snat_rp", "snat_ln"}, ExternalIDs: owner})...)
	ops = append(ops,
		ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "NAT", UUIDName: "snat", Row: ovsdb.Row{"type": "snat",
			"external_ip": netip.MustParsePrefix(snat.External).Addr().String(), "logical_ip": "10.81.0.0/16",
			"gateway_port": ovsdb.UUID{GoUUID: "snat_lrp"}, "external_ids": ovsdb.OvsMap{GoMap: map[any]any{"owner": l.control}}}},
		ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Static_MAC_Binding", Row: ovsdb.Row{"logical_port": f.SNATPort,
			"ip": snat.Witness, "mac": witnessMAC, "override_dynamic_mac": true}},
		ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Router",
			Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: tenant[0]["_uuid"]}},
			Mutations: []ovsdb.Mutation{
				{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "snat_lrp"}}}},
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

// removeEndpoint detaches one test-owned endpoint port from its switch and
// deletes the row explicitly, in its own transaction, and checks that the
// port and every reference to it are gone.
func (l *nlbLab) removeEndpoint(ctx context.Context, name string) {
	t := l.h.t
	t.Helper()
	sel := func(table, column string, fn ovsdb.ConditionFunction, value any) []ovsdb.Row {
		op := ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{{Column: column, Function: fn, Value: value}}}
		res, err := l.raw.Transact(ctx, op)
		require.NoError(t, err)
		require.Empty(t, res[0].Error)
		return res[0].Rows
	}
	ports := sel("Logical_Switch_Port", "name", ovsdb.ConditionEqual, name)
	if len(ports) == 0 {
		return
	}
	require.Len(t, ports, 1, name)
	id := ports[0]["_uuid"]
	held := ovsdb.OvsSet{GoSet: []any{id}}
	parents := sel("Logical_Switch", "ports", ovsdb.ConditionIncludes, held)
	require.Len(t, parents, 1, "%s has one switch", name)
	ops := []ovsdb.Operation{{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
		Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: parents[0]["_uuid"]}},
		Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: held}}},
		{Op: ovsdb.OperationDelete, Table: "Logical_Switch_Port", Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}}}}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	require.NoError(t, err, name)
	require.Equal(t, 1, res[1].Count, "%s is deleted explicitly", name)
	assert.Empty(t, sel("Logical_Switch_Port", "name", ovsdb.ConditionEqual, name), "%s is removed", name)
	assert.Empty(t, sel("Logical_Switch", "ports", ovsdb.ConditionIncludes, held), "no switch holds %s", name)
	assert.Empty(t, sel("Port_Group", "ports", ovsdb.ConditionIncludes, held), "no port group holds %s", name)
	t.Logf("teardown: deleted endpoint %s from %s", name, parents[0]["name"])
}

// teardown removes each endpoint port first, then every root row that the
// fixture owns. It runs again from cleanup after a failure, and finds nothing.
func (l *nlbLab) teardown(ctx context.Context, f packetFixture) {
	t := l.h.t
	t.Helper()
	for _, name := range []string{f.TargetPort, f.MappedClient, f.RoutedClient} {
		l.removeEndpoint(ctx, name)
	}
	byName := func(table, name string) ovsdb.Operation {
		return ovsdb.Operation{Op: ovsdb.OperationDelete, Table: table, Where: []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: name}}}
	}
	ops := []ovsdb.Operation{
		byName("Logical_Router", f.Scope), byName("Logical_Router", f.Tenant), byName("Logical_Router", f.Control),
		byName("Logical_Switch", topology.NLBTransitSwitch(f.Scope)), byName("Logical_Switch", topology.SubnetSwitch(f.MappedSubnet)),
		byName("Logical_Switch", topology.SubnetSwitch(f.BackendSubnet)), byName("Logical_Switch", f.ExternalSW),
		byName("Port_Group", topology.SecurityGroupPortGroup(f.TargetGroup)), byName("Load_Balancer", f.Control),
		{Op: ovsdb.OperationDelete, Table: "Load_Balancer", Where: []ovsdb.Condition{{Column: "external_ids", Function: ovsdb.ConditionIncludes,
			Value: ovsdb.OvsMap{GoMap: map[any]any{"spinifex:nlb_scope": f.Scope}}}}},
		{Op: ovsdb.OperationDelete, Table: "Static_MAC_Binding", Where: []ovsdb.Condition{{Column: "logical_port", Function: ovsdb.ConditionEqual,
			Value: f.SNATPort}}},
	}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	require.NoError(t, err)
	deleted := 0
	for _, r := range res[:len(ops)] {
		deleted += r.Count
	}
	t.Logf("teardown: deleted %d owned root rows", deleted)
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

	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	f := lab.seedPacket(c, pl, snat)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		lab.teardown(ctx, f)
	})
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

	lab.teardown(t.Context(), f)
	final := lab.content(t.Context())
	scoped = ho.compare("final", baseline, final, f)
	assert.Empty(t, scoped, "the teardown leaves no fixture row and restores every touched row")
	ho.post("done", map[string]any{"fixture": f, "scoped_changes": len(scoped)})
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
