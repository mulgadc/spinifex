// Package accounttermination holds the migration account seal: the durable
// mark that stops new migration work for an account being closed, and the
// admission every migration writer takes before it writes.
package accounttermination

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Key prefixes in the shared migration bucket.
const (
	sealPrefix       = "seal"
	obligationPrefix = "cleanup"
	admissionPrefix  = "sadm"
)

// IAM account status that permits a seal.
const accountStatusTerminating = "TERMINATING"

// markAttempts bounds the CAS retries of one obligation or seal write.
const markAttempts = 5

// ReleaseTimeout bounds the delete of one admission after its work ends.
const ReleaseTimeout = 5 * time.Second

const releaseTimeout = ReleaseTimeout

var (
	// ErrSealed means the account is sealed, so no new migration work starts.
	ErrSealed = errors.New("the account is being closed")
	// ErrUnknown means the seal state could not be proven, so nothing starts.
	ErrUnknown = errors.New("the account seal state is unknown")
	// ErrNotReady means the cluster did not prove the migration capability.
	ErrNotReady = errors.New("the cluster did not prove the migration capability")
	// ErrNotTerminating means IAM does not report the account as TERMINATING.
	ErrNotTerminating = errors.New("the account is not terminating")
	// ErrOperationMismatch means another deletion owns the account.
	ErrOperationMismatch = errors.New("another deletion owns the account")
	// ErrSuperseded means a seal of a later deletion already exists.
	ErrSuperseded = errors.New("a later deletion already sealed the account")
	// ErrInconsistentMark means a stored mark names another owner than IAM
	// permits. The mark is kept for an operator to inspect.
	ErrInconsistentMark = errors.New("a stored seal names another owner")
)

// SealKey is the account's seal. Any message on it, a delete marker included,
// reads as sealed to an admission.
func SealKey(accountID string) string { return sealPrefix + "." + accountID }

// ObligationKey is the account's cleanup obligation, written before the seal.
func ObligationKey(accountID string) string { return obligationPrefix + "." + accountID }

// AdmissionKey is one writer's admission for the account. The instance names
// the process, so a replacement on the same node is told apart from it.
func AdmissionKey(accountID, node, instance, id string) string {
	return admissionPrefix + "." + accountID + "." + node + "." + instance + "." + id
}

// NewInstance names one process run for its admissions.
func NewInstance() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AdmissionFilter matches every admission of the account.
func AdmissionFilter(accountID string) string { return admissionPrefix + "." + accountID + ".>" }

// ObligationFilter matches every cleanup obligation.
func ObligationFilter() string { return obligationPrefix + ".*" }

func validToken(s string) bool {
	return s != "" && !strings.ContainsAny(s, ".*> \t\r\n")
}

// Release ends one admission. It is safe to call more than once.
type Release func()

// Admitter admits one unit of migration work for an account, or refuses.
type Admitter interface {
	Admit(ctx context.Context, accountID, action string) (Release, error)
}

// Gate admits work only while the account is unsealed: the leader stores an
// admission only while the seal key is empty. Its presence record lists held
// admissions, so a drain can tell a released one from a running one.
type Gate struct {
	NC       *nats.Conn
	JS       jetstream.JetStream
	KV       jetstream.KeyValue
	Bucket   string
	Node     string
	Instance string
	// Role is the process role, gateway or daemon, in the presence record.
	Role string
	// Every is the presence interval; zero means the default.
	Every time.Duration
	// Now is the presence clock.
	Now func() time.Time
	// CreateReady, when set, must pass before an action that starts new
	// work. Actions that end or converge work do not read it.
	CreateReady func(context.Context) error

	mu      sync.Mutex
	held    map[string]struct{}
	evicted map[string]uint64
	present bool
	closed  bool
	exited  bool
	// idle is closed when the last held admission is released after Exit.
	idle chan struct{}
}

var _ Admitter = (*Gate)(nil)

// creationActions are the requests that start new migration work. A claim
// of a copy or apply continues work that a request already started.
var creationActions = map[string]bool{
	"create-connection": true, "start-assessment": true, "start-migration": true, "retry-migration": true,
}

