package vpcd

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
)

// nlbProbeHost plugs probe ports into this node.
type nlbProbeHost interface {
	List(ctx context.Context) ([]host.NLBProbeDevice, error)
	Ensure(ctx context.Context, p host.NLBProbePort) (host.NLBProbeDevice, error)
	Remove(ctx context.Context, d host.NLBProbeDevice) error
}

// execProbeHost is the nlbProbeHost of a live node.
type execProbeHost struct{ run host.Runner }

var _ nlbProbeHost = execProbeHost{}

func (h execProbeHost) List(ctx context.Context) ([]host.NLBProbeDevice, error) {
	return host.ListNLBProbeDevices(ctx, h.run)
}

func (h execProbeHost) Ensure(ctx context.Context, p host.NLBProbePort) (host.NLBProbeDevice, error) {
	return host.EnsureNLBProbePort(ctx, h.run, integrationBridge(ctx, h.run), p)
}

func (h execProbeHost) Remove(ctx context.Context, d host.NLBProbeDevice) error {
	return host.RemoveNLBProbeDevice(ctx, h.run, d)
}

// nlbProbes keeps the probe ports of this node equal to the ports that the
// Northbound binds to it while it holds the NLB lease. A nil *nlbProbes does
// nothing.
type nlbProbes struct {
	host nlbProbeHost

	mu    sync.Mutex
	local map[string]localProbe // by logical port name
	// vrfWarned is set after a failure that names the VRF device type, so the
	// missing module logs once.
	vrfWarned bool
}

type localProbe struct {
	want host.NLBProbePort
	dev  host.NLBProbeDevice
}

func newNLBProbes(h nlbProbeHost) *nlbProbes {
	return &nlbProbes{host: h, local: make(map[string]localProbe)}
}

func probeHostPort(p ovn.NLBProbePort) host.NLBProbePort {
	return host.NLBProbePort{Port: p.Name, LoadBalancerID: p.LoadBalancerID, MAC: p.MAC, Addr: p.Addr, Gateway: p.Gateway}
}

// active reports whether this node has a probe port plugged in.
func (n *nlbProbes) active() bool {
	if n == nil {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.local) > 0
}

// sync plugs in each wanted port and removes every other probe device, except
// the devices of load balancers in hold, whose VPC this pass did not realize.
func (n *nlbProbes) sync(ctx context.Context, want []ovn.NLBProbePort, hold map[string]bool) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	devs, err := n.host.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "vpcd NLB: list probe ports failed", "err", err)
		return
	}
	wanted := make(map[string]host.NLBProbePort, len(want))
	for _, p := range want {
		wanted[p.Name] = probeHostPort(p)
	}
	present := make(map[string]host.NLBProbeDevice, len(devs))
	for _, d := range devs {
		w, ok := wanted[d.Port]
		keep := d.Port != "" && (hold[d.LoadBalancerID] || ok && n.local[d.Port].want == w)
		if keep {
			present[d.Port] = d
			continue
		}
		if err := n.host.Remove(ctx, d); err != nil {
			slog.WarnContext(ctx, "vpcd NLB: remove probe port failed", "port", d.Port, "vrf", d.VRF, "err", err)
			continue
		}
		delete(n.local, d.Port)
	}
	for name, w := range wanted {
		if d, ok := present[name]; ok && d.Iface != "" && d.Table != 0 {
			continue
		}
		dev, err := n.host.Ensure(ctx, w)
		if err != nil {
			n.warnEnsure(ctx, name, err)
			delete(n.local, name)
			continue
		}
		n.local[name] = localProbe{want: w, dev: dev}
	}
	for name := range n.local {
		if _, ok := wanted[name]; !ok && !hold[n.local[name].want.LoadBalancerID] {
			delete(n.local, name)
		}
	}
}

func (n *nlbProbes) warnEnsure(ctx context.Context, port string, err error) {
	if strings.Contains(err.Error(), "type vrf") {
		if !n.vrfWarned {
			n.vrfWarned = true
			slog.WarnContext(ctx, "vpcd NLB: cannot create a VRF device; is the vrf kernel module loaded? Prober targets stay unknown", "port", port, "err", err)
		}
		return
	}
	slog.WarnContext(ctx, "vpcd NLB: plug probe port failed", "port", port, "err", err)
}

// removeLB removes the probe devices of one load balancer.
func (n *nlbProbes) removeLB(ctx context.Context, lbID string) error {
	if n == nil {
		return nil
	}
	return n.remove(ctx, func(d host.NLBProbeDevice) bool { return d.LoadBalancerID == lbID })
}

// clear removes every probe device of this node.
func (n *nlbProbes) clear(ctx context.Context) error {
	if n == nil {
		return nil
	}
	return n.remove(ctx, func(host.NLBProbeDevice) bool { return true })
}

func (n *nlbProbes) remove(ctx context.Context, match func(host.NLBProbeDevice) bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	devs, err := n.host.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range devs {
		if !match(d) {
			continue
		}
		if err := n.host.Remove(ctx, d); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(n.local, d.Port)
	}
	return errors.Join(errs...)
}

// plugged returns the probe ports plugged in on this node, by logical port name.
func (n *nlbProbes) plugged() map[string]host.NLBProbePort {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]host.NLBProbePort, len(n.local))
	for name, lp := range n.local {
		out[name] = lp.want
	}
	return out
}
