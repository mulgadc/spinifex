//test:in-package — the packet qualification drives the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift publication cases.

package elbv2

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

// SPINIFEX_OVN_NLB_SNAT is "chassis,external/len,next hop,witness": the ordinary
// SNAT gateway of the fixture VPC, its default route's next hop on the
// external switch, and the off-link witness behind that next hop.
const nlbSNATEnv = "SPINIFEX_OVN_NLB_SNAT"

// The routed client is in its own subnet, apart from the mapped and backend
// subnets, and reaches the VIP through the tenant router. witnessMAC is the
// fixed MAC of the SNAT witness port, an ordinary VIF on the external switch
// that holds the next hop.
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

// packetRequest is one posted stage: a fresh request ID and the stage payload.
type packetRequest struct {
	RequestID string `json:"request_id"`
	Stage     string `json:"stage"`
	Payload   any    `json:"payload"`
}

// packetAck is the observer's answer to one stage. RequestID echoes the
// request it answers, and Observed the policy identity of the observe stage.
type packetAck struct {
	RequestID string          `json:"request_id"`
	Stage     string          `json:"stage"`
	OK        bool            `json:"ok"`
	Evidence  []string        `json:"evidence"`
	Observed  *packetPolicyID `json:"observed,omitempty"`
	Overlap   *packetPolicyID `json:"overlap_observed,omitempty"`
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

// newRequestID is 128 random bits, so no earlier answer can name the request.
func newRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// post writes <stage>.json atomically, with a fresh request ID and v as the
// payload, and returns the ID. A dry run only logs the stage.
func (p *packetHandoff) post(stage string, v any) string {
	p.t.Helper()
	id, err := newRequestID()
	require.NoError(p.t, err)
	b, err := json.MarshalIndent(packetRequest{RequestID: id, Stage: stage, Payload: v}, "", "  ")
	require.NoError(p.t, err)
	if !p.live() {
		p.t.Logf("dry run stage %s request %s: %d bytes", stage, id, len(b))
		return id
	}
	path := filepath.Join(p.dir, stage+".json")
	require.NoError(p.t, os.WriteFile(path+".tmp", append(b, '\n'), 0o600))
	require.NoError(p.t, os.Rename(path+".tmp", path))
	p.t.Logf("posted %s request %s", path, id)
	return id
}

// matchAck accepts an answer only for the stage and request ID that were posted.
func matchAck(stage, id string, b []byte) (packetAck, error) {
	var ack packetAck
	if err := json.Unmarshal(b, &ack); err != nil {
		return packetAck{}, err
	}
	switch {
	case ack.RequestID == "":
		return packetAck{}, errors.New("the acknowledgement names no request")
	case ack.RequestID != id:
		return packetAck{}, fmt.Errorf("the acknowledgement answers request %s, not %s", ack.RequestID, id)
	case ack.Stage != stage:
		return packetAck{}, fmt.Errorf("the acknowledgement is for stage %q, not %q", ack.Stage, stage)
	}
	return ack, nil
}

// readAck polls path until it holds the answer to request id. An answer to
// another or no request never satisfies the wait, which ends after wait.
func readAck(path, stage, id string, wait, every time.Duration) (packetAck, error) {
	deadline := time.Now().Add(wait)
	tick := time.NewTicker(every)
	defer tick.Stop()
	last := errors.New("no acknowledgement file")
	for {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			ack, merr := matchAck(stage, id, b)
			if merr == nil {
				return ack, nil
			}
			last = merr
		case !errors.Is(err, fs.ErrNotExist):
			return packetAck{}, err
		}
		if time.Now().After(deadline) {
			return packetAck{}, fmt.Errorf("no acknowledgement of %s request %s at %s within %s: %w", stage, id, path, wait, last)
		}
		<-tick.C
	}
}

// await reads the answer to request id from <stage>.ack.json. A dry run
// answers with dry, under the same request check.
func (p *packetHandoff) await(stage, id string, dry packetAck) packetAck {
	p.t.Helper()
	if !p.live() {
		dry.RequestID = id
		b, err := json.Marshal(dry)
		require.NoError(p.t, err)
		ack, err := matchAck(stage, id, b)
		require.NoError(p.t, err)
		return ack
	}
	ack, err := readAck(filepath.Join(p.dir, stage+".ack.json"), stage, id, p.wait, 2*time.Second)
	require.NoError(p.t, err)
	p.t.Logf("acknowledged %s request %s: ok=%v evidence=%v", stage, id, ack.OK, ack.Evidence)
	return ack
}

// awaitOK fails the case unless the observer accepted request id of the stage.
func (p *packetHandoff) awaitOK(stage, id string) {
	p.t.Helper()
	ack := p.await(stage, id, packetAck{Stage: stage, OK: true, Evidence: []string{"dry run"}})
	require.True(p.t, ack.OK, "the observer refused %s: %v", stage, ack.Evidence)
	require.NotEmpty(p.t, ack.Evidence, "the observer gave no evidence for %s", stage)
}

// packetSNAT is the ordinary SNAT gateway of the fixture VPC. NextHop is the
// on-link next hop of its default route, and Witness an off-link address that
// only the default route reaches.
type packetSNAT struct {
	Chassis  string `json:"chassis"`
	External string `json:"external"`
	NextHop  string `json:"next_hop"`
	Witness  string `json:"witness"`
}

// packetVPCCIDR is the fixture VPC's CIDR, the logical IP of its SNAT.
const packetVPCCIDR = "10.81.0.0/16"

// parsePacketSNAT reads "chassis,external/len,next hop,witness" and refuses a
// next hop off the external network or a witness on it or in the VPC.
func parsePacketSNAT(v string) (packetSNAT, error) {
	f := strings.Split(v, ",")
	if len(f) != 4 {
		return packetSNAT{}, fmt.Errorf("%s needs chassis,external/len,next hop,witness: %q", nlbSNATEnv, v)
	}
	s := packetSNAT{Chassis: f[0], External: f[1], NextHop: f[2], Witness: f[3]}
	ext, err := netip.ParsePrefix(s.External)
	if err != nil {
		return packetSNAT{}, err
	}
	hop, err := netip.ParseAddr(s.NextHop)
	if err != nil {
		return packetSNAT{}, err
	}
	wit, err := netip.ParseAddr(s.Witness)
	if err != nil {
		return packetSNAT{}, err
	}
	switch {
	case !ext.Contains(hop) || hop == ext.Addr():
		return packetSNAT{}, fmt.Errorf("the next hop %s is not another address on %s", hop, ext)
	case ext.Contains(wit):
		return packetSNAT{}, fmt.Errorf("the witness %s is on-link on %s, so the probe needs no default route", wit, ext)
	case netip.MustParsePrefix(packetVPCCIDR).Contains(wit):
		return packetSNAT{}, fmt.Errorf("the witness %s is in the VPC %s", wit, packetVPCCIDR)
	}
	return s, nil
}

func packetSNATFromEnv(t *testing.T) packetSNAT {
	v := os.Getenv(nlbSNATEnv)
	if v == "" {
		v = "nlbfx-snat-1,198.51.100.10/24,198.51.100.1,203.0.113.7"
	}
	s, err := parsePacketSNAT(v)
	require.NoError(t, err, nlbSNATEnv)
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
	// Allocation and Digest are the writer's stamps on the rows it owns.
	Allocation string `json:"-"`
	Digest     string `json:"-"`
	// Second is the test-owned second service ingress, when the case seeds it.
	Second *packetSecond `json:"second,omitempty"`
	// Overlap is the independent fixture with the same addresses, when posted.
	Overlap *packetFixture `json:"overlap,omitempty"`
}

// The second ingress uses its own VIP outside every fixture subnet, its own
// transit network and its own leg on the backend switch.
const (
	secondVIP            = "10.81.9.102"
	secondTransitTenant  = "169.254.251.1/30"
	secondTransitService = "169.254.251.2/30"
	secondLeg            = "10.81.2.251/24"
)

// packetSecond is the names of the test-owned second service ingress: a
// service router with its own load balancer to the same backend, a transit
// switch to the tenant router, and a leg on the backend switch.
type packetSecond struct {
	VIP         string `json:"vip"`
	Backend     string `json:"backend"`
	Router      string `json:"router"`
	LB          string `json:"lb"`
	Transit     string `json:"transit_switch"`
	TenantPort  string `json:"tenant_port"`
	ServicePort string `json:"service_port"`
	Leg         string `json:"leg"`
	LegPort     string `json:"leg_port"`
}

func (s *packetSecond) markers() []string {
	if s == nil {
		return nil
	}
	return []string{s.Router, s.LB, s.Transit, s.TenantPort, s.ServicePort, s.Leg, s.LegPort}
}

// markers are the names that make a Northbound row part of this fixture.
func (f packetFixture) markers() []string {
	return append([]string{f.Scope, f.Control, f.VPC, f.MappedSubnet, f.BackendSubnet, f.TargetENI,
		strings.TrimPrefix(f.TargetGroup, "sg-"), f.RoutedClient, f.RoutedSwitch, f.RoutedRouter, f.ExternalSW, f.SNATPort, f.WitnessPort},
		f.Second.markers()...)
}

// packetFixture is the identity of the rows that this run writes, from the
// names that seed and seedPolicy record before each transaction. Names of a
// stage that has not started are empty.
func (l *nlbLab) packetFixture(c *reconcile.NLBCandidate, snat packetSNAT) packetFixture {
	f := packetFixture{VPC: c.VpcID, MappedSubnet: c.SubnetID, BackendSubnet: l.topo.TargetSubnetID, VIP: c.VIP, Listener: 80,
		Scope: l.scope, Control: l.control, Tenant: l.tenant, Gateway: l.topo.GatewayChassis, SNAT: snat,
		Allocation: c.AllocationToken, Digest: c.Digest}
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
	if sfx := l.second; sfx != "" {
		f.Second = &packetSecond{VIP: secondVIP, Backend: l.policyBackend(), Router: "nlbfx-svcb-" + sfx, LB: "nlbfx-lbb-" + sfx,
			Transit: "nlbfx-xb-" + sfx, TenantPort: "nlbfx-tenb-" + sfx, ServicePort: "nlbfx-svcbx-" + sfx, Leg: "nlbfx-legb-" + sfx,
			LegPort: "nlbfx-legb-" + sfx + "-sw"}
	}
	return f
}

