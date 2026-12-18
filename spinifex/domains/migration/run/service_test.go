package run

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	awsv1 "github.com/aws/aws-sdk-go/aws"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover/discovertest"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

// connectionStore serves one active connection.
type connectionStore struct{}

func (connectionStore) Get(context.Context, string, string) (connect.Record, error) {
	return connect.Record{ConnectionID: "conn-1", AccountID: testAccount, Status: connect.StatusActive, Region: "ap-southeast-2",
		DataRoleARN: "arn:aws:iam::1:role/data"}, nil
}

// recordingTofu counts the OpenTofu runs.
type recordingTofu struct {
	mu   sync.Mutex
	runs []string
	fail error
}

func (r *recordingTofu) Run(_ context.Context, _ string, _ []string, handle func(string), args ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, args[0])
	if args[0] == "plan" && r.fail == nil {
		handle(`{"type":"change_summary","changes":{"add":1,"remove":0,"operation":"plan"}}`)
	}
	return r.fail
}

func (r *recordingTofu) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

func newService(t *testing.T, h *harness, node string) (*Service, *recordingTofu) {
	t.Helper()
	tofu := &recordingTofu{}
	return &Service{Store: h.store, Connections: connectionStore{}, Local: fakeSessions{}, Tofu: tofu, NodeID: node,
		Background: t.Context(), Now: h.clock.Now, Config: Config{Region: "ap-southeast-2", WorkDir: t.TempDir()},
		Admissions: h.gate(node), RoleStarts: func() bool { return true }}, tofu
}

// legacyService is a gateway with daemon apply off: it admits the legacy
// start and no job that passes a role.
func legacyService(t *testing.T, h *harness, node string) (*Service, *recordingTofu) {
	t.Helper()
	svc, tofu := newService(t, h, node)
	svc.RoleStarts = nil
	return svc, tofu
}

var principal = Principal{AccountID: testAccount, PrincipalType: "user", UserName: "u"}

func completeAssessment(t *testing.T, h *harness) {
	t.Helper()
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-1", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{Verdict: discover.VerdictReady},
		Sizes: &JobSizes{RecordBytes: recordFixed, ProjectBytes: 1}}))
}

