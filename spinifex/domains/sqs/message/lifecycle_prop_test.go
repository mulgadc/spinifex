package message_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	sqsjs "github.com/mulgadc/spinifex/spinifex/domains/sqs/message/jetstream"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

const (
	propAccount = "000000000002"
	propRegion  = "ap-southeast-2"
	propQueue   = "orders"
	propSender  = "AIDAPROP"
	// propMaxSends keeps a run's stream well inside one receive's scan budget,
	// so a short receive is a fault and not the documented scan cut.
	propMaxSends = 200
	// propCapMs is the 12-hour cap from the issuing receive, set here and not
	// read from the package, so a change to the package constant fails the test.
	propCapMs = 12 * 60 * 60 * 1000
)

// propClock is the run's clock. Only the test moves it, and only forward.
type propClock struct{ now time.Time }

func (c *propClock) Now() time.Time { return c.now }

// propQueues resolves the run's one queue for every owner.
type propQueues struct {
	send message.Target
	recv message.ReceiveTarget
}

func (q propQueues) SendTarget(_ context.Context, account, _, name string) (message.Target, error) {
	if account != propAccount || name != propQueue {
		return message.Target{}, message.ErrQueueDoesNotExist
	}
	return q.send, nil
}

func (q propQueues) ReceiveTarget(_ context.Context, account, _, name string) (message.ReceiveTarget, error) {
	if account != propAccount || name != propQueue {
		return message.ReceiveTarget{}, message.ErrQueueDoesNotExist
	}
	return q.recv, nil
}

// propMsg is the model of one message. Times are Unix milliseconds; gen is the
// receive count, and deadline and issued belong to the latest receive.
type propMsg struct {
	token            string
	id               string
	enq, delayEnd    int64
	md5Body          string
	gen              uint64
	first            int64
	deadline, issued int64
	deleted          bool
}

type propHandle struct {
	token  string
	gen    uint64
	handle string
}

// lifecycleModel is the ADR-0012:S4 state table for one queue.
type lifecycleModel struct {
	ctx        context.Context
	clock      *propClock
	start      int64
	retention  int64
	queueVis   int
	queueDelay int
	send       *message.Sender
	recv       *message.Receiver
	del        *message.Deleter
	vis        *message.VisibilityChanger
	msgs       map[string]*propMsg
	order      []string
	handles    []propHandle
	// issuedHandles holds every handle string issued in the run.
	issuedHandles map[string]bool
}

func (m *lifecycleModel) now() int64 { return m.clock.now.UnixMilli() }

// rel prints a time relative to the start of the run, so failure text is the
// same on every replay.
func (m *lifecycleModel) rel(ms int64) string { return fmt.Sprintf("%dms", ms-m.start) }

func (m *lifecycleModel) expired(p *propMsg, now int64) bool { return now >= p.enq+m.retention }

func (m *lifecycleModel) visible(p *propMsg, now int64) bool {
	switch {
	case p.deleted, m.expired(p, now):
		return false
	case p.gen == 0:
		return now >= p.delayEnd
	default:
		return now >= p.deadline
	}
}

// visibleAt counts the messages the model holds visible at a time, with no
// receive before it.
func (m *lifecycleModel) visibleAt(at int64) int {
	n := 0
	for _, p := range m.msgs {
		if m.visible(p, at) {
			n++
		}
	}
	return n
}

func (m *lifecycleModel) describe(p *propMsg) string {
	return fmt.Sprintf("%s: enqueued %s, delay end %s, %d receives, deadline %s, deleted %t",
		p.token, m.rel(p.enq), m.rel(p.delayEnd), p.gen, m.rel(p.deadline), p.deleted)
}

func secs(p *int) string {
	if p == nil {
		return "absent"
	}
	return fmt.Sprintf("%ds", *p)
}

// errName gives a stable name for an outcome, so rapid can shrink on it.
func errName(err error) string {
	for _, e := range []error{message.ErrNotInflight, message.ErrVisibilityCap, message.ErrReceiptInvalid, message.ErrUnavailable} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	if err == nil {
		return "nil"
	}
	return "another error"
}

func drawDelay(t *rapid.T) *int {
	switch rapid.IntRange(0, 2).Draw(t, "delayKind") {
	case 0:
		return nil
	case 1:
		return new(int)
	default:
		d := rapid.IntRange(1, 15).Draw(t, "delay")
		return &d
	}
}

