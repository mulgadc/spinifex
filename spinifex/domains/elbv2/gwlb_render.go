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

	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

const (
	attrDeregistrationDelay        = "deregistration_delay.timeout_seconds"
	gwlbOtherIdleTimeoutSeconds    = 120
	gwlbDefaultDeregistrationDelay = 300
)

// renderGWLBConfig builds the node configuration of a gateway load balancer
// from its listener and the GENEVE group the listener forwards to.
func renderGWLBConfig(lb *LoadBalancerRecord, listener *ListenerRecord, tg *TargetGroupRecord) lbagent.GWLBConfig {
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
// load balancer. It writes only when the hash moves, so the heartbeat can call it.
func (s *ELBv2ServiceImpl) storeGatewayConfig(ctx context.Context, lb *LoadBalancerRecord) error {
	listeners, err := s.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
	if err != nil {
		return fmt.Errorf("list listeners: %w", err)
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
				return fmt.Errorf("get target group: %w", err)
			}
			break
		}
	}
	cfg := renderGWLBConfig(lb, listener, tg)
	text, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal gwlb config: %w", err)
	}
	var probes []HealthTargetSpec
	if tg != nil {
		probes = buildNLBHealthTargets(map[string]*TargetGroupRecord{tg.TargetGroupArn: tg})
	}
	hashed := string(text)
	if len(probes) > 0 {
		p, err := json.Marshal(probes)
		if err != nil {
			return fmt.Errorf("marshal health targets: %w", err)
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
		return fmt.Errorf("persist LB: %w", err)
	}
	lb.ConfigText, lb.ConfigHash, lb.CertFiles, lb.HealthTargets = string(text), hash, nil, probes
	if written {
		slog.InfoContext(ctx, "storeGatewayConfig: config stored", "lbId", lb.LoadBalancerID, "hash", hash[:12], "targets", len(cfg.Targets))
	}
	return nil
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
