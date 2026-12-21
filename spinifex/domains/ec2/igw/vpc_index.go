package igw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats.go/jetstream"
)

// KVBucketIGWByVPC maps an account's VPC to the gateway attached to it, so a
// request can find the gateway with one read instead of a bucket scan.
const KVBucketIGWByVPC = "spinifex-igw-by-vpc"

// backfillRetryInterval is the wait between two backfill attempts after one fails.
const backfillRetryInterval = 30 * time.Second

type backfillFunc func(ctx context.Context, igwKV, idxKV jetstream.KeyValue) error

// ErrIndexNotReady is returned by AttachedToVPC until the backfill is complete.
var ErrIndexNotReady error = indexNotReadyError{}

type indexNotReadyError struct{}

func (indexNotReadyError) Error() string { return "IGW index is not complete" }

// IndexNotReady lets a consumer find the refusal without this package.
func (indexNotReadyError) IndexNotReady() bool { return true }

// startBackfill indexes the gateways attached before the index existed. A
// failure does not stop the service: it retries in the background, and
// AttachedToVPC refuses with ErrIndexNotReady until the index is complete.
func (s *IGWServiceImpl) startBackfill(ctx context.Context, backfill backfillFunc, every time.Duration) {
	err := backfill(ctx, s.igwKV, s.vpcIdxKV)
	if err == nil {
		s.indexed.Store(true)
		return
	}
	slog.WarnContext(ctx, "IGW index backfill failed, retrying in the background",
		"bucket", KVBucketIGWByVPC, "retry_ms", otelsetup.Millis(every), "err", err)
	go s.retryBackfill(ctx, backfill, every)
}

func (s *IGWServiceImpl) retryBackfill(ctx context.Context, backfill backfillFunc, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := backfill(ctx, s.igwKV, s.vpcIdxKV); err != nil {
			slog.WarnContext(ctx, "IGW index backfill failed again", "bucket", KVBucketIGWByVPC, "err", err)
			continue
		}
		s.indexed.Store(true)
		slog.InfoContext(ctx, "IGW index backfill complete", "bucket", KVBucketIGWByVPC)
		return
	}
}

// indexAttach names igwID as the gateway of vpcID. It runs before the record
// write, so no attached record is missing from the index. A stale entry is
// harmless: AttachedToVPC checks the record it names.
func (s *IGWServiceImpl) indexAttach(ctx context.Context, accountID, vpcID, igwID string) error {
	if _, err := s.vpcIdxKV.Put(ctx, kvstore.AccountKey(accountID, vpcID), []byte(igwID)); err != nil {
		return fmt.Errorf("index IGW %s for %s: %w", igwID, vpcID, err)
	}
	return nil
}

// indexDetach removes the entry for vpcID after the record write, and only
// while the entry still names igwID.
func (s *IGWServiceImpl) indexDetach(ctx context.Context, accountID, vpcID, igwID string) {
	key := kvstore.AccountKey(accountID, vpcID)
	entry, err := s.vpcIdxKV.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return
	}
	if err == nil && string(entry.Value()) != igwID {
		return
	}
	if err == nil {
		err = s.vpcIdxKV.Delete(ctx, key, jetstream.LastRevision(entry.Revision()))
	}
	if err != nil && !kvstore.IsRevisionConflict(err) {
		slog.WarnContext(ctx, "DetachInternetGateway: stale VPC index entry stays", "internetGatewayId", igwID, "vpcId", vpcID, "err", err)
	}
}

// AttachedToVPC reports whether a gateway record names vpcID. A requested
// attachment that vpcd has not confirmed counts, as in AttachmentIntent.
// Until the backfill is complete, it refuses with ErrIndexNotReady.
func (s *IGWServiceImpl) AttachedToVPC(ctx context.Context, accountID, vpcID string) (bool, error) {
	if !s.indexed.Load() {
		return false, ErrIndexNotReady
	}
	entry, err := s.vpcIdxKV.Get(ctx, kvstore.AccountKey(accountID, vpcID))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read IGW index for %s: %w", vpcID, err)
	}
	recEntry, err := s.igwKV.Get(ctx, kvstore.AccountKey(accountID, string(entry.Value())))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read IGW %s: %w", entry.Value(), err)
	}
	var record IGWRecord
	if err := json.Unmarshal(recEntry.Value(), &record); err != nil {
		return false, fmt.Errorf("decode IGW %s: %w", entry.Value(), err)
	}
	return record.VpcId == vpcID, nil
}

// backfillVPCIndex adds the entries for gateways attached before the index
// existed. It never overwrites an entry, so a racing attach keeps its own.
func backfillVPCIndex(ctx context.Context, igwKV, idxKV jetstream.KeyValue) error {
	keys, err := igwKV.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("list IGW keys: %w", err)
	}
	var all []string
	for k := range keys.Keys() {
		all = append(all, k)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, key := range all {
		if key == kvstore.VersionKey {
			continue
		}
		accountID, _, ok := strings.Cut(key, ".")
		if !ok {
			continue
		}
		entry, err := igwKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read IGW %s: %w", key, err)
		}
		var record IGWRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "IGW index backfill: malformed record skipped", "key", key, "err", err)
			continue
		}
		if record.VpcId == "" {
			continue
		}
		_, err = idxKV.Create(ctx, kvstore.AccountKey(accountID, record.VpcId), []byte(record.InternetGatewayId))
		if err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
			return fmt.Errorf("index IGW %s: %w", key, err)
		}
	}
	return nil
}