// Admit stores this writer's admission conditioned on the seal being absent,
// then reads it back at the leader. A refusal for the seal is ErrSealed; any
// other failure, or an admission not proven stored, is ErrUnknown.
func (g *Gate) Admit(ctx context.Context, accountID, action string) (Release, error) {
	if g == nil || g.NC == nil || g.JS == nil || g.KV == nil || g.Bucket == "" {
		return nil, fmt.Errorf("%w: no admission store", ErrUnknown)
	}
	if !validToken(accountID) || !validToken(g.Node) || !validToken(g.Instance) || !validToken(action) || !validRole(g.Role) {
		return nil, fmt.Errorf("%w: invalid account, node, instance, role or action", ErrUnknown)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	if g.CreateReady != nil && creationActions[action] {
		if err := g.CreateReady(ctx); err != nil {
			return nil, fmt.Errorf("%w: new work is not ready: %w", ErrUnknown, err)
		}
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	key := AdmissionKey(accountID, g.Node, g.Instance, action+"-"+hex.EncodeToString(b))
	if err := g.hold(ctx, key); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	err := kvstore.ConfirmUnchanged(ctx, g.NC, g.Bucket, key, SealKey(accountID), 0)
	if err == nil {
		err = g.stored(ctx, key)
	}
	switch {
	case err == nil:
		return g.release(key), nil
	case errors.Is(err, kvstore.ErrChanged):
		// The seal refused the admission and no work ran, so drop its hold.
		g.release(key)()
		return nil, ErrSealed
	default:
		// The admission may have been stored; no work ran, so removing it is safe.
		g.release(key)()
		return nil, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
}

// stored proves at the stream leader that the admission is the key's live value.
func (g *Gate) stored(ctx context.Context, key string) error {
	msg, err := kvstore.LeaderMsgGet(ctx, g.JS, "KV_"+g.Bucket, kvstore.MsgGetRequest{LastFor: "$KV." + g.Bucket + "." + key})
	if err != nil {
		return fmt.Errorf("read admission back: %w", err)
	}
	if op := msg.Header.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
		return fmt.Errorf("admission %s is not stored", key)
	}
	return nil
}

// hold lists the key before it is written, so each presence record stored
// after the admission names it until its release. The process's presence is
// stored first, so a drain can see every process that holds work.
func (g *Gate) hold(ctx context.Context, key string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return ErrExited
	}
	if !g.present {
		if err := g.write(ctx, false); err != nil {
			return fmt.Errorf("write presence: %w", err)
		}
	}
	if g.held == nil {
		g.held = map[string]struct{}{}
	}
	g.held[key] = struct{}{}
	return nil
}

func (g *Gate) release(key string) Release {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.held, key)
			g.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
			defer cancel()
			if err := g.KV.Delete(ctx, key); err != nil {
				slog.Warn("Migration admission not released; the drain sees it as in flight", "key", key, "err", err)
			}
			g.mu.Lock()
			if g.idle != nil && len(g.held) == 0 {
				close(g.idle)
				g.idle = nil
			}
			g.mu.Unlock()
		})
	}
}