// seedPacket adds the routed client behind a tenant router port, and the
// internet gateway rows on the other chassis: gateway port, default route and
// VPC SNAT. The external switch has only the witness port and no localnet.
func (l *nlbLab) seedPacket(c *reconcile.NLBCandidate, snat packetSNAT) packetFixture {
	t := l.h.t
	t.Helper()
	require.NotEqual(t, l.topo.GatewayChassis, snat.Chassis, "the SNAT gateway is on the other chassis")
	require.NotEmpty(t, l.policy.eni, "seedPolicy runs first")
	f := l.packetFixture(c, snat)
	f.Backend = l.policyBackend()
	owner := map[string]string{"owner": l.control}
	igw := map[string]string{"spinifex:vpc_id": c.VpcID, "spinifex:igw_id": "igw-" + strings.TrimPrefix(f.SNATPort, "nlbfx-gw-"),
		"spinifex:role": "gateway", "owner": l.control}
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, tenant, 1)

	ops := l.create(&nbdb.LogicalSwitchPort{UUID: "client", Name: f.RoutedClient, Addresses: []string{routedClientMAC + " " + routedClientIP},
		ExternalIDs: owner})
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "routed_lrp", Name: f.RoutedRouter, MAC: routedGatewayMAC,
		Networks: []string{routedGatewayIP + routedPrefixLen}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "routed_rp", Name: f.RoutedRouter + "-sw", Type: "router", Addresses: []string{"router"},
		Options: map[string]string{"router-port": f.RoutedRouter}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "routed_sw", Name: f.RoutedSwitch, Ports: []string{"routed_rp", "client"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.GatewayChassis{UUID: "snat_gc", Name: f.SNATPort + "-" + snat.Chassis, ChassisName: snat.Chassis, Priority: 20,
		ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "snat_lrp", Name: f.SNATPort, MAC: "0a:00:00:00:53:01",
		Networks: []string{snat.External}, GatewayChassis: []string{"snat_gc"}, ExternalIDs: igw})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "snat_rp", Name: f.SNATPort + "-sw", Type: "router", Addresses: []string{"router"},
		Options: map[string]string{"router-port": f.SNATPort, "nat-addresses": "router"}, ExternalIDs: igw})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "witness", Name: f.WitnessPort, Addresses: []string{witnessMAC + " " + snat.NextHop},
		ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "snat_sw", Name: f.ExternalSW, Ports: []string{"snat_rp", "witness"}, ExternalIDs: owner})...)
	out := f.SNATPort
	ops = append(ops, l.create(&nbdb.LogicalRouterStaticRoute{UUID: "default_route", IPPrefix: "0.0.0.0/0", Nexthop: snat.NextHop,
		OutputPort: &out, ExternalIDs: owner})...)
	// The NLB client model has no NAT table, so the SNAT row is a raw insert.
	natIDs, err := ovsdb.NewOvsMap(map[string]string{"spinifex:vpc_id": c.VpcID, "spinifex:role": "igw-default-snat", "owner": l.control})
	require.NoError(t, err)
	ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "NAT", UUIDName: "snat", Row: ovsdb.Row{
		"type": "snat", "external_ip": netip.MustParsePrefix(snat.External).Addr().String(), "logical_ip": packetVPCCIDR, "external_ids": natIDs}})
	ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Router",
		Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: tenant[0]["_uuid"]}},
		Mutations: []ovsdb.Mutation{
			{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "snat_lrp"}, ovsdb.UUID{GoUUID: "routed_lrp"}}}},
			{Column: "static_routes", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "default_route"}}}},
			{Column: "nat", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "snat"}}}},
		}})
	l.must(ops...)
	return f
}

// routePrefix reads a route's prefix, where a bare address is a host route.
func routePrefix(t *testing.T, s string) netip.Prefix {
	if a, err := netip.ParseAddr(s); err == nil {
		return netip.PrefixFrom(a, a.BitLen())
	}
	p, err := netip.ParsePrefix(s)
	require.NoError(t, err)
	return p
}

// packetGateway is the fixture's ordinary egress as read: the gateway
// binding, the default route and the SNAT row, each as the server holds it.
type packetGateway struct {
	Binding, Route, NAT ovsdb.Row
}

// gateway reads the ordinary egress of f: one binding on the SNAT chassis, the
// only tenant route to the off-link witness through the gateway port, and one
// VPC SNAT with no gateway_port.
func (l *nlbLab) gateway(f packetFixture) packetGateway {
	t := l.h.t
	t.Helper()
	lrp := l.rawRows("Logical_Router_Port", "name", f.SNATPort)
	require.Len(t, lrp, 1)
	gcs := rawSet(lrp[0]["gateway_chassis"])
	require.Len(t, gcs, 1, "one gateway binding")
	gc := l.rawRows("Gateway_Chassis", "_uuid", gcs[0])
	require.Len(t, gc, 1)
	assert.Equal(t, f.SNAT.Chassis, gc[0]["chassis_name"], "the gateway is bound on the SNAT chassis")
	assert.NotEqual(t, f.Gateway, gc[0]["chassis_name"], "the SNAT gateway is not the NLB gateway")
	tenant := l.rawRows("Logical_Router", "name", f.Tenant)
	require.Len(t, tenant, 1)
	wit := netip.MustParseAddr(f.SNAT.Witness)
	var routes []ovsdb.Row
	for _, id := range rawSet(tenant[0]["static_routes"]) {
		r := l.rawRows("Logical_Router_Static_Route", "_uuid", id)
		require.Len(t, r, 1)
		if routePrefix(t, fmt.Sprint(r[0]["ip_prefix"])).Contains(wit) {
			routes = append(routes, r[0])
		}
	}
	require.Len(t, routes, 1, "one tenant route reaches the witness")
	route := routes[0]
	assert.Equal(t, "0.0.0.0/0", route["ip_prefix"], "only the default route reaches the witness")
	assert.Equal(t, f.SNAT.NextHop, route["nexthop"])
	assert.Equal(t, []any{f.SNATPort}, rawSet(route["output_port"]), "the route leaves through the gateway port")
	for _, id := range rawSet(tenant[0]["ports"]) {
		p := l.rawRows("Logical_Router_Port", "_uuid", id)
		require.Len(t, p, 1)
		for _, n := range rawSet(p[0]["networks"]) {
			assert.False(t, netip.MustParsePrefix(fmt.Sprint(n)).Contains(wit), "the witness is off-link from %s", p[0]["name"])
		}
	}
	nats := rawSet(tenant[0]["nat"])
	require.Len(t, nats, 1, "one SNAT on the tenant router")
	nat := l.rawRows("NAT", "_uuid", nats[0])
	require.Len(t, nat, 1)
	assert.Equal(t, "snat", nat[0]["type"])
	assert.Equal(t, netip.MustParsePrefix(f.SNAT.External).Addr().String(), nat[0]["external_ip"], "the translated source")
	assert.Equal(t, packetVPCCIDR, nat[0]["logical_ip"])
	assert.Empty(t, rawSet(nat[0]["gateway_port"]), "northd selects the gateway port")
	return packetGateway{Binding: gc[0], Route: route, NAT: nat[0]}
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
			if name == "Logical_Switch_Port" {
				// ovn-northd sets the port status at any time, so it is not content.
				delete(row, "up")
			}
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

// compare records the scoped and unrelated changes since baseline, with the
// rows of every fixture in fs as scoped. A dry run on the disposable server
// requires no unrelated change.
func (p *packetHandoff) compare(label string, baseline, now nbContent, fs ...packetFixture) []nbChange {
	p.t.Helper()
	var markers []string
	for _, f := range fs {
		markers = append(markers, f.markers()...)
	}
	scoped, unrelated := diffContent(baseline, now, markers)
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
	return l.portHolders(ctx, []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: name}})
}

// selectWhere selects the rows of table that match every condition.
func (l *nlbLab) selectWhere(ctx context.Context, table string, where []ovsdb.Condition) ([]ovsdb.Row, error) {
	op := ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table, Where: where}
	res, err := l.raw.Transact(ctx, op)
	if err == nil && res[0].Error != "" {
		err = fmt.Errorf("%s: %s", res[0].Error, res[0].Details)
	}
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", table, err)
	}
	return res[0].Rows, nil
}

// portHolders returns the switches that hold a port that matches where.
func (l *nlbLab) portHolders(ctx context.Context, where []ovsdb.Condition) ([]string, error) {
	ports, err := l.selectWhere(ctx, "Logical_Switch_Port", where)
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

// ownerOf is the condition that a row carries the given external IDs.
func ownerOf(ids map[string]string) ovsdb.Condition {
	m := map[any]any{}
	for k, v := range ids {
		m[k] = v
	}
	return ovsdb.Condition{Column: "external_ids", Function: ovsdb.ConditionIncludes, Value: ovsdb.OvsMap{GoMap: m}}
}

// present is an operation that aborts the transaction unless exactly one row
// matches where, with value in column.
func present(table, column string, value any, where []ovsdb.Condition) ovsdb.Operation {
	zero := 0
	return ovsdb.Operation{Op: ovsdb.OperationWait, Table: table, Where: where, Columns: []string{column}, Until: "==",
		Rows: []ovsdb.Row{{column: value}}, Timeout: &zero}
}

// removeEndpoint detaches the run's endpoint port from the run's switch that
// holds it and deletes the port in one transaction. The transaction requires
// the identity and owner of the port and its switch as they were read.
func (l *nlbLab) removeEndpoint(ctx context.Context, ep ownedPort, owner map[string]string) error {
	name := ep.name
	ports, err := l.selectWhere(ctx, "Logical_Switch_Port", ep.where(owner))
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
	if l.afterRead != nil {
		l.afterRead()
	}
	port := append([]ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}}, ep.where(owner)...)
	parent := []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: parents[0]["_uuid"]},
		{Column: "name", Function: ovsdb.ConditionEqual, Value: ep.parent},
		{Column: "ports", Function: ovsdb.ConditionIncludes, Value: held}, ownerOf(owner)}
	ops := []ovsdb.Operation{present("Logical_Switch_Port", "name", name, port), present("Logical_Switch", "name", ep.parent, parent),
		{Op: ovsdb.OperationMutate, Table: "Logical_Switch", Where: parent,
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: held}}},
		{Op: ovsdb.OperationDelete, Table: "Logical_Switch_Port", Where: port}}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	if err != nil {
		return fmt.Errorf("endpoint %s on %s: %w", name, ep.parent, err)
	}
	if res[2].Count != 1 || res[3].Count != 1 {
		return fmt.Errorf("endpoint %s: the transaction detached %d and deleted %d rows", name, res[2].Count, res[3].Count)
	}
	for _, chk := range []struct{ table, column string }{{"Logical_Switch_Port", "_uuid"}, {"Logical_Switch", "ports"}, {"Port_Group", "ports"}} {
		var value any = held
		fn := ovsdb.ConditionIncludes
		if chk.column == "_uuid" {
			value, fn = id, ovsdb.ConditionEqual
		}
		left, err := l.selectRows(ctx, chk.table, chk.column, fn, value)
		if err != nil {
			return err
		}
		if len(left) != 0 {
			return fmt.Errorf("endpoint %s: %d %s rows still hold it", name, len(left), chk.table)
		}
	}
	l.h.t.Logf("teardown: deleted endpoint %s from %s", name, ep.parent)
	return nil
}

// ownedRoot is one root row that the run owns: its name and the external
// IDs that the run or the guarded writer stamped on it at insertion.
type ownedRoot struct {
	table, name string
	ids         map[string]string
}

func (r ownedRoot) where() []ovsdb.Condition {
	return []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: r.name}, ownerOf(r.ids)}
}

func (r ownedRoot) String() string { return r.table + " " + r.name }

// owner is the run's stamp on each row that the fixture inserts.
func (f packetFixture) owner() map[string]string { return map[string]string{"owner": f.Control} }

// writer is the guarded writer's stamp on each row that it writes for the run.
func (f packetFixture) writer() map[string]string {
	return map[string]string{"spinifex:nlb_scope": f.Scope, "spinifex:nlb_allocation": f.Allocation}
}

