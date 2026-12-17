package run

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
)

// Reasons that hold an account drain.
const (
	BlockDraining       = "draining"
	BlockOwnerUnknown   = "owner-unknown"
	BlockNotCleared     = "admission-not-cleared"
	BlockSessionHeld    = "session-held"
	BlockUnreadable     = "record-unreadable"
	BlockCopyRunning    = "copy-running"
	BlockStopPending    = "stop-unfinished"
	BlockExportUnclosed = "unpublish-unconfirmed"
	BlockPublishUnknown = "publish-unanswered"
	BlockRecordShape    = "record-unsupported"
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

// Drain runs one pass: it marks each record delete-requested, clears released
// admissions and reports the work that still holds the account. It proves its
// authority before each write and before Done. Run it again until Done.
func (d *AccountDrain) Drain(ctx context.Context, accountID, operationID string, fence uint64) (DrainReport, error) {
	if d.Store == nil || d.Sealer == nil || d.Census == nil {
		return DrainReport{}, errors.New("account drain is not wired")
	}
	if err := d.Sealer.Proven(ctx, accountID, operationID, fence); err != nil {
		return DrainReport{}, err
	}
	proven := func(before string) error {
		if err := d.Sealer.Proven(ctx, accountID, operationID, fence); err != nil {
			return fmt.Errorf("authority lost before %s: %w", before, err)
		}
		return nil
	}
	var r DrainReport
	block := func(reason, key string) { r.Blocked = append(r.Blocked, DrainBlocker{Reason: reason, Key: key}) }

	keys, err := accounttermination.ListKeys(ctx, d.Store.KV, migrationKey(accountID, "*"))
	if err != nil {
		return DrainReport{}, fmt.Errorf("list the account's migrations: %w", err)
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
		if err := proven("the mark of " + key); err != nil {
			return DrainReport{}, err
		}
		m, changed, err := d.Store.MarkDeleteRequested(ctx, accountID, id)
		switch {
		case errors.Is(err, ErrNotFound):
			continue
		case errors.Is(err, ErrRecordShape):
			block(BlockRecordShape, key)
			continue
		case err != nil:
			return DrainReport{}, fmt.Errorf("mark %s: %w", key, err)
		}
		if changed {
			r.Marked++
		}
		switch {
		case (m.CopyState == CopyClaimed || m.CopyState == CopyCopying) && m.claimLive(d.now()):
			block(BlockCopyRunning, key)
		case m.publishPending():
			block(BlockPublishUnknown, key)
		case m.exportOpen():
			block(BlockExportUnclosed, key)
		case m.CopyState == CopyClaimed || m.CopyState == CopyCopying:
			// The holder is gone, but a stop close still has to end the record.
			block(BlockStopPending, key)
		}
	}

	snap, err := d.Census.Take(ctx, accountID)
	if err != nil {
		return DrainReport{}, err
	}
	for _, a := range snap.Admissions {
		switch a.State {
		case accounttermination.AdmissionReleased:
			if err := proven("the clear of " + a.Key); err != nil {
				return DrainReport{}, err
			}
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
	if err := proven("the drain result"); err != nil {
		return DrainReport{}, err
	}
	r.Done = len(r.Blocked) == 0
	return r, nil
}

func recordID(accountID, key string) (string, bool) {
	prefix := migrationKey(accountID, "")
	if len(key) <= len(prefix) || key[:len(prefix)] != prefix {
		return "", false
	}
	return key[len(prefix):], true
}
