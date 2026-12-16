package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/mulgadc/predastore/endpointproxy"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/prefixlist"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
)

// endpointProxyStatusWait bounds the heartbeat's ask of its own vpcd.
const endpointProxyStatusWait = 2 * time.Second

// advertisedFeatureLevel is the level this node's heartbeat reports: below 2
// until its vpcd can capture and render prefix-list peers, its gate serves
// endpoint proxies and enforces their policies, and its prefix-list entry is
// the gossiped one.
func (d *Daemon) advertisedFeatureLevel() int {
	parent := d.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, endpointProxyStatusWait)
	defer cancel()
	st, err := projection.RequestEndpointProxyStatus(ctx, d.natsConn, d.node)
	agree := prefixListDerivationsAgree(d.clusterConfig, d.mgmtBridgeIP)
	level := featurelevel.Build
	if err != nil || !st.ProbePassed || st.GateContract < endpointproxy.ContractVersion2 ||
		st.Build < featurelevel.GatewayEndpoints || !agree {
		level = featurelevel.GatewayEndpoints - 1
	}
	if prev := d.advertisedLevel.Swap(int64(level)); prev != int64(level) {
		slog.Info("Feature level advertised", "level", level, "build", featurelevel.Build,
			"capture_probe", st.ProbePassed, "gate_ready", st.GateReady, "gate_contract", st.GateContract, "vpcd_build", st.Build,
			"prefix_list_derivations_agree", agree, "err", err)
	}
	return level
}

// prefixListDerivationsAgree reports whether the gossiped node set gives this
// node its own IPv4 entry, and its entries derived with its bridge address equal
// those every node derives from that set, which level 2 switches to.
func prefixListDerivationsAgree(cc *config.ClusterConfig, mgmtBridgeIP string) bool {
	own := cc != nil && slices.ContainsFunc(config.ServiceEndpoints(cc, ""), func(ep config.ServiceEndpoint) bool {
		return ep.Node == cc.Node && ep.Addr.Is4()
	})
	return own && slices.Equal(prefixlist.Entries(cc, mgmtBridgeIP), prefixlist.Entries(cc, ""))
}

// prefixListGossiped reports whether level 2 is active, for the prefix-list
// reads; an unreadable level keeps the local derivation, which agreed at
// activation.
func prefixListGossiped(gate *featurelevel.Gate) func(context.Context) bool {
	return func(ctx context.Context) bool {
		if gate == nil {
			return false
		}
		ok, err := gate.Active(ctx, featurelevel.GatewayEndpoints)
		return err == nil && ok
	}
}

// prefixListAdmission admits security-group writes adding a prefix-list peer.
func prefixListAdmission(gate *featurelevel.Gate) func(context.Context) (func(), bool, error) {
	return func(ctx context.Context) (func(), bool, error) {
		if gate == nil {
			return func() {}, false, errors.New("feature level gate not ready")
		}
		return gate.Admit(ctx, featurelevel.GatewayEndpoints)
	}
}

// endpointDemuxHolding reports this node's endpoint demux to the rollback
// drain: one while it may hold any demux flow.
func (d *Daemon) endpointDemuxHolding() int {
	if d.vmMgr != nil && d.vmMgr.EndpointDemuxHeld() {
		return 1
	}
	return 0
}

// endpointOffered reports whether gateway endpoints are offered, for reads.
func endpointOffered(gate *featurelevel.Gate) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if gate == nil {
			return false, errors.New("feature level gate not ready")
		}
		return gate.Active(ctx, featurelevel.GatewayEndpoints)
	}
}

// endpointAdmission admits gateway-endpoint writes at the feature level.
func endpointAdmission(gate *featurelevel.Gate) func(context.Context) (func(), bool, error) {
	return func(ctx context.Context) (func(), bool, error) {
		if gate == nil {
			return func() {}, false, errors.New("feature level gate not ready")
		}
		return gate.Admit(ctx, featurelevel.GatewayEndpoints)
	}
}

// tgwAdmission admits Transit Gateway writes, and routes naming one, at the
// feature level.
func tgwAdmission(gate *featurelevel.Gate) func(context.Context) (func(), bool, error) {
	return func(ctx context.Context) (func(), bool, error) {
		if gate == nil {
			return func() {}, false, errors.New("feature level gate not ready")
		}
		return gate.Admit(ctx, featurelevel.TransitGateways)
	}
}

// tgwOffered answers whether Transit Gateway reads are served: while the level
// is recorded, so a rollback blocked on a live gateway still lists it.
func tgwOffered(gate *featurelevel.Gate) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if gate == nil {
			return false, errors.New("feature level gate not ready")
		}
		return gate.Recorded(ctx, featurelevel.TransitGateways)
	}
}

// interfaceRouteAdmission admits routes naming a network interface, and a
// disabled source/destination check, at the feature level.
func interfaceRouteAdmission(gate *featurelevel.Gate) func(context.Context) (func(), bool, error) {
	return func(ctx context.Context) (func(), bool, error) {
		if gate == nil {
			return func() {}, false, errors.New("feature level gate not ready")
		}
		return gate.Admit(ctx, featurelevel.InterfaceRoutes)
	}
}

// gatewayLBAdmission admits gateway load balancer writes at the feature level,
// and only on an underlay that can carry them; otherwise each write answers as
// a release without gateway load balancers does.
func gatewayLBAdmission(gate *featurelevel.Gate, offered bool) elbv2domain.GatewayAdmission {
	return func(ctx context.Context) (func(), bool, error) {
		if !offered {
			return func() {}, false, nil
		}
		if gate == nil {
			return func() {}, false, errors.New("feature level gate not ready")
		}
		return gate.Admit(ctx, featurelevel.GatewayLoadBalancers)
	}
}

// gatewayLBOffered answers whether endpoint service reads are served: while
// the level is recorded, so a rollback blocked on a live service still lists it.
func gatewayLBOffered(gate *featurelevel.Gate) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if gate == nil {
			return false, errors.New("feature level gate not ready")
		}
		return gate.Recorded(ctx, featurelevel.GatewayLoadBalancers)
	}
}

// gatewayLBUnderlayFits reports whether the cluster underlay can carry gateway
// load balancer traffic. A daemon with no cluster config assumes the default.
func (d *Daemon) gatewayLBUnderlayFits() bool {
	mtu, ipsec := 0, false
	if d.clusterConfig != nil {
		mtu, ipsec = d.clusterConfig.Network.UnderlayMTU, d.clusterConfig.Network.IPSecEnabled
	}
	return topology.GatewayLoadBalancerOffered(mtu, ipsec)
}
