package vpcd

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats.go"
)

const (
	// nlbFlushWaitBound is how long a node waits for its chassis to reach the
	// nb_cfg of a flush request. A flush before that could cut a connection
	// that OVN still sends to the target, so at the bound the request is dropped.
	nlbFlushWaitBound = 2 * time.Minute

	nlbFlushPollInterval = time.Second

	defaultIntegrationBridge = "br-int"
)

// nlbFlushNB is what the flusher reads from the Northbound cache.
type nlbFlushNB interface {
	GetLogicalSwitchPort(ctx context.Context, name string) (*nbdb.LogicalSwitchPort, error)
}

var _ nlbFlushNB = (*ovn.LiveClient)(nil)

// nlbFlusher flushes, on this node, the conntrack entries of NLB targets that
// the ELBv2 leader reports as no longer served. It runs on every node.
type nlbFlusher struct {
	run   host.Runner
	nb    nlbFlushNB
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

func newNLBFlusher(r host.Runner, nb nlbFlushNB) *nlbFlusher {
	return &nlbFlusher{run: r, nb: nb, now: time.Now, after: time.After}
}

// subscribe starts the flusher on the flush subject with no queue group, so
// every node gets each request.
func (f *nlbFlusher) subscribe(ctx context.Context, nc *nats.Conn) (*nats.Subscription, error) {
	return nc.Subscribe(networkv1.NLBFlushSubject, func(msg *nats.Msg) {
		req, err := networkv1.DecodeNLBFlush(msg.Data)
		if err != nil {
			slog.Warn("vpcd: NLB flush request refused", "err", err)
			return
		}
		go f.handle(ctx, req)
	})
}

// handle waits until this chassis applied req.NbCfg, then flushes each flow in
// the zones of the local ports of req.VpcID. It is safe to repeat.
func (f *nlbFlusher) handle(ctx context.Context, req networkv1.NLBFlush) {
	log := slog.With("vpc_id", req.VpcID, "load_balancer_id", req.LoadBalancerID, "nb_cfg", req.NbCfg)
	start := f.now()
	if !f.waitNBCfg(ctx, req.NbCfg, start) {
		if ctx.Err() == nil {
			log.Warn("vpcd: NLB flush dropped, chassis did not reach nb_cfg", "waited_ms", otelsetup.Millis(f.now().Sub(start)))
		}
		return
	}
	zones, err := f.vpcZones(ctx, req.VpcID)
	if err != nil {
		log.Warn("vpcd: NLB flush zones unreadable", "err", err)
		return
	}
	if len(zones) == 0 {
		return
	}
	flushed, failed := 0, 0
	for _, flow := range req.Flows {
		for _, z := range zones {
			for _, args := range nlbFlushCommands(z.zone, flow, z.addrs) {
				if out, err := f.run.Run(ctx, "ovs-appctl", args...); err != nil {
					failed++
					log.Debug("vpcd: NLB conntrack flush failed", "zone", z.zone, "out", strings.TrimSpace(string(out)), "err", err)
					continue
				}
				flushed++
			}
		}
	}
	log.Info("vpcd: NLB conntrack flushed", "zones", len(zones), "flows", len(req.Flows), "commands", flushed, "failed", failed)
}

// waitNBCfg polls the integration bridge until it reports want or later. It
// returns false at the bound or when ctx ends.
func (f *nlbFlusher) waitNBCfg(ctx context.Context, want int64, start time.Time) bool {
	for {
		if got, err := f.localNBCfg(ctx); err == nil && got >= want {
			return true
		} else if err != nil {
			slog.Debug("vpcd: local nb_cfg unreadable", "err", err)
		}
		if f.now().Sub(start) >= nlbFlushWaitBound {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-f.after(nlbFlushPollInterval):
		}
	}
}

// localNBCfg reads the nb_cfg that ovn-controller last applied, from the
// integration bridge named by Open_vSwitch external_ids:ovn-bridge.
func (f *nlbFlusher) localNBCfg(ctx context.Context) (int64, error) {
	bridge := integrationBridge(ctx, f.run)
	out, err := f.run.Run(ctx, "ovs-vsctl", "--if-exists", "get", "Bridge", bridge, "external_ids:ovn-nb-cfg")
	if err != nil {
		return 0, fmt.Errorf("read %s nb_cfg: %w", bridge, err)
	}
	v := unquoteOVS(out)
	if v == "" {
		return 0, fmt.Errorf("%s has no ovn-nb-cfg", bridge)
	}
	return strconv.ParseInt(v, 10, 64)
}

// integrationBridge returns the bridge named by Open_vSwitch
// external_ids:ovn-bridge, or br-int.
func integrationBridge(ctx context.Context, run host.Runner) string {
	if out, err := run.Run(ctx, "ovs-vsctl", "--if-exists", "get", "Open_vSwitch", ".", "external_ids:ovn-bridge"); err == nil {
		if b := unquoteOVS(out); b != "" {
			return b
		}
	}
	return defaultIntegrationBridge
}

func unquoteOVS(out []byte) string {
	return strings.Trim(strings.TrimSpace(string(out)), `"`)
}

// localZone is the conntrack zone of one local logical port and the addresses
// the Northbound gives that port.
type localZone struct {
	zone  int
	addrs []string
}

// vpcZones returns the conntrack zones of the local logical ports in vpcID,
// sorted by zone. Datapath zones and ports with no VPC are left out.
func (f *nlbFlusher) vpcZones(ctx context.Context, vpcID string) ([]localZone, error) {
	local, err := host.ListLocalPorts(ctx, f.run)
	if err != nil {
		return nil, err
	}
	out, err := f.run.Run(ctx, "ovn-appctl", "-t", "ovn-controller", "ct-zone-list")
	if err != nil {
		return nil, fmt.Errorf("ct-zone-list: %s: %w", strings.TrimSpace(string(out)), err)
	}
	var zones []localZone
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if _, ok := local[fields[0]]; !ok {
			continue
		}
		zone, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		lsp, err := f.nb.GetLogicalSwitchPort(ctx, fields[0])
		if err != nil || lsp.ExternalIDs[ovn.ExternalIDVPCID] != vpcID {
			continue
		}
		addrs := slices.Clone(lsp.Addresses)
		if lsp.DynamicAddresses != nil {
			addrs = append(addrs, *lsp.DynamicAddresses)
		}
		zones = append(zones, localZone{zone: zone, addrs: addrs})
	}
	slices.SortFunc(zones, func(a, b localZone) int { return a.zone - b.zone })
	return zones, nil
}

