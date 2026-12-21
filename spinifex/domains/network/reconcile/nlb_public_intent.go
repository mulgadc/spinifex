package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/nats-io/nats.go/jetstream"
)

// NLBPublicSpec is one public address of a network load balancer, held by the
// gateway of its VPC.
type NLBPublicSpec struct {
	VPCID          string
	LoadBalancerID string
	// Owner is the allocation ID the pool binding of the address carries: the
	// Elastic IP allocation, or the owner token of a pool address.
	Owner string
}

// loadNLBPublic adds each public address of a load balancer that is not
// deleting and whose rows are applied, so the address moves to the gateway
// only after the rows that serve it are in.
func loadNLBPublic(ctx context.Context, js jetstream.JetStream, localVPCs map[string]struct{}, out map[string]NLBPublicSpec, skips *skipLog) error {
	intents, ok, err := openBucket(ctx, js, networkv1.NLBIntentBucket, skips)
	if err != nil || !ok {
		return err
	}
	applied, ok, err := openBucket(ctx, js, networkv1.NLBAppliedBucket, skips)
	if err != nil || !ok {
		return err
	}
	keys, err := intents.Keys(ctx)
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list NLB intent keys: %w", err)
	}
	for _, key := range keys {
		if keyIsVersion(key) {
			continue
		}
		var in networkv1.NLBIntent
		if !readNLBRecord(ctx, intents, key, &in, skips) {
			continue
		}
		if in.FormatVersion != networkv1.NLBIntentFormatVersion || in.LoadBalancerID != key {
			slog.Debug("reconcile/intent: NLB intent unusable", "key", key, "format_version", in.FormatVersion)
			skips.add(key)
			continue
		}
		if in.Deleting || foreign(localVPCs, in.VpcID) {
			continue
		}
		var rec networkv1.NLBApplied
		if !readNLBRecord(ctx, applied, key, &rec, skips) || rec.Absent || rec.VpcID != in.VpcID {
			continue
		}
		for _, m := range in.Mappings {
			// An address with no owner to check is never bound: a stale pass
			// could mark a reallocated address.
			if m.PublicVIP == "" || m.PublicOwner == "" || !validAddr(m.PublicVIP) {
				continue
			}
			out[m.PublicVIP] = NLBPublicSpec{VPCID: in.VpcID, LoadBalancerID: in.LoadBalancerID, Owner: m.PublicOwner}
		}
	}
	return nil
}

// readNLBRecord decodes the record at key into v. A missing key is false; a
// record that does not decode is false and makes intent incomplete.
func readNLBRecord(ctx context.Context, kv jetstream.KeyValue, key string, v any, skips *skipLog) bool {
	entry, err := kv.Get(ctx, key)
	if err != nil {
		if !errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.Debug("reconcile/intent: NLB record unreadable", "key", key, "err", err)
			skips.add(key)
		}
		return false
	}
	if err := json.Unmarshal(entry.Value(), v); err != nil {
		slog.Debug("reconcile/intent: NLB record unmarshal failed", "key", key, "err", err)
		skips.add(key)
		return false
	}
	return true
}
