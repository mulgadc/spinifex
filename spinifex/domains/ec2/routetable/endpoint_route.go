package routetable

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/aws/aws-sdk-go/service/ec2"

	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// EndpointTargets reads the endpoint a VpcEndpointId route names. A missing
// endpoint is (nil, nil).
type EndpointTargets interface {
	RouteTarget(ctx context.Context, accountID, id string) (*ec2vpcendpoint.RouteTarget, error)
}

var (
	_ EndpointTargets               = (*ec2vpcendpoint.ServiceImpl)(nil)
	_ ec2vpcendpoint.EndpointRoutes = (*RouteTableServiceImpl)(nil)
)

// SetEndpointRoutes installs the endpoint query for routes that name a gateway
// load balancer endpoint.
func (s *RouteTableServiceImpl) SetEndpointRoutes(targets EndpointTargets) {
	s.vpceTargets = targets
}

// endpointAvailable is the endpoint state in which its routes forward.
const endpointAvailable = "available"

func endpointNotFoundError(id string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidVpcEndpointIdNotFound, "The vpcEndpoint ID '%s' does not exist", id)
}

// endpointRoute checks that vpceID is an available gateway load balancer
// endpoint in the route table's VPC.
func (s *RouteTableServiceImpl) endpointRoute(ctx context.Context, accountID string, record *RouteTableRecord, vpceID string) (RouteRecord, error) {
	if s.vpceTargets == nil {
		return RouteRecord{}, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	target, err := s.vpceTargets.RouteTarget(ctx, accountID, vpceID)
	if err != nil {
		slog.ErrorContext(ctx, "Endpoint route target lookup failed", "vpcEndpointId", vpceID, "err", err)
		return RouteRecord{}, errors.New(awserrors.ErrorServerInternal)
	}
	switch {
	case target == nil:
		return RouteRecord{}, endpointNotFoundError(vpceID)
	case !target.GatewayLoadBalancer:
		return RouteRecord{}, errors.New(awserrors.ErrorInvalidParameterValue)
	case target.VpcID != record.VpcId:
		// AWS names the endpoint's interface: the route is a route to it.
		return RouteRecord{}, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"route table %s and interface interface-%s belong to different networks", record.RouteTableId, strings.TrimPrefix(target.NetworkInterfaceID, "eni-"))
	case target.State != endpointAvailable:
		return RouteRecord{}, awserrors.Errorf(awserrors.ErrorRouteNotSupported,
			"Route table contains unsupported route target: %s. VPC Endpoints of this type cannot be used as route targets.", vpceID)
	}
	return RouteRecord{VpcEndpointId: vpceID, Origin: ec2.RouteOriginCreateRoute}, nil
}

// deriveEndpointStates sets each endpoint route's state in memory: active
// while its endpoint is available in the table's VPC. Each ID is read once.
func (s *RouteTableServiceImpl) deriveEndpointStates(ctx context.Context, accountID string, records []*RouteTableRecord) error {
	targets := map[string]*ec2vpcendpoint.RouteTarget{}
	for _, rec := range records {
		for i := range rec.Routes {
			r := &rec.Routes[i]
			if r.VpcEndpointId == "" {
				continue
			}
			r.State = ec2.RouteStateBlackhole
			if s.vpceTargets == nil {
				continue
			}
			t, seen := targets[r.VpcEndpointId]
			if !seen {
				var err error
				if t, err = s.vpceTargets.RouteTarget(ctx, accountID, r.VpcEndpointId); err != nil {
					return err
				}
				targets[r.VpcEndpointId] = t
			}
			if t != nil && t.VpcID == rec.VpcId && t.State == endpointAvailable {
				r.State = ec2.RouteStateActive
			}
		}
	}
	return nil
}

// EndpointRouted reports whether a route of vpcID names endpointID.
func (s *RouteTableServiceImpl) EndpointRouted(ctx context.Context, accountID, vpcID, endpointID string) (bool, error) {
	tables, err := s.allRouteTablesForVPC(ctx, accountID, vpcID)
	if err != nil {
		return false, err
	}
	for _, t := range tables {
		for _, r := range t.Routes {
			if r.VpcEndpointId == endpointID {
				return true, nil
			}
		}
	}
	return false, nil
}