// nlbFlushCommands returns the ovs-appctl argument lists that flush one flow in
// one zone: the client to VIP entry by its original and reply tuples, and, in
// the zone of the port that owns the target address, the client to target entry.
func nlbFlushCommands(zone int, flow networkv1.NLBFlushFlow, portAddrs []string) [][]string {
	proto := "6"
	if flow.Protocol == "udp" {
		proto = "17"
	}
	src, dst := "ct_nw_src", "ct_nw_dst"
	if a, err := netip.ParseAddr(flow.VIP); err == nil && a.Is6() {
		src, dst = "ct_ipv6_src", "ct_ipv6_dst"
	}
	z := "zone=" + strconv.Itoa(zone)
	cmds := [][]string{{
		"dpctl/flush-conntrack", z,
		fmt.Sprintf("%s=%s,ct_nw_proto=%s,ct_tp_dst=%d", dst, flow.VIP, proto, flow.Port),
		fmt.Sprintf("%s=%s,ct_tp_src=%d", src, flow.TargetIP, flow.TargetPort),
	}}
	if portOwns(portAddrs, flow.TargetIP) {
		cmds = append(cmds, []string{
			"dpctl/flush-conntrack", z,
			fmt.Sprintf("%s=%s,ct_nw_proto=%s,ct_tp_dst=%d", dst, flow.TargetIP, proto, flow.TargetPort),
		})
	}
	return cmds
}

// portOwns reports whether an LSP addresses entry ("<mac> <ip> ...") holds ip.
func portOwns(addrs []string, ip string) bool {
	for _, a := range addrs {
		if slices.Contains(strings.Fields(a), ip) {
			return true
		}
	}
	return false
}
