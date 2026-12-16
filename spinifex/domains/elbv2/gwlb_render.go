package elbv2

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"

	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

const (
	attrDeregistrationDelay        = "deregistration_delay.timeout_seconds"
	gwlbOtherIdleTimeoutSeconds    = 120
	gwlbDefaultDeregistrationDelay = 300
)

// renderGWLBConfig builds the node configuration of a gateway load balancer
// from its listener and the GENEVE group the listener forwards to.
func renderGWLBConfig(lb *LoadBalancerRecord, listener *ListenerRecord, tg *TargetGroupRecord, served []vpcendpoint.ServedEndpoint) lbagent.GWLBConfig {
	cfg := lbagent.GWLBConfig{
		SourceIP:                   lb.VPCIP,
		TCPIdleTimeoutSeconds:      gatewayIdleTimeout(&ListenerRecord{}),
		OtherIdleTimeoutSeconds:    gwlbOtherIdleTimeoutSeconds,
		Stickiness:                 lbagent.StickinessFiveTuple,
		FailoverOnDeregistration:   FailoverNoRebalance,
		FailoverOnUnhealthy:        FailoverNoRebalance,
		DeregistrationDelaySeconds: gwlbDefaultDeregistrationDelay,
		Targets:                    []lbagent.GWLBTarget{},
		Endpoints:                  []lbagent.GWLBEndpoint{},
	}
	if listener != nil {
		cfg.TCPIdleTimeoutSeconds = gatewayIdleTimeout(listener)
	}
	// An older node has no trunk NIC; it gets one when an endpoint first binds.
	if len(served) > 0 {
		cfg.TrunkMAC = networkids.TrunkMAC(lb.LoadBalancerID)
	}
	for _, e := range served {
		cfg.Endpoints = append(cfg.Endpoints, lbagent.GWLBEndpoint{
			ID: e.ID, VLAN: e.VLAN, MAC: e.MAC, IP: e.IP, RouterMAC: e.RouterMAC, RouterIP: e.RouterIP, Available: e.Available,
		})
	}
	slices.SortFunc(cfg.Endpoints, func(a, b lbagent.GWLBEndpoint) int { return cmp.Compare(a.VLAN, b.VLAN) })
	if tg == nil {
		return cfg
	}
	attrs := DefaultTargetGroupAttributes(tg.Protocol, tg.TargetType)
	maps.Copy(attrs, tg.Attributes)
	if attrs[AttrStickinessEnabled] == "true" {
		cfg.Stickiness = lbagent.StickinessThreeTuple
		if attrs[AttrStickinessType] == StickinessSourceIPDestIP {
			cfg.Stickiness = lbagent.StickinessTwoTuple
		}
	}
	cfg.FailoverOnDeregistration = cmp.Or(attrs[AttrFailoverOnDeregistration], FailoverNoRebalance)
	cfg.FailoverOnUnhealthy = cmp.Or(attrs[AttrFailoverOnUnhealthy], FailoverNoRebalance)
	if n, err := strconv.Atoi(attrs[attrDeregistrationDelay]); err == nil {
		cfg.DeregistrationDelaySeconds = n
	}
	for _, t := range tg.Targets {
		if t.PrivateIP == "" {
			continue
		}
		cfg.Targets = append(cfg.Targets, lbagent.GWLBTarget{
			ServerName: targetServerName(tg, t),
			Address:    t.PrivateIP,
			Port:       cmp.Or(t.Port, tg.Port),
			Health:     t.HealthState,
		})
	}
	slices.SortFunc(cfg.Targets, func(a, b lbagent.GWLBTarget) int { return cmp.Compare(a.ServerName, b.ServerName) })
	return cfg
}