func (f packetFixture) roots() []ownedRoot {
	var out []ownedRoot
	add := func(table, name string, ids map[string]string) {
		if name != "" {
			out = append(out, ownedRoot{table, name, ids})
		}
	}
	own, writer := f.owner(), f.writer()
	add("Logical_Router", f.Scope, writer)
	add("Logical_Router", f.Tenant, own)
	add("Logical_Router", f.Control, own)
	if f.Scope != "" {
		add("Logical_Switch", topology.NLBTransitSwitch(f.Scope), writer)
		add("Logical_Switch", topology.SubnetSwitch(f.MappedSubnet), own)
		add("Load_Balancer", f.Scope, map[string]string{"spinifex:nlb_scope": f.Scope, "spinifex:nlb_digest": f.Digest})
	}
	if f.BackendSubnet != "" && f.BackendSubnet != f.MappedSubnet {
		add("Logical_Switch", topology.SubnetSwitch(f.BackendSubnet), own)
	}
	add("Logical_Switch", f.RoutedSwitch, own)
	add("Logical_Switch", f.ExternalSW, own)
	if f.TargetGroup != "" {
		add("Port_Group", topology.SecurityGroupPortGroup(f.TargetGroup), own)
	}
	add("Load_Balancer", f.Control, own)
	if s := f.Second; s != nil {
		add("Logical_Router", s.Router, own)
		add("Logical_Switch", s.Transit, own)
		add("Load_Balancer", s.LB, own)
	}
	return out
}

// owned lists the endpoint ports and root rows of f that the server still holds.
func (l *nlbLab) owned(ctx context.Context, f packetFixture) ([]string, error) {
	var left []string
	for _, ep := range f.endpoints() {
		rows, err := l.selectWhere(ctx, "Logical_Switch_Port", ep.where(f.owner()))
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			left = append(left, "Logical_Switch_Port "+ep.name)
		}
	}
	for _, r := range f.roots() {
		rows, err := l.selectWhere(ctx, r.table, r.where())
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			left = append(left, r.String())
		}
	}
	return left, nil
}

// ownedPort is an endpoint port that the run inserted and the switch that
// the run inserted to hold it.
type ownedPort struct{ name, parent string }

func (p ownedPort) where(owner map[string]string) []ovsdb.Condition {
	return []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: p.name}, ownerOf(owner)}
}

func (f packetFixture) endpoints() []ownedPort {
	all := []ownedPort{{f.TargetPort, topology.SubnetSwitch(f.BackendSubnet)}, {f.MappedClient, topology.SubnetSwitch(f.MappedSubnet)},
		{f.RoutedClient, f.RoutedSwitch}, {f.WitnessPort, f.ExternalSW}}
	return slices.DeleteFunc(all, func(p ownedPort) bool { return p.name == "" })
}

// switchChildren are the strong child columns of a switch and their tables.
var switchChildren = []struct{ column, table string }{{"ports", "Logical_Switch_Port"}, {"acls", "ACL"}, {"qos_rules", "QoS"}}

// childStamp is the stamp that admits row as a child of a fixture switch: the
// run's owner when the row has an owner, or else the writer's stamp of the run
// for a row that is not a named endpoint. It is nil when neither admits it.
func (f packetFixture) childStamp(table string, row ovsdb.Row) map[string]string {
	ids, _ := row["external_ids"].(ovsdb.OvsMap)
	get := func(k string) string {
		v, _ := ids.GoMap[k].(string)
		return v
	}
	if _, ok := ids.GoMap["owner"]; ok {
		if f.Control != "" && get("owner") == f.Control {
			return f.owner()
		}
		return nil
	}
	if name, _ := row["name"].(string); table == "Logical_Switch_Port" &&
		slices.ContainsFunc(f.endpoints(), func(p ownedPort) bool { return p.name == name }) {
		return nil
	}
	if f.Scope != "" && f.Allocation != "" && get("spinifex:nlb_scope") == f.Scope && get("spinifex:nlb_allocation") == f.Allocation {
		return f.writer()
	}
	return nil
}

// switchGuard is the prepared deletion of one fixture switch: zero-timeout
// waits on the switch and on each child as read, and the delete of its UUID.
// A switch that the preparation cannot hold has a keep reason and no operations.
type switchGuard struct {
	waits []ovsdb.Operation
	del   *ovsdb.Operation
	keep  error
}

// prepareSwitch reads the one switch that r selects and each row of its
// strong child columns, and writes nothing. An absent switch has no operations.
func (l *nlbLab) prepareSwitch(ctx context.Context, r ownedRoot, f packetFixture) switchGuard {
	byID := func(id any) ovsdb.Condition {
		return ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}
	}
	rows, err := l.selectWhere(ctx, r.table, r.where())
	if err != nil {
		return switchGuard{keep: fmt.Errorf("keep %s: %w", r, err)}
	}
	if len(rows) == 0 {
		return switchGuard{}
	}
	if len(rows) != 1 {
		return switchGuard{keep: fmt.Errorf("keep %s: %d switches match", r, len(rows))}
	}
	sw := rows[0]
	if fg := rawSet(sw["forwarding_groups"]); len(fg) != 0 {
		return switchGuard{keep: fmt.Errorf("keep %s: it holds %d forwarding groups", r, len(fg))}
	}
	zero := 0
	held := ovsdb.Row{"_uuid": sw["_uuid"], "forwarding_groups": ovsdb.OvsSet{GoSet: []any{}}}
	var children []ovsdb.Operation
	for _, c := range switchChildren {
		set := rawSet(sw[c.column])
		held[c.column] = ovsdb.OvsSet{GoSet: set}
		for _, id := range set {
			got, err := l.selectWhere(ctx, c.table, []ovsdb.Condition{byID(id)})
			if err != nil {
				return switchGuard{keep: fmt.Errorf("keep %s: %w", r, err)}
			}
			if len(got) != 1 {
				return switchGuard{keep: fmt.Errorf("keep %s: %s %v is not readable", r, c.table, id)}
			}
			stamp := f.childStamp(c.table, got[0])
			if stamp == nil {
				return switchGuard{keep: fmt.Errorf("keep %s: %s %v is not the run's", r, c.table, id)}
			}
			cols, want := []string{"_uuid"}, ovsdb.Row{"_uuid": id}
			if c.table == "Logical_Switch_Port" {
				// The name decides which stamp admits a port, so it must not change.
				cols, want["name"] = append(cols, "name"), got[0]["name"]
			}
			if _, owned := stamp["owner"]; !owned {
				// A row that the writer's stamp admits must not gain an owner.
				cols, want["external_ids"] = append(cols, "external_ids"), got[0]["external_ids"]
			}
			children = append(children, ovsdb.Operation{Op: ovsdb.OperationWait, Table: c.table, Where: []ovsdb.Condition{byID(id), ownerOf(stamp)},
				Columns: cols, Until: "==", Rows: []ovsdb.Row{want}, Timeout: &zero})
		}
	}
	// The wait selects by name and stamp, so a second matching switch refuses it.
	root := ovsdb.Operation{Op: ovsdb.OperationWait, Table: r.table, Where: r.where(),
		Columns: []string{"_uuid", "ports", "acls", "qos_rules", "forwarding_groups"}, Until: "==", Rows: []ovsdb.Row{held}, Timeout: &zero}
	return switchGuard{waits: append([]ovsdb.Operation{root}, children...),
		del: &ovsdb.Operation{Op: ovsdb.OperationDelete, Table: r.table, Where: []ovsdb.Condition{byID(sw["_uuid"])}}}
}

// teardown removes each endpoint port, then each root the run owns. A switch is
// deleted by the UUID it read, and kept when it holds a row that is not the run's.
// It runs again from cleanup after a failure, and finds nothing.
func (l *nlbLab) teardown(ctx context.Context, f packetFixture) error {
	var errs []error
	keep := map[string]bool{}
	keepAll := false
	for _, ep := range f.endpoints() {
		err := l.removeEndpoint(ctx, ep, f.owner())
		if err == nil {
			continue
		}
		errs = append(errs, err)
		held, herr := l.portHolders(ctx, ep.where(f.owner()))
		if herr != nil {
			errs = append(errs, herr)
			keepAll = true
		}
		for _, sw := range held {
			keep[sw] = true
		}
	}
	var guards, ops []ovsdb.Operation
	var kept []string
	guarded := map[int]string{}
	for _, r := range f.roots() {
		if r.table != "Logical_Switch" {
			ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: r.table, Where: r.where()})
			continue
		}
		if keepAll || keep[r.name] {
			kept = append(kept, r.String())
			continue
		}
		g := l.prepareSwitch(ctx, r, f)
		if g.keep != nil {
			errs = append(errs, g.keep)
			kept = append(kept, r.String())
			continue
		}
		if g.del != nil {
			guards = append(guards, g.waits...)
			guarded[len(ops)] = r.String()
			ops = append(ops, *g.del)
		}
	}
	if len(ops) > 0 {
		if l.beforeRootDelete != nil {
			l.beforeRootDelete()
		}
		all := append(slices.Clip(guards), ops...)
		res, err := l.raw.Transact(ctx, all...)
		if err == nil {
			_, err = ovsdb.CheckOperationResults(res, all)
		}
		if err == nil && len(res) < len(all) {
			err = fmt.Errorf("%d results for %d operations", len(res), len(all))
		}
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("delete owned roots: %w", err))...)
		}
		deleted := 0
		for i, r := range res[len(guards):len(all)] {
			deleted += r.Count
			if name, ok := guarded[i]; ok && r.Count != 1 {
				errs = append(errs, fmt.Errorf("delete %s: %d rows", name, r.Count))
			}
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

// planSecond records the names of the second service ingress before any
// write, so the teardown removes its rows after a failure at any stage.
func (l *nlbLab) planSecond() {
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoError(l.h.t, err)
	l.second = hex.EncodeToString(b)
}

// seedSecond adds a service router that balances its own VIP to the same
// backend, with a transit, a tenant route and a leg on the backend switch.
// It adds no policy row, so the target's group has no rule for the leg.
func (l *nlbLab) seedSecond(f packetFixture) {
	t := l.h.t
	t.Helper()
	s := f.Second
	require.NotNil(t, s)
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, tenant, 1)
	target := l.rawRows("Logical_Switch", "name", l.target)
	require.Len(t, target, 1)
	owner := map[string]string{"owner": l.control}
	gw, tcp := l.topo.GatewayChassis, "tcp"
	ten, svc := netip.MustParsePrefix(secondTransitTenant), netip.MustParsePrefix(secondTransitService)

	ops := l.create(&nbdb.GatewayChassis{UUID: "gc_ten", Name: s.TenantPort + "-" + gw, ChassisName: gw, Priority: topology.NLBGatewayPriority,
		ExternalIDs: owner})
	ops = append(ops, l.create(&nbdb.GatewayChassis{UUID: "gc_svc", Name: s.ServicePort + "-" + gw, ChassisName: gw,
		Priority: topology.NLBGatewayPriority, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "ten_lrp", Name: s.TenantPort, MAC: "0a:00:00:00:5b:01", Networks: []string{ten.String()},
		GatewayChassis: []string{"gc_ten"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "svc_lrp", Name: s.ServicePort, MAC: "0a:00:00:00:5b:02", Networks: []string{svc.String()},
		GatewayChassis: []string{"gc_svc"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "leg_lrp", Name: s.Leg, MAC: "0a:00:00:00:5b:fb", Networks: []string{secondLeg},
		ExternalIDs: owner})...)
	for _, p := range []struct{ uuid, name, peer string }{{"ten_sw", s.TenantPort + "-sw", s.TenantPort}, {"svc_sw", s.ServicePort + "-sw", s.ServicePort},
		{"leg_sw", s.LegPort, s.Leg}} {
		ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: p.uuid, Name: p.name, Type: "router", Addresses: []string{"router"},
			Options: map[string]string{"router-port": p.peer}, ExternalIDs: owner})...)
	}
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "transit", Name: s.Transit, Ports: []string{"ten_sw", "svc_sw"}, ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBLoadBalancer{UUID: "lb", Name: s.LB, Vips: map[string]string{s.VIP + ":80": s.Backend},
		Protocol: &tcp, ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterStaticRoute{UUID: "ret", IPPrefix: "10.81.0.0/16", Nexthop: ten.Addr().String(), ExternalIDs: owner})...)
	ops = append(ops, l.create(&nbdb.LogicalRouterStaticRoute{UUID: "vip", IPPrefix: s.VIP + "/32", Nexthop: svc.Addr().String(), ExternalIDs: owner})...)
	ops = append(ops, l.create(&ovn.NLBRouter{UUID: "svc", Name: s.Router, Ports: []string{"svc_lrp", "leg_lrp"}, StaticRoutes: []string{"ret"},
		LoadBalancer: []string{"lb"}, ExternalIDs: owner})...)
	named := func(n string) ovsdb.OvsSet { return ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: n}}} }
	ops = append(ops,
		ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Router",
			Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: tenant[0]["_uuid"]}},
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: named("ten_lrp")},
				{Column: "static_routes", Mutator: ovsdb.MutateOperationInsert, Value: named("vip")}}},
		ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
			Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: target[0]["_uuid"]}},
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: named("leg_sw")}}})
	l.must(ops...)
}

