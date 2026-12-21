package spinifexui

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws/arn"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// HostedKeys provides the console sealing keys. Current names the key for
// new records; Key returns a permitted key by ID, or an error.
type HostedKeys interface {
	Current() (id string, key []byte, err error)
	Key(id string) ([]byte, error)
}

// HostedKVStore names the operator-provisioned console KV entry. Conn must
// have no reconnect buffer, so no write is sent late after a disconnect.
type HostedKVStore struct {
	Conn    *nats.Conn
	Bucket  string
	Key     string
	Cluster string
	Keys    HostedKeys
}

// HostedKVConnectOptions are the client options the store requires.
func HostedKVConnectOptions(inboxPrefix string) []nats.Option {
	return []nats.Option{nats.ReconnectBufSize(-1), nats.CustomInboxPrefix(inboxPrefix)}
}

const (
	hostedRecordVersion = 1
	hostedMaxRecord     = 64 << 10
	hostedMaxTxns       = 32
	hostedMaxPending    = 8
	hostedMaxNonces     = 16
	hostedMaxSessions   = 16
	// hostedRetries caps the conflict retries of one change.
	hostedRetries = 3
	// hostedEndRetries lets a logout or cutoff outlast admission writes; the
	// store budget still bounds it.
	hostedEndRetries = 20
	hostedMaxCohorts = 64
	hostedMaxWaiters = 64
)

// hostedRecord is the one entry for the configured binding. Maps are keyed
// by digests of browser bearer values; credentials are sealed.
type hostedRecord struct {
	Version int    `json:"v"`
	Binding string `json:"binding"`
	// Cutoff is the cutoff generation. Each cutoff advances it by a revision
	// check, and an entry is valid only at the generation it was minted at.
	Cutoff   *uint64              `json:"cutoff"`
	Txns     map[string]kvTxn     `json:"txns"`
	Pending  map[string]kvPending `json:"pending"`
	Nonces   map[string]kvNonce   `json:"nonces"`
	Sessions map[string]kvSession `json:"sessions"`
}

type sealedValue struct {
	KID   string `json:"kid"`
	Nonce []byte `json:"n"`
	Data  []byte `json:"ct"`
}

type kvTxn struct {
	Expiry int64       `json:"exp"`
	Secret sealedValue `json:"secret"`
}

type kvPending struct {
	Identity string      `json:"identity"`
	ARN      string      `json:"arn"`
	Account  string      `json:"account"`
	Gen      uint64      `json:"gen"`
	Expiry   int64       `json:"exp"`
	STSEnd   int64       `json:"sts_end"`
	Creds    sealedValue `json:"creds"`
}

type kvNonce struct {
	Pending  string `json:"pending"`
	Identity string `json:"identity"`
	Existing string `json:"existing"`
	Expiry   int64  `json:"exp"`
}

type kvSession struct {
	Identity   string      `json:"identity"`
	ARN        string      `json:"arn"`
	Account    string      `json:"account"`
	Gen        uint64      `json:"gen"`
	Expiry     int64       `json:"exp"`
	LastActive int64       `json:"last_active"`
	Creds      sealedValue `json:"creds"`
}

type txnSecret struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
}

type credsSecret struct {
	AccessKeyID     string    `json:"akid"`
	SecretAccessKey string    `json:"secret"`
	SessionToken    string    `json:"token"`
	Expiration      time.Time `json:"exp"`
}

