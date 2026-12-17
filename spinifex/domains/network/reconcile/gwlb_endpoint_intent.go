package reconcile

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"strings"

	ec2projection "github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/nats-io/nats.go/jetstream"
)

// TrunkIntent is a gateway load balancer node's trunk port, which exists
// while an endpoint is bound to it.
type TrunkIntent struct {
	LBID     string
	SubnetID string
	MAC      string
}

// GWLBEndpointIntent is one endpoint interface bound, as a child port, to the
// trunk of the node that serves it.
type GWLBEndpointIntent struct {
	EndpointID   string
	ConnectionID string
	ENIID        string
	VPCID        string
	SubnetID     string
	MAC          string
	IP           netip.Addr
	LBID         string
	VLAN         int
	// Available is set when the connection carries traffic, which routes need.
	Available bool
}

// GWLBRetiringIntent is a deleting endpoint whose child port this pass must
// remove and then confirm gone, so its interface and VLAN can be released.
type GWLBRetiringIntent struct {
	EndpointID string
	AccountID  string
	VPCID      string
	SubnetID   string
	ENIID      string
}

// loadGWLBEndpoints binds each endpoint whose connection the provider has
// accepted, through EC2's projection. The interface must carry the
// connection's attachment, so a reused interface or tag cannot carry another
// connection's traffic.
func loadGWLBEndpoints(ctx context.Context, js jetstream.JetStream, localVPCs map[string]struct{}, intent *IntentState, skips *skipLog) error {
	read, err := ec2projection.LoadGWLBEndpoints(ctx, js)
	if err != nil {
		return err
	}
	subnets, trunks, out := intent.Subnets, intent.Trunks, intent.GWLBEndpoints
	for _, r := range read.Retiring {
		if !foreign(localVPCs, r.VPCID) {
			intent.GWLBRetiring = append(intent.GWLBRetiring, GWLBRetiringIntent(r))
		}
	}
	for _, key := range read.Undecodable {
		skips.add(key)
	}
	for _, id := range read.Unbound {
		slog.Warn("reconcile/intent: endpoint interface does not carry its connection; not bound", "vpcEndpointId", id)
	}
	for _, e := range read.Bound {
		if foreign(localVPCs, e.VPCID) {
			continue
		}
		ip, err := netip.ParseAddr(e.IP)
		if _, macErr := net.ParseMAC(e.MAC); err != nil || macErr != nil {
			skips.add(e.EndpointID)
			continue
		}
		if _, ok := subnets[e.SubnetID]; !ok {
			continue
		}
		if _, ok := subnets[e.LoadBalancerSubnet]; !ok {
			continue
		}
		lbID := e.LoadBalancerArn[strings.LastIndex(e.LoadBalancerArn, "/")+1:]
		trunks[lbID] = TrunkIntent{LBID: lbID, SubnetID: e.LoadBalancerSubnet, MAC: topology.TrunkMAC(lbID)}
		out[e.EndpointID] = GWLBEndpointIntent{
			EndpointID: e.EndpointID, ConnectionID: e.ConnectionID, ENIID: e.ENIID,
			VPCID: e.VPCID, SubnetID: e.SubnetID, MAC: e.MAC, IP: ip,
			LBID: lbID, VLAN: e.VLAN, Available: e.Available,
		}
	}
	return nil
}