func TestADR0003S8_StartMigrationReturnsBeforeCopy(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := legacyService(t, h, "gw-1")

	id, err := svc.StartMigration(t.Context(), principal, "asmt-1", "")
	require.NoError(t, err)

	m, err := h.store.GetMigration(t.Context(), testAccount, id)
	require.NoError(t, err)
	assert.Equal(t, CopyRequested, m.CopyState)
	assert.Equal(t, "gw-1", m.ApplyNode)
	require.NotNil(t, m.Principal)
	assert.Equal(t, "u", m.Principal.UserName)
	assert.Empty(t, m.Volumes, "the project is not generated in the request")
	assert.Equal(t, 0, h.vols.createdCount())
	_, err = h.store.ReadProjectFile(t.Context(), testAccount, id, archiveName, "")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestStartMigrationClientTokenGivesOneRecord(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := legacyService(t, h, "gw-1")

	// An earlier request bound the token and stopped before it wrote the record.
	bound, err := h.store.ClaimToken(t.Context(), testAccount, "tok", "mig-bound")
	require.NoError(t, err)
	require.Equal(t, "mig-bound", bound)

	id, err := svc.StartMigration(t.Context(), principal, "asmt-1", "tok")
	require.NoError(t, err)
	assert.Equal(t, "mig-bound", id)
	m, err := h.store.GetMigration(t.Context(), testAccount, id)
	require.NoError(t, err)
	assert.Equal(t, CopyRequested, m.CopyState)

	again, err := svc.StartMigration(t.Context(), principal, "asmt-1", "tok")
	require.NoError(t, err)
	assert.Equal(t, id, again)
	all, err := h.store.ListMigrations(t.Context(), testAccount)
	require.NoError(t, err)
	assert.Len(t, all, 1)
}

func TestGetMigrationShowsExecutorProgressFromTheRecord(t *testing.T) {
	h := newHarness(t)
	h.request(func(m *Migration) {
		m.Progress = 33
		m.Volumes = []VolumeCopy{{Name: "v", BlocksChecked: 5}}
	})
	svc, _ := newService(t, h, "gw-1")

	got, err := svc.GetMigration(t.Context(), testAccount, testMigID)
	require.NoError(t, err)
	assert.Equal(t, 33, got.Progress)
	assert.Equal(t, int64(5), got.Volumes[0].BlocksChecked)
}

func copiedRecord(h *harness, mutate ...func(*Migration)) {
	h.request(append([]func(*Migration){func(m *Migration) {
		m.CopyState, m.PlanStored = CopyCopied, true
		m.Progress = 60
		m.CopyResults = &generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
		m.ApplyNode = "gw-1"
	}}, mutate...)...)
}

func waitFor(t *testing.T, h *harness, what string, cond func(*Migration) bool) *Migration {
	t.Helper()
	require.Eventually(t, func() bool { return cond(h.record()) }, 10*time.Second, 10*time.Millisecond, what)
	return h.record()
}

func TestApplyWatcherAppliesACopiedRecordWhenItHoldsTheSession(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-1")
	svc.hold(testAccount, testMigID, "", localCredentials{})
	copiedRecord(h)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go svc.RunApplyWatcher(ctx)

	m := waitFor(t, h, "the apply ends", func(m *Migration) bool { return m.Status == StatusSucceeded })
	assert.Equal(t, PhaseComplete, m.Phase)
	assert.True(t, m.ApplyStarted)
	assert.Equal(t, 3, tofu.count())
}

func TestApplyWatcherMarksCopiedRecordFailedWithoutASession(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-1")
	copiedRecord(h)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go svc.RunApplyWatcher(ctx)

	m := waitFor(t, h, "the record fails", func(m *Migration) bool { return m.Status == StatusFailed })
	assert.Equal(t, "The copy is complete. Retry the migration to apply.", m.StatusMessage)
	assert.Equal(t, 0, tofu.count())
}

func TestApplyWatcherIgnoresARecordOfAnotherGateway(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-2")
	copiedRecord(h)

	svc.scanApplies(t.Context(), true)

	assert.Equal(t, StatusRunning, h.record().Status)
	assert.Equal(t, 0, tofu.count())
}

func TestApplyWatcherEndsAnApplyThatARestartLost(t *testing.T) {
	for _, phase := range []string{PhasePlan, PhaseApply} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			svc, _ := newService(t, h, "gw-1")
			copiedRecord(h, func(m *Migration) { m.Phase = phase })

			svc.scanApplies(t.Context(), true)

			m := h.record()
			assert.Equal(t, StatusFailed, m.Status)
			assert.Equal(t, "The gateway restarted during apply. Retry the migration.", m.StatusMessage)
		})
	}
}

func TestRetryMigrationKeepsTheOpenTofuStateOnItsGateway(t *testing.T) {
	failedApply := func(m *Migration) {
		m.Status, m.Phase, m.ApplyStarted, m.ApplyNode = StatusFailed, PhaseApply, true, "gw-1"
		m.Volumes = []VolumeCopy{{Status: StatusSucceeded, TargetVolumeID: "vol-1", CopyItem: generate.CopyItem{Address: "aws_ebs_volume.d"}}}
	}
	t.Run("another gateway after the apply started", func(t *testing.T) {
		h := newHarness(t)
		completeAssessment(t, h)
		svc, tofu := newService(t, h, "gw-2")
		copiedRecord(h, failedApply)

		err := svc.RetryMigration(t.Context(), principal, testMigID, nil)

		require.ErrorIs(t, err, ErrRefused)
		assert.Contains(t, err.Error(), "gateway on node gw-1")
		assert.Equal(t, StatusFailed, h.record().Status)
		assert.Equal(t, 0, tofu.count())
	})
	t.Run("same gateway", func(t *testing.T) {
		h := newHarness(t)
		completeAssessment(t, h)
		svc, tofu := newService(t, h, "gw-1")
		copiedRecord(h, failedApply)

		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, nil))
		waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status == StatusSucceeded })
		assert.Equal(t, 3, tofu.count())
	})
	t.Run("another gateway before the apply started", func(t *testing.T) {
		h := newHarness(t)
		completeAssessment(t, h)
		svc, _ := newService(t, h, "gw-2")
		copiedRecord(h, failedApply, func(m *Migration) { m.ApplyStarted = false })

		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, nil))
		m := waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status == StatusSucceeded })
		assert.Equal(t, "gw-2", m.ApplyNode)
	})
	t.Run("not failed", func(t *testing.T) {
		h := newHarness(t)
		svc, _ := newService(t, h, "gw-1")
		copiedRecord(h)

		require.ErrorIs(t, svc.RetryMigration(t.Context(), principal, testMigID, nil), ErrRefused)
	})
}