// requireSecond asserts the second path of f next to the published first
// one, and returns the rows that the observer must find installed: the
// second translation on the gateway and the target's default deny.
func (l *nlbLab) requireSecond(c *reconcile.NLBCandidate, f packetFixture) []packetRow {
	t := l.h.t
	t.Helper()
	s := f.Second
	assert.Equal(t, l.proxyOptions(c, seedProxy+" "+c.VIP), l.mappedOptions(), "the second VIP is not in the proxy ARP value")
	routes := l.rawRows("Logical_Router_Static_Route", "ip_prefix", s.VIP+"/32")
	require.Len(t, routes, 1)
	assert.Equal(t, strings.Split(secondTransitService, "/")[0], routes[0]["nexthop"])
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, tenant, 1)
	assert.Contains(t, rawSet(tenant[0]["static_routes"]), routes[0]["_uuid"])
	assert.Len(t, rawSet(tenant[0]["static_routes"]), 4, "the seeded route, the default route, the first VIP route and the second VIP route")
	assert.Len(t, l.vipRouteRows(c), 1, "the first VIP keeps its one route")

	held, err := l.holders(l.h.t.Context(), s.LegPort)
	require.NoError(t, err)
	assert.Equal(t, []string{l.target}, held, "the second leg is on the backend switch")
	group := l.rawRows("Port_Group", "name", l.policy.pg)
	require.Len(t, group, 1)
	var allows int
	for _, id := range rawSet(group[0]["acls"]) {
		acl := l.rawRows("ACL", "_uuid", id)
		require.Len(t, acl, 1)
		assert.NotContains(t, acl[0]["match"], s.LegPort, "no rule of the target's group names the second leg")
		if acl[0]["action"] == "allow-related" {
			allows++
			assert.Contains(t, acl[0]["match"], `inport == "`+topology.NLBSwitchPort(topology.NLBServiceTargetPort(l.scope))+`"`,
				"the one service allow names the first leg")
		}
	}
	assert.Equal(t, 1, allows, "the target's group admits only the first service ingress")
	return []packetRow{
		{Table: "Load_Balancer", Datapath: s.Router, Priority: 120, Match: fmt.Sprintf("ip4.dst == %s && tcp && tcp.dst == 80", s.VIP),
			Action: "ct_lb_mark(backends=" + s.Backend + ")", Role: "gateway"},
		{Table: "ACL", Datapath: l.target, Direction: "to-lport", Priority: 900, Match: "outport == @" + l.policy.pg, Action: "drop", Role: "target"},
	}
}

// removeSecond detaches the second path of f from the tenant router and the
// backend switch and deletes its roots in one transaction. It changes nothing
// when the transit switch holds a row that is not the run's.
func (l *nlbLab) removeSecond(ctx context.Context, f packetFixture) error {
	s := f.Second
	own := ownerOf(f.owner())
	one := func(table, name string) (any, error) {
		rows, err := l.selectWhere(ctx, table, []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: name}, own})
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, fmt.Errorf("%s %s: %d rows", table, name, len(rows))
		}
		return rows[0]["_uuid"], nil
	}
	ten, err := one("Logical_Router_Port", s.TenantPort)
	if err != nil {
		return err
	}
	leg, err := one("Logical_Switch_Port", s.LegPort)
	if err != nil {
		return err
	}
	routes, err := l.selectWhere(ctx, "Logical_Router_Static_Route",
		[]ovsdb.Condition{{Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: s.VIP + "/32"}, own})
	if err != nil {
		return err
	}
	vip := make([]any, 0, len(routes))
	for _, r := range routes {
		vip = append(vip, r["_uuid"])
	}
	var transit switchGuard
	for _, r := range f.roots() {
		if r.table == "Logical_Switch" && r.name == s.Transit {
			transit = l.prepareSwitch(ctx, r, f)
		}
	}
	if transit.keep != nil {
		return fmt.Errorf("remove the second path: %w", transit.keep)
	}
	if l.afterRead != nil {
		l.afterRead()
	}
	byID := func(id any) ovsdb.Condition {
		return ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}
	}
	byName := func(name string) ovsdb.Condition {
		return ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name}
	}
	guards := []ovsdb.Operation{present("Logical_Router_Port", "name", s.TenantPort, []ovsdb.Condition{byID(ten), byName(s.TenantPort), own}),
		present("Logical_Switch_Port", "name", s.LegPort, []ovsdb.Condition{byID(leg), byName(s.LegPort), own})}
	for _, id := range vip {
		guards = append(guards, present("Logical_Router_Static_Route", "ip_prefix", s.VIP+"/32",
			[]ovsdb.Condition{byID(id), {Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: s.VIP + "/32"}, own}))
	}
	ops := []ovsdb.Operation{
		{Op: ovsdb.OperationMutate, Table: "Logical_Router", Where: []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: l.tenant}, own},
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: ovsdb.OvsSet{GoSet: []any{ten}}},
				{Column: "static_routes", Mutator: ovsdb.MutateOperationDelete, Value: ovsdb.OvsSet{GoSet: vip}}}},
		{Op: ovsdb.OperationMutate, Table: "Logical_Switch", Where: []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: l.target}, own},
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: ovsdb.OvsSet{GoSet: []any{leg}}}}},
	}
	for _, r := range f.roots() {
		if r.table != "Logical_Switch" && slices.Contains([]string{s.Router, s.LB}, r.name) {
			ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: r.table, Where: r.where()})
		}
	}
	del := -1
	if transit.del != nil {
		del = len(ops)
		ops = append(ops, *transit.del)
	}
	guards = append(guards, transit.waits...)
	ops = append(guards, ops...)
	if l.beforeRootDelete != nil {
		l.beforeRootDelete()
	}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	if err == nil && len(res) < len(ops) {
		err = fmt.Errorf("%d results for %d operations", len(res), len(ops))
	}
	if err != nil {
		return fmt.Errorf("remove the second path: %w", err)
	}
	if del >= 0 && res[len(guards)+del].Count != 1 {
		return fmt.Errorf("remove the second path: deleted %d transit switches", res[len(guards)+del].Count)
	}
	for _, chk := range []struct{ table, name string }{{"Logical_Router_Port", s.TenantPort}, {"Logical_Router_Port", s.Leg},
		{"Logical_Switch_Port", s.LegPort}, {"Logical_Router", s.Router}, {"Logical_Switch", s.Transit}, {"Load_Balancer", s.LB}} {
		left, err := l.selectRows(ctx, chk.table, "name", ovsdb.ConditionEqual, chk.name)
		if err != nil {
			return err
		}
		if len(left) != 0 {
			return fmt.Errorf("the second path keeps %s %s", chk.table, chk.name)
		}
	}
	return nil
}

// packetRun is one normal-API fixture of a packet case and its stage state.
type packetRun struct {
	t         *testing.T
	h         *ovnCreateHarness
	lab       *nlbLab
	snat      packetSNAT
	src       *fixtureNLBSource
	c         *reconcile.NLBCandidate
	pl        policyLab
	f         packetFixture
	enis      map[string]uint64
	installed labState
	published labState
	// gateway is the ordinary egress as read before the first NLB write.
	gateway packetGateway
	id      packetPolicyID
	rows    []packetRow
}

// newPacketRun is a fixture in its own harness, with its own stores and
// admission slot, and distinct mapped and backend subnets.
func newPacketRun(t *testing.T) *packetRun {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	return &packetRun{t: t, h: h, lab: newNLBLab(h), snat: packetSNATFromEnv(t)}
}

// seed creates the fixture through the normal API, registers its teardown
// and seeds its Northbound rows. The ENI snapshot is taken before the create.
func (r *packetRun) seed() {
	r.enis = r.h.state(ec2vpc.KVBucketENIs)
	p, src, _ := r.h.writeFixture()
	r.src, r.c = src, r.h.oneTarget(p, src)
	r.lab.cleanupPacket(r.c, r.snat)
	r.lab.seed(r.c)
	r.pl = r.lab.seedPolicy(r.c)
	r.f = r.lab.seedPacket(r.c, r.snat)
}

// install reads the ordinary egress, then closes the topology and installs
// the policy with one elected pass.
func (r *packetRun) install() {
	r.gateway = r.lab.gateway(r.f)
	r.installed = r.lab.installed(r.src, r.c, r.pl)
	r.id, r.rows = r.lab.policyRequest(r.c, r.installed)
}

// dryObserved is the fixture's own observation, the answer of a dry run.
func (r *packetRun) dryObserved() *packetPolicyID {
	o := r.lab.observe(r.c)
	return &packetPolicyID{Scope: o.Scope, AllocationToken: o.AllocationToken, OwnerRevision: o.OwnerRevision, Digest: o.Digest, Policy: o.Policy}
}

// publish runs one guarded elected publication with the observation and
// checks the VIP route, the responder and that no appliance was allocated.
func (r *packetRun) publish(observed *reconcile.NLBPolicyObservation) {
	t := r.t
	t.Helper()
	rx := r.lab.receiver()
	w, a := r.h.observedLoop(r.src, rx, r.lab.policyInput(r.c, r.pl), observed)
	a.trigger <- struct{}{}
	res := w.await(t, intentDeadline, "the publishing pass")
	require.NoError(t, res.err)
	a.stop()
	assert.Equal(t, 1, rx.applied(), "one transaction publishes the route and the responder")
	r.published = r.lab.state(rx.NLBWriter)
	rest := r.lab.requirePublished(r.published, r.c, seedProxy)
	r.lab.requireEffect(rest, r.c, res.grant, r.lab.policyBackend())
	assert.Equal(t, withoutStatus(r.installed).Graph, withoutStatus(rest).Graph, "the topology and policy rows are unchanged")
	assert.Equal(t, r.installed.Tenant, rest.Tenant, "the tenant router gains only the VIP route")
	assert.Equal(t, r.gateway, r.lab.gateway(r.f), "the gateway binding, default route and SNAT are as before the first NLB write")
	requireNoAppliance(r.h, r.enis)
}

// ordinaryRoutes reads each tenant route of the installed state.
func (r *packetRun) ordinaryRoutes() [][]ovsdb.Row {
	r.t.Helper()
	require.Len(r.t, r.installed.Tenant, 1)
	var out [][]ovsdb.Row
	for _, id := range r.installed.Tenant[0].StaticRoutes {
		out = append(out, r.lab.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: id}))
	}
	return out
}

