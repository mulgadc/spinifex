package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		h, svc, _ := partialApplyFixture(t, nil, false, &fnTofu{fn: func(context.Context, string, func(string), []string) error { return nil }})
		svc.StopAccount(testAccount)
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
		m := waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status != StatusRunning })
		assert.Equal(t, msgAccountClosed, m.StatusMessage)
		assert.Empty(t, svc.Tofu.(*fnTofu).runs)
	})
	t.Run("another account", func(t *testing.T) {
		t.Parallel()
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

// stoppedCopy records a delete-requested copy that a node left with an open
// export.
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

// An export that was open at the delete request is not closed by a stop
// close, as no reply of the node proves that its writer stopped. The record
// stays as it is, and the drain reports it.
func TestAnExportOpenAtTheDeleteStaysOpen(t *testing.T) {
	t.Parallel()
	for _, state := range []string{CopyFailed, CopyCopying} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			stoppedCopy(h, state)
			before := h.record()
			h.expire()
			h.executor("node-b").Scan(t.Context())
			m := h.record()
			assert.Empty(t, h.unpublished())
			assert.True(t, m.Volumes[0].ExportOpen)
			assert.Equal(t, state, m.CopyState)
			assert.Equal(t, before.ClaimEpoch, m.ClaimEpoch, "no node claims the record")
		})
	}
}

// A running copy whose holder died and that has no open export is ended as
// stopped, and the old holder's epoch can write nothing more.
func TestAStopCloseEndsACopyWhoseHolderIsGone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	stoppedCopy(h, CopyCopying)
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.Volumes[0].ExportOpen, m.Volumes[0].PublishDone = false, false
		return nil
	})
	require.NoError(t, err)
	statusBefore, err := h.kv.Get(t.Context(), migrationStatusKey(testAccount, testMigID))
	require.NoError(t, err)
	h.expire()
	h.executor("node-b").Scan(t.Context())
	m := h.record()
	assert.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StatusFailed, m.Status)
	assert.Equal(t, msgDeleteStopped, m.StatusMessage)
	assert.Empty(t, m.ClaimNode)
	assert.Equal(t, int64(5), m.ClaimEpoch)
	statusAfter, err := h.kv.Get(t.Context(), migrationStatusKey(testAccount, testMigID))
	require.NoError(t, err)
	assert.Equal(t, statusBefore.Revision(), statusAfter.Revision(), "the stop close, which holds no admission, writes no status")
	assert.Empty(t, h.unpublished())
	assert.Equal(t, 0, h.vols.createdCount(), "nothing is copied after the delete request")
}

// A cleanup-only executor has no admission, client or export. It claims no
// requested copy and still ends a delete-requested copy whose holder is gone.
func TestACleanupOnlyExecutorOnlyEndsStoppedCopies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cleanup := &Executor{Store: h.store, Now: h.clock.Now, NodeID: "node-c", CleanupOnly: true}

	h.request()
	cleanup.Scan(t.Context())
	m := h.record()
	assert.Equal(t, CopyRequested, m.CopyState)
	assert.Empty(t, m.ClaimNode, "a cleanup-only executor claims nothing")

	require.NoError(t, h.store.KV.Delete(t.Context(), migrationKey(testAccount, testMigID)))
	stoppedCopy(h, CopyCopying)
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.Volumes[0].ExportOpen, m.Volumes[0].PublishDone = false, false
		return nil
	})
	require.NoError(t, err)
	h.expire()
	cleanup.Scan(t.Context())
	m = h.record()
	assert.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, msgDeleteStopped, m.StatusMessage)
	assert.Empty(t, m.ClaimNode)
	assert.Equal(t, int64(5), m.ClaimEpoch)
}

// pauseExports holds the first close until release is closed.
type pauseExports struct {
	nodeExports

	entered chan struct{}
	release chan struct{}
	once    *sync.Once
	// paused, when set, receives the volume whose close was paused.
	paused *string
}

func (x pauseExports) Unpublish(ctx context.Context, acct, volumeID, node string) error {
	x.once.Do(func() {
		if x.paused != nil {
			*x.paused = volumeID
		}
		close(x.entered)
		<-x.release
	})
	return x.nodeExports.Unpublish(ctx, acct, volumeID, node)
}

// recordAtRelease keeps the record as it was when the copy released its
// admission.
type recordAtRelease struct {
	accounttermination.Admitter

	h  *harness
	at chan *Migration
}

func (r recordAtRelease) Admit(ctx context.Context, acct, action string) (accounttermination.Release, error) {
	release, err := r.Admitter.Admit(ctx, acct, action)
	if err != nil {
		return nil, err
	}
	return func() {
		m, gerr := r.h.store.GetMigration(context.Background(), acct, testMigID)
		require.NoError(r.h.t, gerr)
		r.at <- m
		release()
	}, nil
}

