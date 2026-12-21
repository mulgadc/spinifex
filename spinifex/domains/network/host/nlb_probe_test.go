package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeHost fakes the ip, ovs-vsctl and nft state that the probe plumbing reads.
type probeHost struct {
	vrfs   map[string]uint32
	ovs    map[string]map[string]string // OVS interface name to external_ids
	routes []string                     // route tables in use, as ip -N prints them
	rules  []string
	cmds   []string
	fail   string
}

func newProbeHost() *probeHost {
	return &probeHost{vrfs: map[string]uint32{}, ovs: map[string]map[string]string{}, routes: []string{"254", "255"}, rules: []string{"255", "254", "253"}}
}

func (h *probeHost) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	if h.fail != "" && strings.HasPrefix(cmd, h.fail) {
		return []byte("boom"), errors.New("failed")
	}
	switch {
	case cmd == "ip -j -d link show type vrf":
		var out []map[string]any
		for _, n := range slices.Sorted(maps.Keys(h.vrfs)) {
			out = append(out, map[string]any{"ifname": n, "linkinfo": map[string]any{"info_kind": "vrf", "info_data": map[string]any{"table": h.vrfs[n]}}})
		}
		b, _ := json.Marshal(out)
		return b, nil
	case cmd == "ovs-vsctl --format=json --columns=name,external_ids list Interface":
		var data [][]any
		for _, n := range slices.Sorted(maps.Keys(h.ovs)) {
			var pairs [][]string
			for _, k := range slices.Sorted(maps.Keys(h.ovs[n])) {
				pairs = append(pairs, []string{k, h.ovs[n][k]})
			}
			data = append(data, []any{n, []any{"map", pairs}})
		}
		b, _ := json.Marshal(map[string]any{"headings": []string{"name", "external_ids"}, "data": data})
		return b, nil
	case strings.HasPrefix(cmd, "ip -N -j -4 route show"), strings.HasPrefix(cmd, "ip -N -j -6 route show"):
		return tablesJSON(h.routes), nil
	case strings.HasPrefix(cmd, "ip -N -j -4 rule show"), strings.HasPrefix(cmd, "ip -N -j -6 rule show"):
		return tablesJSON(h.rules), nil
	}
	h.cmds = append(h.cmds, cmd)
	switch {
	case strings.HasPrefix(cmd, "ip link add ") && strings.Contains(cmd, " type vrf table "):
		var n string
		var t uint32
		_, _ = fmt.Sscanf(cmd, "ip link add %s type vrf table %d", &n, &t)
		h.vrfs[n] = t
	case strings.HasPrefix(cmd, "ip link del dev "):
		delete(h.vrfs, strings.TrimPrefix(cmd, "ip link del dev "))
	case strings.HasPrefix(cmd, "ovs-vsctl --may-exist add-port "):
		iface := args[3]
		ids := map[string]string{}
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "external_ids:"); ok {
				k, val, _ := strings.Cut(v, "=")
				ids[k] = val
			}
		}
		h.ovs[iface] = ids
	case strings.HasPrefix(cmd, "ovs-vsctl --if-exists del-port "):
		delete(h.ovs, args[2])
	}
	return nil, nil
}

func tablesJSON(tables []string) []byte {
	var rows []map[string]string
	for _, t := range tables {
		rows = append(rows, map[string]string{"table": t})
	}
	b, _ := json.Marshal(rows)
	return b
}

func testProbePort() NLBProbePort {
	return NLBProbePort{
		Port: "nlb-lb1-probe-subnet-a", LoadBalancerID: "lb1", MAC: "0a:01:02:03:04:05",
		Addr: netip.MustParsePrefix("10.0.1.200/24"), Gateway: netip.MustParseAddr("10.0.1.1"),
	}
}

func TestNLBProbeNames_FitTheKernelLimit(t *testing.T) {
	p := testProbePort().Port
	assert.Len(t, NLBProbeIface(p), 15)
	assert.Len(t, NLBProbeVRF(p), 15)
	assert.Equal(t, NLBProbeIface(p)[5:], NLBProbeVRF(p)[5:])
	assert.NotEqual(t, NLBProbeIface(p), NLBProbeIface("nlb-lb1-probe-subnet-b"))
}

