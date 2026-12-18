package releasebuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// LegacyLevelKey is the record a release from before Key read at start. It
// refuses a level above the one it supports, which was at most 5.
const LegacyLevelKey = "feature-level"

// FenceLevel is the level that refuses every such release.
const FenceLevel = 6

const fenceAttempts = 16

// Fence raises the legacy level record to FenceLevel, keeping its other
// fields, so an older daemon or vpcd refuses to start. A level already at or
// above it is left as it is.
func (s *Store) Fence(ctx context.Context) error {
	var lastErr error
	for range fenceAttempts {
		rec := map[string]json.RawMessage{}
		var rev uint64
		e, err := s.kv.Get(ctx, LegacyLevelKey)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
		case err != nil:
			return fmt.Errorf("read %s: %w", LegacyLevelKey, err)
		default:
			if err := json.Unmarshal(e.Value(), &rec); err != nil {
				return fmt.Errorf("decode %s: %w", LegacyLevelKey, err)
			}
			rev = e.Revision()
		}
		var level int
		if raw, ok := rec["level"]; ok {
			if err := json.Unmarshal(raw, &level); err != nil {
				return fmt.Errorf("decode %s level: %w", LegacyLevelKey, err)
			}
		}
		if level >= FenceLevel {
			return nil
		}
		rec["level"] = json.RawMessage(strconv.Itoa(FenceLevel))
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if rev == 0 {
			_, err = s.kv.Create(ctx, LegacyLevelKey, data)
		} else {
			_, err = s.kv.Update(ctx, LegacyLevelKey, data, rev)
		}
		if err == nil {
			return nil
		}
		if !kvstore.IsRevisionConflict(err) {
			return fmt.Errorf("write %s: %w", LegacyLevelKey, err)
		}
		lastErr = err
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return fmt.Errorf("write %s: contended: %w", LegacyLevelKey, lastErr)
}
