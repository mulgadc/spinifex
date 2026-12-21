package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingKV records each key-value operation as op key.
type recordingKV struct {
	jetstream.KeyValue

	mu  sync.Mutex
	ops []string
}

func (k *recordingKV) note(op, key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ops = append(k.ops, op+" "+key)
}

func (k *recordingKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.note("get", key)
	return k.KeyValue.Get(ctx, key)
}

func (k *recordingKV) GetRevision(ctx context.Context, key string, rev uint64) (jetstream.KeyValueEntry, error) {
	k.note("getrevision", key)
	return k.KeyValue.GetRevision(ctx, key, rev)
}

func (k *recordingKV) Put(ctx context.Context, key string, v []byte) (uint64, error) {
	k.note("put", key)
	return k.KeyValue.Put(ctx, key, v)
}

func (k *recordingKV) Create(ctx context.Context, key string, v []byte, o ...jetstream.KVCreateOpt) (uint64, error) {
	k.note("create", key)
	return k.KeyValue.Create(ctx, key, v, o...)
}

func (k *recordingKV) Update(ctx context.Context, key string, v []byte, rev uint64) (uint64, error) {
	k.note("update", key)
	return k.KeyValue.Update(ctx, key, v, rev)
}

func (k *recordingKV) Delete(ctx context.Context, key string, o ...jetstream.KVDeleteOpt) error {
	k.note("delete", key)
	return k.KeyValue.Delete(ctx, key, o...)
}

func (k *recordingKV) Purge(ctx context.Context, key string, o ...jetstream.KVDeleteOpt) error {
	k.note("purge", key)
	return k.KeyValue.Purge(ctx, key, o...)
}

func (k *recordingKV) Watch(ctx context.Context, keys string, o ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	k.note("watch", keys)
	return k.KeyValue.Watch(ctx, keys, o...)
}

func (k *recordingKV) WatchAll(ctx context.Context, o ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	k.note("watchall", "")
	return k.KeyValue.WatchAll(ctx, o...)
}

func (k *recordingKV) WatchFiltered(ctx context.Context, keys []string, o ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	k.note("watchfiltered", strings.Join(keys, ","))
	return k.KeyValue.WatchFiltered(ctx, keys, o...)
}

func (k *recordingKV) ListKeys(ctx context.Context, o ...jetstream.WatchOpt) (jetstream.KeyLister, error) {
	k.note("listkeys", "")
	return k.KeyValue.ListKeys(ctx, o...)
}

func (k *recordingKV) ListKeysFiltered(ctx context.Context, filters ...string) (jetstream.KeyLister, error) {
	k.note("listkeysfiltered", strings.Join(filters, ","))
	return k.KeyValue.ListKeysFiltered(ctx, filters...)
}

func (k *recordingKV) History(ctx context.Context, key string, o ...jetstream.WatchOpt) ([]jetstream.KeyValueEntry, error) {
	k.note("history", key)
	return k.KeyValue.History(ctx, key, o...)
}

// failObjects fails the test on any object call.
type failObjects struct{ t *testing.T }

var _ Objects = failObjects{}

func (f failObjects) GetObject(context.Context, *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	f.t.Error("the retry read an object")
	return nil, errors.New("no objects")
}

func (f failObjects) HeadObject(context.Context, *s3.HeadObjectInput) (*s3.HeadObjectOutput, error) {
	f.t.Error("the retry read an object")
	return nil, errors.New("no objects")
}

func (f failObjects) PutObject(context.Context, *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	f.t.Error("the retry wrote an object")
	return nil, errors.New("no objects")
}

func (f failObjects) DeleteObject(context.Context, *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	f.t.Error("the retry deleted an object")
	return nil, errors.New("no objects")
}

// gateKV can pause the first Get of one key, fail the Updates of a key
// prefix, and block the Updates of another prefix.
type gateKV struct {
	jetstream.KeyValue

	mu          sync.Mutex
	pauseKey    string
	paused      chan struct{}
	resume      chan struct{}
	failPrefix  string
	blockPrefix string
	blocked     chan struct{}
	unblock     chan struct{}
}

func (k *gateKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	pause := k.pauseKey != "" && key == k.pauseKey
	if pause {
		k.pauseKey = ""
	}
	k.mu.Unlock()
	if pause {
		close(k.paused)
		<-k.resume
	}
	return k.KeyValue.Get(ctx, key)
}