func TestEnsureNLBProbePort_PlugsThePortIntoItsOwnVRF(t *testing.T) {
	h := newProbeHost()
	p := testProbePort()
	dev, err := EnsureNLBProbePort(t.Context(), h, "br-int", p)
	require.NoError(t, err)
	iface, vrf := NLBProbeIface(p.Port), NLBProbeVRF(p.Port)
	want, err := pickNLBProbeTable(p.Port, nil)
	require.NoError(t, err)
	assert.Equal(t, NLBProbeDevice{Port: p.Port, LoadBalancerID: "lb1", Iface: iface, VRF: vrf, Table: want}, dev)
	tbl := strconv.FormatUint(uint64(want), 10)
	assert.Equal(t, []string{
		"ip link add " + vrf + " type vrf table " + tbl,
		"ip link set dev " + vrf + " up",
		"ovs-vsctl --may-exist add-port br-int " + iface + " -- set Interface " + iface + ` type=internal mac="0a:01:02:03:04:05" external_ids:iface-id=nlb-lb1-probe-subnet-a external_ids:spinifex-nlb-probe=lb1`,
		"ip link set dev " + iface + " addrgenmode none",
		"ip -6 addr flush dev " + iface,
		"ip link set dev " + iface + " master " + vrf + " up",
		"ip addr replace 10.0.1.200/24 dev " + iface,
		"ip route replace default via 10.0.1.1 dev " + iface + " table " + tbl,
	}, h.cmds)

	h.cmds = nil
	again, err := EnsureNLBProbePort(t.Context(), h, "br-int", p)
	require.NoError(t, err)
	assert.Equal(t, dev, again)
	assert.NotContains(t, strings.Join(h.cmds, "\n"), "type vrf", "an existing VRF keeps its table")
}

func TestEnsureNLBProbePort_StepsPastTablesInUse(t *testing.T) {
	h := newProbeHost()
	p := testProbePort()
	first, err := pickNLBProbeTable(p.Port, nil)
	require.NoError(t, err)
	h.routes = append(h.routes, strconv.FormatUint(uint64(first), 10))
	h.rules = append(h.rules, strconv.FormatUint(uint64(first+1), 10))
	h.vrfs["vrf-other"] = first + 2

	dev, err := EnsureNLBProbePort(t.Context(), h, "br-int", p)
	require.NoError(t, err)
	if first+3 < nlbProbeTableBase+nlbProbeTableSpan {
		assert.Equal(t, first+3, dev.Table)
	}
	assert.Equal(t, first+2, h.vrfs["vrf-other"], "a VRF we did not create is left alone")
	for _, c := range h.cmds {
		assert.NotContains(t, c, "vrf-other")
	}
}

func TestPickNLBProbeTable_StaysInItsRange(t *testing.T) {
	used := map[uint32]bool{}
	for i := range uint32(nlbProbeTableSpan) {
		used[nlbProbeTableBase+i] = true
	}
	_, err := pickNLBProbeTable("p", used)
	require.Error(t, err)
	delete(used, nlbProbeTableBase+7)
	got, err := pickNLBProbeTable("p", used)
	require.NoError(t, err)
	assert.Equal(t, uint32(nlbProbeTableBase+7), got)
}

func TestEnsureNLBProbePort_RejectsAnIncompletePort(t *testing.T) {
	p := testProbePort()
	p.Gateway = netip.Addr{}
	_, err := EnsureNLBProbePort(t.Context(), newProbeHost(), "br-int", p)
	require.Error(t, err)
}

func TestListAndRemoveNLBProbeDevices_TouchOnlyProbeDevices(t *testing.T) {
	h := newProbeHost()
	p := testProbePort()
	dev, err := EnsureNLBProbePort(t.Context(), h, "br-int", p)
	require.NoError(t, err)
	h.ovs["tap123"] = map[string]string{"iface-id": "eni-1"}
	h.vrfs["vrf-mgmt"] = 10
	h.vrfs["nlbv-0123456789"] = nlbProbeTableBase + 1

	devs, err := ListNLBProbeDevices(t.Context(), h)
	require.NoError(t, err)
	assert.ElementsMatch(t, []NLBProbeDevice{dev, {VRF: "nlbv-0123456789", Table: nlbProbeTableBase + 1}}, devs)

	h.cmds = nil
	for _, d := range devs {
		require.NoError(t, RemoveNLBProbeDevice(t.Context(), h, d))
	}
	assert.Equal(t, []string{
		"ovs-vsctl --if-exists del-port " + dev.Iface,
		"ip link del dev " + dev.VRF,
		"ip link del dev nlbv-0123456789",
	}, h.cmds)
	assert.Contains(t, h.ovs, "tap123")
	assert.Contains(t, h.vrfs, "vrf-mgmt")

	require.NoError(t, RemoveNLBProbeDevice(t.Context(), h, NLBProbeDevice{Iface: "tap123", VRF: "vrf-mgmt"}))
	assert.Contains(t, h.ovs, "tap123")
	assert.Contains(t, h.vrfs, "vrf-mgmt")
}

func TestEnsureNLBProbeGuard_DropsNewConnectionsFromProbePorts(t *testing.T) {
	h := newProbeHost()
	require.NoError(t, EnsureNLBProbeGuard(t.Context(), h))
	assert.Equal(t, []string{"nft " + `add table inet spinifex_nlb_probe
delete table inet spinifex_nlb_probe
table inet spinifex_nlb_probe {
	chain input {
		type filter hook input priority filter - 1; policy accept;
		iifname "nlbp-*" ct state new drop
		iifname "nlbv-*" ct state new drop
	}
}
`}, h.cmds)
	h.fail = "nft"
	require.Error(t, EnsureNLBProbeGuard(t.Context(), h))
}