// withdraw removes only the VIP route and responder, and keeps the unrelated
// proxy entry, the ordinary tenant route and the default route.
func (r *packetRun) withdraw() {
	t, l := r.t, r.lab
	t.Helper()
	ordinary := r.ordinaryRoutes()
	require.Len(t, ordinary, 2, "the ordinary tenant route and the default route")
	l.withdrawVIP(r.published, r.c)
	l.requireClosedVIP(r.c)
	assert.Empty(t, l.vipRouteRows(r.c), "the withdrawal leaves no route row to the VIP")
	assert.Equal(t, l.proxyOptions(r.c, seedProxy), l.mappedOptions(), "the unrelated proxy entry and the router port option stay")
	assert.Equal(t, ordinary, r.ordinaryRoutes(), "the ordinary tenant route and the default route stay")
	assert.Equal(t, r.gateway, l.gateway(r.f), "the withdrawal keeps the ordinary egress")
	withdrawn := l.state(l.connect())
	assert.Equal(t, r.published.Routers, withdrawn.Routers, "the withdrawal keeps the witness")
	withdrawn.Routers = r.installed.Routers
	assert.Equal(t, withoutStatus(r.installed), withoutStatus(withdrawn), "the withdrawal removes only the VIP route and responder")
}

// observeOne posts the observation request of r and returns the accepted observation.
func (r *packetRun) observeOne(ho *packetHandoff) *reconcile.NLBPolicyObservation {
	req := ho.post("observe", map[string]any{"observe": r.id, "rows": r.rows, "fixture": r.f})
	ack := ho.await("observe", req, packetAck{Stage: "observe", OK: true, Evidence: []string{"dry run: the fixture's Northbound rows, no installed flows"},
		Observed: r.dryObserved()})
	observed, err := observationFromAck(r.id, ack)
	require.NoError(r.t, err)
	return observed
}

// The packet qualification of one fixed fixture with distinct mapped and
// backend subnets: ordinary SNAT, closed policy, the observation of the
// installed policy, one guarded publication, the probes, the scoped
// withdrawal and the teardown, each compared with a complete baseline.
func TestOVNFixturePacket_PublishProbeAndWithdraw(t *testing.T) {
	r := newPacketRun(t)
	ho := newPacketHandoff(t)
	baseline := r.lab.content(t.Context())
	ho.post("baseline", baseline)

	r.seed()
	ho.compare("seeded", baseline, r.lab.content(t.Context()), r.f)
	ho.awaitOK("seeded", ho.post("seeded", r.f))

	r.install()
	ho.compare("installed", baseline, r.lab.content(t.Context()), r.f)
	r.publish(r.observeOne(ho))
	scoped := ho.compare("published", baseline, r.lab.content(t.Context()), r.f)
	require.NotEmpty(t, scoped)
	ho.awaitOK("published", ho.post("published", map[string]any{"fixture": r.f, "observe": r.id}))

	r.withdraw()
	ho.compare("withdrawn", baseline, r.lab.content(t.Context()), r.f)
	ho.awaitOK("withdrawn", ho.post("withdrawn", r.f))

	require.NoError(t, r.lab.teardown(t.Context(), r.f))
	scoped = ho.compare("final", baseline, r.lab.content(t.Context()), r.f)
	assert.Empty(t, scoped, "the teardown leaves no fixture row and restores every touched row")
	ho.post("done", map[string]any{"fixture": r.f, "scoped_changes": len(scoped)})
}

// A second, test-owned service ingress to the same backend is rejected at
// the target's group check. The fixture admits one load balancer per VPC,
// so the second path is seeded rows, removed before the withdrawal.
func TestOVNFixturePacket_SecondIngressRejectedAtTarget(t *testing.T) {
	r := newPacketRun(t)
	ho := newPacketHandoff(t)
	baseline := r.lab.content(t.Context())
	ho.post("baseline", baseline)

	r.lab.planSecond()
	r.seed()
	require.NotNil(t, r.f.Second, "the second path's names are recorded before the first write")
	ho.compare("seeded", baseline, r.lab.content(t.Context()), r.f)
	ho.awaitOK("seeded", ho.post("seeded", r.f))

	r.install()
	ho.compare("installed", baseline, r.lab.content(t.Context()), r.f)
	r.publish(r.observeOne(ho))
	ho.compare("published", baseline, r.lab.content(t.Context()), r.f)

	before := r.lab.content(t.Context())
	r.lab.seedSecond(r.f)
	second := r.lab.requireSecond(r.c, r.f)
	ho.compare("second", baseline, r.lab.content(t.Context()), r.f)
	ho.awaitOK("second", ho.post("second", map[string]any{"rows": second, "fixture": r.f}))
	ho.awaitOK("published", ho.post("published", map[string]any{"fixture": r.f, "observe": r.id}))

	require.NoError(t, r.lab.removeSecond(t.Context(), r.f))
	scoped, _ := diffContent(before, r.lab.content(t.Context()), r.f.markers())
	assert.Empty(t, scoped, "the removal of the second path restores every fixture row")
	ho.compare("second-removed", baseline, r.lab.content(t.Context()), r.f)

	r.withdraw()
	ho.compare("withdrawn", baseline, r.lab.content(t.Context()), r.f)
	ho.awaitOK("withdrawn", ho.post("withdrawn", r.f))

	require.NoError(t, r.lab.teardown(t.Context(), r.f))
	scoped = ho.compare("final", baseline, r.lab.content(t.Context()), r.f)
	assert.Empty(t, scoped, "the teardown leaves no fixture row and restores every touched row")
	ho.post("done", map[string]any{"fixture": r.f, "scoped_changes": len(scoped)})
}

// Two independent normal-API fixtures in VPCs with identical addresses, VIPs,
// MACs and transit networks are published at once. Each keeps its own rows,
// and neither fixture's rows reference the other's.
func TestOVNFixturePacket_OverlappingVPCsStayIsolated(t *testing.T) {
	a, b := newPacketRun(t), newPacketRun(t)
	ho := newPacketHandoff(t)
	baseline := a.lab.content(t.Context())
	ho.post("baseline", baseline)

	a.seed()
	b.seed()
	both := func() packetFixture {
		f := a.f
		f.Overlap = &b.f
		return f
	}
	ho.compare("seeded", baseline, a.lab.content(t.Context()), a.f, b.f)
	ho.awaitOK("seeded", ho.post("seeded", both()))

	a.install()
	b.install()
	ho.compare("installed", baseline, a.lab.content(t.Context()), a.f, b.f)
	req := ho.post("observe", map[string]any{"observe": a.id, "rows": a.rows, "fixture": both(),
		"overlap": map[string]any{"observe": b.id, "rows": b.rows}})
	ack := ho.await("observe", req, packetAck{Stage: "observe", OK: true, Evidence: []string{"dry run: the fixtures' Northbound rows, no installed flows"},
		Observed: a.dryObserved(), Overlap: b.dryObserved()})
	observedA, err := observationFromAck(a.id, ack)
	require.NoError(t, err)
	observedB, err := observationFromAck(b.id, packetAck{Stage: ack.Stage, OK: ack.OK, Evidence: ack.Evidence, Observed: ack.Overlap})
	require.NoError(t, err)
	a.publish(observedA)
	b.publish(observedB)

	requireOverlapIsolated(t, baseline, a.lab.content(t.Context()), a, b)
	ho.compare("published", baseline, a.lab.content(t.Context()), a.f, b.f)
	ho.awaitOK("published", ho.post("published", map[string]any{"fixture": both(), "observe": a.id, "overlap_observe": b.id}))

	a.withdraw()
	b.withdraw()
	ho.compare("withdrawn", baseline, a.lab.content(t.Context()), a.f, b.f)
	ho.awaitOK("withdrawn", ho.post("withdrawn", both()))

	require.NoError(t, a.lab.teardown(t.Context(), a.f))
	require.NoError(t, b.lab.teardown(t.Context(), b.f))
	scoped := ho.compare("final", baseline, a.lab.content(t.Context()), a.f, b.f)
	assert.Empty(t, scoped, "the teardown leaves no row of either fixture")
	ho.post("done", map[string]any{"fixture": both(), "scoped_changes": len(scoped)})
}

// requireOverlapIsolated asserts that the two published fixtures use the same
// addresses in different datapaths, and that the rows each one changed are
// disjoint, so no row of one references a row of the other.
func requireOverlapIsolated(t *testing.T, baseline, now nbContent, a, b *packetRun) {
	t.Helper()
	assert.Equal(t, a.c.VIP, b.c.VIP, "the same VIP")
	assert.Equal(t, a.lab.policyBackend(), b.lab.policyBackend(), "the same backend tuple")
	assert.Equal(t, a.published.LBs[0].Vips, b.published.LBs[0].Vips, "the same translation")
	assert.NotEqual(t, a.f.VPC, b.f.VPC)
	for _, pair := range [][2]string{{a.f.Scope, b.f.Scope}, {a.f.Tenant, b.f.Tenant}, {a.lab.target, b.lab.target},
		{a.lab.mapped, b.lab.mapped}, {a.f.TargetPort, b.f.TargetPort}, {a.f.MappedClient, b.f.MappedClient}, {a.f.RoutedClient, b.f.RoutedClient}} {
		assert.NotEqual(t, pair[0], pair[1], "each fixture has its own datapaths and ports")
	}
	scopedA, _ := diffContent(baseline, now, a.f.markers())
	scopedB, _ := diffContent(baseline, now, b.f.markers())
	require.NotEmpty(t, scopedA)
	require.NotEmpty(t, scopedB)
	ids := map[string]bool{}
	for _, ch := range scopedA {
		ids[ch.UUID] = true
	}
	for _, ch := range scopedB {
		assert.False(t, ids[ch.UUID], "%s %s belongs to both fixtures", ch.Table, ch.UUID)
	}
}

// A run that stops after any seed stage leaves the server as it found it.
// The cleanup uses only the names recorded before each transaction, never a
// stage's return value, as after a lost reply.
func TestOVNFixturePacket_CleanupAfterPartialSeed(t *testing.T) {
	for _, stage := range []string{"seed", "policy", "packet", "second"} {
		t.Run(stage, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.backendSubnet = h.subnet2ID
			lab := newNLBLab(h)
			snat := packetSNATFromEnv(t)
			baseline := lab.content(t.Context())
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			if stage == "second" {
				lab.planSecond()
			}
			lab.seed(c)
			if stage != "seed" {
				lab.seedPolicy(c)
			}
			if stage == "packet" || stage == "second" {
				lab.seedPacket(c, snat)
			}
			if stage == "second" {
				lab.seedSecond(lab.packetFixture(c, snat))
			}
			f := lab.packetFixture(c, snat)
			require.NotEmpty(t, lab.content(t.Context()).changes(baseline), "the stage writes rows")
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
			require.NoError(t, lab.teardown(t.Context(), f), "a second cleanup finds nothing")
		})
	}
}

// foreignRoot is a root row that another owner holds under a name that a
// packet run records.
type foreignRoot struct {
	table string
	id    any
}