func (k *gateKV) Update(ctx context.Context, key string, v []byte, rev uint64) (uint64, error) {
	k.mu.Lock()
	fail := k.failPrefix != "" && strings.HasPrefix(key, k.failPrefix)
	block := k.blockPrefix != "" && strings.HasPrefix(key, k.blockPrefix)
	if block {
		k.blockPrefix = ""
	}
	k.mu.Unlock()
	if fail {
		return 0, errors.New("the stream leader is gone")
	}
	if block {
		close(k.blocked)
		<-k.unblock
	}
	return k.KeyValue.Update(ctx, key, v, rev)
}

// permit reads the retry permit of the test job.
func (h *harness) permit() *RetryPermit {
	h.t.Helper()
	p, _, err := h.store.getPermit(h.t.Context(), testAccount, testMigID)
	require.NoError(h.t, err)
	return p
}

func (h *harness) putPermit(p RetryPermit) {
	h.t.Helper()
	p.AccountID, p.MigrationID, p.Role = testAccount, testMigID, applyRole
	raw, err := encodePermit(&p)
	require.NoError(h.t, err)
	_, err = h.kv.Put(h.t.Context(), retryPermitKey(testAccount, testMigID), raw)
	require.NoError(h.t, err)
}

// failedRoleJob records a job whose apply generation gen failed under epoch.
func failedRoleJob(h *harness, gen, epoch int64, mutate ...func(*Migration)) {
	copiedRoleJob(h, append([]func(*Migration){func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.ClaimEpoch, m.ClaimNode = ApplyFailed, gen, epoch, "node-a"
		m.ApplyStarted, m.ApplyNode, m.Status, m.Phase = true, ApplyNodeDaemon, StatusFailed, PhasePlan
		m.StatusMessage = "boom"
	}}, mutate...)...)
}

func sameRole(context.Context, string) (RoleBinding, error) { return applyRole, nil }

// failPlanOnce fails the first plan and runs every later command.
func failPlanOnce(w *fakeWorkers) {
	var once sync.Once
	w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
		failed := false
		if job.Args[0] == "plan" {
			once.Do(func() { failed = true })
		}
		if failed {
			return errors.New("plan failed")
		}
		return fw.standard(ctx, job)
	}
}

// A failed apply publishes a ready permit. A retry records the request
// only, the daemon queues the next generation once, and then applies it.
func TestARetryQueuesTheNextGenerationOnceAndTheDaemonAppliesIt(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	require.NoError(t, h.store.createPermit(t.Context(), &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 1, State: PermitIdle}))
	failPlanOnce(w)

	scanAndJoin(t.Context(), e)
	m := h.record()
	require.Equal(t, ApplyFailed, m.ApplyState)
	assert.Equal(t, &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 1, State: PermitReady, FailedEpoch: 1}, h.permit())

	svc := newService(t, h, "gw-1")
	rec, st := h.revisions()
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
	assert.Equal(t, PermitRequested, h.permit().State)
	require.ErrorIs(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole), ErrRefused, "one request per generation")
	gotRec, gotSt := h.revisions()
	assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt}, "the request writes no record and no status")

	scanAndJoin(t.Context(), e)
	m = h.record()
	assert.Equal(t, ApplyQueued, m.ApplyState)
	assert.Equal(t, int64(2), m.ApplyGen)
	assert.Equal(t, StatusRunning, m.Status)
	assert.Equal(t, &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 2, State: PermitIdle}, h.permit())

	scanAndJoin(t.Context(), e)
	m = h.record()
	assert.Equal(t, ApplyDone, m.ApplyState)
	assert.Equal(t, StatusSucceeded, m.Status)
	assert.Equal(t, int64(2), m.ClaimEpoch)
	assert.Equal(t, []string{"init", "plan", "init", "plan", "apply"}, w.commands())
	require.ErrorIs(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole), ErrRefused)
}

