package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	"github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/reconciler"
	"github.com/nats-io/nats.go/jetstream"
)

// Retained reasons a deleting queue records while its cleanup cannot finish.
const (
	RetainedStoreUnavailable = "store-unavailable"
	RetainedCountNotZero     = "count-not-zero"
)

// Defaults for Cleaner.
const (
	DefaultDiscoveryLimit = 30 * time.Second
	DefaultAttemptLimit   = 30 * time.Second
	DefaultCleanupResync  = time.Minute
)

// retainLimit bounds recording why a queue is retained, on a budget of its own
// so an attempt that ran out of time can still record it.
const retainLimit = 5 * time.Second

// Purger removes and counts a queue's messages and state.
type Purger interface {
	DeleteNamespace(ctx context.Context, ns message.Namespace) error
	Count(ctx context.Context, ns message.Namespace) (message.Usage, error)
}

// Cleaner purges a deleting queue once its name reservation has passed, then
// removes its record; the reserved binding stays until a new queue takes the
// name. A send delayed past the purge can leave data under the removed ID.
type Cleaner struct {
	Queues   *Store
	Messages Purger
	// DiscoveryLimit bounds one listing of queue records; zero is the default.
	DiscoveryLimit time.Duration
	// AttemptLimit bounds the store calls for one queue; zero is the default.
	AttemptLimit time.Duration
	// ErrorRetry is how soon a failed queue or listing is retried; zero is
	// the reconciler's default.
	ErrorRetry time.Duration
	// Resync bounds how long a pass waits with nothing changed; zero is the
	// default.
	Resync time.Duration
}

// Run cleans on every change to the queue bucket and every resync until ctx
// ends, never running two passes at once.
func (c *Cleaner) Run(ctx context.Context) {
	resync := c.Resync
	if resync <= 0 {
		resync = DefaultCleanupResync
	}
	reconciler.Run(ctx, reconciler.Config{
		Name:      "sqs-queue-cleanup",
		Sources:   []reconciler.Source{reconciler.Fixed(c.Queues.watch, ">")},
		Reconcile: c.Pass,
		Resync:    resync,
	})
}

// Pass cleans every deleting queue once. A listing that fails or is cut
// short cleans nothing; one queue's failure is logged and the rest proceed.
func (c *Cleaner) Pass(ctx context.Context) (time.Duration, error) {
	listCtx, cancel := context.WithTimeout(ctx, limitOr(c.DiscoveryLimit, DefaultDiscoveryLimit))
	keys, err := c.Queues.kv.keys(listCtx, "q.>")
	cancel()
	if err != nil {
		return c.retry(), fmt.Errorf("%w: list queue records: %w", ErrUnavailable, err)
	}
	var revisit time.Duration
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		account, queueID, ok := splitRecordKey(key)
		if !ok {
			slog.WarnContext(ctx, "SQS cleanup: skipping a malformed queue record key", "key", key)
			continue
		}
		next, err := c.clean(ctx, account, queueID)
		if err != nil {
			slog.WarnContext(ctx, "SQS cleanup: queue not cleaned; retrying", "sqs.queue_id", queueID, "cloud.account.id", account, "err", err)
			next = c.retry()
		}
		revisit = reconciler.Earliest(revisit, next)
	}
	return revisit, nil
}

func (c *Cleaner) retry() time.Duration { return limitOr(c.ErrorRetry, reconciler.DefaultErrorRetry) }

func limitOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// splitRecordKey parses q.<account>.<queueId>.
func splitRecordKey(key string) (account, queueID string, ok bool) {
	parts := strings.Split(key, ".")
	if len(parts) != 3 || parts[0] != "q" || !accountPattern.MatchString(parts[1]) || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// clean advances one queue: it reserves the name, waits out the reservation,
// purges, counts, and removes the record read, all within one attempt limit.
// It returns when the queue next needs a pass.
func (c *Cleaner) clean(ctx context.Context, account, queueID string) (time.Duration, error) {
	attempt, cancel := context.WithTimeout(ctx, limitOr(c.AttemptLimit, DefaultAttemptLimit))
	defer cancel()
	r, rev, err := c.Queues.readRecord(attempt, account, queueID)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return 0, nil
	case err != nil:
		return 0, err
	case r.State != StateDeleting:
		return 0, nil
	}
	if err := r.cleanable(account, queueID); err != nil {
		return 0, err
	}
	if err := c.Queues.Reserve(attempt, account, queueID); err != nil {
		return 0, c.retain(ctx, &r, rev, RetainedStoreUnavailable, err)
	}
	if wait := r.Deletion.RequestedAt.Add(ReservationPeriod).Sub(c.Queues.now()); wait > 0 {
		return wait, nil
	}
	ns := r.Namespace()
	if err := c.Messages.DeleteNamespace(attempt, ns); err != nil {
		return 0, c.retain(ctx, &r, rev, RetainedStoreUnavailable, err)
	}
	usage, err := c.Messages.Count(attempt, ns)
	if err != nil {
		return 0, c.retain(ctx, &r, rev, RetainedStoreUnavailable, err)
	}
	if usage != (message.Usage{}) {
		return 0, c.retain(ctx, &r, rev, RetainedCountNotZero,
			fmt.Errorf("%d messages and %d states remain", usage.Messages, usage.States))
	}
	if err := c.Queues.kv.delete(attempt, recordKey(account, queueID), rev); err != nil {
		return 0, c.retain(ctx, &r, rev, RetainedStoreUnavailable,
			fmt.Errorf("%w: remove the record of queue %s: %w", ErrUnavailable, queueID, err))
	}
	return 0, nil
}

// cleanable refuses a deleting record that does not prove the deletion of
// the queue it was listed under, so it never authorizes another's purge.
func (r *Record) cleanable(account, queueID string) error {
	d := r.Deletion
	switch {
	case r.V < 1 || r.V > RecordVersion:
		return fmt.Errorf("%w: queue %s record has unsupported schema version %d", ErrUnavailable, queueID, r.V)
	case r.Account != account || r.QueueID != queueID ||
		validIdentity(r.Account, r.Region) != nil || ValidateName(r.Name) != nil:
		return fmt.Errorf("%w: queue %s record identity is inconsistent", ErrUnavailable, queueID)
	case r.Namespace().Validate() != nil:
		return fmt.Errorf("%w: queue %s record has an invalid namespace", ErrUnavailable, queueID)
	case d == nil || d.RequestedAt.IsZero() || d.Generation != r.Generation:
		return fmt.Errorf("%w: queue %s has no deletion intent for its current generation", ErrUnavailable, queueID)
	}
	return nil
}

// retain records why cleanup stopped by compare-and-swap at the revision read.
// An unchanged reason is not rewritten, so the watch is not woken by the
// loop's own retries.
func (c *Cleaner) retain(ctx context.Context, r *Record, rev uint64, reason string, cause error) error {
	if r.Deletion.RetainedReason != reason {
		ctx, cancel := context.WithTimeout(ctx, retainLimit)
		defer cancel()
		next := *r
		d := *r.Deletion
		d.RetainedReason, d.LastCheck = reason, c.Queues.now().UTC()
		next.Deletion = &d
		enc, err := next.Encode()
		if err == nil {
			_, err = c.Queues.kv.update(ctx, recordKey(r.Account, r.QueueID), enc, rev)
		}
		if err != nil {
			slog.WarnContext(ctx, "SQS cleanup: could not record why a queue is retained", "sqs.queue_id", r.QueueID, "cloud.account.id", r.Account, "reason", reason, "err", err)
			if cause == nil {
				return fmt.Errorf("%w: record cleanup of queue %s: %w", ErrUnavailable, r.QueueID, err)
			}
		}
	}
	return cause
}
