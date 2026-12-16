package run

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

const otherAccount = "000000000002"

// blockingSessions holds every AWS session request until its job ends, and
// reports the account of each request.
type blockingSessions struct{ entered chan string }

func (b blockingSessions) Credentials(ctx context.Context, conn issuer.Connection, _ string) (issuer.Session, error) {
	select {
	case b.entered <- conn.AccountID:
	default:
	}
	<-ctx.Done()
	return issuer.Session{}, ctx.Err()
}

// accountConnections returns an active connection of the account asked for.
type accountConnections struct{}

func (accountConnections) Get(_ context.Context, accountID, id string) (connect.Record, error) {
	return connect.Record{ConnectionID: id, AccountID: accountID, Status: connect.StatusActive, Region: "ap-southeast-2"}, nil
}

func awaitAccount(t *testing.T, entered <-chan string, account string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case got := <-entered:
			if got == account {
				return
			}
		case <-deadline:
			t.Fatalf("no AWS request of account %s", account)
		}
	}
}

func assessmentEnds(t *testing.T, svc *Service, account, id string) *Assessment {
	t.Helper()
	var a *Assessment
	require.Eventually(t, func() bool {
		var err error
		a, err = svc.Store.GetAssessment(t.Context(), account, id)
		return err == nil && a.Status != StatusRunning
	}, 10*time.Second, 10*time.Millisecond)
	return a
}

// StopAccount ends the running assessment of the account, which says why,
// and leaves another account's assessment running.
func TestStopAccountEndsARunningAssessment(t *testing.T) {
	h := newHarness(t)
	svc, _ := newService(t, h, "gw-1")
	sessions := blockingSessions{entered: make(chan string, 16)}
	svc.AWS, svc.Connections = sessions, accountConnections{}
	id, err := svc.StartAssessment(t.Context(), principal, "conn-1", "", "")
	require.NoError(t, err)
	awaitAccount(t, sessions.entered, testAccount)
	other := Principal{AccountID: otherAccount, PrincipalType: "user", UserName: "u"}
	otherID, err := svc.StartAssessment(t.Context(), other, "conn-1", "", "")
	require.NoError(t, err)
	awaitAccount(t, sessions.entered, otherAccount)

	svc.StopAccount(testAccount)
	a := assessmentEnds(t, svc, testAccount, id)
	assert.Equal(t, StatusFailed, a.Status)
	assert.Equal(t, msgAccountClosed, a.StatusMessage)
	require.Eventually(t, func() bool { return len(h.keys(accounttermination.AdmissionFilter(testAccount))) == 0 },
		10*time.Second, 10*time.Millisecond, "the assessment releases its admission")

	o, err := svc.Store.GetAssessment(t.Context(), otherAccount, otherID)
	require.NoError(t, err)
	assert.Equal(t, StatusRunning, o.Status, "another account is not stopped")
	assert.Len(t, h.keys(accounttermination.AdmissionFilter(otherAccount)), 1)

	svc.StopAccount(otherAccount)
	assessmentEnds(t, svc, otherAccount, otherID)
}

// StopAccount sends the running OpenTofu apply of the account the stop and
// records that the account is being closed.
func TestStopAccountEndsARunningApply(t *testing.T) {
	applying := make(chan struct{})
	tf := &fnTofu{fn: func(ctx context.Context, _ string, handle func(string), args []string) error {
		switch args[0] {
		case "plan":
			handle(cleanPlan)
		case "apply":
			close(applying)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	h, svc, _ := partialApplyFixture(t, nil, false, tf)
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
	select {
	case <-applying:
	case <-time.After(10 * time.Second):
		t.Fatal("the apply did not start")
	}
	svc.StopAccount(otherAccount)
	assert.Equal(t, StatusRunning, h.record().Status, "another account's stop leaves the apply")

	svc.StopAccount(testAccount)
	m := waitFor(t, h, "the apply ends", func(m *Migration) bool { return m.Status != StatusRunning })
	assert.Equal(t, StatusFailed, m.Status)
	assert.Equal(t, msgAccountClosed, m.StatusMessage)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, svc.Drain(ctx), "no apply is left running")
	assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)))
}

// A job that starts after StopAccount ends before it runs OpenTofu; another
// account still applies.
func TestAStoppedAccountRunsNoLaterJob(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		h, svc, _ := partialApplyFixture(t, nil, false, &fnTofu{fn: func(context.Context, string, func(string), []string) error { return nil }})
		svc.StopAccount(testAccount)
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
		m := waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status != StatusRunning })
		assert.Equal(t, msgAccountClosed, m.StatusMessage)
		assert.Empty(t, svc.Tofu.(*fnTofu).runs)
	})
	t.Run("another account", func(t *testing.T) {
		tf := &fnTofu{fn: func(_ context.Context, _ string, handle func(string), args []string) error {
			if args[0] == "plan" {
				handle(cleanPlan)
			}
			return nil
		}}
		h, svc, _ := partialApplyFixture(t, nil, false, tf)
		svc.StopAccount(otherAccount)
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
		m := waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status != StatusRunning })
		assert.Equal(t, StatusSucceeded, m.Status)
	})
}