// A retry of a job with a permit is refused, and writes nothing, unless the
// permit is ready and the role is the same; a permit that moved while the
// role was checked asks for another try.
func TestARetryOfAPermitIsRefusedUnlessReadyAndTheRoleHolds(t *testing.T) {
	other := applyRole
	other.RoleID = "AROA0000000000OTHERID"
	cases := map[string]struct {
		state    string
		delegate func(h *harness) RoleDelegate
		want     error
		message  string
	}{
		"idle":      {state: PermitIdle, delegate: func(*harness) RoleDelegate { return sameRole }, want: ErrRefused, message: "not ready"},
		"requested": {state: PermitRequested, delegate: func(*harness) RoleDelegate { return sameRole }, want: ErrRefused, message: "not ready"},
		"replaced role": {state: PermitReady, want: ErrRoleReplaced, delegate: func(*harness) RoleDelegate {
			return func(context.Context, string) (RoleBinding, error) { return other, nil }
		}},
		"no delegate": {state: PermitReady, delegate: func(*harness) RoleDelegate { return nil }},
		"moved during the check": {state: PermitReady, want: ErrRefused, message: "changed while its role was checked",
			delegate: func(h *harness) RoleDelegate {
				return func(context.Context, string) (RoleBinding, error) {
					h.putPermit(RetryPermit{Gen: 1, State: PermitReady, FailedEpoch: 1})
					return applyRole, nil
				}
			}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			failedRoleJob(h, 1, 1)
			fe := int64(1)
			if tc.state == PermitIdle {
				fe = 0
			}
			h.putPermit(RetryPermit{Gen: 1, State: tc.state, FailedEpoch: fe})
			svc := newService(t, h, "gw-1")
			err := svc.RetryMigration(t.Context(), principal, testMigID, tc.delegate(h))
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			if tc.message != "" {
				assert.Contains(t, err.Error(), tc.message)
			}
			if tc.state != PermitRequested {
				assert.NotEqual(t, PermitRequested, h.permit().State, "a refused retry requests nothing")
			}
		})
	}
}

// The retry reads and writes only the permit, so its cost is the same for a
// small job and for a large record with a large project.
func TestRetryCostIsFixedAsTheRecordAndPlanGrow(t *testing.T) {
	ops := map[string][]string{}
	for _, size := range []string{"small", "large"} {
		t.Run(size, func(t *testing.T) {
			h := newHarness(t)
			failedRoleJob(h, 1, 1, func(m *Migration) {
				if size == "small" {
					return
				}
				for i := range 2000 {
					m.Applied = append(m.Applied, AppliedResource{Address: fmt.Sprintf("aws_instance.r%d", i), Kind: "instance", Action: "create"})
				}
			})
			if size == "large" {
				require.NoError(t, h.store.PutProject(t.Context(), testAccount, testMigID, map[string][]byte{"main.tf": make([]byte, 4<<20)}))
			}
			h.putPermit(RetryPermit{Gen: 1, State: PermitReady, FailedEpoch: 1})
			rec := &recordingKV{KeyValue: h.kv}
			svc := newService(t, h, "gw-1")
			svc.Store = &Store{KV: rec, Objects: failObjects{t}, Bucket: h.store.Bucket}

			require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
			assert.Equal(t, PermitRequested, h.permit().State)
			ops[size] = rec.ops
		})
	}
	key := retryPermitKey(testAccount, testMigID)
	assert.Equal(t, []string{"get " + key, "update " + key}, ops["small"])
	assert.Equal(t, ops["small"], ops["large"])
}

// The request returns while the daemon's consume is blocked: the request
// records only the obligation, and the daemon converges after it.
func TestRetryReturnsWhileTheDaemonConsumeIsBlocked(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	kv := &gateKV{KeyValue: h.kv, blockPrefix: "mig.", blocked: make(chan struct{}), unblock: make(chan struct{})}
	e.Store = &Store{KV: kv, Objects: h.store.Objects, Bucket: h.store.Bucket}
	failedRoleJob(h, 1, 1)
	h.putPermit(RetryPermit{Gen: 1, State: PermitReady, FailedEpoch: 1})
	applying := make(chan struct{})
	w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
		if job.Args[0] == "init" {
			close(applying)
		}
		return fw.standard(ctx, job)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	svc := newService(t, h, "gw-1")
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
	<-kv.blocked
	assert.Equal(t, PermitRequested, h.permit().State, "the obligation is recorded")
	assert.Equal(t, ApplyFailed, h.record().ApplyState, "the daemon has not converged yet")
	close(kv.unblock)
	<-applying
	assert.Equal(t, int64(2), h.record().ApplyGen)
}