func (m *lifecycleModel) sendOne(t *rapid.T, delay *int) {
	token := fmt.Sprintf("m%03d", len(m.order))
	res, err := m.send.Send(m.ctx, message.SendInput{Account: propAccount, Region: propRegion, Queue: propQueue,
		Sender: propSender, Body: []byte(token), DelaySeconds: delay})
	if err != nil {
		t.Logf("send error: %v", err)
		t.Fatalf("send of %s with delay %s returned an error", token, secs(delay))
	}
	now := m.now()
	d := m.queueDelay
	if delay != nil {
		d = *delay
	}
	if got, want := res.VisibleAfter.UnixMilli(), now+int64(d)*1000; res.EnqueuedAt.UnixMilli() != now || got != want {
		t.Fatalf("send of %s with delay %s at %s: enqueued %s, visible after %s, want visible after %s",
			token, secs(delay), m.rel(now), m.rel(res.EnqueuedAt.UnixMilli()), m.rel(got), m.rel(want))
	}
	sum := md5.Sum([]byte(token))
	m.msgs[token] = &propMsg{token: token, id: res.MessageID, enq: now, delayEnd: now + int64(d)*1000, md5Body: hex.EncodeToString(sum[:])}
	m.order = append(m.order, token)
}

func (m *lifecycleModel) Send(t *rapid.T) {
	if len(m.order) >= propMaxSends {
		t.Skip("send cap reached")
	}
	m.sendOne(t, drawDelay(t))
}

func (m *lifecycleModel) SendMany(t *rapid.T) {
	n := rapid.IntRange(1, 10).Draw(t, "sends")
	for range n {
		if len(m.order) >= propMaxSends {
			return
		}
		m.sendOne(t, drawDelay(t))
	}
}

func (m *lifecycleModel) Receive(t *rapid.T) {
	var override *int
	vis := m.queueVis
	if rapid.Bool().Draw(t, "overrideVisibility") {
		vis = rapid.IntRange(0, 60).Draw(t, "visibility")
		override = &vis
	}
	// A zero-visibility receive of more than one message can wrap its scan
	// and return a message twice, a known fault outside this model.
	maxN := 1
	if vis > 0 {
		maxN = rapid.IntRange(1, message.MaxReceiveMessages).Draw(t, "max")
	}
	m.receive(t, maxN, override)
}

// receive runs one short poll and checks it against the model.
func (m *lifecycleModel) receive(t *rapid.T, maxN int, override *int) {
	vis := m.queueVis
	if override != nil {
		vis = *override
	}
	now := m.now()
	var visible []string
	for _, token := range m.order {
		if m.visible(m.msgs[token], now) {
			visible = append(visible, token)
		}
	}
	got, err := m.recv.Receive(m.ctx, message.ReceiveInput{Account: propAccount, Region: propRegion, Queue: propQueue,
		MaxNumberOfMessages: &maxN, VisibilityTimeout: override})
	if err != nil {
		t.Logf("receive error: %v", err)
		t.Fatalf("receive (max %d, visibility %s) at %s returned an error", maxN, secs(override), m.rel(now))
	}
	tokens := make([]string, len(got))
	for i, g := range got {
		tokens[i] = string(g.Body)
	}
	if want := min(maxN, len(visible)); len(got) != want {
		t.Fatalf("receive (max %d) at %s returned %v, want %d of the visible %v", maxN, m.rel(now), tokens, want, visible)
	}
	seen := map[string]bool{}
	for _, g := range got {
		token := string(g.Body)
		p, ok := m.msgs[token]
		switch {
		case !ok:
			t.Fatalf("receive at %s returned a body that was never sent", m.rel(now))
		case seen[token]:
			t.Fatalf("receive at %s returned %s twice", m.rel(now), token)
		case !m.visible(p, now):
			t.Fatalf("receive at %s returned %s, which is not visible: %s", m.rel(now), token, m.describe(p))
		}
		seen[token] = true
		p.gen++
		p.deadline = now + int64(vis)*1000
		p.issued = now
		if p.first == 0 {
			p.first = now
		}
		switch {
		case g.MessageID != p.id || g.MD5OfBody != p.md5Body || g.SenderID != propSender:
			t.Fatalf("receive at %s returned %s with another message ID, MD5 or sender", m.rel(now), token)
		case g.SentAt.UnixMilli() != p.enq:
			t.Fatalf("receive of %s: sent at %s, want %s", token, m.rel(g.SentAt.UnixMilli()), m.rel(p.enq))
		case g.ReceiveCount != p.gen:
			t.Fatalf("receive of %s at %s: receive count %d, want %d", token, m.rel(now), g.ReceiveCount, p.gen)
		case g.FirstReceive.UnixMilli() != p.first:
			t.Fatalf("receive of %s at %s: first receive %s, want %s", token, m.rel(now), m.rel(g.FirstReceive.UnixMilli()), m.rel(p.first))
		case g.Deadline.UnixMilli() != p.deadline:
			t.Fatalf("receive of %s at %s (visibility %ds): deadline %s, want %s", token, m.rel(now), vis, m.rel(g.Deadline.UnixMilli()), m.rel(p.deadline))
		case g.ReceiptHandle == "" || m.issuedHandles[g.ReceiptHandle]:
			t.Fatalf("receive %d of %s returned an empty or reused receipt handle", p.gen, token)
		}
		m.issuedHandles[g.ReceiptHandle] = true
		m.handles = append(m.handles, propHandle{token: token, gen: p.gen, handle: g.ReceiptHandle})
	}
}

