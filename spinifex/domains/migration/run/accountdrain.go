package run

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/nats-io/nats.go/jetstream"
)

// Reasons that hold an account drain.
const (
	BlockDraining       = "draining"
	BlockOwnerUnknown   = "owner-unknown"
	BlockNotCleared     = "admission-not-cleared"
	BlockSessionHeld    = "session-held"
	BlockUnreadable     = "record-unreadable"
	BlockCopyRunning    = "copy-running"
	BlockExportUnclosed = "unpublish-unconfirmed"
)

// DrainBlocker is one item that holds the drain, and the key that shows it.
type DrainBlocker struct {
	Reason string
	Key    string
}

// DrainReport is the result of one drain pass. Done is true only when no
// work of the account can still write.
type DrainReport struct {
	Done    bool
	Blocked []DrainBlocker
	Marked  int
	Cleared int
}

// AccountDrain stops the migration work of a sealed account. It changes
// nothing unless the account's seal and IAM name the caller's operation and
// fence, and it reports what is still running instead of guessing.
type AccountDrain struct {
	Store  *Store
	Sealer *accounttermination.Sealer
	Census *accounttermination.Census
	Now    func() time.Time
}

func (d *AccountDrain) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Drain runs one pass: it clears the admissions of ended processes, marks
// each record delete-requested, and reports the work that still holds the
// account. Run it again until Done.
func (d *AccountDrain) Drain(ctx context.Context, accountID, operationID string, fence uint64) (DrainReport, error) {
	if d.Store == nil || d.Sealer == nil || d.Census == nil {
		return DrainReport{}, errors.New("account drain is not wired")
	}
	if err := d.Sealer.Proven(ctx, accountID, operationID, fence); err != nil {
		return DrainReport{}, err
	}
	var r DrainReport
	block := func(reason, key string) { r.Blocked = append(r.Blocked, DrainBlocker{Reason: reason, Key: key}) }

	keys, err := d.recordKeys(ctx, accountID)
	if err != nil {
		return DrainReport{}, err
	}
	for _, key := range keys {
		id, ok := recordID(accountID, key)
		if !ok {
			block(BlockUnreadable, key)
			continue
		}
		if _, err := d.Store.GetMigration(ctx, accountID, id); err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			block(BlockUnreadable, key)
			continue
		}
		m, changed, err := d.Store.MarkDeleteRequested(ctx, accountID, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return DrainReport{}, fmt.Errorf("mark %s: %w", key, err)
		}
		if changed {
			r.Marked++
		}
		switch {
		case (m.CopyState == CopyClaimed || m.CopyState == CopyCopying) && m.claimLive(d.now()):
			block(BlockCopyRunning, key)
		case m.exportOpen():
			block(BlockExportUnclosed, key)
		}
	}

	snap, err := d.Census.Take(ctx, accountID)
	if err != nil {
		return DrainReport{}, err
	}
	for _, a := range snap.Admissions {
		switch a.State {
		case accounttermination.AdmissionReleased, accounttermination.AdmissionReplaced:
			if err := d.Census.Clear(ctx, a); err != nil {
				block(BlockNotCleared, a.Key)
				continue
			}
			r.Cleared++
		case accounttermination.AdmissionLive:
			block(BlockDraining, a.Key)
		default:
			block(BlockOwnerUnknown, a.Key)
		}
	}
	for _, h := range snap.SessionHolders {
		if h.State == accounttermination.AdmissionLive {
			block(BlockSessionHeld, h.Process)
		} else {
			block(BlockOwnerUnknown, h.Process)
		}
	}
	if err := d.Sealer.Proven(ctx, accountID, operationID, fence); err != nil {
		return DrainReport{}, fmt.Errorf("authority lost during the drain: %w", err)
	}
	r.Done = len(r.Blocked) == 0
	return r, nil
}

// recordKeys lists the account's record keys, unreadable ones included.
func (d *AccountDrain) recordKeys(ctx context.Context, accountID string) ([]string, error) {
	lister, err := d.Store.KV.ListKeysFiltered(ctx, migrationKey(accountID, "*"))
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the account's migrations: %w", err)
	}
	defer func() { _ = lister.Stop() }()
	var keys []string
	for k := range lister.Keys() {
		keys = append(keys, k)
	}
	return keys, nil
}

func recordID(accountID, key string) (string, bool) {
	prefix := migrationKey(accountID, "")
	if len(key) <= len(prefix) || key[:len(prefix)] != prefix {
		return "", false
	}
	return key[len(prefix):], true
}
