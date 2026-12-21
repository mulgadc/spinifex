package vpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// ListVPCSubnets returns every subnet of one VPC in an account. Any read or
// decode failure is an error, so a caller never works from a partial list.
func (s *VPCServiceImpl) ListVPCSubnets(ctx context.Context, accountID, vpcID string) ([]*SubnetRecord, error) {
	keys, err := s.subnetKV.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, fmt.Errorf("list subnet keys: %w", err)
	}
	prefix := accountID + "."
	var out []*SubnetRecord
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read subnet %s: %w", key, err)
		}
		var rec SubnetRecord
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			return nil, fmt.Errorf("decode subnet %s: %w", key, err)
		}
		if rec.VpcId == vpcID {
			out = append(out, &rec)
		}
	}
	return out, nil
}
