package accounttermination

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

const presencePrefix = "live"

// defaultBeat is how often a process writes its presence.
const defaultBeat = 10 * time.Second

// PresenceKey is the presence record of one process run.
func PresenceKey(node, instance string) string { return presencePrefix + "." + node + "." + instance }

// PresenceFilter matches every presence record.
func PresenceFilter() string { return presencePrefix + ".>" }

// Presence is what one process run reports about its migration work. Held
// lists the admissions it has not released when the record was written.
// Evicted maps each sealed account to the seal revision whose AWS sessions
// it dropped. Exited is written once, after its work joined. At is the
// writer's clock, which a census compares like a copy lease.
type Presence struct {
	At       int64             `json:"at"`
	Role     string            `json:"role"`
	Node     string            `json:"node"`
	Instance string            `json:"instance"`
	Held     []string          `json:"held"`
	Evicted  map[string]uint64 `json:"evicted,omitempty"`
	Exited   bool              `json:"exited,omitempty"`
}

// ErrExited means the gate's process has ended its migration work.
var ErrExited = errors.New("the process has stopped its migration work")

// Beat writes this process's presence. The held set cannot change while the
// record is written, so a record written after an admission lists it until
// its release.
func (g *Gate) Beat(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.write(ctx, false)
}

// write stores the presence record with g.mu held. After the exit record no
// other record is written.
func (g *Gate) write(ctx context.Context, exited bool) error {
	if g.KV == nil || !validToken(g.Node) || !validToken(g.Instance) || !validRole(g.Role) {
		return fmt.Errorf("%w: no presence store", ErrUnknown)
	}
	if g.exited {
		return ErrExited
	}
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	p := Presence{At: now().UnixMilli(), Role: g.Role, Node: g.Node, Instance: g.Instance, Held: []string{}, Exited: exited}
	for k := range g.held {
		p.Held = append(p.Held, k)
	}
	slices.Sort(p.Held)
	if len(g.evicted) > 0 {
		p.Evicted = maps.Clone(g.evicted)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	if _, err := g.KV.Put(ctx, PresenceKey(g.Node, g.Instance), raw); err != nil {
		return err
	}
	g.present = true
	g.exited = exited
	return nil
}

// Run writes the presence every Every until ctx ends. An end of ctx writes
// nothing: only Exit, after the work joined, records that the process ended.
func (g *Gate) Run(ctx context.Context) {
	every := g.Every
	if every <= 0 {
		every = defaultBeat
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := g.Beat(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, ErrExited) {
			slog.WarnContext(ctx, "Migration presence not written", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Exit records that this process ended its migration work. It refuses every
// later admission, waits until ctx ends for the held ones to be released, and
// writes the exit record only then. drop must forget every cached AWS session.
func (g *Gate) Exit(ctx context.Context, drop func()) error {
	g.mu.Lock()
	g.closed = true
	var idle chan struct{}
	if len(g.held) > 0 {
		if g.idle == nil {
			g.idle = make(chan struct{})
		}
		idle = g.idle
	}
	g.mu.Unlock()
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			g.mu.Lock()
			held := len(g.held)
			g.mu.Unlock()
			return fmt.Errorf("%d migration admissions are still held; the exit is not recorded", held)
		}
	}
	if drop != nil {
		drop()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.write(ctx, true)
}

// Evicted records that this process dropped the account's AWS sessions at
// the seal revision, and writes the presence that shows it.
func (g *Gate) Evicted(ctx context.Context, accountID string, sealRevision uint64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.evicted == nil {
		g.evicted = map[string]uint64{}
	}
	if sealRevision > g.evicted[accountID] {
		g.evicted[accountID] = sealRevision
	}
	return g.write(ctx, false)
}

// Follow writes the gate's presence and calls evict for each account seal
// until ctx ends. The eviction is recorded only after evict returns, when the
// process holds no AWS session of the account and refuses new ones.
func (g *Gate) Follow(ctx context.Context, evict func(accountID string)) {
	go g.Run(ctx)
	go WatchSeals(ctx, g.KV, func(accountID string, rev uint64) {
		evict(accountID)
		if err := g.Evicted(ctx, accountID, rev); err != nil && ctx.Err() == nil && !errors.Is(err, ErrExited) {
			slog.WarnContext(ctx, "Migration session eviction not recorded", "accountId", accountID, "err", err)
		}
	})
}

// Sealed reads the account's seal at the stream leader. Any message on the
// seal key, a delete marker included, is a seal.
func (g *Gate) Sealed(ctx context.Context, accountID string) (bool, error) {
	if g == nil || g.JS == nil || g.Bucket == "" || !validToken(accountID) {
		return false, fmt.Errorf("%w: no seal store", ErrUnknown)
	}
	_, err := kvstore.LeaderMsgGet(ctx, g.JS, "KV_"+g.Bucket, kvstore.MsgGetRequest{LastFor: "$KV." + g.Bucket + "." + SealKey(accountID)})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, jetstream.ErrMsgNotFound):
		return false, nil
	default:
		return false, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
}

// SealReader reads whether an account is sealed.
type SealReader interface {
	Sealed(ctx context.Context, accountID string) (bool, error)
}

var _ SealReader = (*Gate)(nil)

func validRole(r string) bool { return r == migrationv1.RoleGateway || r == migrationv1.RoleDaemon }

// WatchSeals calls onSeal with each sealed account and its seal revision:
// every seal present when the watch starts and each one written later. It
// runs until ctx ends.
func WatchSeals(ctx context.Context, kv jetstream.KeyValue, onSeal func(accountID string, rev uint64)) {
	for ctx.Err() == nil {
		w, err := kv.Watch(ctx, sealPrefix+".*")
		if err != nil {
			slog.WarnContext(ctx, "Migration seal watch failed; retrying", "err", err)
		} else {
			for e := range w.Updates() {
				if e == nil {
					continue
				}
				if acct := strings.TrimPrefix(e.Key(), sealPrefix+"."); validToken(acct) {
					onSeal(acct, e.Revision())
				}
			}
			_ = w.Stop()
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

// Admission states of a drain census.
const (
	// AdmissionLive is held by a process that is still present.
	AdmissionLive = "live"
	// AdmissionReleased was released by its own process; only its delete
	// failed. A later record of that process omits it.
	AdmissionReleased = "released"
	// AdmissionUnknown belongs to a process that is not present and did not
	// show its release, so its work may still commit.
	AdmissionUnknown = "unknown"
)

// Admission is one admission of an account in a drain census.
type Admission struct {
	Key      string
	Revision uint64
	State    string
}

// presenceEntry is one presence record as the stream leader stores it.
type presenceEntry struct {
	Presence

	Revision uint64
}

// Census reads the admissions and presence records that a drain needs. All
// reads go to the stream leader.
type Census struct {
	JS     jetstream.JetStream
	KV     jetstream.KeyValue
	Bucket string
	// Window is how old a presence record may be and still count as present.
	Window time.Duration
	Now    func() time.Time
}

// Snapshot is one census of an account.
type Snapshot struct {
	// SealRevision is the account's seal that the evictions are checked against.
	SealRevision uint64
	Admissions   []Admission
	// SessionHolders are the processes that have not shown that they dropped
	// the account's AWS sessions at the seal revision.
	SessionHolders []SessionHolder
}

// SessionHolder is one process that may still hold AWS sessions of the
// account. State is AdmissionLive for a present process and AdmissionUnknown
// for a lost one.
type SessionHolder struct {
	Process string
	State   string
}

func (c *Census) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Census) window() time.Duration {
	if c.Window > 0 {
		return c.Window
	}
	return 3 * defaultBeat
}

// Take reads the account's seal, every admission of the account and every
// presence record. An unreadable record or a truncated list fails the
// census, so nothing is cleared on a guess.
func (c *Census) Take(ctx context.Context, accountID string) (Snapshot, error) {
	if c == nil || c.JS == nil || c.KV == nil || c.Bucket == "" || !validToken(accountID) {
		return Snapshot{}, fmt.Errorf("%w: no census store", ErrUnknown)
	}
	seal, err := c.leader(ctx, SealKey(accountID))
	if err != nil {
		return Snapshot{}, fmt.Errorf("%w: read seal: %w", ErrUnknown, err)
	}
	procs, err := c.presence(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	keys, err := ListKeys(ctx, c.KV, AdmissionFilter(accountID))
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{SealRevision: seal.Sequence}
	for _, key := range keys {
		msg, err := c.leader(ctx, key)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return Snapshot{}, err
		}
		if deleted(msg) {
			continue
		}
		node, instance, _, ok := parseAdmission(accountID, key)
		if !ok {
			return Snapshot{}, fmt.Errorf("admission key %s is not valid", key)
		}
		snap.Admissions = append(snap.Admissions, Admission{Key: key, Revision: msg.Sequence,
			State: c.classify(procs, key, msg.Sequence, node, instance)})
	}
	for _, p := range procs {
		if p.Exited || p.Evicted[accountID] >= seal.Sequence {
			continue
		}
		state := AdmissionLive
		if !c.fresh(p) {
			state = AdmissionUnknown
		}
		snap.SessionHolders = append(snap.SessionHolders, SessionHolder{Process: PresenceKey(p.Node, p.Instance), State: state})
	}
	return snap, nil
}

// Sealed reads the account's seal at the stream leader, as Gate.Sealed does.
func (c *Census) Sealed(ctx context.Context, accountID string) (bool, error) {
	if c == nil || c.JS == nil || c.Bucket == "" || !validToken(accountID) {
		return false, fmt.Errorf("%w: no census store", ErrUnknown)
	}
	_, err := c.leader(ctx, SealKey(accountID))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, jetstream.ErrMsgNotFound):
		return false, nil
	default:
		return false, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
}

// Clear deletes a released admission at its census revision, so a newer
// write to the key is never removed.
func (c *Census) Clear(ctx context.Context, a Admission) error {
	if a.State != AdmissionReleased {
		return fmt.Errorf("admission %s is %s and is kept", a.Key, a.State)
	}
	return c.KV.Delete(ctx, a.Key, jetstream.LastRevision(a.Revision))
}

// classify reads only the admission's own process. A record stored after the
// admission that omits it shows the release; nothing else retires it.
func (c *Census) classify(procs []presenceEntry, key string, rev uint64, node, instance string) string {
	for _, p := range procs {
		if p.Node != node || p.Instance != instance {
			continue
		}
		if p.Revision > rev && !slices.Contains(p.Held, key) {
			return AdmissionReleased
		}
		if c.fresh(p) && !p.Exited {
			return AdmissionLive
		}
	}
	return AdmissionUnknown
}

func (c *Census) fresh(p presenceEntry) bool {
	return p.At > 0 && c.now().Sub(time.UnixMilli(p.At)) <= c.window()
}

func (c *Census) presence(ctx context.Context) ([]presenceEntry, error) {
	keys, err := ListKeys(ctx, c.KV, PresenceFilter())
	if err != nil {
		return nil, err
	}
	var out []presenceEntry
	for _, key := range keys {
		msg, err := c.leader(ctx, key)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if deleted(msg) {
			continue
		}
		var p Presence
		if err := json.Unmarshal(msg.Data, &p); err != nil || PresenceKey(p.Node, p.Instance) != key || !validRole(p.Role) {
			return nil, fmt.Errorf("presence record %s is not readable", key)
		}
		out = append(out, presenceEntry{Presence: p, Revision: msg.Sequence})
	}
	return out, nil
}

func (c *Census) leader(ctx context.Context, key string) (*jetstream.RawStreamMsg, error) {
	return kvstore.LeaderMsgGet(ctx, c.JS, "KV_"+c.Bucket, kvstore.MsgGetRequest{LastFor: "$KV." + c.Bucket + "." + key})
}

func deleted(msg *jetstream.RawStreamMsg) bool {
	op := msg.Header.Get("KV-Operation")
	return op == "DEL" || op == "PURGE"
}

// parseAdmission splits sadm.<account>.<node>.<instance>.<action>-<id>.
func parseAdmission(accountID, key string) (node, instance, action string, ok bool) {
	parts := strings.Split(key, ".")
	if len(parts) != 5 || parts[0] != admissionPrefix || parts[1] != accountID {
		return "", "", "", false
	}
	i := strings.LastIndex(parts[4], "-")
	if i <= 0 {
		return "", "", "", false
	}
	return parts[2], parts[3], parts[4][:i], true
}
