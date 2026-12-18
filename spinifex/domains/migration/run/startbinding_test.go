package run

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
)

const testRoleID = "AROA0123456789ABCDEFG"

var testRole = RoleBinding{RoleARN: "arn:aws:iam::" + testAccount + ":role/migration", RoleID: testRoleID}

// jobKeys is every job token, record, status and index key with its revision.
func (h *harness) jobKeys() map[string]uint64 {
	h.t.Helper()
	out := map[string]uint64{}
	for _, f := range []string{"jobtoken.>", "mig.>", "msum.>", "jobidx.>", "mretry.>"} {
		for _, k := range h.keys(f) {
			e, err := h.kv.Get(h.t.Context(), k)
			require.NoError(h.t, err)
			out[k] = e.Revision()
		}
	}
	return out
}

func (h *harness) tokenValue(token string) []byte {
	h.t.Helper()
	e, err := h.kv.Get(h.t.Context(), tokenKey(testAccount, token))
	require.NoError(h.t, err)
	return e.Value()
}

// closedConnections reports every connection deleted.
type closedConnections struct{}

func (closedConnections) Get(context.Context, string, string) (connect.Record, error) {
	return connect.Record{ConnectionID: "conn-1", AccountID: testAccount, Status: connect.StatusDeleted}, nil
}

// startWithRole starts with role.RoleARN, and the delegate returns role as
// the role that it checked.
func startWithRole(t *testing.T, svc *Service, assessmentID, token string, role RoleBinding) (string, error) {
	return svc.StartMigrationWithRole(t.Context(), principal, assessmentID, token, role.RoleARN, func(context.Context, string) (RoleBinding, error) {
		return role, nil
	})
}

func roleWithARNBytes(n int) RoleBinding {
	prefix := "arn:aws:iam::" + testAccount + ":role/"
	r := testRole
	r.RoleARN = prefix + strings.Repeat("p/", (n-len(prefix)-1)/2)
	r.RoleARN += strings.Repeat("r", n-len(r.RoleARN))
	return r
}

// The stored start names the assessment and role only, so a large workload
// stores the same binding as a small one, and a role over the bound is refused.
func TestAStartBindingDoesNotGrowWithTheAssessment(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	resources := make([]discover.Resource, 2000)
	for i := range resources {
		resources[i] = discover.Resource{AwsID: strings.Repeat("i", 40), Kind: "instance", TerraformType: "aws_instance"}
	}
	require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-2", AccountID: testAccount, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: &discover.Map{Resources: resources}, Summary: &discover.Summary{Verdict: discover.VerdictReady},
		Sizes: &JobSizes{RecordBytes: recordFixed, ProjectBytes: 1}}))
	svc, _ := newService(t, h, "gw-1")
	role := roleWithARNBytes(maxRoleARNBytes)

	_, err := startWithRole(t, svc, "asmt-1", "tok-small", role)
	require.NoError(t, err)
	_, err = startWithRole(t, svc, "asmt-2", "tok-large", role)
	require.NoError(t, err)
	small, large := h.tokenValue("tok-small"), h.tokenValue("tok-large")
	assert.Len(t, large, len(small))
	assert.LessOrEqual(t, len(large), maxStartBindingBytes)

	before := h.jobKeys()
	_, err = startWithRole(t, svc, "asmt-1", "tok-over", roleWithARNBytes(maxRoleARNBytes+1))
	require.ErrorIs(t, err, ErrRecordShape)
	assert.Equal(t, before, h.jobKeys(), "a role over the bound binds nothing")
}

// A replay of the same start returns its job and writes nothing, also when
// the assessment could not start a new job any more.
func TestAnUnchangedStartReplayReturnsTheSameJob(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")

	id, err := startWithRole(t, svc, "asmt-1", "tok", testRole)
	require.NoError(t, err)
	m, err := h.store.GetMigration(t.Context(), testAccount, id)
	require.NoError(t, err)
	require.NotNil(t, m.Role)
	assert.Equal(t, RoleBinding{RoleARN: testRole.RoleARN, RoleID: testRoleID, SessionName: "spinifex-" + id}, *m.Role)
	assert.Equal(t, CopyRequested, m.CopyState)
	assert.Nil(t, m.Principal, "the job keeps no caller session")

	before := h.jobKeys()
	svc.Connections = closedConnections{}
	again, err := startWithRole(t, svc, "asmt-1", "tok", testRole)
	require.NoError(t, err)
	assert.Equal(t, id, again)
	assert.Equal(t, before, h.jobKeys())
}