func TestApplyFailureShowsTheError(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-1")
	tofu.fail = errors.New("tofu exploded")
	svc.hold(testAccount, testMigID, "", localCredentials{})
	copiedRecord(h)

	svc.scanApplies(t.Context(), false)

	m := waitFor(t, h, "the apply fails", func(m *Migration) bool { return m.Status == StatusFailed })
	assert.Equal(t, "tofu exploded", m.StatusMessage)
	assert.NotZero(t, m.FinishedAt)
}

// keyedSessions returns a session whose key is the user name.
type keyedSessions struct{}

func (keyedSessions) ContinueSession(_, _, userName, _ string) (*v1sts.Credentials, error) {
	return &v1sts.Credentials{AccessKeyId: awsv1.String(userName), SecretAccessKey: awsv1.String("s"), SessionToken: awsv1.String("t"),
		Expiration: awsv1.Time(time.Now().Add(time.Hour))}, nil
}

func TestRepeatedStartKeepsTheApplySessionOfTheFirstCaller(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := legacyService(t, h, "gw-1")
	svc.Local = keyedSessions{}

	first := principal
	first.UserName = "first"
	other := principal
	other.UserName = "other"
	id, err := svc.StartMigration(t.Context(), first, "asmt-1", "tok")
	require.NoError(t, err)
	again, err := svc.StartMigration(t.Context(), other, "asmt-1", "tok")
	require.NoError(t, err)
	require.Equal(t, id, again)

	m, err := h.store.GetMigration(t.Context(), testAccount, id)
	require.NoError(t, err)
	lc, ok := svc.take(testAccount, id, m.ApplyToken)
	require.True(t, ok)
	assert.Equal(t, "first", lc.cred.AccessKeyID)
	assert.Equal(t, "first", m.Principal.UserName)
}

func TestOverlappingStartsBindTheSessionOfTheRecordWinner(t *testing.T) {
	for range 20 {
		h := newHarness(t)
		completeAssessment(t, h)
		svc, _ := legacyService(t, h, "gw-1")
		svc.Local = keyedSessions{}
		var wg sync.WaitGroup
		ids := make([]string, 4)
		for i := range ids {
			p := principal
			p.UserName = "user" + string(rune('a'+i))
			wg.Go(func() {
				id, err := svc.StartMigration(t.Context(), p, "asmt-1", "tok")
				require.NoError(t, err)
				ids[i] = id
			})
		}
		wg.Wait()
		for _, id := range ids {
			require.Equal(t, ids[0], id)
		}
		m, err := h.store.GetMigration(t.Context(), testAccount, ids[0])
		require.NoError(t, err)
		lc, ok := svc.take(testAccount, ids[0], m.ApplyToken)
		require.True(t, ok, "the winner's session is held")
		assert.Equal(t, m.Principal.UserName, lc.cred.AccessKeyID, "the apply runs as the caller of the stored record")
		svc.mu.Lock()
		assert.Empty(t, svc.held, "a losing request leaves no session behind")
		svc.mu.Unlock()
	}
}

