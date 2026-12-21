package queue

import (
	"context"
	"fmt"
)

// DeleteQueue is the DeleteQueue action: it succeeds once the durable
// deletion intent is recorded, leaving every message for background cleanup.
func (s *Store) DeleteQueue(ctx context.Context, account, region, name string) error {
	_, err := s.MarkDeleting(ctx, account, region, name)
	return err
}

// MarkDeleting records DeleteQueue's durable intent: one compare-and-swap of
// the pinned active queue to deleting with requestedAt and generation + 1.
// A queue already deleting under its current intent is returned unwritten.
func (s *Store) MarkDeleting(ctx context.Context, account, region, name string) (Record, error) {
	var pinned string
	for range updateAttempts {
		r, rev, err := s.resolveBinding(ctx, account, region, name, true)
		if err != nil {
			return Record{}, err
		}
		if pinned != "" && r.QueueID != pinned {
			return Record{}, ErrQueueDoesNotExist
		}
		pinned = r.QueueID
		if r.State == StateDeleting && r.Deletion != nil && r.Deletion.Generation == r.Generation {
			if err := r.cleanable(account, r.QueueID); err != nil {
				return Record{}, err
			}
			return r, nil
		}
		if err := settable(&r); err != nil {
			return Record{}, err
		}

		next := r
		next.State = StateDeleting
		next.Generation = r.Generation + 1
		d := Deletion{}
		if r.Deletion != nil {
			d = *r.Deletion
		}
		d.RequestedAt = s.now().UTC()
		d.Generation = next.Generation
		next.Deletion = &d
		if err := next.cleanable(account, r.QueueID); err != nil {
			return Record{}, err
		}
		enc, err := next.Encode()
		if err != nil {
			return Record{}, err
		}
		_, err = s.kv.update(ctx, recordKey(account, r.QueueID), enc, rev)
		switch {
		case err == nil:
			return next, nil
		case isConflict(err):
			continue
		}

		done, retry, uerr := s.settleDelete(ctx, account, region, name, r.QueueID, rev, err)
		if done != nil {
			return *done, nil
		}
		if !retry {
			return Record{}, uerr
		}
	}
	return Record{}, fmt.Errorf("%w: DeleteQueue %s lost %d races", ErrUnavailable, name, updateAttempts)
}

// settleDelete decides a lost-reply deletion from the pinned record, not the
// name cleanup may have reserved: deleting under its current intent succeeds;
// missing, unreadable, foreign or unmoved fails closed; other moves retry.
func (s *Store) settleDelete(ctx context.Context, account, region, name, queueID string, rev uint64, cause error) (*Record, bool, error) {
	unknown := fmt.Errorf("%w: DeleteQueue %s outcome unknown: %w", ErrUnavailable, name, cause)
	r, grev, err := s.readRecord(ctx, account, queueID)
	switch {
	case err != nil, grev == rev, r.Region != region, r.Name != name, ownedBy(&r, account) != nil:
		return nil, false, unknown
	case r.State == StateDeleting:
		if _, err := r.reuseAfter(); err != nil || r.Deletion.Generation != r.Generation {
			return nil, false, unknown
		}
		return &r, false, nil
	}
	return nil, true, nil
}
