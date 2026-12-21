package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
)

const (
	// NLBProbeIfacePrefix names the OVS internal port of a probe source.
	NLBProbeIfacePrefix = "nlbp-"
	// NLBProbeVRFPrefix names the VRF device that holds the routes of one probe port.
	NLBProbeVRFPrefix = "nlbv-"

	// nlbProbeExtID marks an OVS interface as a probe port and names its load balancer.
	nlbProbeExtID = "spinifex-nlb-probe"

	// The VRF tables of probe ports come from this range. No other Spinifex
	// component uses a table in it.
	nlbProbeTableBase = 0x4E4C0000
	nlbProbeTableSpan = 1 << 16

	nlbProbeGuardTable = "spinifex_nlb_probe"
)

// NLBProbePort is one probe port that this node must plug in.
type NLBProbePort struct {
	Port           string // the logical switch port, also the OVS iface-id
	LoadBalancerID string
	MAC            string
	Addr           netip.Prefix // the probe address with the subnet prefix length
	Gateway        netip.Addr
}

// NLBProbeDevice is a probe port found on this node.
type NLBProbeDevice struct {
	Port           string
	LoadBalancerID string
	Iface          string // empty for a VRF whose OVS port is gone
	VRF            string
	Table          uint32
}

func nlbProbeSuffix(port string) string {
	sum := sha256.Sum256([]byte(port))
	return hex.EncodeToString(sum[:5])
}

// NLBProbeIface is the OVS internal port of a probe port (15 bytes, the
// kernel limit).
func NLBProbeIface(port string) string { return NLBProbeIfacePrefix + nlbProbeSuffix(port) }

// NLBProbeVRF is the VRF device of a probe port. Sockets of the prober bind to it.
func NLBProbeVRF(port string) string { return NLBProbeVRFPrefix + nlbProbeSuffix(port) }

// ListNLBProbeDevices returns the probe ports plugged in on this node and the
// probe VRFs left without one.
func ListNLBProbeDevices(ctx context.Context, r Runner) ([]NLBProbeDevice, error) {
	out, err := r.Run(ctx, "ovs-vsctl", "--format=json", "--columns=name,external_ids", "list", "Interface")
	if err != nil {
		return nil, fmt.Errorf("list OVS interfaces: %s: %w", string(out), err)
	}
	rows, err := parseOVSInterfaceRows(out)
	if err != nil {
		return nil, err
	}
	vrfs, err := listVRFs(ctx, r)
	if err != nil {
		return nil, err
	}
	var devs []NLBProbeDevice
	seen := make(map[string]bool)
	for _, row := range rows {
		lb, ok := row.externalIDs[nlbProbeExtID]
		if !ok || !strings.HasPrefix(row.name, NLBProbeIfacePrefix) {
			continue
		}
		port := row.externalIDs["iface-id"]
		vrf := NLBProbeVRF(port)
		seen[vrf] = true
		devs = append(devs, NLBProbeDevice{Port: port, LoadBalancerID: lb, Iface: row.name, VRF: vrf, Table: vrfs[vrf]})
	}
	for name, table := range vrfs {
		if strings.HasPrefix(name, NLBProbeVRFPrefix) && !seen[name] {
			devs = append(devs, NLBProbeDevice{VRF: name, Table: table})
		}
	}
	return devs, nil
}

// EnsureNLBProbePort plugs one probe port into bridge: an OVS internal port
// enslaved to its own VRF, with the probe address and a default route through
// the subnet gateway in the VRF table only.
func EnsureNLBProbePort(ctx context.Context, r Runner, bridge string, p NLBProbePort) (NLBProbeDevice, error) {
	if p.Port == "" || p.LoadBalancerID == "" || !p.Addr.IsValid() || !p.Gateway.IsValid() || p.MAC == "" {
		return NLBProbeDevice{}, fmt.Errorf("probe port %q is incomplete", p.Port)
	}
	dev := NLBProbeDevice{Port: p.Port, LoadBalancerID: p.LoadBalancerID, Iface: NLBProbeIface(p.Port), VRF: NLBProbeVRF(p.Port)}
	vrfs, err := listVRFs(ctx, r)
	if err != nil {
		return dev, err
	}
	if t, ok := vrfs[dev.VRF]; ok {
		dev.Table = t
	} else {
		used, err := usedRouteTables(ctx, r)
		if err != nil {
			return dev, err
		}
		for _, t := range vrfs {
			used[t] = true
		}
		if dev.Table, err = pickNLBProbeTable(p.Port, used); err != nil {
			return dev, err
		}
		if out, err := r.Run(ctx, "ip", "link", "add", dev.VRF, "type", "vrf", "table", strconv.FormatUint(uint64(dev.Table), 10)); err != nil {
			return dev, fmt.Errorf("add VRF %s: %s: %w", dev.VRF, string(out), err)
		}
	}
	steps := [][]string{
		{"ip", "link", "set", "dev", dev.VRF, "up"},
		{"ovs-vsctl", "--may-exist", "add-port", bridge, dev.Iface, "--", "set", "Interface", dev.Iface, "type=internal",
			fmt.Sprintf("mac=%q", p.MAC), "external_ids:iface-id=" + p.Port, "external_ids:" + nlbProbeExtID + "=" + p.LoadBalancerID},
		// No IPv6 link-local address: the port must send no ND or RS of its own.
		{"ip", "link", "set", "dev", dev.Iface, "addrgenmode", "none"},
		{"ip", "-6", "addr", "flush", "dev", dev.Iface},
		{"ip", "link", "set", "dev", dev.Iface, "master", dev.VRF, "up"},
		{"ip", "addr", "replace", p.Addr.String(), "dev", dev.Iface},
		{"ip", "route", "replace", "default", "via", p.Gateway.String(), "dev", dev.Iface, "table", strconv.FormatUint(uint64(dev.Table), 10)},
	}
	for _, s := range steps {
		if out, err := r.Run(ctx, s[0], s[1:]...); err != nil {
			return dev, fmt.Errorf("plug probe port %s: %s: %w", dev.Iface, string(out), err)
		}
	}
	return dev, nil
}