// A replay that names another assessment or role, or a token that a start
// without a role bound, gets a mismatch and changes nothing.
func TestAChangedStartReplayIsAMismatch(t *testing.T) {
	other := testRole
	other.RoleARN = "arn:aws:iam::" + testAccount + ":role/other"
	for name, replay := range map[string]struct {
		assessment string
		role       RoleBinding
	}{
		"role":       {"asmt-1", other},
		"assessment": {"asmt-2", testRole},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			completeAssessment(t, h)
			require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-2", AccountID: testAccount, ConnectionID: "conn-1",
				Status: StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{Verdict: discover.VerdictReady},
				Sizes: &JobSizes{RecordBytes: recordFixed, ProjectBytes: 1}}))
			svc, _ := newService(t, h, "gw-1")
			_, err := startWithRole(t, svc, "asmt-1", "tok", testRole)
			require.NoError(t, err)
			before := h.jobKeys()

			_, err = startWithRole(t, svc, replay.assessment, "tok", replay.role)
			require.ErrorIs(t, err, ErrStartMismatch)
			assert.Equal(t, before, h.jobKeys())
		})
	}
	t.Run("token without a role", func(t *testing.T) {
		h := newHarness(t)
		completeAssessment(t, h)
		svc, _ := legacyService(t, h, "gw-1")
		_, err := svc.StartMigration(t.Context(), principal, "asmt-1", "tok")
		require.NoError(t, err)
		before := h.jobKeys()

		svc.RoleStarts = func() bool { return true }
		_, err = startWithRole(t, svc, "asmt-1", "tok", testRole)
		require.ErrorIs(t, err, ErrStartMismatch)
		assert.Equal(t, before, h.jobKeys())
	})
}

// A process that stops after the token binding and before the record leaves
// the start accepted. Materialise makes the job under the original ID with
// the bound role, and a changed replay racing it cannot rebind the token.
func TestAStartBoundBeforeAStopIsMadeUnderItsOriginalID(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")
	role := testRole
	role.SessionName = roleSessionName("mig-0a0b0c0d0e0f")
	b := StartBinding{AccountID: testAccount, AssessmentID: "asmt-1", MigrationID: "mig-0a0b0c0d0e0f", Role: role}
	_, err := h.store.bindStart(t.Context(), "tok", b)
	require.NoError(t, err)
	bound := h.tokenValue("tok")
	require.Empty(t, h.keys("mig.>"), "the process stopped before the record")

	changed := testRole
	changed.RoleARN = "arn:aws:iam::" + testAccount + ":role/other"
	rebind := b
	rebind.Role.RoleARN = changed.RoleARN
	cur, err := h.store.bindStart(t.Context(), "tok", rebind)
	require.NoError(t, err)
	assert.Equal(t, &b, cur.Start, "a second binding reads the first")
	assert.Equal(t, bound, h.tokenValue("tok"))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 4 {
		wg.Go(func() {
			_, err := startWithRole(t, svc, "asmt-1", "tok", changed)
			errs <- err
		})
		wg.Go(func() { errs <- svc.MaterialiseStart(t.Context(), b) })
	}
	wg.Wait()
	close(errs)
	var mismatches int
	for err := range errs {
		if err != nil {
			require.ErrorIs(t, err, ErrStartMismatch)
			mismatches++
		}
	}
	assert.Equal(t, 4, mismatches, "every changed replay is a mismatch")
	assert.Equal(t, bound, h.tokenValue("tok"), "the token keeps its binding")

	m, err := h.store.GetMigration(t.Context(), testAccount, b.MigrationID)
	require.NoError(t, err)
	require.NotNil(t, m.Role)
	assert.Equal(t, role, *m.Role)
	assert.Equal(t, "asmt-1", m.AssessmentID)
	assert.Equal(t, "conn-1", m.ConnectionID)
	assert.Equal(t, CopyRequested, m.CopyState)
	permit, _, err := h.store.getPermit(t.Context(), testAccount, b.MigrationID)
	require.NoError(t, err)
	assert.Equal(t, &RetryPermit{AccountID: testAccount, MigrationID: b.MigrationID, Role: role, Gen: 1, State: PermitIdle}, permit,
		"the job starts with an idle permit of the first generation")

	before := h.jobKeys()
	require.NoError(t, svc.MaterialiseStart(t.Context(), b))
	id, err := startWithRole(t, svc, "asmt-1", "tok", testRole)
	require.NoError(t, err)
	assert.Equal(t, b.MigrationID, id)
	assert.Equal(t, before, h.jobKeys(), "a second materialise and a matching replay write nothing")
}