// stopped records a delete-requested copy that a node left with an export
// that it did not confirm closed.
func stoppedCopy(h *harness, state string) {
	h.request(func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch, m.PlanStored, m.DeleteRequested = state, "node-old", 4, true, true
		m.LeaseExpiresAt = h.clock.Now().Add(leaseDuration).UnixMilli()
		m.Volumes = []VolumeCopy{
			{SourceVolumeID: "vol-src1", TargetVolumeID: "vol-t1", ExportNode: "node-old", ExportOpen: true, PublishDone: true, Step: StepRetained},
			{SourceVolumeID: "vol-src2", TargetVolumeID: "vol-t2", Step: StepDone},
		}
	})
}

func (h *harness) unpublished() []string {
	h.exp.mu.Lock()
	defer h.exp.mu.Unlock()
	var out []string
	for _, l := range h.exp.log {
		if len(l) > 10 && l[:10] == "unpublish:" {
			out = append(out, l)
		}
	}
	return out
}

// A terminal copy with an open export stays blocked until the export's node
// confirms the close. A sealed account does not stop this close.
func TestATerminalCopyExportIsClosedOnlyOnConfirmation(t *testing.T) {
	h := newHarness(t)
	stoppedCopy(h, CopyFailed)
	require.NoError(t, h.seal("op-1", 3))
	h.exp.failNode["node-old"] = errors.New("node unreachable")
	ex := h.executor("node-b")

	ex.Scan(t.Context())
	assert.Empty(t, h.unpublished(), "the old holder's lease is live")
	assert.Equal(t, "node-old", h.record().ClaimNode)

	h.expire()
	ex.Scan(t.Context())
	m := h.record()
	assert.Equal(t, []string{"unpublish:vol-t1@node-old"}, h.unpublished())
	assert.True(t, m.Volumes[0].ExportOpen, "an unconfirmed close keeps the export open")
	assert.Contains(t, m.StatusMessage, "vol-src1 is not confirmed closed")
	assert.Equal(t, "node-b", m.ClaimNode)
	assert.Equal(t, int64(5), m.ClaimEpoch)
	assert.Equal(t, CopyFailed, m.CopyState)

	ex.Scan(t.Context())
	assert.Len(t, h.unpublished(), 1, "no retry inside the new lease")

	delete(h.exp.failNode, "node-old")
	h.expire()
	h.executor("node-c").Scan(t.Context())
	m = h.record()
	assert.False(t, m.Volumes[0].ExportOpen)
	assert.Empty(t, m.ClaimNode)
	assert.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, []string{"unpublish:vol-t1@node-old", "unpublish:vol-t1@node-old"}, h.unpublished())

	h.expire()
	ex.Scan(t.Context())
	assert.Len(t, h.unpublished(), 2, "a closed record needs nothing more")
}

// A running copy whose holder died is ended as stopped once its export closes.
func TestAStopCloseEndsACopyWhoseHolderIsGone(t *testing.T) {
	h := newHarness(t)
	stoppedCopy(h, CopyCopying)
	h.expire()
	h.executor("node-b").Scan(t.Context())
	m := h.record()
	assert.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StatusFailed, m.Status)
	assert.Equal(t, msgDeleteStopped, m.StatusMessage)
	assert.Empty(t, m.ClaimNode)
	assert.False(t, m.Volumes[0].ExportOpen)
	assert.Equal(t, 0, h.vols.createdCount(), "nothing is copied after the delete request")
}

// takeoverExports moves the claim to another node while the close is in flight.
type takeoverExports struct {
	nodeExports
	h    *harness
	once sync.Once
}

func (x *takeoverExports) Unpublish(ctx context.Context, acct, volumeID, node string) error {
	x.once.Do(func() {
		_, err := x.h.store.UpdateMigration(ctx, acct, testMigID, func(m *Migration) error {
			m.ClaimNode, m.ClaimEpoch = "node-c", m.ClaimEpoch+1
			return nil
		})
		require.NoError(x.h.t, err)
	})
	return x.nodeExports.Unpublish(ctx, acct, volumeID, node)
}

// A closer that lost its claim during the close writes nothing.
func TestAStopCloseThatLostItsClaimWritesNothing(t *testing.T) {
	h := newHarness(t)
	stoppedCopy(h, CopyFailed)
	h.expire()
	ex := h.executor("node-b")
	ex.Exports = &takeoverExports{nodeExports: nodeExports{f: h.exp, node: "node-b"}, h: h}
	ex.Scan(t.Context())
	m := h.record()
	assert.True(t, m.Volumes[0].ExportOpen, "only the holder records the close")
	assert.Equal(t, "node-c", m.ClaimNode)
}

