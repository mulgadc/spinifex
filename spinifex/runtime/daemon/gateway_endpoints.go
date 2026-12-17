package daemon

import (
	"context"

	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
)

// gatewayEndpoints gives ELBv2 the endpoints its gateway nodes serve, from
// the VPC endpoint service, in ELBv2's own terms.
type gatewayEndpoints struct{ svc *ec2vpcendpoint.ServiceImpl }

var _ elbv2domain.GatewayEndpoints = gatewayEndpoints{}

func (g gatewayEndpoints) ServedEndpoints(ctx context.Context, lbArn string) ([]elbv2domain.ServedEndpoint, error) {
	served, err := g.svc.ServedEndpoints(ctx, lbArn)
	if err != nil {
		return nil, err
	}
	out := make([]elbv2domain.ServedEndpoint, 0, len(served))
	for _, e := range served {
		out = append(out, elbv2domain.ServedEndpoint(e))
	}
	return out, nil
}

func (g gatewayEndpoints) MarkServed(ctx context.Context, serviceID, endpointID string) error {
	return g.svc.MarkServed(ctx, serviceID, endpointID)
}
