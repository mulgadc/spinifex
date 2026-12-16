package vpcendpointservice

import (
	"context"
	"errors"
	"slices"
)

// ServiceForEndpoint returns the service named name if consumer may connect
// to it: its owner, or an account an allowed principal names. Else nil.
func (s *ServiceImpl) ServiceForEndpoint(ctx context.Context, consumer, name string) (*ServiceRecord, error) {
	all, err := s.store.ListServices(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		if r.ServiceName != name {
			continue
		}
		if r.AccountID == consumer || slices.ContainsFunc(r.Principals, func(p Principal) bool { return allows(p.ARN, consumer) }) {
			return r, nil
		}
		return nil, nil
	}
	return nil, nil
}

// LoadBalancerFor returns the load balancer of svc that serves zone, or "".
func LoadBalancerFor(svc *ServiceRecord, zone string) string {
	for _, arn := range svc.GatewayLoadBalancerArns {
		if slices.Contains(svc.LoadBalancerZones[arn], zone) {
			return arn
		}
	}
	return ""
}

// Connect records c unless a connection of its endpoint exists, and returns
// the stored one, so a redelivered create writes nothing new.
func (s *ServiceImpl) Connect(ctx context.Context, c *ConnectionRecord) (*ConnectionRecord, error) {
	if err := s.store.CreateConnection(ctx, c); err != nil && !errors.Is(err, errExists) {
		return nil, err
	}
	return s.store.GetConnection(ctx, c.ServiceID, c.EndpointID)
}

// Connection returns the connection of endpointID to serviceID, or nil.
func (s *ServiceImpl) Connection(ctx context.Context, serviceID, endpointID string) (*ConnectionRecord, error) {
	return s.store.GetConnection(ctx, serviceID, endpointID)
}

// MarkConnectionAvailable moves an accepted connection to available once its
// endpoint carries traffic. Another state is left as it is.
func (s *ServiceImpl) MarkConnectionAvailable(ctx context.Context, serviceID, endpointID string) error {
	_, err := s.store.UpdateConnection(ctx, serviceID, endpointID, func(c *ConnectionRecord) (bool, error) {
		if c.State != ConnectionPending {
			return false, nil
		}
		c.State = ConnectionAvailable
		return true, nil
	})
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// Disconnect removes the connection of a deleted endpoint.
func (s *ServiceImpl) Disconnect(ctx context.Context, serviceID, endpointID string) error {
	return s.store.DeleteConnection(ctx, serviceID, endpointID)
}