func TestStopCloseDue(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	stale := ms(now) - (takeoverGrace + time.Second).Milliseconds()
	open := []VolumeCopy{{ExportOpen: true, PublishDone: true}}
	for name, tc := range map[string]struct {
		m    Migration
		want bool
	}{
		"no delete request":     {Migration{CopyState: CopyFailed, Volumes: open}, false},
		"live holder":           {Migration{DeleteRequested: true, CopyState: CopyCopying, ClaimNode: "a", LeaseExpiresAt: ms(now), Volumes: open}, false},
		"stale copying":         {Migration{DeleteRequested: true, CopyState: CopyCopying, ClaimNode: "a", LeaseExpiresAt: stale}, true},
		"terminal open export":  {Migration{DeleteRequested: true, CopyState: CopyFailed, ClaimNode: "a", LeaseExpiresAt: stale, Volumes: open}, true},
		"terminal closed":       {Migration{DeleteRequested: true, CopyState: CopyFailed, LeaseExpiresAt: stale}, false},
		"copied open, no claim": {Migration{DeleteRequested: true, CopyState: CopyCopied, Volumes: open}, true},
		"requested":             {Migration{DeleteRequested: true, CopyState: CopyRequested}, false},
		"publish unanswered":    {Migration{DeleteRequested: true, CopyState: CopyFailed, LeaseExpiresAt: stale, Volumes: []VolumeCopy{{ExportOpen: true}}}, false},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, tc.m.stopCloseDue(now)) })
	}
}

// stallExports holds each publish until its context ends, like a provider
// that never answers.
type stallExports struct {
	nodeExports
	entered chan struct{}
}

func (x stallExports) Publish(ctx context.Context, _, volumeID string) (string, error) {
	x.f.mu.Lock()
	x.f.log = append(x.f.log, "publish:"+volumeID+"@"+x.node)
	x.f.mu.Unlock()
	select {
	case x.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return "", context.Cause(ctx)
}

// A publish with no answer can still open its export, so no node closes it
// early, and the record keeps it open with a visible reason.
func TestAnUnansweredPublishIsNotClosedEarly(t *testing.T) {
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	entered := make(chan struct{}, 1)
	ex.Exports = stallExports{nodeExports: nodeExports{f: h.exp, node: "node-a"}, entered: entered}
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not reach the publish")
	}
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.DeleteRequested = true
		return nil
	})
	require.NoError(t, err)
	h.expire()
	before := h.record()
	h.executor("node-b").Scan(t.Context())
	assert.Empty(t, h.unpublished(), "a pending publish is not closed")
	assert.Equal(t, before.ClaimEpoch, h.record().ClaimEpoch, "no node claims past a pending publish")

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not stop after the delete request")
	}
	m := h.record()
	var v *VolumeCopy
	for k := range m.Volumes {
		if m.Volumes[k].ExportOpen {
			v = &m.Volumes[k]
		}
	}
	require.NotNil(t, v, "the export stays open on the record")
	assert.False(t, v.PublishDone)
	assert.Contains(t, v.Reason, "gave no answer to the publish")
	assert.Empty(t, h.unpublished())

	h.expire()
	h.executor("node-b").Scan(t.Context())
	assert.Empty(t, h.unpublished(), "a later scan does not close it either")
	assert.True(t, h.record().publishPending())
}

// answerExports fails each publish with an answer from the node.
type answerExports struct{ nodeExports }

func (x answerExports) Publish(_ context.Context, _, volumeID string) (string, error) {
	x.f.mu.Lock()
	defer x.f.mu.Unlock()
	x.f.log = append(x.f.log, "publish:"+volumeID+"@"+x.node)
	return "", fmt.Errorf("%w: volume busy", ErrPublishAnswered)
}

// A refused publish whose close also fails keeps the export open and visible,
// and a later stop close may close it.
func TestARefusedPublishWithAFailedCloseStaysVisible(t *testing.T) {
	h := newHarness(t)
	h.request()
	h.exp.failNode["node-a"] = errors.New("node unreachable")
	ex := h.executor("node-a")
	ex.Exports = answerExports{nodeExports{f: h.exp, node: "node-a"}}
	ex.Scan(t.Context())

	m := h.record()
	var v *VolumeCopy
	for k := range m.Volumes {
		if m.Volumes[k].ExportOpen {
			v = &m.Volumes[k]
		}
	}
	require.NotNil(t, v, "the export stays open on the record")
	assert.True(t, v.PublishDone, "the node answered")
	assert.Contains(t, v.Reason, "not confirmed closed")
	assert.False(t, m.publishPending())
}