// A failed apply whose permit write was lost gets its permit from the next
// scan of any daemon.
func TestStartupPublishesAPermitThatTheFailedApplyLost(t *testing.T) {
	h := newHarness(t)
	a, w := applyExecutor(t, h, "node-a")
	a.Store = &Store{KV: &gateKV{KeyValue: h.kv, failPrefix: "mretry."}, Objects: h.store.Objects, Bucket: h.store.Bucket}
	copiedRoleJob(h)
	require.NoError(t, h.store.createPermit(t.Context(), &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 1, State: PermitIdle}))
	failPlanOnce(w)

	scanAndJoin(t.Context(), a)
	require.Equal(t, ApplyFailed, h.record().ApplyState)
	require.Equal(t, PermitIdle, h.permit().State, "the publish was lost")

	b, _ := applyExecutor(t, h, "node-b")
	scanAndJoin(t.Context(), b)
	assert.Equal(t, &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 1, State: PermitReady, FailedEpoch: 1}, h.permit())
	assert.Equal(t, ApplyFailed, h.record().ApplyState, "a publish starts nothing")
}

// A publisher of an earlier generation that runs late writes nothing, and a
// permit that names another failed epoch cannot requeue the job.
func TestAStalePermitPublisherCannotRequeueALaterGeneration(t *testing.T) {
	t.Run("late publisher", func(t *testing.T) {
		h := newHarness(t)
		failedRoleJob(h, 1, 1)
		h.putPermit(RetryPermit{Gen: 1, State: PermitIdle})
		stale := h.record()
		a, _ := applyExecutor(t, h, "node-a")
		kv := &gateKV{KeyValue: h.kv, pauseKey: retryPermitKey(testAccount, testMigID), paused: make(chan struct{}), resume: make(chan struct{})}
		a.Store = &Store{KV: kv, Objects: h.store.Objects, Bucket: h.store.Bucket}
		published := make(chan error, 1)
		go func() { published <- a.publishPermit(t.Context(), stale) }()
		<-kv.paused

		b, _ := applyExecutor(t, h, "node-b")
		scanAndJoin(t.Context(), b)
		require.Equal(t, PermitReady, h.permit().State)
		svc := newService(t, h, "gw-1")
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
		scanAndJoin(t.Context(), b)
		require.Equal(t, int64(2), h.record().ApplyGen)
		want := h.permit()
		require.Equal(t, &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 2, State: PermitIdle}, want)

		close(kv.resume)
		require.NoError(t, <-published)
		assert.Equal(t, want, h.permit(), "the late publisher writes nothing")
	})
	t.Run("permit of another epoch", func(t *testing.T) {
		h := newHarness(t)
		failedRoleJob(h, 2, 5)
		h.putPermit(RetryPermit{Gen: 2, State: PermitReady, FailedEpoch: 3})
		svc := newService(t, h, "gw-1")
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
		rec, _ := h.revisions()

		e, w := applyExecutor(t, h, "node-a")
		scanAndJoin(t.Context(), e)
		scanAndJoin(t.Context(), e)

		got, _ := h.revisions()
		assert.Equal(t, rec, got, "the record is not requeued")
		assert.Equal(t, ApplyFailed, h.record().ApplyState)
		assert.Zero(t, w.opened())
	})
}

// A crash between the two consume writes leaves the permit at the earlier
// generation; the next scan moves it to idle at the record's generation.
func TestAPermitLeftBehindByAConsumeIsRepaired(t *testing.T) {
	h := newHarness(t)
	failedRoleJob(h, 1, 1, func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.Status = ApplyQueued, 2, StatusRunning
	})
	h.putPermit(RetryPermit{Gen: 1, State: PermitRequested, FailedEpoch: 1})
	e, _ := applyExecutor(t, h, "node-a")
	e.Workers = &fakeWorkers{step: func(context.Context, *fakeWorker, WorkerJob) error { return errors.New("plan failed") }}
	scanAndJoin(t.Context(), e)
	p := h.permit()
	assert.Equal(t, int64(2), p.Gen)
	assert.Equal(t, PermitReady, p.State, "the repaired permit is published after the next generation failed")
	assert.Equal(t, int64(2), p.FailedEpoch)
}