// seedForeign adds rows of another owner with the names that seedOps recorded
// for c: a service router, transit switch and load balancer with the run's
// scope and another allocation or digest, and a tenant router and subnet
// switches with another owner. With port, the mapped switch also holds a port
// with the mapped client's name. The cleanup of the case removes them by UUID.
func (l *nlbLab) seedForeign(c *reconcile.NLBCandidate, port bool) []foreignRoot {
	t := l.h.t
	t.Helper()
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoError(t, err)
	other := "nlbfx-foreign-" + hex.EncodeToString(b)
	owner := map[string]string{"owner": other}
	stamp := map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_allocation": other}
	tcp := "tcp"
	ops := l.create(&ovn.NLBRouter{UUID: "svc", Name: l.scope, ExternalIDs: stamp})
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "transit", Name: topology.NLBTransitSwitch(l.scope), ExternalIDs: stamp})...)
	ops = append(ops, l.create(&ovn.NLBLoadBalancer{UUID: "lb", Name: l.scope, Protocol: &tcp,
		ExternalIDs: map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_digest": other}})...)
	ops = append(ops, l.create(&ovn.NLBRouter{UUID: "ten", Name: l.tenant, ExternalIDs: owner})...)
	mapped := &ovn.NLBSwitch{UUID: "mapped", Name: topology.SubnetSwitch(c.SubnetID), ExternalIDs: owner}
	if port {
		ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "client", Name: "nlbfx-port-" + c.SubnetID, ExternalIDs: owner})...)
		mapped.Ports = []string{"client"}
	}
	ops = append(ops, l.create(mapped)...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "target", Name: l.target, ExternalIDs: owner})...)
	res := l.must(ops...)
	var out []foreignRoot
	for i, op := range ops {
		if op.Table != "Logical_Switch_Port" {
			out = append(out, foreignRoot{op.Table, res[i].UUID})
		}
	}
	t.Cleanup(func() {
		var del []ovsdb.Operation
		for _, r := range out {
			del = append(del, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: r.table,
				Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: r.id}}})
		}
		res, err := l.raw.Transact(context.Background(), del...)
		if err == nil {
			_, err = ovsdb.CheckOperationResults(res, del)
		}
		if err != nil {
			t.Errorf("remove the foreign rows: %v", err)
		}
	})
	return out
}

// Rows of another owner under the names that a run records stay: after a
// seed transaction that fails, and after a seed that commits and loses its
// reply. The cleanup removes only the rows that the run wrote.
func TestOVNFixturePacket_CleanupKeepsForeignRows(t *testing.T) {
	for _, commit := range []bool{false, true} {
		name := "failed_seed"
		if commit {
			name = "lost_reply"
		}
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.backendSubnet = h.subnet2ID
			lab := newNLBLab(h)
			snat := packetSNATFromEnv(t)
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			ops := lab.seedOps(c)
			foreign := lab.seedForeign(c, !commit)
			before := lab.content(t.Context())
			if commit {
				lab.must(ops...)
			} else {
				ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationAbort})
				res, err := lab.raw.Transact(t.Context(), ops...)
				if err == nil {
					_, err = ovsdb.CheckOperationResults(res, ops)
				}
				require.Error(t, err, "the seed transaction fails")
				assert.Empty(t, lab.content(t.Context()).changes(before), "the failed seed writes nothing")
			}
			f := lab.packetFixture(c, snat)
			require.NotEmpty(t, f.endpoints())
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(before), "the cleanup removes only the rows of the run")
			for _, r := range foreign {
				assert.Len(t, lab.rawRows(r.table, "_uuid", r.id), 1, "the foreign %s stays", r.table)
			}
		})
	}
}

// A switch that changes between the cleanup's read and its transaction keeps
// the endpoint port: a new switch of another owner that takes the port, or
// the same switch taken by another owner. The transaction requires the
// switch and port identity and owner that it read.
func TestOVNFixturePacket_EndpointCleanupKeepsAChangedParent(t *testing.T) {
	for _, change := range []string{"replaced", "reowned"} {
		t.Run(change, func(t *testing.T) {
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
			witness := lab.rawRows("Logical_Switch_Port", "name", f.WitnessPort)
			ext := lab.rawRows("Logical_Switch", "name", f.ExternalSW)
			require.Len(t, witness, 1)
			require.Len(t, ext, 1)
			held := ovsdb.OvsSet{GoSet: []any{witness[0]["_uuid"]}}
			byID := func(id any) []ovsdb.Condition {
				return []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}}
			}
			ids := func(owner string) ovsdb.OvsMap { return ovsdb.OvsMap{GoMap: map[any]any{"owner": owner}} }
			holder := ext[0]["_uuid"]
			lab.afterRead = func() {
				lab.afterRead = nil
				if change == "reowned" {
					lab.must(ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: "Logical_Switch", Where: byID(holder),
						Row: ovsdb.Row{"external_ids": ids("nlbfx-foreign")}})
					return
				}
				res := lab.must(ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch", Where: byID(holder),
					Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: held}}},
					ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Logical_Switch",
						Row: ovsdb.Row{"name": f.ExternalSW, "ports": held, "external_ids": ids("nlbfx-foreign")}})
				holder = res[1].UUID
			}

			err := lab.removeEndpoint(t.Context(), ownedPort{f.WitnessPort, f.ExternalSW}, f.owner())
			require.ErrorContains(t, err, "endpoint "+f.WitnessPort+" on "+f.ExternalSW)
			sw := lab.rawRows("Logical_Switch", "_uuid", holder)
			require.Len(t, sw, 1)
			assert.Contains(t, rawSet(sw[0]["ports"]), witness[0]["_uuid"], "the changed switch keeps the port")
			assert.Len(t, lab.rawRows("Logical_Switch_Port", "_uuid", witness[0]["_uuid"]), 1, "the port stays")

			if change == "reowned" {
				lab.must(ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: "Logical_Switch", Where: byID(holder),
					Row: ovsdb.Row{"external_ids": ids(f.Control)}})
			} else {
				lab.must(ovsdb.Operation{Op: ovsdb.OperationDelete, Table: "Logical_Switch", Where: byID(holder)})
			}
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// setIDs replaces the external IDs of one row outside the fixture.
func (l *nlbLab) setIDs(table string, id any, ids map[any]any) {
	l.must(ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: table,
		Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}},
		Row:   ovsdb.Row{"external_ids": ovsdb.OvsMap{GoMap: ids}}})
}

// withIDs is ids with key set to value.
func withIDs(ids map[any]any, key, value string) map[any]any {
	out := map[any]any{key: value}
	for k, v := range ids {
		if k != key {
			out[k] = v
		}
	}
	return out
}

// The explicit withdrawal refuses a mapped port of another owner, and refuses
// when the proxy value or the VIP route changes between its read and its
// transaction. A refused withdrawal changes nothing, and the next withdrawal
// removes only the VIP route and responder.
func TestOVNFixturePacket_WithdrawRefusesAChangedRow(t *testing.T) {
	for _, change := range []string{"foreign_port", "stale_proxy", "reowned_route"} {
		t.Run(change, func(t *testing.T) {
			r := newPacketRun(t)
			baseline := r.lab.content(t.Context())
			r.seed()
			r.install()
			observed, err := observationFromAck(r.id, packetAck{Stage: "observe", OK: true, Evidence: []string{"dry run"}, Observed: r.dryObserved()})
			require.NoError(t, err)
			r.publish(observed)
			l, c := r.lab, r.c
			port := l.rawRows("Logical_Switch_Port", "name", l.mapped)
			require.Len(t, port, 1)
			route := l.vipRouteRows(c)
			require.Len(t, route, 1)
			portIDs := port[0]["external_ids"].(ovsdb.OvsMap).GoMap
			routeIDs := route[0]["external_ids"].(ovsdb.OvsMap).GoMap
			published, stale := seedProxy+" "+c.VIP, seedProxy+" "+c.VIP+" 10.81.1.78"
			before := l.content(t.Context())
			var undo func()
			switch change {
			case "foreign_port":
				l.setIDs("Logical_Switch_Port", port[0]["_uuid"], withIDs(portIDs, "owner", "nlbfx-foreign"))
				undo = func() { l.setIDs("Logical_Switch_Port", port[0]["_uuid"], portIDs) }
			case "stale_proxy":
				l.afterRead = func() {
					l.afterRead = nil
					l.setProxy(published, stale)
				}
				undo = func() { l.setProxy(stale, published) }
			case "reowned_route":
				l.afterRead = func() {
					l.afterRead = nil
					l.setIDs("Logical_Router_Static_Route", route[0]["_uuid"], withIDs(routeIDs, "spinifex:nlb_allocation", "nlbfx-foreign"))
				}
				undo = func() { l.setIDs("Logical_Router_Static_Route", route[0]["_uuid"], routeIDs) }
			}

			err = l.tryWithdrawVIP(t.Context(), r.published, c)
			require.ErrorContains(t, err, "withdraw "+c.VIP)
			assert.Len(t, l.vipRouteRows(c), 1, "the VIP route stays")
			undo()
			assert.Empty(t, l.content(t.Context()).changes(before), "the refused withdrawal changes nothing")
			assert.Equal(t, l.proxyOptions(c, published), l.mappedOptions(), "the VIP and the unrelated proxy entry stay")

			r.withdraw()
			require.NoError(t, l.teardown(t.Context(), r.f))
			assert.Empty(t, l.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// The removal of the second ingress refuses a leg port that another owner
// takes between its read and its transaction, and changes nothing.
func TestOVNFixturePacket_RemoveSecondRefusesAReownedLeg(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	snat := packetSNATFromEnv(t)
	baseline := lab.content(t.Context())
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.cleanupPacket(c, snat)
	lab.planSecond()
	lab.seed(c)
	lab.seedPolicy(c)
	lab.seedPacket(c, snat)
	f := lab.packetFixture(c, snat)
	lab.seedSecond(f)
	leg := lab.rawRows("Logical_Switch_Port", "name", f.Second.LegPort)
	require.Len(t, leg, 1)
	ids := leg[0]["external_ids"].(ovsdb.OvsMap).GoMap
	before := lab.content(t.Context())
	lab.afterRead = func() {
		lab.afterRead = nil
		lab.setIDs("Logical_Switch_Port", leg[0]["_uuid"], withIDs(ids, "owner", "nlbfx-foreign"))
	}

	require.ErrorContains(t, lab.removeSecond(t.Context(), f), "remove the second path")
	held, err := lab.holders(t.Context(), f.Second.LegPort)
	require.NoError(t, err)
	assert.Equal(t, []string{lab.target}, held, "the backend switch keeps the leg")
	lab.setIDs("Logical_Switch_Port", leg[0]["_uuid"], ids)
	assert.Empty(t, lab.content(t.Context()).changes(before), "the refused removal changes nothing")

	require.NoError(t, lab.removeSecond(t.Context(), f))
	require.NoError(t, lab.teardown(t.Context(), f))
	assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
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

// newCleanupCase seeds a packet fixture on a private server with the second
// ingress when second is set, and returns the server's prior content. It skips
// in a live run.
func newCleanupCase(t *testing.T, second bool) (*nlbLab, packetFixture, nbContent) {
	if os.Getenv(nlbHandoffEnv) != "" || os.Getenv(nlbGatewayEnv) != "" {
		t.Skip("a fault-injection case needs a private Northbound server, not a live run")
	}
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	snat := packetSNATFromEnv(t)
	baseline := lab.content(t.Context())
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.cleanupPacket(c, snat)
	if second {
		lab.planSecond()
	}
	lab.seed(c)
	lab.seedPolicy(c)
	lab.seedPacket(c, snat)
	f := lab.packetFixture(c, snat)
	if second {
		lab.seedSecond(f)
	}
	return lab, f, baseline
}

// oneRow is the single row of table with the given name.
func (l *nlbLab) oneRow(table, name string) ovsdb.Row {
	l.h.t.Helper()
	rows := l.rawRows(table, "name", name)
	require.Len(l.h.t, rows, 1, "%s %s", table, name)
	return rows[0]
}

// attachForeign inserts a port of another owner on the switch sw and returns
// the port's UUID.
func (l *nlbLab) attachForeign(sw any) any {
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoError(l.h.t, err)
	name := "nlbfx-foreign-" + hex.EncodeToString(b)
	res := l.must(ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Logical_Switch_Port", UUIDName: "foreign",
		Row: ovsdb.Row{"name": name, "external_ids": ovsdb.OvsMap{GoMap: map[any]any{"owner": name}}}},
		ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
			Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: sw}},
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationInsert,
				Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "foreign"}}}}}})
	l.h.t.Logf("attached foreign port %s %v", name, res[0].UUID)
	return res[0].UUID
}