func TestRetryRefusesAFailedRecordWhoseCopyNeverFinished(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-1")
	h.request(func(m *Migration) {
		m.Status, m.CopyState, m.StatusMessage = StatusFailed, CopyFailed, "read the assessment: gone"
	})

	require.ErrorIs(t, svc.RetryMigration(t.Context(), principal, testMigID, nil), ErrRefused)
	assert.Equal(t, 0, tofu.count())
	assert.Equal(t, StatusFailed, h.record().Status)
}

func TestADR0003S8_RetryGeneratesTheProjectAfterItReturns(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-1", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded}))
	svc, tofu := newService(t, h, "gw-1")
	copiedRecord(h, func(m *Migration) {
		m.Status, m.Phase, m.ApplyStarted, m.ApplyNode = StatusFailed, PhaseApply, true, "gw-1"
		m.Volumes = []VolumeCopy{{Status: StatusSucceeded, TargetVolumeID: "vol-1", CopyItem: generate.CopyItem{Address: "aws_ebs_volume.d"}}}
	})

	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, nil), "an assessment that cannot generate is found after the request")
	m := waitFor(t, h, "the retry fails", func(m *Migration) bool { return m.Status == StatusFailed && m.Phase == PhasePlan })
	assert.Contains(t, m.StatusMessage, "not complete")
	assert.Equal(t, 0, tofu.count())
}

// scriptedTofu answers each OpenTofu command with the lines of its script.
type scriptedTofu struct {
	mu     sync.Mutex
	runs   []string
	script map[string][]string
}

func (r *scriptedTofu) Run(_ context.Context, _ string, _ []string, handle func(string), args ...string) error {
	r.mu.Lock()
	r.runs = append(r.runs, args[0])
	lines := r.script[args[0]]
	r.mu.Unlock()
	for _, l := range lines {
		handle(l)
	}
	return nil
}