// Concurrent first starts under one token with different roles accept one
// start and make one job; the others get a mismatch.
func TestConcurrentFirstStartsBindOneRole(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")
	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			role := testRole
			role.RoleARN += strings.Repeat("x", i)
			ids[i], errs[i] = startWithRole(t, svc, "asmt-1", "tok", role)
		})
	}
	wg.Wait()
	var won []int
	for i, err := range errs {
		if err == nil {
			won = append(won, i)
		} else {
			require.ErrorIs(t, err, ErrStartMismatch)
		}
	}
	require.Len(t, won, 1)
	require.Len(t, h.keys("mig.>"), 1)
	m, err := h.store.GetMigration(t.Context(), testAccount, ids[won[0]])
	require.NoError(t, err)
	cur, err := h.store.readToken(t.Context(), testAccount, "tok")
	require.NoError(t, err)
	assert.Equal(t, m.Role.RoleARN, cur.Start.Role.RoleARN, "the job has the role that the token binds")
}

// Materialise takes the account admission, so a sealed account gets no job.
func TestMaterialiseOnASealedAccountWritesNothing(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")
	role := testRole
	role.SessionName = roleSessionName("mig-0a0b0c0d0e0f")
	b := StartBinding{AccountID: testAccount, AssessmentID: "asmt-1", MigrationID: "mig-0a0b0c0d0e0f", Role: role}
	_, err := h.store.bindStart(t.Context(), "tok", b)
	require.NoError(t, err)
	require.NoError(t, h.seal("op-1", 3))
	before := h.jobKeys()

	require.ErrorIs(t, svc.MaterialiseStart(t.Context(), b), accounttermination.ErrSealed)
	assert.Equal(t, before, h.jobKeys())
	assert.Empty(t, h.keys("mig.>"))
}

// Until the release proof passes, a production start writes the current
// shapes: a bare job ID under the token and a record without a role.
func TestAProductionStartKeepsTheCurrentShapes(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := legacyService(t, h, "gw-1")

	id, err := svc.StartMigration(t.Context(), principal, "asmt-1", "tok")
	require.NoError(t, err)
	assert.Equal(t, id, string(h.tokenValue("tok")))
	e, err := h.kv.Get(t.Context(), migrationKey(testAccount, id))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(e.Value(), &fields))
	assert.NotContains(t, fields, "role")
}

// A token read returns the job ID of either token shape.
func TestClaimTokenReadsBothTokenShapes(t *testing.T) {
	h := newHarness(t)
	role := testRole
	role.SessionName = roleSessionName("mig-0a0b0c0d0e0f")
	_, err := h.store.bindStart(t.Context(), "tok-role", StartBinding{AccountID: testAccount, AssessmentID: "asmt-1",
		MigrationID: "mig-0a0b0c0d0e0f", Role: role})
	require.NoError(t, err)
	_, err = h.store.ClaimToken(t.Context(), testAccount, "tok-bare", "mig-1")
	require.NoError(t, err)

	id, err := h.store.ClaimToken(t.Context(), testAccount, "tok-role", "mig-2")
	require.NoError(t, err)
	assert.Equal(t, "mig-0a0b0c0d0e0f", id)
	id, err = h.store.ClaimToken(t.Context(), testAccount, "tok-bare", "mig-2")
	require.NoError(t, err)
	assert.Equal(t, "mig-1", id)
}