// A close that the copy holder started before the delete request and that
// its node confirms after it ends the copy as stopped. The copy keeps its
// admission until that last write. A close with no confirmation keeps the
// export open.
func TestAHolderCloseThatReturnsAfterTheDelete(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		closeErr error
		closed   bool
	}{
		"the node confirms": {nil, true},
		"the reply is lost": {context.DeadlineExceeded, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.request()
			if tc.closeErr != nil {
				h.exp.failNode["node-a"] = tc.closeErr
			}
			ex := h.executor("node-a")
			at := make(chan *Migration, 1)
			ex.Admissions = recordAtRelease{Admitter: ex.Admissions, h: h, at: at}
			px := pauseExports{nodeExports: nodeExports{f: h.exp, node: "node-a"}, entered: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
			ex.Exports = px
			done := make(chan struct{})
			go func() { defer close(done); ex.Scan(context.Background()) }()
			select {
			case <-px.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the copy did not reach the close")
			}
			_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
				m.DeleteRequested = true
				return nil
			})
			require.NoError(t, err)
			assert.Len(t, h.keys(accounttermination.AdmissionFilter(testAccount)), 1, "the copy holds its admission during the close")
			close(px.release)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the copy did not stop after the delete request")
			}

			m := h.record()
			if !tc.closed {
				assert.True(t, m.exportOpen(), "an unconfirmed close keeps the export open")
				assert.Contains(t, []string{CopyClaimed, CopyCopying}, m.CopyState)
				assert.Equal(t, "node-a", m.ClaimNode)
				return
			}
			assert.False(t, m.exportOpen())
			assert.Equal(t, CopyFailed, m.CopyState)
			assert.Equal(t, msgDeleteStopped, m.StatusMessage)
			assert.Empty(t, m.ClaimNode)
			select {
			case got := <-at:
				assert.Equal(t, CopyFailed, got.CopyState, "the admission is released after the last write")
				assert.Empty(t, got.ClaimNode)
			default:
				t.Fatal("the copy did not release its admission")
			}
			assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)))
		})
	}
}

// refuseClose fails each record write that clears the export of src.
type refuseClose struct {
	jetstream.KeyValue

	src string
}

func (r refuseClose) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	if r.open(ctx, key, nil) && !r.open(ctx, key, value) {
		return 0, errors.New("the store is unavailable")
	}
	return r.KeyValue.Update(ctx, key, value, last)
}

// open reads whether the export of src is open in value, or in the stored
// record when value is nil.
func (r refuseClose) open(ctx context.Context, key string, value []byte) bool {
	if value == nil {
		e, err := r.Get(ctx, key)
		if err != nil {
			return false
		}
		value = e.Value()
	}
	var m Migration
	if json.Unmarshal(value, &m) != nil {
		return false
	}
	for _, v := range m.Volumes {
		if v.SourceVolumeID == r.src {
			return v.ExportOpen
		}
	}
	return false
}

// A confirmed close that the record cannot store keeps the export open and
// fails the volume, so the copy does not go on to complete the volume.
func TestACloseThatIsNotRecordedRetainsTheVolume(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	ex.Store = &Store{KV: refuseClose{KeyValue: h.kv, src: "vol-src1"}, Objects: h.store.Objects, Bucket: h.store.Bucket}
	ex.Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	var found bool
	for _, v := range m.Volumes {
		if v.SourceVolumeID != "vol-src1" {
			continue
		}
		found = true
		assert.True(t, v.ExportOpen)
		assert.Equal(t, StepRetained, v.Step)
		assert.Contains(t, v.Reason, "not recorded")
		assert.Equal(t, "creating", h.vols.state(v.TargetVolumeID), "the volume is not completed")
		assert.True(t, h.exp.logged("unpublish:"+v.TargetVolumeID+"@node-a"), "the node closed the export")
	}
	require.True(t, found)
}