func TestADR0003S7_RetryAfterPartialApplyNeverRunsADestructivePlan(t *testing.T) {
	for name, lines := range map[string][]string{
		"replace": {
			`{"type":"planned_change","change":{"resource":{"addr":"aws_instance.web"},"action":"replace"}}`,
			`{"type":"change_summary","changes":{"add":1,"remove":1,"operation":"plan"}}`,
		},
		"delete": {
			`{"type":"planned_change","change":{"resource":{"addr":"aws_ebs_volume.root"},"action":"delete"}}`,
			`{"type":"change_summary","changes":{"add":0,"remove":1,"operation":"plan"}}`,
		},
		"summary only":                    {`{"type":"change_summary","changes":{"add":0,"remove":1,"operation":"plan"}}`},
		"no summary":                      {`{"type":"planned_change","change":{"resource":{"addr":"aws_instance.web"},"action":"create"}}`},
		"summary without a removal count": {`{"type":"change_summary","changes":{"add":1,"operation":"plan"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			completeAssessment(t, h)
			svc, _ := newService(t, h, "gw-1")
			tofu := &scriptedTofu{script: map[string][]string{"plan": lines}}
			svc.Tofu = tofu
			copiedRecord(h, func(m *Migration) {
				m.Status, m.Phase, m.ApplyStarted, m.ApplyNode = StatusFailed, PhaseApply, true, "gw-1"
				m.Volumes = []VolumeCopy{{Status: StatusSucceeded, TargetVolumeID: "vol-1", CopyItem: generate.CopyItem{Address: "aws_ebs_volume.d"}}}
				m.Applied = []AppliedResource{{Address: "aws_instance.web", Kind: "instance", Action: "create", State: "running", ID: "i-1"}}
			})

			require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, nil))
			m := waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status == StatusFailed && m.Phase == PhasePlan })

			tofu.mu.Lock()
			assert.Equal(t, []string{"init", "plan"}, tofu.runs, "a plan that deletes or replaces is never applied, and nothing is destroyed")
			tofu.mu.Unlock()
			assert.Regexp(t, "delete or replace|no summary", m.StatusMessage)
		})
	}
}

func TestADR0003S8_StartReturnsWhileTheExecutorGenerates(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	h.request()
	entered, release := make(chan struct{}), make(chan struct{})
	ex := h.executor("node-a")
	ex.Generate = func(*Assessment, string, string) (*generate.Project, error) {
		close(entered)
		<-release
		p := h.plan
		return &p, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the executor did not start to generate")
	}
	svc, _ := legacyService(t, h, "gw-1")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	id, err := svc.StartMigration(ctx, principal, "asmt-1", "")
	close(release)
	<-done

	require.NoError(t, err)
	assert.NotEmpty(t, id)
}

func TestStartRefusesAnAssessmentWithoutAnAdmissionRecord(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	require.NoError(t, h.store.KV.Delete(t.Context(), admissionKey(testAccount, "asmt-1")))
	svc, _ := legacyService(t, h, "gw-1")

	_, err := svc.StartMigration(t.Context(), principal, "asmt-1", "")

	require.ErrorIs(t, err, ErrRefused)
	assert.Contains(t, err.Error(), "run a new assessment")
}

func TestStartAdmissionDoesNotReadTheResourceMap(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-big", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{Verdict: discover.VerdictBlocked}}))
	raw, err := h.store.KV.Get(t.Context(), admissionKey(testAccount, "asmt-big"))
	require.NoError(t, err)
	assert.Less(t, len(raw.Value()), 256, "the admission record has a fixed size")
	// The full record is gone: admission still answers from its own record.
	require.NoError(t, h.store.KV.Delete(t.Context(), assessmentKey(testAccount, "asmt-big")))
	svc, _ := legacyService(t, h, "gw-1")

	_, err = svc.StartMigration(t.Context(), principal, "asmt-big", "")
	require.ErrorIs(t, err, ErrRefused)
	assert.Contains(t, err.Error(), "cannot create")
}

// Verifies: ADR-0021:S8. A wildcard Allow stops the start before copy or apply.
func TestS8_StartRefusesAWildcardAllowBeforeCopyOrApply(t *testing.T) {
	h := newHarness(t)
	m := discovertest.Shop()
	m.ByID()["arn:aws:iam::111122223333:policy/shop-s3"].ManagedPolicy.Document = `{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	sum := discover.Assess(m, discover.Destination{AccountID: testAccount, AvailabilityZones: []string{"ap-southeast-2a"}})
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-star", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: m, Summary: &sum}))
	svc, _ := newService(t, h, "gw-1")

	_, err := svc.StartMigration(t.Context(), principal, "asmt-star", "")

	require.ErrorIs(t, err, ErrRefused, "ADR-0021:S8: an Allow of a Spinifex-only action is not-supported")
	all, err := h.store.ListAllMigrations(t.Context())
	require.NoError(t, err)
	assert.Empty(t, all, "no migration record, so no copy or apply starts")
	assert.Equal(t, 0, h.vols.createdCount())
}

func TestStartRefusesARoleWithAPermissionsBoundaryBeforeCopyOrApply(t *testing.T) {
	h := newHarness(t)
	m := discovertest.Shop()
	m.ByID()["arn:aws:iam::111122223333:role/shop-web"].Role.PermissionsBoundary = "arn:aws:iam::111122223333:policy/shop-boundary"
	sum := discover.Assess(m, discover.Destination{AccountID: testAccount, AvailabilityZones: []string{"ap-southeast-2a"}})
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-pb", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: m, Summary: &sum}))
	svc, _ := newService(t, h, "gw-1")

	_, err := svc.StartMigration(t.Context(), principal, "asmt-pb", "")

	require.ErrorIs(t, err, ErrRefused)
	all, err := h.store.ListAllMigrations(t.Context())
	require.NoError(t, err)
	assert.Empty(t, all, "no migration record, so no copy or apply starts")
	assert.Equal(t, 0, h.vols.createdCount())
}
