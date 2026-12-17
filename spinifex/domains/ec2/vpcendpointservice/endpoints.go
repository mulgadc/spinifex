package vpcendpointservice

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
)

var serviceIDPattern = regexp.MustCompile(`^vpce-svc-[0-9a-f]{17}$`)

// ServiceForEndpoint returns the service named name if principal, in account
// consumer, may connect to it: its owner, or an allowed principal. Else nil.
func (s *ServiceImpl) ServiceForEndpoint(ctx context.Context, consumer, principal, name string) (*ServiceRecord, error) {
	r, err := s.serviceNamed(ctx, name)
	if err != nil || r == nil || !visibleTo(r, consumer, principal) {
		return nil, err
	}
	return r, nil
}

// serviceNamed returns the service named name, or nil. The name ends in the
// service ID, so one keyed read resolves it.
func (s *ServiceImpl) serviceNamed(ctx context.Context, name string) (*ServiceRecord, error) {
	id := name[strings.LastIndexByte(name, '.')+1:]
	if !serviceIDPattern.MatchString(id) {
		return nil, nil
	}
	r, err := s.store.GetService(ctx, id)
	if err != nil || r == nil || r.ServiceName != name {
		return nil, err
	}
	return r, nil
}

// LoadBalancerFor returns the load balancer of svc that serves zone and its
// node's subnet, or "".
func LoadBalancerFor(svc *ServiceRecord, zone string) (arn, subnet string) {
	for _, arn := range svc.GatewayLoadBalancerArns {
		if subnet, ok := svc.LoadBalancerSubnets[arn][zone]; ok {
			return arn, subnet
		}
	}
	return "", ""
}

// Connect records c, with a VLAN on its node's trunk, unless a connection of
// its endpoint exists, and returns the stored one, so a redelivered create
// writes nothing new.
func (s *ServiceImpl) Connect(ctx context.Context, c *ConnectionRecord) (*ConnectionRecord, error) {
	stored, err := s.store.GetConnection(ctx, c.ServiceID, c.EndpointID)
	if err != nil || stored != nil {
		return stored, err
	}
	if len(c.GatewayLoadBalancerArns) == 1 && c.VLAN == 0 {
		if c.VLAN, err = s.store.claimVLAN(ctx, c.GatewayLoadBalancerArns[0], c.ConnectionID); err != nil {
			return nil, err
		}
	}
	err = s.store.CreateConnection(ctx, c)
	if errors.Is(err, errExists) {
		s.dropVLAN(ctx, c)
		return s.store.GetConnection(ctx, c.ServiceID, c.EndpointID)
	}
	if err != nil {
		s.dropVLAN(ctx, c)
		return nil, err
	}
	return c, nil
}

// dropVLAN releases c's tag; a failure leaves a tag that names no connection.
func (s *ServiceImpl) dropVLAN(ctx context.Context, c *ConnectionRecord) {
	if c.VLAN == 0 || len(c.GatewayLoadBalancerArns) != 1 {
		return
	}
	if err := s.store.releaseVLAN(ctx, c.GatewayLoadBalancerArns[0], c.VLAN, c.ConnectionID); err != nil {
		slog.WarnContext(ctx, "VPC endpoint connection VLAN release failed", "vpcEndpointId", c.EndpointID, "vlan", c.VLAN, "err", err)
	}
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

// Disconnect removes the connection of a deleted endpoint, then its VLAN.
func (s *ServiceImpl) Disconnect(ctx context.Context, serviceID, endpointID string) error {
	c, err := s.store.GetConnection(ctx, serviceID, endpointID)
	if err != nil || c == nil {
		return err
	}
	if err := s.store.DeleteConnection(ctx, serviceID, endpointID); err != nil {
		return err
	}
	s.dropVLAN(ctx, c)
	return nil
}

// LoadBalancerConnections returns the connections bound to a node of lbArn:
// accepted, not yet removed, with a VLAN on its trunk.
func (s *ServiceImpl) LoadBalancerConnections(ctx context.Context, lbArn string) ([]*ConnectionRecord, error) {
	services, err := s.store.ListServices(ctx)
	if err != nil {
		return nil, err
	}
	var out []*ConnectionRecord
	for _, svc := range services {
		if _, ok := svc.LoadBalancerSubnets[lbArn]; !ok {
			continue
		}
		conns, err := s.store.ListConnections(ctx, svc.ServiceID)
		if err != nil {
			return nil, err
		}
		for _, c := range conns {
			if (c.State == ConnectionPending || c.State == ConnectionAvailable) && c.VLAN > 0 &&
				len(c.GatewayLoadBalancerArns) == 1 && c.GatewayLoadBalancerArns[0] == lbArn {
				out = append(out, c)
			}
		}
	}
	return out, nil
}
