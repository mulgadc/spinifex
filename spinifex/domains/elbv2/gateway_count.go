package elbv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// GatewayCounts is the number of stored records that only a release at the
// gateway load balancer feature level can run or remove.
type GatewayCounts struct {
	LoadBalancers int
	TargetGroups  int
}

// CountGatewayResources counts stored gateway load balancers and GENEVE target
// groups. It reads the bucket without creating it, and a record it cannot
// decode is an error, so a rollback never reads a partial count as complete.
func CountGatewayResources(ctx context.Context, js jetstream.JetStream) (GatewayCounts, error) {
	var n GatewayCounts
	kv, err := js.KeyValue(ctx, KVBucketELBv2)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return n, nil
	}
	if err != nil {
		return n, fmt.Errorf("open %s: %w", KVBucketELBv2, err)
	}
	keys, err := kvstore.Keys(ctx, kv)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return n, fmt.Errorf("list %s: %w", KVBucketELBv2, err)
	}
	for _, key := range keys {
		lb, tg := strings.HasPrefix(key, KeyPrefixLB), strings.HasPrefix(key, KeyPrefixTG)
		if !lb && !tg {
			continue
		}
		entry, err := kv.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return GatewayCounts{}, fmt.Errorf("read %s: %w", key, err)
		}
		var rec struct {
			Type     string `json:"type"`
			Protocol string `json:"protocol"`
		}
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			return GatewayCounts{}, fmt.Errorf("decode %s: %w", key, err)
		}
		switch {
		case lb && rec.Type == LoadBalancerTypeGateway:
			n.LoadBalancers++
		case tg && rec.Protocol == ProtocolGENEVE:
			n.TargetGroups++
		}
	}
	return n, nil
}
