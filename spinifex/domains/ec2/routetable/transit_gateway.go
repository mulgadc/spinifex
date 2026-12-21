package routetable

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aws/aws-sdk-go/service/ec2"

	ec2tgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/tgw"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// TransitGatewayLookup is the narrow Transit Gateway query route tables need:
// whether a VPC may route to a gateway, and whether such a route forwards.
type TransitGatewayLookup interface {
	RouteTarget(ctx context.Context, accountID, tgwID, vpcID string) (bool, error)
	RouteActive(ctx context.Context, accountID, tgwID, vpcID string) (bool, error)
}

var _ TransitGatewayLookup = (*ec2tgw.Store)(nil)

// SetTransitGatewayLookup installs the Transit Gateway query for routes that
// name a Transit Gateway.
func (s *RouteTableServiceImpl) SetTransitGatewayLookup(l TransitGatewayLookup) { s.tgws = l }

func transitGatewayNotFoundError(id string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidTransitGatewayIDNotFound, "The transitGateway ID '%s' does not exist.", id)
}

// transitGatewayRoute checks that the route table's VPC may route to tgwID.
func (s *RouteTableServiceImpl) transitGatewayRoute(ctx context.Context, accountID string, record *RouteTableRecord, destCidr, tgwID string) (RouteRecord, error) {
	if s.tgws == nil {
		slog.ErrorContext(ctx, "Route to a Transit Gateway with no Transit Gateway lookup installed", "transitGatewayId", tgwID)
		return RouteRecord{}, errors.New(awserrors.ErrorServerInternal)
	}
	routable, err := s.tgws.RouteTarget(ctx, accountID, tgwID, record.VpcId)
	if err != nil {
		slog.ErrorContext(ctx, "Transit Gateway route target lookup failed", "transitGatewayId", tgwID, "err", err)
		return RouteRecord{}, errors.New(awserrors.ErrorServerInternal)
	}
	if !routable {
		return RouteRecord{}, transitGatewayNotFoundError(tgwID)
	}
	return RouteRecord{DestinationCidrBlock: destCidr, TransitGatewayId: tgwID, Origin: ec2.RouteOriginCreateRoute}, nil
}

// deriveTransitGatewayStates sets each Transit Gateway route's state in
// memory: active while the gateway and the VPC's attachment are available.
func (s *RouteTableServiceImpl) deriveTransitGatewayStates(ctx context.Context, accountID string, records []*RouteTableRecord) error {
	for _, rec := range records {
		for i := range rec.Routes {
			id := rec.Routes[i].TransitGatewayId
			if id == "" {
				continue
			}
			active := false
			if s.tgws != nil {
				var err error
				if active, err = s.tgws.RouteActive(ctx, accountID, id, rec.VpcId); err != nil {
					return err
				}
			}
			rec.Routes[i].State = ec2.RouteStateBlackhole
			if active {
				rec.Routes[i].State = ec2.RouteStateActive
			}
		}
	}
	return nil
}
