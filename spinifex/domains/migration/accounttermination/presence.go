package accounttermination

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
// lists the admissions it has not released when the record was written;
// Sessions lists the accounts whose AWS sessions it caches. At is the
// writer's clock, which a census compares like a copy lease.
type Presence struct {
	At       int64    `json:"at"`
	Role     string   `json:"role"`
	Node     string   `json:"node"`
	Instance string   `json:"instance"`
	First    uint64   `json:"first,omitempty"`
	Held     []string `json:"held"`
	Sessions []string `json:"sessions"`
	Stopped  bool     `json:"stopped,omitempty"`
}

// Beat writes this process's presence. The held set cannot change while the
// record is written, so a record written after an admission lists it until
// its release.
func (g *Gate) Beat(ctx context.Context, stopped bool) error {
	if g == nil || g.KV == nil || !validToken(g.Node) || !validToken(g.Instance) || !validRole(g.Role) {
		return fmt.Errorf("%w: no presence store", ErrUnknown)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	p := Presence{At: now().UnixMilli(), Role: g.Role, Node: g.Node, Instance: g.Instance, First: g.first, Held: []string{}, Sessions: []string{}, Stopped: stopped}
	for k := range g.held {
		p.Held = append(p.Held, k)
	}
	slices.Sort(p.Held)
	if g.Sessions != nil {
		p.Sessions = append(p.Sessions, g.Sessions()...)
		slices.Sort(p.Sessions)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	rev, err := g.KV.Put(ctx, PresenceKey(g.Node, g.Instance), raw)
	if err != nil {
		return err
	}
	if g.first == 0 {
		g.first = rev
	}
	return nil
}

// Run writes the presence every Every until ctx ends, then once more as
// stopped.
func (g *Gate) Run(ctx context.Context) {
	every := g.Every
	if every <= 0 {
		every = defaultBeat
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := g.Beat(ctx, false); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "Migration presence not written", "err", err)
		}
		select {
		case <-ctx.Done():
			if err := g.Beat(context.WithoutCancel(ctx), true); err != nil {
				slog.Warn("Migration presence not written at stop", "err", err)
			}
			return
		case <-tick.C:
		}
	}
}

// Follow writes the gate's presence and calls onSeal for each sealed account
// until ctx ends. Set Sessions before it starts.
func (g *Gate) Follow(ctx context.Context, onSeal func(accountID string)) {
	go g.Run(ctx)
	go WatchSeals(ctx, g.KV, onSeal)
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

// roleOf is the process role that takes an admission for action.
func roleOf(action string) string {
	if action == "copy" {
		return migrationv1.RoleDaemon
	}
	return migrationv1.RoleGateway
}

// WatchSeals calls onSeal for each sealed account: every seal present when
// the watch starts and each one written later. It runs until ctx ends.
func WatchSeals(ctx context.Context, kv jetstream.KeyValue, onSeal func(accountID string)) {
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
					onSeal(acct)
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
	// AdmissionReleased was released by its process; only its delete failed.
	AdmissionReleased = "released"
	// AdmissionReplaced belongs to a process run that a later run of the same
	// role on the same node has replaced.
	AdmissionReplaced = "replaced"
	// AdmissionUnknown belongs to a process that is not present and not
	// replaced, so its work may still commit.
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
	Admissions []Admission
	// SessionHolders are the processes that may still hold AWS sessions of
	// the account.
	SessionHolders []SessionHolder
}

// SessionHolder is one process that listed the account's sessions. State is
// AdmissionLive for a present process and AdmissionUnknown for a lost one.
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

// Take reads every admission of the account and every presence record. An
// unreadable record fails the census, so nothing is cleared on a guess.
func (c *Census) Take(ctx context.Context, accountID string) (Snapshot, error) {
	if c == nil || c.JS == nil || c.KV == nil || c.Bucket == "" || !validToken(accountID) {
		return Snapshot{}, fmt.Errorf("%w: no census store", ErrUnknown)
	}
	procs, err := c.presence(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	keys, err := c.keys(ctx, AdmissionFilter(accountID))
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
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
		node, instance, action, ok := parseAdmission(accountID, key)
		if !ok {
			return Snapshot{}, fmt.Errorf("admission key %s is not valid", key)
		}
		snap.Admissions = append(snap.Admissions, Admission{Key: key, Revision: msg.Sequence,
			State: c.classify(procs, key, msg.Sequence, node, instance, roleOf(action))})
	}
	for _, p := range procs {
		// A stopped process wrote its last record on exit; its memory is gone.
		if !slices.Contains(p.Sessions, accountID) || p.Stopped {
			continue
		}
		state := AdmissionLive
		if !c.fresh(p) {
			state = AdmissionUnknown
			if c.replaced(procs, p.Node, p.Role, p.Instance, p.Revision) {
				continue
			}
		}
		snap.SessionHolders = append(snap.SessionHolders, SessionHolder{Process: PresenceKey(p.Node, p.Instance), State: state})
	}
	return snap, nil
}

// Clear deletes an admission at its census revision, so a newer write to the
// key is never removed.
func (c *Census) Clear(ctx context.Context, a Admission) error {
	if a.State != AdmissionReleased && a.State != AdmissionReplaced {
		return fmt.Errorf("admission %s is %s and is kept", a.Key, a.State)
	}
	return c.KV.Delete(ctx, a.Key, jetstream.LastRevision(a.Revision))
}

func (c *Census) classify(procs []presenceEntry, key string, rev uint64, node, instance, role string) string {
	after := rev
	for _, p := range procs {
		if p.Node != node || p.Instance != instance {
			continue
		}
		if p.Revision > rev && !slices.Contains(p.Held, key) {
			return AdmissionReleased
		}
		if c.fresh(p) && !p.Stopped {
			return AdmissionLive
		}
		after = max(after, p.Revision)
	}
	if c.replaced(procs, node, role, instance, after) {
		return AdmissionReplaced
	}
	return AdmissionUnknown
}

// replaced is true when a present run of role on node started after the
// stream position after, so the run named by instance has ended.
func (c *Census) replaced(procs []presenceEntry, node, role, instance string, after uint64) bool {
	for _, q := range procs {
		if q.Node == node && q.Role == role && q.Instance != instance && c.fresh(q) && !q.Stopped && q.first() > after {
			return true
		}
	}
	return false
}

func (p presenceEntry) first() uint64 {
	if p.First != 0 {
		return p.First
	}
	return p.Revision
}

func (c *Census) fresh(p presenceEntry) bool {
	return p.At > 0 && c.now().Sub(time.UnixMilli(p.At)) <= c.window()
}

func (c *Census) presence(ctx context.Context) ([]presenceEntry, error) {
	keys, err := c.keys(ctx, PresenceFilter())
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

func (c *Census) keys(ctx context.Context, filter string) ([]string, error) {
	lister, err := c.KV.ListKeysFiltered(ctx, filter)
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", filter, err)
	}
	var keys []string
	for k := range lister.Keys() {
		keys = append(keys, k)
	}
	return keys, nil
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