// dropPort detaches the port id from every switch and deletes it, when the
// server still holds it.
func (l *nlbLab) dropPort(id any) {
	held := ovsdb.OvsSet{GoSet: []any{id}}
	l.must(ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
		Where:     []ovsdb.Condition{{Column: "ports", Function: ovsdb.ConditionIncludes, Value: held}},
		Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: held}}},
		ovsdb.Operation{Op: ovsdb.OperationDelete, Table: "Logical_Switch_Port",
			Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}}})
}

// assertHolds asserts that the switch sw stays with exactly ports, and that
// each of those ports stays.
func (l *nlbLab) assertHolds(sw any, ports []any) {
	t := l.h.t
	t.Helper()
	rows := l.rawRows("Logical_Switch", "_uuid", sw)
	if assert.Len(t, rows, 1, "the switch %v stays", sw) {
		assert.ElementsMatch(t, ports, rawSet(rows[0]["ports"]), "the switch keeps exactly its ports")
	}
	for _, p := range ports {
		assert.Len(t, l.rawRows("Logical_Switch_Port", "_uuid", p), 1, "the port %v stays", p)
	}
}

// An endpoint port that another owner takes, or that carries only the
// writer's stamp of the run, stays on its switch. The cleanup keeps that
// switch, removes every other root, and reports it.
func TestOVNFixturePacket_CleanupKeepsAReownedEndpoint(t *testing.T) {
	for _, change := range []string{"foreign_owner", "writer_stamp_only"} {
		t.Run(change, func(t *testing.T) {
			lab, f, baseline := newCleanupCase(t, false)
			client := lab.oneRow("Logical_Switch_Port", f.RoutedClient)
			sw := lab.oneRow("Logical_Switch", f.RoutedSwitch)
			ports := rawSet(sw["ports"])
			require.Contains(t, ports, client["_uuid"])
			ids := client["external_ids"].(ovsdb.OvsMap).GoMap
			if change == "foreign_owner" {
				lab.setIDs("Logical_Switch_Port", client["_uuid"], withIDs(ids, "owner", "nlbfx-foreign"))
			} else {
				require.NotEmpty(t, f.Scope)
				require.NotEmpty(t, f.Allocation)
				lab.setIDs("Logical_Switch_Port", client["_uuid"], f.writerIDs())
			}
			t.Logf("%s endpoint %s %v on %s %v", change, f.RoutedClient, client["_uuid"], f.RoutedSwitch, sw["_uuid"])

			assert.Error(t, lab.teardown(t.Context(), f), "the cleanup reports the switch that it keeps")
			lab.assertHolds(sw["_uuid"], ports)
			left, err := lab.owned(t.Context(), f)
			require.NoError(t, err)
			assert.Equal(t, []string{"Logical_Switch " + f.RoutedSwitch}, left, "only the switch that holds the port stays")

			if len(lab.rawRows("Logical_Switch_Port", "_uuid", client["_uuid"])) == 1 {
				lab.setIDs("Logical_Switch_Port", client["_uuid"], ids)
			}
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// writerIDs is the writer's stamp of the run as a raw external IDs value.
func (f packetFixture) writerIDs() map[any]any {
	out := map[any]any{}
	for k, v := range f.writer() {
		out[k] = v
	}
	return out
}

// A port of another owner on a fixture switch stays, with the fixture port
// that the switch still holds. The cleanup keeps that switch, removes every
// other root, and reports it.
func TestOVNFixturePacket_CleanupKeepsAForeignPort(t *testing.T) {
	lab, f, baseline := newCleanupCase(t, false)
	sw := lab.oneRow("Logical_Switch", f.ExternalSW)
	rp := lab.oneRow("Logical_Switch_Port", f.SNATPort+"-sw")
	foreign := lab.attachForeign(sw["_uuid"])
	t.Logf("foreign port %v on %s %v", foreign, f.ExternalSW, sw["_uuid"])

	assert.Error(t, lab.teardown(t.Context(), f), "the cleanup reports the switch that it keeps")
	lab.assertHolds(sw["_uuid"], []any{rp["_uuid"], foreign})
	left, err := lab.owned(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, []string{"Logical_Switch " + f.ExternalSW}, left, "only the switch that holds the port stays")

	lab.dropPort(foreign)
	require.NoError(t, lab.teardown(t.Context(), f))
	assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
}

// A switch port that another owner takes, or a port of another owner that a
// fixture switch gains, after the cleanup's reads and before its root
// transaction makes that transaction refuse and change nothing.
func TestOVNFixturePacket_CleanupRefusesALateSwitchChange(t *testing.T) {
	for _, change := range []string{"reowned_port", "foreign_port"} {
		t.Run(change, func(t *testing.T) {
			lab, f, baseline := newCleanupCase(t, false)
			sw := lab.oneRow("Logical_Switch", f.RoutedSwitch)
			rp := lab.oneRow("Logical_Switch_Port", f.RoutedRouter+"-sw")
			ids := rp["external_ids"].(ovsdb.OvsMap).GoMap
			want := []any{rp["_uuid"]}
			var foreign any
			var after nbContent
			lab.beforeRootDelete = func() {
				lab.beforeRootDelete = nil
				if change == "reowned_port" {
					lab.setIDs("Logical_Switch_Port", rp["_uuid"], withIDs(ids, "owner", "nlbfx-foreign"))
				} else {
					foreign = lab.attachForeign(sw["_uuid"])
					want = append(want, foreign)
				}
				after = lab.content(t.Context())
			}
			t.Logf("late %s on %s %v, router port %v", change, f.RoutedSwitch, sw["_uuid"], rp["_uuid"])

			assert.ErrorContains(t, lab.teardown(t.Context(), f), "delete owned roots", "the root transaction refuses")
			require.NotNil(t, after, "the root hook ran")
			assert.Empty(t, lab.content(t.Context()).changes(after), "the refused transaction changes nothing after the late edit")
			lab.assertHolds(sw["_uuid"], want)

			if foreign != nil {
				lab.dropPort(foreign)
			} else if len(lab.rawRows("Logical_Switch_Port", "_uuid", rp["_uuid"])) == 1 {
				lab.setIDs("Logical_Switch_Port", rp["_uuid"], ids)
			}
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// The removal of the second ingress keeps its transit switch when the switch
// holds a port of another owner before the removal, or when a transit port
// changes owner or a foreign port arrives after its reads. A refused removal
// changes nothing.
func TestOVNFixturePacket_RemoveSecondKeepsAChangedTransit(t *testing.T) {
	for _, change := range []string{"foreign_port", "late_reowned_port", "late_foreign_port"} {
		t.Run(change, func(t *testing.T) {
			lab, f, baseline := newCleanupCase(t, true)
			s := f.Second
			sw := lab.oneRow("Logical_Switch", s.Transit)
			ten := lab.oneRow("Logical_Switch_Port", s.TenantPort+"-sw")
			ids := ten["external_ids"].(ovsdb.OvsMap).GoMap
			want := rawSet(sw["ports"])
			var foreign any
			if change == "foreign_port" {
				foreign = lab.attachForeign(sw["_uuid"])
				want = append(want, foreign)
			}
			ref := lab.content(t.Context())
			ran := change == "foreign_port"
			if !ran {
				lab.beforeRootDelete = func() {
					lab.beforeRootDelete = nil
					ran = true
					if change == "late_reowned_port" {
						lab.setIDs("Logical_Switch_Port", ten["_uuid"], withIDs(ids, "owner", "nlbfx-foreign"))
					} else {
						foreign = lab.attachForeign(sw["_uuid"])
						want = append(want, foreign)
					}
					ref = lab.content(t.Context())
				}
			}
			t.Logf("%s on %s %v, tenant port %v", change, s.Transit, sw["_uuid"], ten["_uuid"])

			err := lab.removeSecond(t.Context(), f)
			assert.Error(t, err, "the removal refuses")
			require.True(t, ran, "the change ran")
			assert.Empty(t, lab.content(t.Context()).changes(ref), "the refused removal changes nothing")
			lab.assertHolds(sw["_uuid"], want)

			if foreign != nil {
				lab.dropPort(foreign)
			} else if len(lab.rawRows("Logical_Switch_Port", "_uuid", ten["_uuid"])) == 1 {
				lab.setIDs("Logical_Switch_Port", ten["_uuid"], ids)
			}
			if len(lab.rawRows("Logical_Router", "name", s.Router)) == 1 {
				require.NoError(t, lab.removeSecond(t.Context(), f))
			}
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// A fixture switch that holds an ACL or a QoS rule of another owner, or any
// forwarding group, stays with it. The cleanup removes every other root and
// reports the switch.
func TestOVNFixturePacket_CleanupKeepsASwitchWithPolicyRows(t *testing.T) {
	for _, kind := range []string{"acl", "qos", "forwarding_group"} {
		t.Run(kind, func(t *testing.T) {
			lab, f, baseline := newCleanupCase(t, false)
			sw := lab.oneRow("Logical_Switch", f.ExternalSW)
			foreign := ovsdb.OvsMap{GoMap: map[any]any{"owner": "nlbfx-foreign"}}
			var insert ovsdb.Operation
			var column string
			switch kind {
			case "acl":
				column = "acls"
				insert = ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "ACL", Row: ovsdb.Row{"direction": "to-lport", "priority": 1,
					"match": "1", "action": "allow", "external_ids": foreign}}
			case "qos":
				column = "qos_rules"
				insert = ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "QoS", Row: ovsdb.Row{"direction": "to-lport", "priority": 1,
					"match": "1", "action": ovsdb.OvsMap{GoMap: map[any]any{"mark": 1}}, "external_ids": foreign}}
			default:
				// The run's own stamp: the fixture creates no forwarding group.
				column = "forwarding_groups"
				insert = ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Forwarding_Group", Row: ovsdb.Row{"name": "nlbfx-fg-" + f.Control,
					"vip": "10.9.9.1", "vmac": "0a:00:00:00:59:01", "child_port": ovsdb.OvsSet{GoSet: []any{"nlbfx-none"}},
					"external_ids": ovsdb.OvsMap{GoMap: map[any]any{"owner": f.Control}}}}
			}
			insert.UUIDName = "row"
			mutate := func(m ovsdb.Mutator, v any) ovsdb.Operation {
				return ovsdb.Operation{Op: ovsdb.OperationMutate, Table: "Logical_Switch",
					Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: sw["_uuid"]}},
					Mutations: []ovsdb.Mutation{{Column: column, Mutator: m, Value: ovsdb.OvsSet{GoSet: []any{v}}}}}
			}
			res := lab.must(insert, mutate(ovsdb.MutateOperationInsert, ovsdb.UUID{GoUUID: "row"}))
			id := res[0].UUID
			t.Logf("%s %v on %s %v", insert.Table, id, f.ExternalSW, sw["_uuid"])

			assert.ErrorContains(t, lab.teardown(t.Context(), f), "keep Logical_Switch "+f.ExternalSW)
			rows := lab.rawRows("Logical_Switch", "_uuid", sw["_uuid"])
			if assert.Len(t, rows, 1, "the switch stays") {
				assert.Equal(t, []any{id}, rawSet(rows[0][column]), "the switch keeps the row")
			}
			left, err := lab.owned(t.Context(), f)
			require.NoError(t, err)
			assert.Equal(t, []string{"Logical_Switch " + f.ExternalSW}, left, "only the switch that holds the row stays")

			lab.must(mutate(ovsdb.MutateOperationDelete, id))
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// A writer-stamped switch port that takes a free endpoint name after the
// cleanup's reads makes the root transaction refuse and change nothing,
// because a named endpoint needs the run's owner.
func TestOVNFixturePacket_CleanupRefusesALateEndpointRename(t *testing.T) {
	lab, f, baseline := newCleanupCase(t, false)
	require.NotEmpty(t, f.Scope)
	require.NotEmpty(t, f.Allocation)
	sw := lab.oneRow("Logical_Switch", f.RoutedSwitch)
	rp := lab.oneRow("Logical_Switch_Port", f.RoutedRouter+"-sw")
	ids := rp["external_ids"].(ovsdb.OvsMap).GoMap
	lab.setIDs("Logical_Switch_Port", rp["_uuid"], f.writerIDs())
	rename := func(name string) {
		lab.must(ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: "Logical_Switch_Port",
			Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: rp["_uuid"]}},
			Row:   ovsdb.Row{"name": name}})
	}
	var after nbContent
	lab.beforeRootDelete = func() {
		lab.beforeRootDelete = nil
		rename(f.RoutedClient)
		after = lab.content(t.Context())
	}
	t.Logf("writer-stamped port %v on %s %v takes %s", rp["_uuid"], f.RoutedSwitch, sw["_uuid"], f.RoutedClient)

	assert.ErrorContains(t, lab.teardown(t.Context(), f), "delete owned roots", "the root transaction refuses")
	require.NotNil(t, after, "the root hook ran")
	assert.Empty(t, lab.content(t.Context()).changes(after), "the refused transaction changes nothing after the rename")
	lab.assertHolds(sw["_uuid"], []any{rp["_uuid"]})

	if len(lab.rawRows("Logical_Switch_Port", "_uuid", rp["_uuid"])) == 1 {
		rename(f.RoutedRouter + "-sw")
		lab.setIDs("Logical_Switch_Port", rp["_uuid"], ids)
	}
	require.NoError(t, lab.teardown(t.Context(), f))
	assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
}

// A switch port with the writer's stamp of the run and another owner stays.
// The owner wins over the stamp before the cleanup's reads, and an owner that
// the port gains after them makes the root transaction refuse.
func TestOVNFixturePacket_CleanupKeepsAForeignOwnerOverTheWriterStamp(t *testing.T) {
	for _, when := range []string{"before", "late"} {
		t.Run(when, func(t *testing.T) {
			lab, f, baseline := newCleanupCase(t, false)
			require.NotEmpty(t, f.Scope)
			require.NotEmpty(t, f.Allocation)
			sw := lab.oneRow("Logical_Switch", f.RoutedSwitch)
			rp := lab.oneRow("Logical_Switch_Port", f.RoutedRouter+"-sw")
			ids := rp["external_ids"].(ovsdb.OvsMap).GoMap
			lab.setIDs("Logical_Switch_Port", rp["_uuid"], f.writerIDs())
			foreign := withIDs(f.writerIDs(), "owner", "nlbfx-foreign")
			var after nbContent
			if when == "before" {
				lab.setIDs("Logical_Switch_Port", rp["_uuid"], foreign)
			} else {
				lab.beforeRootDelete = func() {
					lab.beforeRootDelete = nil
					lab.setIDs("Logical_Switch_Port", rp["_uuid"], foreign)
					after = lab.content(t.Context())
				}
			}
			t.Logf("%s: writer-stamped port %v on %s %v gains a foreign owner", when, rp["_uuid"], f.RoutedSwitch, sw["_uuid"])

			err := lab.teardown(t.Context(), f)
			if when == "before" {
				assert.ErrorContains(t, err, "keep Logical_Switch "+f.RoutedSwitch)
				left, lerr := lab.owned(t.Context(), f)
				require.NoError(t, lerr)
				assert.Equal(t, []string{"Logical_Switch " + f.RoutedSwitch}, left, "only the switch that holds the port stays")
			} else {
				assert.ErrorContains(t, err, "delete owned roots", "the root transaction refuses")
				require.NotNil(t, after, "the root hook ran")
				assert.Empty(t, lab.content(t.Context()).changes(after), "the refused transaction changes nothing after the late edit")
			}
			lab.assertHolds(sw["_uuid"], []any{rp["_uuid"]})

			if len(lab.rawRows("Logical_Switch_Port", "_uuid", rp["_uuid"])) == 1 {
				lab.setIDs("Logical_Switch_Port", rp["_uuid"], ids)
			}
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
}

// A second switch with the name and owner of a fixture switch stays, and so
// does the fixture switch. One that appears after the cleanup's reads makes
// the root transaction refuse, so a later cleanup cannot take it for the run's.
func TestOVNFixturePacket_CleanupKeepsASameNameSwitch(t *testing.T) {
	for _, when := range []string{"before", "late"} {
		t.Run(when, func(t *testing.T) {
			lab, f, baseline := newCleanupCase(t, false)
			sw := lab.oneRow("Logical_Switch", f.ExternalSW)
			rp := lab.oneRow("Logical_Switch_Port", f.SNATPort+"-sw")
			var dup any
			var after nbContent
			add := func() {
				res := lab.must(ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Logical_Switch",
					Row: ovsdb.Row{"name": f.ExternalSW, "external_ids": ovsdb.OvsMap{GoMap: map[any]any{"owner": f.Control}}}})
				dup = res[0].UUID
				after = lab.content(t.Context())
				t.Logf("same-name switch %v next to %v", dup, sw["_uuid"])
			}
			if when == "before" {
				add()
			} else {
				lab.beforeRootDelete = func() {
					lab.beforeRootDelete = nil
					add()
				}
			}

			err := lab.teardown(t.Context(), f)
			require.NotNil(t, dup, "the same-name switch was added")
			assert.Len(t, lab.rawRows("Logical_Switch", "_uuid", dup), 1, "the same-name switch stays")
			if when == "before" {
				assert.ErrorContains(t, err, "2 switches match")
				assert.Len(t, lab.rawRows("Logical_Switch", "_uuid", sw["_uuid"]), 1, "the fixture switch stays")
			} else {
				assert.ErrorContains(t, err, "delete owned roots", "the root transaction refuses")
				assert.Empty(t, lab.content(t.Context()).changes(after), "the refused transaction changes nothing after the insert")
				lab.assertHolds(sw["_uuid"], []any{rp["_uuid"]})
				assert.ErrorContains(t, lab.teardown(t.Context(), f), "2 switches match", "the next cleanup keeps both switches")
				assert.Len(t, lab.rawRows("Logical_Switch", "_uuid", dup), 1, "the same-name switch stays after the next cleanup")
				lab.assertHolds(sw["_uuid"], []any{rp["_uuid"]})
			}

			lab.must(ovsdb.Operation{Op: ovsdb.OperationDelete, Table: "Logical_Switch",
				Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: dup}}})
			require.NoError(t, lab.teardown(t.Context(), f))
			assert.Empty(t, lab.content(t.Context()).changes(baseline), "the cleanup leaves the server as the baseline")
		})
	}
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

// Every awaited answer names the posted request: an earlier accepted answer
// to the same stage, or one with no request, never satisfies the wait, and a
// refusal of the current request stays a refusal.
func TestPacketHandoffBindsTheAnswerToTheRequest(t *testing.T) {
	dir := t.TempDir()
	ho := &packetHandoff{t: t, dir: dir, wait: time.Minute}
	first := ho.post("published", map[string]any{"n": 1})
	current := ho.post("published", map[string]any{"n": 2})
	require.Regexp(t, "^[0-9a-f]{32}$", current)
	require.NotEqual(t, first, current, "each post has a fresh request ID")
	var posted map[string]any
	b, err := os.ReadFile(filepath.Join(dir, "published.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &posted))
	assert.Equal(t, map[string]any{"request_id": current, "stage": "published", "payload": map[string]any{"n": float64(2)}}, posted,
		"the request file holds the ID and the original payload together")

	path := filepath.Join(dir, "published.ack.json")
	write := func(a packetAck) {
		b, err := json.Marshal(a)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path+".tmp", b, 0o600))
		require.NoError(t, os.Rename(path+".tmp", path))
	}
	accepted := packetAck{Stage: "published", OK: true, Evidence: []string{"probe replied"}}

	for name, a := range map[string]packetAck{
		"an earlier accepted answer": {RequestID: first, Stage: accepted.Stage, OK: true, Evidence: accepted.Evidence},
		"an answer with no request":  {Stage: accepted.Stage, OK: true, Evidence: accepted.Evidence},
		"another stage's answer":     {RequestID: current, Stage: "withdrawn", OK: true, Evidence: accepted.Evidence},
	} {
		write(a)
		_, err := readAck(path, "published", current, 50*time.Millisecond, 5*time.Millisecond)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "no acknowledgement of published request "+current, name)
	}

	write(packetAck{RequestID: first, Stage: accepted.Stage, OK: true, Evidence: accepted.Evidence})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-time.After(30 * time.Millisecond)
		write(packetAck{RequestID: current, Stage: accepted.Stage, OK: true, Evidence: accepted.Evidence})
	}()
	got, err := readAck(path, "published", current, 5*time.Second, 5*time.Millisecond)
	<-done
	require.NoError(t, err, "the wait passes the stale answer and takes the current one")
	assert.Equal(t, current, got.RequestID)
	assert.True(t, got.OK)

	write(packetAck{RequestID: current, Stage: "published", OK: false, Evidence: []string{"the observer failed"}})
	got, err = readAck(path, "published", current, time.Second, 5*time.Millisecond)
	require.NoError(t, err)
	assert.False(t, got.OK, "a refusal of the current request stays a refusal")
	_, err = observationFromAck(packetPolicyID{Scope: "s"}, packetAck{RequestID: current, Stage: "observe", OK: false, Evidence: got.Evidence})
	require.ErrorContains(t, err, "observer refused")
}

// The witness is off-link, so only the default route reaches it, and the
// next hop is another address on the gateway's network.
func TestPacketSNATNeedsAnOffLinkWitness(t *testing.T) {
	s, err := parsePacketSNAT("nlbfx-snat-1,198.51.100.10/24,198.51.100.1,203.0.113.7")
	require.NoError(t, err)
	assert.Equal(t, packetSNAT{Chassis: "nlbfx-snat-1", External: "198.51.100.10/24", NextHop: "198.51.100.1", Witness: "203.0.113.7"}, s)
	for name, v := range map[string]string{
		"the old on-link witness":       "nlbfx-snat-1,198.51.100.10/24,198.51.100.1",
		"an on-link witness":            "nlbfx-snat-1,198.51.100.10/24,198.51.100.1,198.51.100.7",
		"a witness in the VPC":          "nlbfx-snat-1,198.51.100.10/24,198.51.100.1,10.81.4.7",
		"an off-link next hop":          "nlbfx-snat-1,198.51.100.10/24,203.0.113.1,203.0.113.7",
		"the gateway as next hop":       "nlbfx-snat-1,198.51.100.10/24,198.51.100.10,203.0.113.7",
		"a next hop that is no address": "nlbfx-snat-1,198.51.100.10/24,hop,203.0.113.7",
	} {
		_, err := parsePacketSNAT(v)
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