// Mark is the stored obligation or seal of one account.
type Mark struct {
	AccountID   string `json:"account_id"`
	OperationID string `json:"operation_id,omitempty"`
	Fence       uint64 `json:"fence,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

// AccountReader reads the account's authoritative IAM status and owner.
type AccountReader interface {
	AccountTermination(ctx context.Context, accountID string) (status string, operationID string, fence uint64, err error)
}

// Sealer seals an account for migration. It reads no migration record. JS
// and Bucket give the stream leader reads that prove a seal.
type Sealer struct {
	KV       jetstream.KeyValue
	JS       jetstream.JetStream
	Bucket   string
	Ready    func(ctx context.Context) bool
	Accounts AccountReader
	Now      func() time.Time
}

// SealResult is the stored revisions of the obligation and the seal.
type SealResult struct {
	ObligationRevision uint64
	SealRevision       uint64
}

// Seal records the obligation, then the seal. It needs a fresh cluster proof
// and a TERMINATING account owned by the operation, if given. Authority is
// read again around the seal; a caller that lost it gets an error.
func (s *Sealer) Seal(ctx context.Context, accountID, operationID string, fence uint64) (SealResult, error) {
	if err := ctx.Err(); err != nil {
		return SealResult{}, err
	}
	if !validToken(accountID) {
		return SealResult{}, fmt.Errorf("invalid account ID %q", accountID)
	}
	if s.KV == nil || s.Ready == nil || s.Accounts == nil {
		return SealResult{}, fmt.Errorf("%w: seal not wired", ErrNotReady)
	}
	if !s.Ready(ctx) {
		return SealResult{}, ErrNotReady
	}
	if err := s.authorized(ctx, accountID, operationID, fence); err != nil {
		return SealResult{}, err
	}
	// The seal is written after the obligation, so this state means the
	// cleanup for this operation is done; do not record it again.
	if done, err := s.Resolved(ctx, accountID, operationID, fence); err != nil || done {
		return SealResult{}, err
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	m := Mark{AccountID: accountID, OperationID: operationID, Fence: fence, CreatedAt: now().UnixMilli()}
	var res SealResult
	var err error
	if res.ObligationRevision, err = s.put(ctx, ObligationKey(accountID), m); err != nil {
		return SealResult{}, fmt.Errorf("record cleanup obligation: %w", err)
	}
	if err := s.authorized(ctx, accountID, operationID, fence); err != nil {
		return SealResult{}, fmt.Errorf("authority lost before the seal: %w", err)
	}
	if res.SealRevision, err = s.put(ctx, SealKey(accountID), m); err != nil {
		return SealResult{}, fmt.Errorf("record seal: %w", err)
	}
	if err := s.authorized(ctx, accountID, operationID, fence); err != nil {
		return SealResult{}, fmt.Errorf("authority lost after the seal: %w", err)
	}
	return res, nil
}

// Proven reads the stored obligation and seal at the stream leader, then
// IAM. Both marks must name exactly this operation and fence, and IAM must
// still give it the account.
func (s *Sealer) Proven(ctx context.Context, accountID, operationID string, fence uint64) error {
	if !validToken(accountID) || s.JS == nil || s.Bucket == "" || s.Accounts == nil {
		return fmt.Errorf("%w: seal proof not wired", ErrNotReady)
	}
	for _, key := range []string{ObligationKey(accountID), SealKey(accountID)} {
		msg, err := kvstore.LeaderMsgGet(ctx, s.JS, "KV_"+s.Bucket, kvstore.MsgGetRequest{LastFor: "$KV." + s.Bucket + "." + key})
		if err != nil {
			return fmt.Errorf("%w: read %s: %w", ErrUnknown, key, err)
		}
		var m Mark
		if op := msg.Header.Get("KV-Operation"); op == "DEL" || op == "PURGE" || json.Unmarshal(msg.Data, &m) != nil || m.AccountID != accountID {
			return fmt.Errorf("%w: unreadable mark %s", ErrUnknown, key)
		}
		if m.OperationID != operationID || m.Fence != fence {
			return fmt.Errorf("%w: %s holds %s at fence %d", ErrOperationMismatch, key, m.OperationID, m.Fence)
		}
	}
	return s.authorized(ctx, accountID, operationID, fence)
}

// authorized reads IAM at the leader: the account must be TERMINATING and
// owned by exactly this operation and fence, or unbound for no operation.
func (s *Sealer) authorized(ctx context.Context, accountID, operationID string, fence uint64) error {
	status, owner, ownerFence, err := s.Accounts.AccountTermination(ctx, accountID)
	if err != nil {
		return fmt.Errorf("read account status: %w", err)
	}
	if status != accountStatusTerminating {
		return ErrNotTerminating
	}
	if owner != operationID || ownerFence != fence {
		return ErrOperationMismatch
	}
	return nil
}

// put creates the mark or keeps an equal one. Like the IAM owner, a stored
// mark moves only to a higher fence of the same operation, or from no
// operation to one. Any other stored owner is refused and kept.
func (s *Sealer) put(ctx context.Context, key string, m Mark) (uint64, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	for range markAttempts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		entry, err := s.KV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			rev, err := s.KV.Create(ctx, key, raw)
			if kvstore.IsRevisionConflict(err) || errors.Is(err, jetstream.ErrKeyExists) {
				continue
			}
			return rev, err
		}
		if err != nil {
			return 0, err
		}
		var cur Mark
		if err := json.Unmarshal(entry.Value(), &cur); err != nil || cur.AccountID != m.AccountID ||
			(cur.OperationID == "") != (cur.Fence == 0) {
			return 0, fmt.Errorf("unreadable mark %s", key)
		}
		switch {
		case cur.OperationID == m.OperationID && cur.Fence == m.Fence:
			return entry.Revision(), nil
		case cur.OperationID == "":
			// A legacy mark of an unbound account is adopted by its owner.
		case cur.OperationID != m.OperationID:
			return 0, fmt.Errorf("%w: %s holds %s at fence %d", ErrInconsistentMark, key, cur.OperationID, cur.Fence)
		case m.Fence < cur.Fence:
			return 0, ErrSuperseded
		}
		rev, err := s.KV.Update(ctx, key, raw, entry.Revision())
		if kvstore.IsRevisionConflict(err) {
			continue
		}
		return rev, err
	}
	return 0, fmt.Errorf("mark %s: too many concurrent writes", key)
}