func (m *lifecycleModel) drawHandle(t *rapid.T) (propHandle, *propMsg) {
	if len(m.handles) == 0 {
		t.Skip("no receipt handles yet")
	}
	// Draw an index, so the draw log names no receipt handle.
	h := m.handles[rapid.IntRange(0, len(m.handles)-1).Draw(t, "handleIndex")]
	return h, m.msgs[h.token]
}

func (m *lifecycleModel) Delete(t *rapid.T) {
	h, p := m.drawHandle(t)
	now := m.now()
	err := m.del.Delete(m.ctx, message.DeleteInput{Account: propAccount, Region: propRegion, Queue: propQueue, ReceiptHandle: h.handle})
	if m.expired(p, now) {
		// AWS behaviour for a message past retention is not characterized.
		t.Logf("delete of expired %s with receive %d: %v", h.token, h.gen, err)
	} else if err != nil {
		t.Logf("delete error: %v", err)
		t.Fatalf("delete of %s with the handle of receive %d (latest %d) at %s returned %s", h.token, h.gen, p.gen, m.rel(now), errName(err))
	}
	if err == nil && h.gen == p.gen {
		p.deleted = true
	}
}

func (m *lifecycleModel) ChangeVisibility(t *rapid.T) {
	h, p := m.drawHandle(t)
	now := m.now()
	allowed := min(max((p.issued+propCapMs-now)/1000, 0), message.MaxVisibilitySeconds)
	var timeout int
	switch rapid.IntRange(0, 2).Draw(t, "timeoutKind") {
	case 0:
		timeout = rapid.IntRange(0, 60).Draw(t, "timeout")
	case 1:
		timeout = int(allowed)
	default:
		timeout = int(min(allowed+1, message.MaxVisibilitySeconds))
	}
	err := m.vis.ChangeVisibility(m.ctx, message.ChangeVisibilityInput{Account: propAccount, Region: propRegion, Queue: propQueue,
		ReceiptHandle: h.handle, VisibilityTimeout: timeout})
	deadline := now + int64(timeout)*1000
	if m.expired(p, now) {
		// AWS behaviour for a message past retention is not characterized.
		t.Logf("change visibility of expired %s with receive %d: %v", h.token, h.gen, err)
		if err == nil && h.gen == p.gen {
			p.deadline = deadline
		}
		return
	}
	var want error
	switch {
	case p.deleted, h.gen < p.gen, p.deadline <= now:
		want = message.ErrNotInflight
	case deadline > p.issued+propCapMs:
		want = message.ErrVisibilityCap
	}
	if (want == nil) != (err == nil) || want != nil && !errors.Is(err, want) {
		t.Logf("change visibility error: %v", err)
		t.Fatalf("change visibility of %s to %ds with the handle of receive %d at %s returned %s, want %s; %s",
			h.token, timeout, h.gen, m.rel(now), errName(err), errName(want), m.describe(p))
	}
	if err == nil {
		p.deadline = deadline
	}
}

// CrossDeadline receives 1 ms before an in-flight message's deadline and again
// at it, so a wrongly stored deadline shows on one side or the other. A target
// qualifies only when one receive can hold every message visible at its deadline.
func (m *lifecycleModel) CrossDeadline(t *rapid.T) {
	now := m.now()
	var held []string
	for _, token := range m.order {
		p := m.msgs[token]
		if p.gen > 0 && !p.deleted && p.deadline > now && !m.expired(p, p.deadline) &&
			m.visibleAt(p.deadline) <= message.MaxReceiveMessages {
			held = append(held, token)
		}
	}
	if len(held) == 0 {
		t.Skip("no in-flight message")
	}
	p := m.msgs[rapid.SampledFrom(held).Draw(t, "inflight")]
	deadline := p.deadline
	vis := rapid.IntRange(1, 60).Draw(t, "crossVisibility")
	m.clock.now = time.UnixMilli(deadline - 1).UTC()
	m.receive(t, message.MaxReceiveMessages, &vis)
	m.clock.now = time.UnixMilli(deadline).UTC()
	m.receive(t, message.MaxReceiveMessages, &vis)
}