// storeGatewayConfig renders and stores the node configuration of a gateway
// load balancer, and returns the endpoints it names. It writes only when the
// hash moves, so the heartbeat can call it.
func (s *ELBv2ServiceImpl) storeGatewayConfig(ctx context.Context, lb *LoadBalancerRecord) ([]vpcendpoint.ServedEndpoint, error) {
	listeners, err := s.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
	if err != nil {
		return nil, fmt.Errorf("list listeners: %w", err)
	}
	var listener *ListenerRecord
	var tg *TargetGroupRecord
	if len(listeners) > 0 {
		listener = listeners[0]
		for _, a := range listener.DefaultActions {
			if a.TargetGroupArn == "" {
				continue
			}
			tg, err = s.store.replicaReads().GetTargetGroupByArn(ctx, a.TargetGroupArn)
			if err != nil {
				return nil, fmt.Errorf("get target group: %w", err)
			}
			break
		}
	}
	var served []vpcendpoint.ServedEndpoint
	if s.gatewayEndpoints != nil {
		if served, err = s.gatewayEndpoints.ServedEndpoints(ctx, lb.LoadBalancerArn); err != nil {
			return nil, fmt.Errorf("list served endpoints: %w", err)
		}
	}
	cfg := renderGWLBConfig(lb, listener, tg, served)
	text, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal gwlb config: %w", err)
	}
	var probes []HealthTargetSpec
	if tg != nil {
		probes = buildNLBHealthTargets(map[string]*TargetGroupRecord{tg.TargetGroupArn: tg})
	}
	hashed := string(text)
	if len(probes) > 0 {
		p, err := json.Marshal(probes)
		if err != nil {
			return nil, fmt.Errorf("marshal health targets: %w", err)
		}
		hashed += "\n# probes " + string(p)
	}
	hash := configCertHash(hashed, nil)
	written := false
	if _, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		if rec.ConfigHash == hash {
			return false, nil
		}
		rec.ConfigText = string(text)
		rec.ConfigHash = hash
		rec.CertFiles = nil
		rec.HealthTargets = probes
		written = true
		return true, nil
	}); err != nil {
		return nil, fmt.Errorf("persist LB: %w", err)
	}
	lb.ConfigText, lb.ConfigHash, lb.CertFiles, lb.HealthTargets = string(text), hash, nil, probes
	if written {
		slog.InfoContext(ctx, "storeGatewayConfig: config stored", "lbId", lb.LoadBalancerID, "hash", hash[:12], "targets", len(cfg.Targets), "endpoints", len(cfg.Endpoints))
	}
	return served, nil
}

// reRenderGateway re-reads a gateway load balancer and stores its node configuration.
func (s *ELBv2ServiceImpl) reRenderGateway(ctx context.Context, lbID string) error {
	lb, err := s.store.GetLoadBalancer(ctx, lbID)
	if err != nil || lb == nil {
		slog.ErrorContext(ctx, "reRenderGateway: failed to re-read load balancer", "lbId", lbID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.updateStoredConfig(ctx, lb); err != nil {
		slog.ErrorContext(ctx, "reRenderGateway: failed to update config", "lbId", lbID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// GatewayEndpoints is the endpoint capability a gateway node needs: the
// endpoints bound to it, and the record that one carries traffic.
type GatewayEndpoints interface {
	ServedEndpoints(ctx context.Context, lbArn string) ([]vpcendpoint.ServedEndpoint, error)
	MarkServed(ctx context.Context, serviceID, endpointID string) error
}

var _ GatewayEndpoints = (*vpcendpoint.ServiceImpl)(nil)

// SetGatewayEndpoints installs the endpoint capability gateway nodes serve from.
func (s *ELBv2ServiceImpl) SetGatewayEndpoints(e GatewayEndpoints) { s.gatewayEndpoints = e }

// markServedEndpoints makes a pending connection available once the node's
// probe from the endpoint address reaches the consumer subnet's router.
func (s *ELBv2ServiceImpl) markServedEndpoints(ctx context.Context, lb *LoadBalancerRecord, input *LBAgentHeartbeatInput, served []vpcendpoint.ServedEndpoint) {
	if s.gatewayEndpoints == nil || lb.InstanceID == "" || aws.StringValue(input.InstanceID) != lb.InstanceID {
		return
	}
	reached := map[string]bool{}
	for _, n := range input.NICs {
		if n != nil && aws.BoolValue(n.ProbeOK) && aws.Int64Value(n.ConsecutiveFailures) == 0 {
			reached[strings.ToLower(aws.StringValue(n.MAC))] = true
		}
	}
	for _, e := range served {
		if e.Available || !reached[strings.ToLower(e.MAC)] {
			continue
		}
		if err := s.gatewayEndpoints.MarkServed(ctx, e.ServiceID, e.EndpointID); err != nil {
			slog.WarnContext(ctx, "LBAgentHeartbeat: endpoint connection not marked available", "vpcEndpointId", e.EndpointID, "err", err)
			continue
		}
		slog.InfoContext(ctx, "gateway load balancer endpoint available", "lbId", lb.LoadBalancerID, "vpcEndpointId", e.EndpointID)
	}
}