// hostedBinding names the one configured cluster, issuer, client, account,
// role and subject.
func hostedBinding(cfg *HostedSignIn, cluster string) (string, error) {
	role, err := arn.Parse(cfg.RoleARN)
	if err != nil {
		return "", errors.New("hosted sign-in role ARN is not a role ARN")
	}
	b, err := json.Marshal([]string{cluster, cfg.Issuer, cfg.ClientID, role.AccountID, cfg.RoleARN, cfg.Subject})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func newHostedRecord(binding string) hostedRecord {
	var gen uint64
	return hostedRecord{Version: hostedRecordVersion, Binding: binding, Cutoff: &gen, Txns: map[string]kvTxn{},
		Pending: map[string]kvPending{}, Nonces: map[string]kvNonce{}, Sessions: map[string]kvSession{}}
}

// BootstrapHostedStore writes the empty entry for the configured binding.
// It is an operator step and fails if the entry exists.
func BootstrapHostedStore(ctx context.Context, kv jetstream.KeyValue, key string, cfg *HostedSignIn, cluster string) error {
	binding, err := hostedBinding(cfg, cluster)
	if err != nil {
		return err
	}
	data, err := json.Marshal(newHostedRecord(binding))
	if err != nil {
		return err
	}
	_, err = kv.Create(ctx, key, data)
	return err
}

// CutoffHostedStore advances the cutoff generation. It ends every session
// and pending sign-in minted at an earlier revision of the entry.
func CutoffHostedStore(ctx context.Context, kv jetstream.KeyValue, key string) error {
	ctx, cancel := context.WithTimeout(ctx, hostedStoreBudget)
	defer cancel()
	for attempt := range hostedEndRetries + 1 {
		if attempt > 0 {
			if err := retryWait(ctx, attempt); err != nil {
				return err
			}
		}
		e, err := kv.Get(ctx, key)
		if err != nil {
			return err
		}
		rec, err := decodeRecord(e.Value(), "")
		if err != nil {
			return err
		}
		next := *rec.Cutoff + 1
		rec.Cutoff = &next
		rec.applyCutoff()
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if _, err = kv.Update(ctx, key, data, e.Revision()); err == nil {
			return nil
		} else if !isRevisionConflict(err) {
			return err
		}
	}
	return errors.New("hosted store cutoff ran out of retries")
}

func (r *hostedRecord) applyCutoff() {
	for k, p := range r.Pending {
		if p.Gen != *r.Cutoff {
			delete(r.Pending, k)
		}
	}
	for k, n := range r.Nonces {
		if _, ok := r.Pending[n.Pending]; !ok {
			delete(r.Nonces, k)
		}
	}
	for k, s := range r.Sessions {
		if s.Gen != *r.Cutoff {
			delete(r.Sessions, k)
		}
	}
}

// decodeRecord refuses an entry with unknown fields, a missing or invalid
// cutoff, a missing map or another binding. An empty binding skips that check.
func decodeRecord(data []byte, binding string) (*hostedRecord, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rec hostedRecord
	if err := dec.Decode(&rec); err != nil {
		return nil, errHostedUnavailable
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errHostedUnavailable
	}
	if rec.Version != hostedRecordVersion || rec.Binding == "" || (binding != "" && rec.Binding != binding) ||
		rec.Cutoff == nil || rec.Txns == nil || rec.Pending == nil || rec.Nonces == nil || rec.Sessions == nil {
		return nil, errHostedUnavailable
	}
	return &rec, nil
}

// isRevisionConflict reports a failed revision check. A replicated stream
// reports 10164 where a single replica reports 10071.
func isRevisionConflict(err error) bool {
	var apiErr *jetstream.APIError
	return errors.Is(err, jetstream.ErrKeyExists) || errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
			apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant)
}

// notSent reports a write error after which the store has not applied it.
func notSent(err error) bool {
	return errors.Is(err, nats.ErrReconnectBufExceeded) || errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, jetstream.ErrNoStreamResponse) || errors.Is(err, nats.ErrConnectionClosed) ||
		errors.Is(err, nats.ErrInvalidConnection)
}

// kvState keeps the hosted state in one sealed console KV entry. Every
// decision reads the entry and commits with a revision check.
type kvState struct {
	cfg     *HostedSignIn
	store   *HostedKVStore
	kv      jetstream.KeyValue
	binding string

	mu      sync.Mutex
	cohorts map[string]*cohort
	// retrySlot lets one conflicted change of this process retry at a time.
	retrySlot chan struct{}
	// afterCommit runs after an admission commit and before its result is
	// delivered. Tests use it to hold a cohort.
	afterCommit func()
	// onAttempts receives the attempt count of each change. Tests set it
	// before traffic starts.
	onAttempts func(int)
}

var _ hostedState = (*kvState)(nil)

type cohort struct {
	waiters []cohortWaiter
}

type cohortWaiter struct {
	renew bool
	ch    chan admitResult
}

type admitResult struct {
	s   *hostedSession
	err error
}

