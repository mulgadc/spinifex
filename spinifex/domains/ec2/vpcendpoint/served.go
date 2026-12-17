package vpcendpoint

import (
	"context"
	"log/slog"

	svc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
)

// ServedEndpoint is one endpoint a gateway load balancer node answers for on
// its trunk: the endpoint interface and the router of its subnet.
type ServedEndpoint struct {
	EndpointID string
	ServiceID  string
	ID         uint64
	VLAN       int
	MAC        string
	IP         string
	RouterMAC  string
	RouterIP   string
	// Available is set once the node has shown that it carries the endpoint.
	Available bool
}

// ServedEndpoints returns the endpoints bound to the node of lbArn. An
// endpoint being deleted, or whose interface does not carry its connection,
// is left out, so the node stops answering for it.
func (s *ServiceImpl) ServedEndpoints(ctx context.Context, lbArn string) ([]ServedEndpoint, error) {
	if s.gwlbServices == nil || s.gwlbENIs == nil {
		return nil, nil
	}
	conns, err := s.gwlbServices.LoadBalancerConnections(ctx, lbArn)
	if err != nil {
		return nil, err
	}
	var out []ServedEndpoint
	for _, c := range conns {
		rec, _, err := s.load(ctx, c.EndpointOwner, c.EndpointID)
		if err != nil {
			return nil, err
		}
		if rec == nil || !rec.isGWLB() || rec.State != StateAvailable || rec.ConnectionID != c.ConnectionID ||
			rec.NetworkInterfaceID == "" || rec.NetworkInterfaceID != c.NetworkInterfaceID {
			continue
		}
		eni, err := s.gwlbENIs.EndpointInterface(ctx, rec.AccountID, rec.NetworkInterfaceID)
		if err != nil {
			return nil, err
		}
		if eni == nil || eni.AttachmentID != AttachmentID(c.ConnectionID) || eni.SubnetID != rec.SubnetID {
			continue
		}
		id, ok := awsidentifiers.ResourceID64(rec.ID, "vpce")
		if !ok || eni.RouterIP == "" {
			slog.WarnContext(ctx, "gateway load balancer endpoint not served: bad ID or subnet", "vpcEndpointId", rec.ID)
			continue
		}
		out = append(out, ServedEndpoint{
			EndpointID: rec.ID, ServiceID: c.ServiceID, ID: id, VLAN: c.VLAN, MAC: eni.MAC, IP: eni.IP,
			RouterMAC: eni.RouterMAC, RouterIP: eni.RouterIP, Available: c.State == svc.ConnectionAvailable,
		})
	}
	return out, nil
}

// MarkServed records that the node carries an endpoint's traffic, which makes
// its connection available. Only a pending connection moves.
func (s *ServiceImpl) MarkServed(ctx context.Context, serviceID, endpointID string) error {
	if s.gwlbServices == nil {
		return nil
	}
	return s.gwlbServices.MarkConnectionAvailable(ctx, serviceID, endpointID)
}
