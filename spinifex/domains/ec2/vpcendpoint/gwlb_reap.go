package vpcendpoint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// gwlbDeleteGrace keeps a deleted endpoint's interface for the node to stop
// serving it; the reaper also waits for network to confirm the child port is gone.
const gwlbDeleteGrace = claimGrace

// GWLBReapInterval is how often the cluster leader finishes endpoint work.
const GWLBReapInterval = 30 * time.Second

// ReapGatewayLoadBalancerEndpoints finishes what a request recorded: the
// interface, connection, tags and record of a deleted endpoint, and the
// interface and connection of a create that stopped after its record.
func (s *ServiceImpl) ReapGatewayLoadBalancerEndpoints(ctx context.Context) (int, error) {
	if s.gwlbServices == nil || s.gwlbENIs == nil {
		return 0, nil
	}
	keys, err := kvstore.Keys(ctx, s.kv)
	if err != nil {
		return 0, fmt.Errorf("list %s: %w", KVBucketVpcEndpoints, err)
	}
	n := 0
	var errs []error
	for _, key := range keys {
		if key == kvstore.VersionKey || strings.Count(key, ".") != 1 {
			continue
		}
		rec, rev, err := getJSON[EndpointRecord](ctx, s.kv, key)
		if err != nil || rec == nil || !rec.isGWLB() {
			if err != nil {
				errs = append(errs, err)
			}
			continue
		}
		var done bool
		switch {
		case rec.State == StateDeleting && s.now().Sub(rec.DeletingAt) >= gwlbDeleteGrace && (rec.NetworkInterfaceID == "" || rec.PortReleased):
			done, err = s.finishGWLBDelete(ctx, rec, rev)
		case rec.State == StateAvailable && s.now().Sub(rec.CreatedAt) >= claimGrace:
			done, err = s.finishGWLBCreate(ctx, rec)
		}
		if err != nil {
			slog.WarnContext(ctx, "gateway load balancer endpoint reaper skipped an endpoint", "vpcEndpointId", rec.ID, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", rec.ID, err))
		}
		if done {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// finishGWLBDelete removes the interface first, while the connection still
// fences it, then the connection and its VLAN, then the record.
func (s *ServiceImpl) finishGWLBDelete(ctx context.Context, rec *EndpointRecord, rev uint64) (bool, error) {
	if rec.NetworkInterfaceID != "" {
		if err := s.gwlbENIs.DeleteEndpointInterface(ctx, rec.AccountID, rec.NetworkInterfaceID, AttachmentID(rec.ConnectionID)); err != nil {
			return false, fmt.Errorf("delete interface %s: %w", rec.NetworkInterfaceID, err)
		}
	}
	if err := s.gwlbServices.Disconnect(ctx, rec.ServiceID, rec.ID); err != nil {
		return false, fmt.Errorf("disconnect: %w", err)
	}
	if err := s.finishDelete(ctx, rec, rev); err != nil {
		return false, err
	}
	slog.InfoContext(ctx, "VPC endpoint deleted", "vpcEndpointId", rec.ID)
	return true, nil
}

// finishGWLBCreate repeats the once-only writes of a create whose request
// failed after the record. A service that is gone leaves it as it is.
func (s *ServiceImpl) finishGWLBCreate(ctx context.Context, rec *EndpointRecord) (bool, error) {
	conn, err := s.gwlbServices.Connection(ctx, rec.ServiceID, rec.ID)
	if err != nil || conn != nil {
		return false, err
	}
	service, err := s.gwlbServices.ServiceForEndpoint(ctx, rec.AccountID, rec.PrincipalARN, rec.ServiceName)
	if err != nil || service == nil || service.ServiceID != rec.ServiceID {
		return false, err
	}
	if _, err := s.finishGWLB(ctx, rec, service); err != nil {
		return false, err
	}
	slog.InfoContext(ctx, "VPC endpoint create finished", "vpcEndpointId", rec.ID)
	return true, nil
}

// GWLBReaper runs ReapGatewayLoadBalancerEndpoints at most once per GWLBReapInterval.
type GWLBReaper struct {
	svc *ServiceImpl

	mu   sync.Mutex
	last time.Time
}

// NewGWLBReaper returns the gateway load balancer endpoint reaper for the cluster-wide GC.
func (s *ServiceImpl) NewGWLBReaper() *GWLBReaper { return &GWLBReaper{svc: s} }

func (r *GWLBReaper) Class() string { return "vpc-endpoint-gwlb" }

func (r *GWLBReaper) Sweep(ctx context.Context) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.svc.now()
	if !r.last.IsZero() && now.Sub(r.last) < GWLBReapInterval {
		return 0, nil
	}
	n, err := r.svc.ReapGatewayLoadBalancerEndpoints(ctx)
	if err == nil {
		r.last = now
	}
	return n, err
}
