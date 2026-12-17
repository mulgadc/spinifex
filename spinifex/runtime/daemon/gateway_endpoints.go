package daemon

import (
	"context"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
)

// The gateway load balancer capabilities the daemon installs.
var (
	_ ec2vpcendpoint.GatewayServices          = (*vpcendpointservice.ServiceImpl)(nil)
	_ ec2vpcendpoint.EndpointInterfaces       = (*ec2vpc.VPCServiceImpl)(nil)
	_ ec2vpcendpoint.EndpointRoutes           = (*ec2routetable.RouteTableServiceImpl)(nil)
	_ vpcendpointservice.GatewayLoadBalancers = (*elbv2domain.ELBv2ServiceImpl)(nil)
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