// A retry whose plan creates an address that the restored state holds is
// refused before any intent, and so is the next retry: no apply command runs
// and the checkpoint stays where generation 1 left it.
func TestARetryOfAPlanThatCreatesARestoredAddressIsRefusedAgain(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	e, w := applyExecutor(t, h, "node-a")
	require.NoError(t, h.store.createPermit(t.Context(), &RetryPermit{AccountID: testAccount, MigrationID: testMigID, Role: applyRole, Gen: 1, State: PermitIdle}))
	firstGen(t, h, e, w, dest, resWeb)
	require.Equal(t, PermitReady, h.permit().State)
	// The record no longer lists the address, so only the restored state can refuse its create.
	h.update(func(m *Migration) {
		m.Applied = slices.DeleteFunc(m.Applied, func(a AppliedResource) bool { return a.Address == resWeb.addr() })
		ledger, err := ledgerDigest(m)
		require.NoError(t, err)
		m.Checkpoint.LedgerDigest = ledger
	})
	cp := h.record().Checkpoint
	intent := *h.record().Intent
	model := newTofuModel(dest, w, resWeb)
	model.planLines = []string{planLine(resWeb, "create")}
	svc := newService(t, h, "gw-1")
	applies := func() int { return len(slices.DeleteFunc(w.commands(), func(c string) bool { return c != "apply" })) }
	require.Equal(t, 1, applies(), "generation 1 applied once")

	for gen := int64(2); gen <= 3; gen++ {
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole), "generation %d", gen)
		scanAndJoin(t.Context(), e)
		require.Equal(t, gen, h.record().ApplyGen)
		scanAndJoin(t.Context(), e)

		m := h.record()
		require.Equal(t, ApplyFailed, m.ApplyState, m.StatusMessage)
		assert.Equal(t, StatusFailed, m.Status)
		assert.Contains(t, m.StatusMessage, "the restored state holds them")
		assert.Equal(t, cp, m.Checkpoint, "the checkpoint pointer is unchanged")
		assert.Equal(t, intent, *m.Intent, "no intent opens")
		p := h.permit()
		assert.Equal(t, PermitReady, p.State)
		assert.Equal(t, gen, p.Gen)
	}
	assert.Equal(t, 1, applies(), "no generation after the first runs apply")
	assert.Equal(t, 1, dest.createCount(resWeb.addr()))
}


// legacyJob records a job that an earlier gateway started with no role and
// failed in its apply, with its results snapshot.
func legacyJob(t *testing.T, h *harness, acct, id string) {
	t.Helper()
	h.migration(acct, id, func(m *Migration) {
		m.Status, m.Phase, m.FinishedAt, m.StatusMessage = StatusFailed, PhaseApply, 1000, "apply failed"
		m.CopyState, m.PlanStored, m.Progress = CopyCopied, true, 60
		m.Principal = &Principal{AccountID: acct, PrincipalType: "user", UserName: "u"}
		m.ApplyNode, m.ApplyToken, m.ApplyStarted = "gw-1", "apply-token", true
		m.Applied = []AppliedResource{{Address: "aws_vpc.main", Kind: "aws_vpc", Name: "main", Action: "create", State: "applied"}}
	})
	m, err := h.store.GetMigration(t.Context(), acct, id)
	require.NoError(t, err)
	require.NoError(t, h.store.PutResults(t.Context(), m, 5))
}

// A retry of a job with no role is refused and writes nothing. The job stays
// readable, and no executor claims it.
func TestARetryOfAJobWithNoRoleIsRefusedAndTheJobStaysReadable(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	legacyJob(t, h, testAccount, testMigID)
	svc := newService(t, h, "gw-1")
	before := h.jobKeys()

	err := svc.RetryMigration(t.Context(), principal, testMigID, sameRole)
	require.ErrorIs(t, err, ErrRetryNeedsRole)
	require.ErrorIs(t, err, ErrRefused)
	assert.Contains(t, err.Error(), "ServiceRoleArn")
	assert.Equal(t, before, h.jobKeys(), "the refused retry writes nothing")

	e, w := applyExecutor(t, h, "node-a")
	scanAndJoin(t.Context(), e)
	assert.Equal(t, before, h.jobKeys(), "no executor claims the job")
	assert.Zero(t, w.opened())

	m := h.record()
	assert.Equal(t, StatusFailed, m.Status)
	assert.Nil(t, m.Role)
	st, err := h.store.GetMigrationStatus(t.Context(), testAccount, testMigID)
	require.NoError(t, err)
	assert.Equal(t, StatusFailed, st.Status)
	page, err := h.store.GetResultsPage(t.Context(), testAccount, testMigID, "")
	require.NoError(t, err)
	require.Len(t, page.Applied, 1)
	assert.Equal(t, "aws_vpc.main", page.Applied[0].Address)
}
