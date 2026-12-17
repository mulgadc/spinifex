package elbv2

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// SetEndpointServiceLookup installs the check that tells whether a claiming
// endpoint service still exists. Without it every claim is held.
func (s *ELBv2ServiceImpl) SetEndpointServiceLookup(exists func(ctx context.Context, serviceID string) (bool, error)) {
	s.endpointServiceExists = exists
}

// GatewayClaimGrace is how long a claim holds before its service is written.
// A create that cannot publish its service within half of it gives up.
const GatewayClaimGrace = 2 * time.Minute

func (s *ELBv2ServiceImpl) claimNow() time.Time {
	if s.claimClock != nil {
		return s.claimClock()
	}
	return time.Now()
}

// claimHeld reports whether the claim on lb still blocks another holder: its
// service exists, or its create can still write the service.
func (s *ELBv2ServiceImpl) claimHeld(ctx context.Context, lb *LoadBalancerRecord) (bool, error) {
	if lb.EndpointServiceID == "" {
		return false, nil
	}
	if s.endpointServiceExists == nil {
		return true, nil
	}
	exists, err := s.endpointServiceExists(ctx, lb.EndpointServiceID)
	if err != nil || exists {
		return exists, err
	}
	return s.claimNow().Sub(lb.EndpointServiceClaimedAt) < GatewayClaimGrace, nil
}

var errGatewayClaimed = errors.New("elbv2: gateway load balancer held by another endpoint service")

// ClaimGateway lets serviceID hold accountID's active gateway load balancer
// lbArn, and returns the zones of the load balancer.
func (s *ELBv2ServiceImpl) ClaimGateway(ctx context.Context, accountID, lbArn, serviceID string) (map[string]string, error) {
	lb, err := s.store.GetLoadBalancerByArn(ctx, lbArn)
	if err != nil {
		slog.ErrorContext(ctx, "ClaimGateway: failed to get LB", "arn", lbArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || lb.AccountID != accountID || lb.Type != LoadBalancerTypeGateway {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Gateway Load Balancer '%s' was not found.", lbArn)
	}
	if lb.State != StateActive {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Gateway Load Balancer '%s' is not active.", lbArn)
	}
	held, err := s.claimHeld(ctx, lb)
	if err != nil {
		slog.ErrorContext(ctx, "ClaimGateway: failed to read the claiming service", "arn", lbArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	prior := lb.EndpointServiceID
	updated, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(r *LoadBalancerRecord) (bool, error) {
		if r.EndpointServiceID == serviceID {
			return false, nil
		}
		// A claim that changed after the read is decided again on the next request.
		if r.EndpointServiceID != "" && (held || r.EndpointServiceID != prior) {
			return false, errGatewayClaimed
		}
		r.EndpointServiceID = serviceID
		r.EndpointServiceClaimedAt = s.claimNow().UTC()
		return true, nil
	})
	switch {
	case errors.Is(err, errGatewayClaimed):
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter,
			"LBs are already associated with another VPC Endpoint Service Configuration: %s", lbArn)
	case errors.Is(err, ErrLoadBalancerNotFound):
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Gateway Load Balancer '%s' was not found.", lbArn)
	case err != nil:
		slog.ErrorContext(ctx, "ClaimGateway: failed to store the claim", "arn", lbArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	zones := make(map[string]string, len(updated.AvailZones))
	for _, az := range updated.AvailZones {
		zones[az.ZoneName] = az.SubnetId
	}
	return zones, nil
}

// ReleaseGateway drops serviceID's claim on lbArn. A load balancer that is
// gone or held by another service is left as it is.
func (s *ELBv2ServiceImpl) ReleaseGateway(ctx context.Context, accountID, lbArn, serviceID string) error {
	lb, err := s.store.GetLoadBalancerByArn(ctx, lbArn)
	if err != nil {
		return err
	}
	if lb == nil || lb.AccountID != accountID {
		return nil
	}
	_, err = s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(r *LoadBalancerRecord) (bool, error) {
		if r.EndpointServiceID != serviceID {
			return false, nil
		}
		r.EndpointServiceID = ""
		r.EndpointServiceClaimedAt = time.Time{}
		return true, nil
	})
	if errors.Is(err, ErrLoadBalancerNotFound) {
		return nil
	}
	return err
}
