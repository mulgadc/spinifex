package elbv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// KeyPrefixLBEngine holds whether the data-plane engine in a load balancer's VM
// is running. It is its own key so a daemon that rewrites the lbhealth record
// without knowing this state cannot drop it.
const KeyPrefixLBEngine = "lbengine."

// LBEngineRecord is the engine state that the agent in InstanceID last
// reported. A zero DownSince means the engine runs.
type LBEngineRecord struct {
	InstanceID string    `json:"instance_id"`
	DownSince  time.Time `json:"down_since,omitzero"`
}

// downFor reports whether the record says the engine of instanceID is down.
func (r *LBEngineRecord) downFor(instanceID string) bool {
	return r != nil && instanceID != "" && r.InstanceID == instanceID && !r.DownSince.IsZero()
}

// GetLBEngine returns the engine record of a load balancer, or nil when none
// has been written.
func (s *Store) GetLBEngine(ctx context.Context, lbID string) (*LBEngineRecord, error) {
	entry, err := s.kv.Get(ctx, KeyPrefixLBEngine+lbID)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var rec LBEngineRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return nil, fmt.Errorf("unmarshal lb engine: %w", err)
	}
	return &rec, nil
}

// UpdateLBEngine applies mutate to the engine record under optimistic
// concurrency, creating it when absent. mutate returns false to write nothing.
func (s *Store) UpdateLBEngine(ctx context.Context, lbID string, mutate func(*LBEngineRecord) (bool, error)) (*LBEngineRecord, error) {
	return kvstore.Update(ctx, s.kv, KeyPrefixLBEngine+lbID, kvstore.CASConfig{
		Attempts:       targetGroupCASAttempts,
		CreateIfAbsent: true,
		Exhausted: func(_ string, attempts int) error {
			return fmt.Errorf("elbv2: lb engine %s contended, CAS exhausted after %d attempts", lbID, attempts)
		},
	}, mutate)
}

// DeleteLBEngine removes the engine record of a load balancer.
func (s *Store) DeleteLBEngine(ctx context.Context, lbID string) error {
	err := s.kv.Delete(ctx, KeyPrefixLBEngine+lbID)
	if err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return err
	}
	return nil
}

// recordEngineState stores the engine state that a heartbeat reports. It writes
// only when the state changes, and only for the VM the LB record names.
func (s *ELBv2ServiceImpl) recordEngineState(ctx context.Context, lb *LoadBalancerRecord, input *LBAgentHeartbeatInput) {
	if input.EngineRunning == nil || lb.InstanceID == "" || input.InstanceID == nil || *input.InstanceID != lb.InstanceID {
		return
	}
	down := !*input.EngineRunning
	rec, err := s.store.GetLBEngine(ctx, lb.LoadBalancerID)
	if err != nil {
		slog.WarnContext(ctx, "LBAgentHeartbeat: failed to read engine state", "lbId", lb.LoadBalancerID, "err", err)
		return
	}
	if rec.downFor(lb.InstanceID) == down {
		return
	}

	now := time.Now().UTC()
	changed := false
	_, err = s.store.UpdateLBEngine(ctx, lb.LoadBalancerID, func(cur *LBEngineRecord) (bool, error) {
		changed = cur.downFor(lb.InstanceID) != down
		if !changed {
			return false, nil
		}
		// A record of another VM may be the replacement's: a heartbeat that
		// read the LB before a relaunch must not overwrite it.
		if cur.InstanceID != "" && cur.InstanceID != lb.InstanceID {
			fresh, err := s.store.GetLoadBalancer(ctx, lb.LoadBalancerID)
			if err != nil {
				return false, err
			}
			if fresh == nil || fresh.InstanceID != lb.InstanceID {
				changed = false
				return false, nil
			}
		}
		cur.InstanceID = lb.InstanceID
		cur.DownSince = time.Time{}
		if down {
			cur.DownSince = now
		}
		return true, nil
	})
	if err != nil {
		slog.WarnContext(ctx, "LBAgentHeartbeat: failed to store engine state", "lbId", lb.LoadBalancerID, "err", err)
		return
	}
	if !changed {
		return
	}
	if down {
		slog.WarnContext(ctx, "ELBv2 data-plane engine down",
			"lbArn", lb.LoadBalancerArn, "lbId", lb.LoadBalancerID, "instanceId", lb.InstanceID)
		return
	}
	slog.InfoContext(ctx, "ELBv2 data-plane engine running again",
		"lbArn", lb.LoadBalancerArn, "lbId", lb.LoadBalancerID, "instanceId", lb.InstanceID)
}

// engineDownForCurrentVM reports whether the agent in the LB's current VM last
// reported its data-plane engine down.
func (s *ELBv2ServiceImpl) engineDownForCurrentVM(ctx context.Context, r *LoadBalancerRecord) bool {
	if r.State != StateActive || r.InstanceID == "" {
		return false
	}
	rec, err := s.store.GetLBEngine(ctx, r.LoadBalancerID)
	if err != nil {
		slog.DebugContext(ctx, "lbRecordToSDK: failed to read engine state", "lbId", r.LoadBalancerID, "err", err)
		return false
	}
	return rec.downFor(r.InstanceID)
}