func newKVState(cfg *HostedSignIn, store *HostedKVStore) (*kvState, error) {
	if store.Conn == nil || store.Bucket == "" || store.Key == "" || store.Cluster == "" || store.Keys == nil {
		return nil, errors.New("hosted store needs a connection, bucket, key, cluster and sealing keys")
	}
	if store.Conn.Opts.ReconnectBufSize >= 0 {
		return nil, errors.New("hosted store connection must not buffer writes while disconnected")
	}
	if _, key, err := store.Keys.Current(); err != nil || len(key) != 32 {
		return nil, errors.New("hosted store sealing key is not a 256-bit key")
	}
	binding, err := hostedBinding(cfg, store.Cluster)
	if err != nil {
		return nil, err
	}
	js, err := jetstream.New(store.Conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostedStoreBudget)
	defer cancel()
	stream, err := js.Stream(ctx, "KV_"+store.Bucket)
	if err != nil {
		return nil, fmt.Errorf("hosted store bucket is not reachable: %w", errHostedUnavailable)
	}
	// A direct get can be served by a follower that lags. Memory storage or
	// an age limit can drop sign-outs and cutoffs on a restart or over time.
	sc := stream.CachedInfo().Config
	if sc.AllowDirect {
		return nil, errors.New("hosted store bucket must not allow direct gets")
	}
	if sc.Storage != jetstream.FileStorage || sc.MaxAge != 0 {
		return nil, errors.New("hosted store bucket must use file storage with no age limit")
	}
	kv, err := js.KeyValue(ctx, store.Bucket)
	if err != nil {
		return nil, fmt.Errorf("hosted store bucket is not reachable: %w", errHostedUnavailable)
	}
	s := &kvState{cfg: cfg, store: store, kv: kv, binding: binding, cohorts: map[string]*cohort{},
		retrySlot: make(chan struct{}, 1)}
	if _, _, err := s.read(ctx); err != nil {
		return nil, fmt.Errorf("hosted store entry: %w", err)
	}
	return s, nil
}