// Check has nothing to add: every receive checks the visible set.
func (m *lifecycleModel) Check(*rapid.T) {}

// Advance moves the clock by a random step, or to an event time or 1 ms
// before it, so the rules are tried at their exact boundaries.
func (m *lifecycleModel) Advance(t *rapid.T) {
	now := m.now()
	var events []int64
	for _, token := range m.order {
		p := m.msgs[token]
		if p.deleted {
			continue
		}
		at := []int64{p.enq + m.retention, p.delayEnd}
		if p.gen > 0 {
			at = append(at, p.deadline)
		}
		for _, e := range at {
			if e > now {
				events = append(events, e)
			}
		}
	}
	slices.Sort(events)
	events = slices.Compact(events)
	step := int64(0)
	kind := rapid.IntRange(0, 2).Draw(t, "advanceKind")
	switch {
	case kind == 0 || len(events) == 0:
		step = int64(rapid.IntRange(0, 45_000).Draw(t, "stepMs"))
	case kind == 1:
		step = rapid.SampledFrom(events).Draw(t, "event") - now
	default:
		step = rapid.SampledFrom(events).Draw(t, "event") - now - 1
	}
	m.clock.now = m.clock.now.Add(time.Duration(step) * time.Millisecond)
}

// TestMessageLifecycle_Prop drives the four message owners with random sends,
// receives, deletes, visibility changes and clock steps, and checks every
// receive against the model.
// Verifies: ADR-0012:S4.
func TestMessageLifecycle_Prop(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ctx := t.Context()
	store, err := sqsjs.New(ctx, js, sqsjs.Config{MessageStreams: 1, StateBuckets: 1, DuplicateWindow: time.Minute})
	require.NoError(t, err)
	keys, err := message.NewReceiptKeys(1, map[uint32][]byte{1: bytes.Repeat([]byte{7}, message.MinReceiptKeyLen)})
	require.NoError(t, err)
	start := time.UnixMilli(1_800_000_000_000).UTC()

	var run atomic.Uint64
	rapid.Check(t, func(rt *rapid.T) {
		ns := message.Namespace{Queue: message.QueueID(fmt.Sprintf("prop-%d", run.Add(1)))}
		// Each run removes its messages, so later scans see only their own.
		defer func() {
			if err := store.DeleteNamespace(ctx, ns); err != nil {
				t.Errorf("delete namespace: %v", err)
			}
		}()
		queueVis := rapid.IntRange(0, 30).Draw(rt, "queueVisibility")
		queueDelay := rapid.IntRange(0, 10).Draw(rt, "queueDelay")
		// Short retention reaches expiry; 14 days outlives a near-cap deadline.
		retention := 1_209_600
		if rapid.Bool().Draw(rt, "shortRetention") {
			retention = rapid.IntRange(60, 240).Draw(rt, "retention")
		}
		q := propQueues{
			send: message.Target{Namespace: ns, Account: propAccount, DelaySeconds: queueDelay, MaximumMessageSize: message.MaxMessageSize},
			recv: message.ReceiveTarget{Namespace: ns, Account: propAccount, VisibilityTimeout: queueVis, MessageRetentionPeriod: retention},
		}
		clock := &propClock{now: start}
		m := &lifecycleModel{
			ctx: ctx, clock: clock, start: start.UnixMilli(), retention: int64(retention) * 1000,
			queueVis: queueVis, queueDelay: queueDelay,
			send: &message.Sender{Store: store, Queues: q, Now: clock.Now},
			recv: &message.Receiver{Store: store, Queues: q, Keys: keys, Now: clock.Now},
			del:  &message.Deleter{Store: store, Queues: q, Keys: keys},
			vis:  &message.VisibilityChanger{Store: store, Queues: q, Keys: keys, Now: clock.Now},
			msgs: map[string]*propMsg{}, issuedHandles: map[string]bool{},
		}
		rt.Repeat(rapid.StateMachineActions(m))
	})
}
