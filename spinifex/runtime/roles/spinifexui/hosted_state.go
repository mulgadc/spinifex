package spinifexui

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"
)

// hostedState holds the sign-in transactions, pending sign-ins, one-use
// nonces and sessions. Every value that a browser holds is a bearer value;
// an implementation may store only its digest.
type hostedState interface {
	putTxn(ctx context.Context, id string, t *hostedTxn) error
	// takeTxn removes and returns the live transaction when its state is
	// state. A transaction with another state stays usable.
	takeTxn(ctx context.Context, id, state string) (*hostedTxn, txnOutcome, error)
	putPending(ctx context.Context, id string, p *hostedPending) error
	// issueNonce records a one-use nonce for the pending sign-in when the
	// signed-in identity, if any, is the same.
	issueNonce(ctx context.Context, pendingID, sessionID, nonce string) (nonceOutcome, error)
	// checkRedeem reads, with no change, whether the nonce, the pending
	// sign-in and the current session allow a redeem.
	checkRedeem(ctx context.Context, nonce, pendingID, sessionID string) (*pendingView, redeemOutcome, error)
	// redeem consumes the nonce and the pending sign-in and creates the
	// session newID in one change, only while the pending entry is ref.
	redeem(ctx context.Context, nonce, pendingID, sessionID, newID, ref string) (*hostedSession, redeemOutcome, error)
	// spend consumes the nonce with an acknowledged write, even when a read
	// shows it absent.
	spend(ctx context.Context, nonce string) error
	// admit returns the live session, or nil. It does not change idle time.
	admit(ctx context.Context, sessionID string) (*hostedSession, error)
	// touch refreshes the idle time of a live session. It never brings back
	// an ended session.
	touch(ctx context.Context, sessionID string) error
	// signout deletes the session and reports whether it existed.
	signout(ctx context.Context, sessionID string) (bool, error)
}

// pendingView is a pending sign-in as read before the gateway check. ref
// names that exact entry.
type pendingView struct {
	p   *hostedPending
	ref string
}

type nonceOutcome int

const (
	nonceIssued nonceOutcome = iota
	nonceNoPending
	nonceDiffers
)

type txnOutcome int

const (
	txnTaken txnOutcome = iota
	txnNone
	txnStateDiffers
)

// sameState compares a callback state with a transaction state in constant time.
func sameState(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

type redeemOutcome int

const (
	redeemCreated redeemOutcome = iota
	redeemInvalid
	redeemDiffers
)

var (
	// errHostedUnavailable means the store refused or did not answer and
	// nothing was changed.
	errHostedUnavailable = errors.New("session store unavailable")
	// errHostedUncertain means a change may or may not have been applied.
	errHostedUncertain = errors.New("session store result unknown")
	// errHostedFull means the bounded state cannot hold the change.
	errHostedFull = errors.New("session store full")
	// errHostedBusy means admission is over its bound or ran out of retries.
	errHostedBusy = errors.New("session store busy")
)

// memState keeps the state in the broker maps of one process. It is the
// local fixture and gives no assurance across processes.
type memState struct{ b *hostedBroker }

var _ hostedState = memState{}

func (m memState) putTxn(_ context.Context, id string, t *hostedTxn) error {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	m.b.txns[id] = t
	return nil
}

func (m memState) takeTxn(_ context.Context, id, state string) (*hostedTxn, txnOutcome, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	txn := m.b.txns[id]
	if txn != nil && m.b.cfg.Now().Before(txn.expiry) && !sameState(state, txn.state) {
		return nil, txnStateDiffers, nil
	}
	delete(m.b.txns, id)
	if txn == nil || !m.b.cfg.Now().Before(txn.expiry) {
		return nil, txnNone, nil
	}
	return txn, txnTaken, nil
}

func (m memState) putPending(_ context.Context, id string, p *hostedPending) error {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	m.b.pending[id] = p
	return nil
}

func (m memState) issueNonce(_ context.Context, pendingID, sessionID, nonce string) (nonceOutcome, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	p := m.b.livePending(pendingID)
	existing := ""
	if s := m.b.liveSession(sessionID); s != nil {
		existing = s.identity
	}
	switch {
	case p == nil:
		return nonceNoPending, nil
	case existing != "" && existing != p.identity:
		return nonceDiffers, nil
	}
	m.b.nonces[nonce] = hostedNonce{pending: pendingID, newIdentity: p.identity, existing: existing}
	return nonceIssued, nil
}

func (m memState) checkRedeem(_ context.Context, nonce, pendingID, sessionID string) (*pendingView, redeemOutcome, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	n, ok := m.b.nonces[nonce]
	p := m.b.livePending(pendingID)
	existing := ""
	if s := m.b.liveSession(sessionID); s != nil {
		existing = s.identity
	}
	switch {
	case existing != "" && existing != n.newIdentity:
		return nil, redeemDiffers, nil
	case !ok || p == nil || n.pending != pendingID || n.newIdentity != p.identity || n.existing != existing:
		return nil, redeemInvalid, nil
	}
	return &pendingView{p: p, ref: memPendingRef(p)}, redeemCreated, nil
}

func (m memState) redeem(_ context.Context, nonce, pendingID, sessionID, newID, ref string) (*hostedSession, redeemOutcome, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	n, ok := m.b.nonces[nonce]
	delete(m.b.nonces, nonce)
	p := m.b.livePending(pendingID)
	existing := ""
	if s := m.b.liveSession(sessionID); s != nil {
		existing = s.identity
	}
	valid := ok && p != nil && memPendingRef(p) == ref && n.pending == pendingID && n.newIdentity == p.identity && n.existing == existing
	switch {
	case existing != "" && existing != n.newIdentity:
		return nil, redeemDiffers, nil
	case !valid:
		return nil, redeemInvalid, nil
	}
	delete(m.b.pending, pendingID)
	now := m.b.cfg.Now()
	s := &hostedSession{creds: p.creds, identity: p.identity, arn: p.arn, account: p.account,
		expiry: sessionExpiry(now, p.stsEnd, m.b.cfg.MaxLifetime), lastActive: now}
	m.b.sessions[newID] = s
	return s, redeemCreated, nil
}

func (m memState) spend(_ context.Context, nonce string) error {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	delete(m.b.nonces, nonce)
	return nil
}

func (m memState) admit(_ context.Context, sessionID string) (*hostedSession, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	return m.b.liveSession(sessionID), nil
}

func (m memState) touch(_ context.Context, sessionID string) error {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	if s := m.b.liveSession(sessionID); s != nil {
		s.lastActive = m.b.cfg.Now()
	}
	return nil
}

func (m memState) signout(_ context.Context, sessionID string) (bool, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	_, ok := m.b.sessions[sessionID]
	delete(m.b.sessions, sessionID)
	return ok, nil
}

// memPendingRef names one in-memory pending entry and the fields the redeem
// relies on.
func memPendingRef(p *hostedPending) string {
	return fmt.Sprintf("%p|%d|%d|%q|%q|%q", p, p.expiry.UnixNano(), p.stsEnd.UnixNano(), p.identity, p.arn, p.account)
}

// sessionExpiry is the first of the configured maximum, the federation cap
// and the STS expiry.
func sessionExpiry(now, stsEnd time.Time, maxLife time.Duration) time.Time {
	limit := hostedSessionCap
	if maxLife > 0 && maxLife < limit {
		limit = maxLife
	}
	expiry := now.Add(limit)
	if stsEnd.Before(expiry) {
		return stsEnd
	}
	return expiry
}