func TestStopCloseDue(t *testing.T) {
	t.Parallel()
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
		"terminal open export":  {Migration{DeleteRequested: true, CopyState: CopyFailed, ClaimNode: "a", LeaseExpiresAt: stale, Volumes: open}, false},
		"stale open export":     {Migration{DeleteRequested: true, CopyState: CopyCopying, ClaimNode: "a", LeaseExpiresAt: stale, Volumes: open}, false},
		"terminal closed":       {Migration{DeleteRequested: true, CopyState: CopyFailed, LeaseExpiresAt: stale}, false},
		"copied open, no claim": {Migration{DeleteRequested: true, CopyState: CopyCopied, Volumes: open}, false},
		"stale claimed":         {Migration{DeleteRequested: true, CopyState: CopyClaimed, ClaimNode: "a", LeaseExpiresAt: stale}, true},
		"requested":             {Migration{DeleteRequested: true, CopyState: CopyRequested}, false},
		"publish unanswered":    {Migration{DeleteRequested: true, CopyState: CopyFailed, LeaseExpiresAt: stale, Volumes: []VolumeCopy{{ExportOpen: true}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.m.stopCloseDue(now))
		})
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
	t.Parallel()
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
	assert.Contains(t, v.Reason, "did not complete the publish")
	assert.Empty(t, h.unpublished())

	h.expire()
	h.executor("node-b").Scan(t.Context())
	assert.Empty(t, h.unpublished(), "a later scan does not close it either")
	assert.True(t, h.record().publishPending())
}

// failExports fails each publish with err.
type failExports struct {
	nodeExports

	err error
}

func (x failExports) Publish(_ context.Context, _, volumeID string) (string, error) {
	x.f.mu.Lock()
	defer x.f.mu.Unlock()
	x.f.log = append(x.f.log, "publish:"+volumeID+"@"+x.node)
	return "", x.err
}

// A publish that the node refused can still leave an export that starts
// later, so the export stays open and is not closed.
func TestARefusedPublishStaysOpen(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	ex.Exports = failExports{nodeExports{f: h.exp, node: "node-a"}, errors.New("provider: volume busy")}
	ex.Scan(t.Context())

	m := h.record()
	require.True(t, m.publishPending(), "the export stays open with no completed publish")
	assert.Empty(t, h.unpublished(), "no close can come before the export starts")
}

// An unusable published export whose close fails stays open and visible.
func TestAnUnusableExportWithAFailedCloseStaysVisible(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	h.exp.failNode["node-a"] = errors.New("node unreachable")
	ex := h.executor("node-a")
	ex.Exports = failExports{nodeExports{f: h.exp, node: "node-a"}, fmt.Errorf("%w: not NBD", ErrPublishUnusable)}
	ex.Scan(t.Context())

	m := h.record()
	var v *VolumeCopy
	for k := range m.Volumes {
		if m.Volumes[k].ExportOpen {
			v = &m.Volumes[k]
		}
	}
	require.NotNil(t, v, "the export stays open on the record")
	assert.True(t, v.PublishDone, "the node published the export")
	assert.Contains(t, v.Reason, "not confirmed closed")
	assert.NotEmpty(t, h.unpublished(), "the copy tried to close it")
}

// A daemon stop cancels the copy during the close of its export. The node
// confirms the close, so the record shows that export closed. A volume whose
// publish the stop cut off can stay open.
func TestACloseConfirmedAfterTheStopIsRecorded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	var paused string
	px := pauseExports{nodeExports: nodeExports{f: h.exp, node: "node-a"}, entered: make(chan struct{}), release: make(chan struct{}),
		once: &sync.Once{}, paused: &paused}
	ex.Exports = px
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(ctx) }()
	select {
	case <-px.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not reach the close")
	}
	stop()
	close(px.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not end after the stop")
	}

	var found bool
	for _, v := range h.record().Volumes {
		if v.TargetVolumeID == paused {
			found = true
			assert.False(t, v.ExportOpen, "a confirmed close is recorded after the stop")
		}
	}
	require.True(t, found, "the record has the paused volume %s", paused)
}

// A record that the scan cannot decode does not stop the scan. The stopped
// copy of another account still ends, and that account deletes.
func TestAnUnreadableRecordDoesNotStopTheCleanupOfAnotherAccount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, err := h.kv.Put(t.Context(), migrationKey(otherAccount, "mig-bad"), []byte("not json"))
	require.NoError(t, err)
	stoppedCopy(h, CopyCopying)
	_, err = h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.Volumes[0].ExportOpen, m.Volumes[0].PublishDone = false, false
		return nil
	})
	require.NoError(t, err)
	h.expire()

	h.executor("node-b").Scan(t.Context())
	assert.Equal(t, CopyFailed, h.record().CopyState, "the other account's bad record did not stop the scan")
	require.NoError(t, h.seal("op-1", 3))
	drain := h.drainer()
	gw := &Service{Store: h.store, NodeID: "gw-a", Seals: drain.Sealer, Config: Config{WorkDir: t.TempDir()}}
	rep, err := (&AccountRetire{Drain: drain, WorkDirs: owners{gw}}).Retire(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	assert.True(t, rep.Clean, "the account deletes: %+v", rep.Blocked)
	_, err = h.store.GetMigration(t.Context(), testAccount, testMigID)
	assert.ErrorIs(t, err, ErrNotFound)
}
