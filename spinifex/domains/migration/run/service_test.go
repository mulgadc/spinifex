package run

import (
	"context"
	"testing"
	"time"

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

func newService(t *testing.T, h *harness, node string) *Service {
	t.Helper()
	return &Service{Store: h.store, Connections: connectionStore{}, Local: fakeSessions{}, NodeID: node,
		Background: t.Context(), Now: h.clock.Now, Config: Config{Region: "ap-southeast-2", WorkDir: t.TempDir()},
		Admissions: h.gate(node)}
}

// roleStart starts a migration that passes testRole.
func roleStart(ctx context.Context, svc *Service, p Principal, assessmentID, token string) (string, error) {
	return svc.StartMigrationWithRole(ctx, p, assessmentID, token, testRole.RoleARN, func(context.Context, string) (RoleBinding, error) {
		return testRole, nil
	})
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
	svc := newService(t, h, "gw-1")

	id, err := roleStart(t.Context(), svc, principal, "asmt-1", "")
	require.NoError(t, err)

	m, err := h.store.GetMigration(t.Context(), testAccount, id)
	require.NoError(t, err)
	assert.Equal(t, CopyRequested, m.CopyState)
	require.NotNil(t, m.Role)
	assert.Equal(t, testRole.RoleARN, m.Role.RoleARN)
	assert.Empty(t, m.Volumes, "the project is not generated in the request")
	assert.Equal(t, 0, h.vols.createdCount())
	_, err = h.store.ReadProjectFile(t.Context(), testAccount, id, archiveName, "")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestGetMigrationShowsExecutorProgressFromTheRecord(t *testing.T) {
	h := newHarness(t)
	h.request(func(m *Migration) {
		m.Progress = 33
		m.Volumes = []VolumeCopy{{Name: "v", BlocksChecked: 5}}
	})
	svc := newService(t, h, "gw-1")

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
	}}, mutate...)...)
}

func waitFor(t *testing.T, h *harness, what string, cond func(*Migration) bool) *Migration {
	t.Helper()
	require.Eventually(t, func() bool { return cond(h.record()) }, 10*time.Second, 10*time.Millisecond, what)
	return h.record()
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
	svc := newService(t, h, "gw-1")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	id, err := roleStart(ctx, svc, principal, "asmt-1", "")
	close(release)
	<-done

	require.NoError(t, err)
	assert.NotEmpty(t, id)
}

func TestStartRefusesAnAssessmentWithoutAnAdmissionRecord(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	require.NoError(t, h.store.KV.Delete(t.Context(), admissionKey(testAccount, "asmt-1")))
	svc := newService(t, h, "gw-1")

	_, err := roleStart(t.Context(), svc, principal, "asmt-1", "")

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
	svc := newService(t, h, "gw-1")

	_, err = roleStart(t.Context(), svc, principal, "asmt-big", "")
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
	svc := newService(t, h, "gw-1")

	_, err := roleStart(t.Context(), svc, principal, "asmt-star", "")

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
	svc := newService(t, h, "gw-1")

	_, err := roleStart(t.Context(), svc, principal, "asmt-pb", "")

	require.ErrorIs(t, err, ErrRefused)
	all, err := h.store.ListAllMigrations(t.Context())
	require.NoError(t, err)
	assert.Empty(t, all, "no migration record, so no copy or apply starts")
	assert.Equal(t, 0, h.vols.createdCount())
}