// digest names a bearer value in the entry without storing the value.
func digest(kind, value string) string {
	sum := sha256.Sum256([]byte("spx-hosted-bearer-v1\x00" + kind + "\x00" + value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *kvState) aad(kind, id string) []byte {
	return []byte("spx-hosted-seal-v1\x00" + s.store.Cluster + "\x00" + s.binding + "\x00" + kind + "\x00" + id)
}

func (s *kvState) seal(kind, id string, v any) (sealedValue, error) {
	kid, key, err := s.store.Keys.Current()
	if err != nil {
		return sealedValue{}, errHostedUnavailable
	}
	aead, err := newAEAD(key)
	if err != nil {
		return sealedValue{}, errHostedUnavailable
	}
	plain, err := json.Marshal(v)
	if err != nil {
		return sealedValue{}, errHostedUnavailable
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return sealedValue{}, errHostedUnavailable
	}
	return sealedValue{KID: kid, Nonce: nonce, Data: aead.Seal(nil, nonce, plain, s.aad(kind, id))}, nil
}

// open fails closed on an unknown key, a wrong binding or changed data.
func (s *kvState) open(kind, id string, sv sealedValue, v any) error {
	key, err := s.store.Keys.Key(sv.KID)
	if err != nil {
		return errHostedUnavailable
	}
	aead, err := newAEAD(key)
	if err != nil || len(sv.Nonce) != aead.NonceSize() {
		return errHostedUnavailable
	}
	plain, err := aead.Open(nil, sv.Nonce, sv.Data, s.aad(kind, id))
	if err != nil || json.Unmarshal(plain, v) != nil {
		return errHostedUnavailable
	}
	return nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("not a 256-bit key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *kvState) read(ctx context.Context) (*hostedRecord, uint64, error) {
	e, err := s.kv.Get(ctx, s.store.Key)
	if err != nil {
		return nil, 0, errHostedUnavailable
	}
	rec, err := decodeRecord(e.Value(), s.binding)
	if err != nil {
		return nil, 0, err
	}
	return rec, e.Revision(), nil
}

// mutate reads the entry, applies fn and commits with a revision check. A
// conflict re-reads and re-applies fn. fn returns false to skip the write.
func (s *kvState) mutate(ctx context.Context, fn func(rec *hostedRecord, now time.Time) (bool, error)) error {
	return s.mutateN(ctx, hostedRetries, fn)
}

// mutateN makes one change with at most retries conflict retries within
// the store budget. Retries of this process run one at a time.
func (s *kvState) mutateN(ctx context.Context, retries int, fn func(rec *hostedRecord, now time.Time) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, hostedStoreBudget)
	defer cancel()
	attempts := 0
	defer func() {
		if s.onAttempts != nil {
			s.onAttempts(attempts)
		}
	}()
	for attempt := range retries + 1 {
		if attempt > 0 {
			if err := retryWait(ctx, attempt); err != nil {
				return errHostedBusy
			}
			select {
			case s.retrySlot <- struct{}{}:
			case <-ctx.Done():
				return errHostedBusy
			}
		}
		attempts++
		err, conflict := s.tryChange(ctx, fn)
		if attempt > 0 {
			<-s.retrySlot
		}
		if !conflict {
			return err
		}
	}
	return errHostedBusy
}

// tryChange reads the entry, applies fn and commits with a revision check.
// It reports a revision conflict apart from the other results.
func (s *kvState) tryChange(ctx context.Context, fn func(rec *hostedRecord, now time.Time) (bool, error)) (error, bool) {
	rec, rev, err := s.read(ctx)
	if err != nil {
		return err, false
	}
	now := s.cfg.Now()
	rec.prune(now, s.cfg.IdleLimit)
	write, err := fn(rec, now)
	if err != nil || !write {
		return err, false
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return errHostedUnavailable, false
	}
	if len(data) > hostedMaxRecord {
		return errHostedFull, false
	}
	_, err = s.kv.Update(ctx, s.store.Key, data, rev)
	switch {
	case err == nil:
		return nil, false
	case isRevisionConflict(err):
		return nil, true
	case notSent(err):
		return errHostedUnavailable, false
	default:
		return errHostedUncertain, false
	}
}

// retryWait waits between a minimum that doubles with each attempt and
// three times that minimum, so conflicted writers spread out.
func retryWait(ctx context.Context, attempt int) error {
	low := int64(10) << min(attempt-1, 4)
	n, err := rand.Int(rand.Reader, big.NewInt(2*low))
	if err != nil {
		return err
	}
	t := time.NewTimer(time.Duration(low+n.Int64()) * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// prune frees the slots of expired, idle and cut-off entries.
func (r *hostedRecord) prune(now time.Time, idle time.Duration) {
	r.applyCutoff()
	t := now.UnixNano()
	for k, v := range r.Txns {
		if v.Expiry <= t {
			delete(r.Txns, k)
		}
	}
	for k, v := range r.Pending {
		if v.Expiry <= t || v.STSEnd <= t {
			delete(r.Pending, k)
		}
	}
	for k, v := range r.Nonces {
		if _, ok := r.Pending[v.Pending]; !ok || v.Expiry <= t {
			delete(r.Nonces, k)
		}
	}
	for k, v := range r.Sessions {
		if v.Expiry <= t || (idle > 0 && t >= v.LastActive+idle.Nanoseconds()) {
			delete(r.Sessions, k)
		}
	}
}

// liveSession returns the session if it is within its limits and was
// issued after the cutoff.
func (s *kvState) liveSession(rec *hostedRecord, d string, now time.Time) (kvSession, bool) {
	ss, ok := rec.Sessions[d]
	if !ok || ss.Gen != *rec.Cutoff || now.UnixNano() >= ss.Expiry {
		return kvSession{}, false
	}
	if s.cfg.IdleLimit > 0 && now.UnixNano() >= ss.LastActive+s.cfg.IdleLimit.Nanoseconds() {
		return kvSession{}, false
	}
	return ss, true
}

func (s *kvState) putTxn(ctx context.Context, id string, t *hostedTxn) error {
	d := digest("txn", id)
	secret, err := s.seal("txn", d, txnSecret{State: t.state, Nonce: t.nonce, Verifier: t.verifier})
	if err != nil {
		return err
	}
	return s.mutate(ctx, func(rec *hostedRecord, _ time.Time) (bool, error) {
		if len(rec.Txns) >= hostedMaxTxns {
			return false, errHostedFull
		}
		rec.Txns[d] = kvTxn{Expiry: t.expiry.UnixNano(), Secret: secret}
		return true, nil
	})
}

// takeTxn opens the sealed state inside the revision-checked change, so a
// transaction is consumed only by its own state.
func (s *kvState) takeTxn(ctx context.Context, id, state string) (*hostedTxn, txnOutcome, error) {
	d := digest("txn", id)
	var found *hostedTxn
	outcome := txnNone
	err := s.mutate(ctx, func(rec *hostedRecord, _ time.Time) (bool, error) {
		found, outcome = nil, txnNone
		t, ok := rec.Txns[d]
		if !ok {
			return false, nil
		}
		var sec txnSecret
		if err := s.open("txn", d, t.Secret, &sec); err != nil {
			return false, err
		}
		if !sameState(state, sec.State) {
			outcome = txnStateDiffers
			return false, nil
		}
		found, outcome = &hostedTxn{state: sec.State, nonce: sec.Nonce, verifier: sec.Verifier, expiry: time.Unix(0, t.Expiry)}, txnTaken
		delete(rec.Txns, d)
		return true, nil
	})
	if err != nil {
		return nil, txnNone, err
	}
	return found, outcome, nil
}

func (s *kvState) putPending(ctx context.Context, id string, p *hostedPending) error {
	d := digest("pending", id)
	creds, err := s.seal("pending", d, credsOf(p.creds))
	if err != nil {
		return err
	}
	return s.mutate(ctx, func(rec *hostedRecord, now time.Time) (bool, error) {
		if len(rec.Pending) >= hostedMaxPending {
			return false, errHostedFull
		}
		rec.Pending[d] = kvPending{Identity: p.identity, ARN: p.arn, Account: p.account, Gen: *rec.Cutoff,
			Expiry: p.expiry.UnixNano(), STSEnd: p.stsEnd.UnixNano(), Creds: creds}
		return true, nil
	})
}

func (s *kvState) issueNonce(ctx context.Context, pendingID, sessionID, nonce string) (nonceOutcome, error) {
	pd, sd, nd := digest("pending", pendingID), digest("session", sessionID), digest("nonce", nonce)
	var outcome nonceOutcome
	err := s.mutate(ctx, func(rec *hostedRecord, now time.Time) (bool, error) {
		p, ok := rec.Pending[pd]
		if !ok || p.Gen != *rec.Cutoff {
			outcome = nonceNoPending
			return false, nil
		}
		existing := ""
		if ss, ok := s.liveSession(rec, sd, now); ok && sessionID != "" {
			existing = ss.Identity
		}
		if existing != "" && existing != p.Identity {
			outcome = nonceDiffers
			return false, nil
		}
		if len(rec.Nonces) >= hostedMaxNonces {
			return false, errHostedFull
		}
		outcome = nonceIssued
		rec.Nonces[nd] = kvNonce{Pending: pd, Identity: p.Identity, Existing: existing, Expiry: p.Expiry}
		return true, nil
	})
	return outcome, err
}

func (s *kvState) checkRedeem(ctx context.Context, nonce, pendingID, sessionID string) (*pendingView, redeemOutcome, error) {
	pd, sd, nd := digest("pending", pendingID), digest("session", sessionID), digest("nonce", nonce)
	rec, _, err := s.read(ctx)
	if err != nil {
		return nil, 0, err
	}
	now := s.cfg.Now()
	rec.prune(now, s.cfg.IdleLimit)
	n, ok := rec.Nonces[nd]
	p, pok := rec.Pending[pd]
	existing := ""
	if ss, live := s.liveSession(rec, sd, now); live && sessionID != "" {
		existing = ss.Identity
	}
	switch {
	case existing != "" && existing != n.Identity:
		return nil, redeemDiffers, nil
	case !ok || !pok || p.Gen != *rec.Cutoff || n.Pending != pd || n.Identity != p.Identity || n.Existing != existing:
		return nil, redeemInvalid, nil
	}
	var creds credsSecret
	if err := s.open("pending", pd, p.Creds, &creds); err != nil {
		return nil, 0, err
	}
	return &pendingView{ref: pendingRef(p), p: &hostedPending{creds: creds.sts(), identity: p.Identity, arn: p.ARN,
		account: p.Account, expiry: time.Unix(0, p.Expiry), stsEnd: time.Unix(0, p.STSEnd)}}, redeemCreated, nil
}

// pendingRef names one pending entry by every field the redeem relies on:
// generation, identity, ARN, account, both expiry times and the sealed value.
func pendingRef(p kvPending) string {
	h := sha256.New()
	_ = binary.Write(h, binary.BigEndian, p.Gen)
	_ = binary.Write(h, binary.BigEndian, p.Expiry)
	_ = binary.Write(h, binary.BigEndian, p.STSEnd)
	for _, v := range [][]byte{[]byte(p.Identity), []byte(p.ARN), []byte(p.Account),
		[]byte(p.Creds.KID), p.Creds.Nonce, p.Creds.Data} {
		h.Write([]byte(strconv.Itoa(len(v)) + ":"))
		h.Write(v)
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (s *kvState) redeem(ctx context.Context, nonce, pendingID, sessionID, newID, ref string) (*hostedSession, redeemOutcome, error) {
	pd, sd, nd, newD := digest("pending", pendingID), digest("session", sessionID), digest("nonce", nonce), digest("session", newID)
	var (
		outcome redeemOutcome
		created kvSession
		creds   credsSecret
	)
	err := s.mutate(ctx, func(rec *hostedRecord, now time.Time) (bool, error) {
		n, ok := rec.Nonces[nd]
		// The nonce is used once, whatever the outcome.
		delete(rec.Nonces, nd)
		p, pok := rec.Pending[pd]
		existing := ""
		if ss, live := s.liveSession(rec, sd, now); live && sessionID != "" {
			existing = ss.Identity
		}
		valid := ok && pok && p.Gen == *rec.Cutoff && pendingRef(p) == ref && n.Pending == pd && n.Identity == p.Identity && n.Existing == existing
		switch {
		case existing != "" && existing != n.Identity:
			outcome = redeemDiffers
			return ok, nil
		case !valid:
			outcome = redeemInvalid
			return ok, nil
		}
		if len(rec.Sessions) >= hostedMaxSessions {
			return false, errHostedFull
		}
		if err := s.open("pending", pd, p.Creds, &creds); err != nil {
			return false, err
		}
		sealed, err := s.seal("session", newD, creds)
		if err != nil {
			return false, err
		}
		delete(rec.Pending, pd)
		created = kvSession{Identity: p.Identity, ARN: p.ARN, Account: p.Account, Gen: *rec.Cutoff,
			Expiry: sessionExpiry(now, time.Unix(0, p.STSEnd), s.cfg.MaxLifetime).UnixNano(), LastActive: now.UnixNano(), Creds: sealed}
		rec.Sessions[newD] = created
		outcome = redeemCreated
		return true, nil
	})
	if errors.Is(err, errHostedUncertain) {
		s.discard(pd, nd, newD)
	}
	if err != nil || outcome != redeemCreated {
		return nil, outcome, err
	}
	return created.session(creds), redeemCreated, nil
}

// discard removes what an uncertain redeem may have left: the nonce, the
// pending sign-in and the session that no browser received. If it fails,
// the pending sign-in expires.
func (s *kvState) discard(pd, nd, newD string) {
	ctx, cancel := context.WithTimeout(context.Background(), hostedStoreBudget)
	defer cancel()
	_ = s.mutateN(ctx, hostedEndRetries, func(rec *hostedRecord, _ time.Time) (bool, error) {
		_, n := rec.Nonces[nd]
		_, p := rec.Pending[pd]
		_, ss := rec.Sessions[newD]
		delete(rec.Nonces, nd)
		delete(rec.Pending, pd)
		delete(rec.Sessions, newD)
		return n || p || ss, nil
	})
}

func (ss kvSession) session(c credsSecret) *hostedSession {
	return &hostedSession{creds: c.sts(), identity: ss.Identity, arn: ss.ARN, account: ss.Account,
		expiry: time.Unix(0, ss.Expiry), lastActive: time.Unix(0, ss.LastActive)}
}

func credsOf(c *sts.Credentials) credsSecret {
	var out credsSecret
	if c == nil {
		return out
	}
	if c.AccessKeyId != nil {
		out.AccessKeyID = *c.AccessKeyId
	}
	if c.SecretAccessKey != nil {
		out.SecretAccessKey = *c.SecretAccessKey
	}
	if c.SessionToken != nil {
		out.SessionToken = *c.SessionToken
	}
	if c.Expiration != nil {
		out.Expiration = *c.Expiration
	}
	return out
}

func (c credsSecret) sts() *sts.Credentials {
	return &sts.Credentials{AccessKeyId: &c.AccessKeyID, SecretAccessKey: &c.SecretAccessKey, SessionToken: &c.SessionToken, Expiration: &c.Expiration}
}

func (s *kvState) signout(ctx context.Context, sessionID string) (bool, error) {
	d := digest("session", sessionID)
	var found bool
	// The write is made even for an absent session, so the answer rests on
	// an acknowledged revision and not on a possibly stale read.
	err := s.mutateN(ctx, hostedEndRetries, func(rec *hostedRecord, _ time.Time) (bool, error) {
		_, found = rec.Sessions[d]
		delete(rec.Sessions, d)
		return true, nil
	})
	return found, err
}

func (s *kvState) spend(ctx context.Context, nonce string) error {
	nd := digest("nonce", nonce)
	// The write is made even for an absent nonce, so a stale read cannot
	// leave a live nonce behind a refusal.
	return s.mutateN(ctx, hostedEndRetries, func(rec *hostedRecord, _ time.Time) (bool, error) {
		delete(rec.Nonces, nd)
		return true, nil
	})
}

func (s *kvState) admit(ctx context.Context, sessionID string) (*hostedSession, error) {
	return s.join(ctx, sessionID, false)
}

func (s *kvState) touch(ctx context.Context, sessionID string) error {
	_, err := s.join(ctx, sessionID, true)
	return err
}

// join adds the request to the open cohort for the session digest. A cohort
// closes when its read starts; later requests wait for the next cohort and
// its own revision check. No result is reused across cohorts.
func (s *kvState) join(ctx context.Context, sessionID string, renew bool) (*hostedSession, error) {
	d := digest("session", sessionID)
	ch := make(chan admitResult, 1)
	s.mu.Lock()
	c, ok := s.cohorts[d]
	switch {
	case !ok && len(s.cohorts) >= hostedMaxCohorts:
		s.mu.Unlock()
		return nil, errHostedBusy
	case !ok:
		c = &cohort{}
		s.cohorts[d] = c
		// The cohort serves later requests too, so it keeps no request's deadline.
		go s.runCohorts(context.WithoutCancel(ctx), d, c)
	case len(c.waiters) >= hostedMaxWaiters:
		s.mu.Unlock()
		return nil, errHostedBusy
	}
	c.waiters = append(c.waiters, cohortWaiter{renew: renew, ch: ch})
	s.mu.Unlock()
	select {
	case res := <-ch:
		return res.s, res.err
	case <-ctx.Done():
		return nil, errHostedBusy
	}
}

func (s *kvState) runCohorts(base context.Context, d string, c *cohort) {
	for {
		s.mu.Lock()
		batch := c.waiters
		c.waiters = nil
		if len(batch) == 0 {
			delete(s.cohorts, d)
			s.mu.Unlock()
			return
		}
		hook := s.afterCommit
		s.mu.Unlock()
		extend := false
		for _, w := range batch {
			extend = extend || w.renew
		}
		ctx, cancel := context.WithTimeout(base, hostedStoreBudget)
		res := s.admitOnce(ctx, d, extend)
		cancel()
		if res.err == nil && hook != nil {
			hook()
		}
		for _, w := range batch {
			w.ch <- res
		}
	}
}

// admitOnce checks the session and commits a revision check on the entry,
// so a cutoff or logout acknowledged before the read always applies.
func (s *kvState) admitOnce(ctx context.Context, d string, extend bool) admitResult {
	var ss kvSession
	var live bool
	err := s.mutate(ctx, func(rec *hostedRecord, now time.Time) (bool, error) {
		ss, live = s.liveSession(rec, d, now)
		if !live {
			return false, nil
		}
		if extend {
			ss.LastActive = now.UnixNano()
			rec.Sessions[d] = ss
		}
		return true, nil
	})
	if err != nil || !live {
		return admitResult{err: err}
	}
	var creds credsSecret
	if err := s.open("session", d, ss.Creds, &creds); err != nil {
		return admitResult{err: err}
	}
	return admitResult{s: ss.session(creds)}
}