// RemoveNLBProbeDevice unplugs a probe port and deletes its VRF, which takes
// the routes of the VRF table with it. It touches only probe devices.
func RemoveNLBProbeDevice(ctx context.Context, r Runner, d NLBProbeDevice) error {
	var errs []error
	if strings.HasPrefix(d.Iface, NLBProbeIfacePrefix) {
		if out, err := r.Run(ctx, "ovs-vsctl", "--if-exists", "del-port", d.Iface); err != nil {
			errs = append(errs, fmt.Errorf("delete probe port %s: %s: %w", d.Iface, string(out), err))
		}
	}
	if strings.HasPrefix(d.VRF, NLBProbeVRFPrefix) {
		vrfs, err := listVRFs(ctx, r)
		switch {
		case err != nil:
			errs = append(errs, err)
		case vrfs[d.VRF] != 0:
			if out, err := r.Run(ctx, "ip", "link", "del", "dev", d.VRF); err != nil {
				errs = append(errs, fmt.Errorf("delete VRF %s: %s: %w", d.VRF, string(out), err))
			}
		}
	}
	return errors.Join(errs...)
}

// pickNLBProbeTable derives the table of a probe port from its name and steps
// past any table in use.
func pickNLBProbeTable(port string, used map[uint32]bool) (uint32, error) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(port))
	start := h.Sum32() % nlbProbeTableSpan
	for i := range uint32(nlbProbeTableSpan) {
		t := nlbProbeTableBase + (start+i)%nlbProbeTableSpan
		if !used[t] {
			return t, nil
		}
	}
	return 0, errors.New("no free VRF table for the probe port")
}

// listVRFs returns the VRF devices of the node and their tables.
func listVRFs(ctx context.Context, r Runner) (map[string]uint32, error) {
	out, err := r.Run(ctx, "ip", "-j", "-d", "link", "show", "type", "vrf")
	if err != nil {
		return nil, fmt.Errorf("list VRF devices: %s: %w", string(out), err)
	}
	var links []struct {
		Name     string `json:"ifname"`
		LinkInfo struct {
			Data struct {
				Table uint32 `json:"table"`
			} `json:"info_data"`
		} `json:"linkinfo"`
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &links); err != nil {
			return nil, fmt.Errorf("parse VRF devices: %w", err)
		}
	}
	vrfs := make(map[string]uint32, len(links))
	for _, l := range links {
		vrfs[l.Name] = l.LinkInfo.Data.Table
	}
	return vrfs, nil
}

// usedRouteTables returns every table that holds a route or that a rule looks up.
func usedRouteTables(ctx context.Context, r Runner) (map[uint32]bool, error) {
	used := make(map[uint32]bool)
	for _, args := range [][]string{
		{"-N", "-j", "-4", "route", "show", "table", "all"},
		{"-N", "-j", "-6", "route", "show", "table", "all"},
		{"-N", "-j", "-4", "rule", "show"},
		{"-N", "-j", "-6", "rule", "show"},
	} {
		out, err := r.Run(ctx, "ip", args...)
		if err != nil {
			return nil, fmt.Errorf("list route tables: %s: %w", string(out), err)
		}
		if len(strings.TrimSpace(string(out))) == 0 {
			continue
		}
		var rows []struct {
			Table string `json:"table"`
		}
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil, fmt.Errorf("parse ip %s: %w", strings.Join(args, " "), err)
		}
		for _, row := range rows {
			if t, err := strconv.ParseUint(row.Table, 10, 32); err == nil {
				used[uint32(t)] = true
			}
		}
	}
	return used, nil
}

// nlbProbeGuardRuleset drops new connections that arrive on a probe port, so
// a guest cannot reach a host service on the probe address. The input hook
// sees the VRF device as the input, so both names match.
const nlbProbeGuardRuleset = "add table inet " + nlbProbeGuardTable + "\ndelete table inet " + nlbProbeGuardTable + "\n" +
	"table inet " + nlbProbeGuardTable + " {\n\tchain input {\n\t\ttype filter hook input priority filter - 1; policy accept;\n" +
	"\t\tiifname \"" + NLBProbeIfacePrefix + "*\" ct state new drop\n" +
	"\t\tiifname \"" + NLBProbeVRFPrefix + "*\" ct state new drop\n\t}\n}\n"

// EnsureNLBProbeGuard replaces the probe guard table in one nft transaction.
func EnsureNLBProbeGuard(ctx context.Context, r Runner) error {
	if out, err := r.Run(ctx, "nft", nlbProbeGuardRuleset); err != nil {
		return fmt.Errorf("install NLB probe guard: %s: %w", strings.TrimSpace(string(out)), err)
	}
	slog.Debug("host: ensured NLB probe guard", "table", nlbProbeGuardTable)
	return nil
}
