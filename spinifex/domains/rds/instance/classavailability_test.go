package instance

//test:in-package — drives the create, restore and modify harnesses, whose
// launch fakes and stores are unexported.

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInstanceTypes answers from a fixed set of types the nodes run, or with
// err when the fan-out is incomplete, and records each type it is asked about.
type fakeInstanceTypes struct {
	running map[string]bool
	err     error
	asked   []string
}

var _ InstanceTypes = (*fakeInstanceTypes)(nil)

func (f *fakeInstanceTypes) Runs(_ context.Context, instanceType string) (bool, error) {
	f.asked = append(f.asked, instanceType)
	if f.err != nil {
		return false, f.err
	}
	return f.running[instanceType], nil
}

func armOnly() *fakeInstanceTypes {
	return &fakeInstanceTypes{running: map[string]bool{"t4g.medium": true, "m7g.large": true}}
}

func incompleteFanOut() *fakeInstanceTypes {
	return &fakeInstanceTypes{err: awserrors.RetryAfter(awserrors.ErrorServiceUnavailable, 0)}
}

func requireUnsupportedCombination(t *testing.T, err error, want string) {
	t.Helper()
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "err %v", err)
	assert.Equal(t, awserrors.ErrorInvalidParameterCombination, code)
	assert.Equal(t, want, msg)
}

func TestCreateDBInstance_RefusesAClassNoNodeRunsBeforeProvisioning(t *testing.T) {
	t.Parallel()
	h := newCreateHarness(t, testBaseDomain)
	types := armOnly()
	h.svc.deps.InstanceTypes = types

	_, err := h.svc.CreateDBInstance(t.Context(), validCreateInput(), testAccountID)

	requireUnsupportedCombination(t, err, "RDS does not support creating a DB instance with the following combination: "+
		"DBInstanceClass=db.t3.medium, Engine=postgres, EngineVersion=18, LicenseModel=postgresql-license. "+
		"For supported combinations of instance class and database engine version, see the documentation.")
	assert.Equal(t, []string{"t3.medium"}, types.asked)
	assert.False(t, h.recordExists(t, testDBInstanceID))
	assert.Empty(t, h.launch.volumes.created)
	assert.Empty(t, h.launch.enis.created)
}

func TestCreateDBInstance_ProvisionsAClassANodeRuns(t *testing.T) {
	t.Parallel()
	h := newCreateHarness(t, testBaseDomain)
	h.svc.deps.InstanceTypes = armOnly()

	in := validCreateInput()
	in.DBInstanceClass = aws.String("db.t4g.medium")
	_, err := h.svc.CreateDBInstance(t.Context(), in, testAccountID)

	require.NoError(t, err)
	assert.Equal(t, "db.t4g.medium", h.record(t, testDBInstanceID).DBInstanceClass)
}

// A node that did not answer may run the class, so the caller can retry.
func TestCreateDBInstance_AnIncompleteAnswerStaysRetryable(t *testing.T) {
	t.Parallel()
	h := newCreateHarness(t, testBaseDomain)
	h.svc.deps.InstanceTypes = incompleteFanOut()

	_, err := h.svc.CreateDBInstance(t.Context(), validCreateInput(), testAccountID)

	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok, "err %v", err)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
	assert.False(t, h.recordExists(t, testDBInstanceID))
	assert.Empty(t, h.launch.volumes.created)
}

// With no class in the request the restore runs the snapshot's class, so that
// is the class checked.
func TestRestoreDBInstanceFromDBSnapshot_RefusesTheSnapshotClassWhenNoNodeRunsIt(t *testing.T) {
	t.Parallel()
	h := newSnapshotHarness(t, false)
	h.seedSnapshot(t)
	types := armOnly()
	h.svc.deps.InstanceTypes = types

	_, err := h.svc.RestoreDBInstanceFromDBSnapshot(t.Context(), restoreInput(), testAccountID)

	requireUnsupportedCombination(t, err, "RDS does not support creating a DB instance with the following combination: "+
		"DBInstanceClass=db.t3.medium, Engine=postgres, EngineVersion=18.1, LicenseModel=postgresql-license. "+
		"For supported combinations of instance class and database engine version, see the documentation.")
	assert.Equal(t, []string{"t3.medium"}, types.asked)
	assert.False(t, h.instanceExists(t, testRestoredID))
	assert.Empty(t, h.launch.volumes.created)
	assert.Empty(t, h.launch.enis.created)
}

func TestRestoreDBInstanceFromDBSnapshot_ChecksTheRequestedClass(t *testing.T) {
	t.Parallel()
	h := newSnapshotHarness(t, false)
	h.seedSnapshot(t)
	types := armOnly()
	h.svc.deps.InstanceTypes = types

	in := restoreInput()
	in.DBInstanceClass = aws.String("db.m7g.large")
	_, err := h.svc.RestoreDBInstanceFromDBSnapshot(t.Context(), in, testAccountID)

	require.NoError(t, err)
	assert.Equal(t, []string{"m7g.large"}, types.asked)
	assert.Equal(t, "db.m7g.large", h.instance(t, testRestoredID).DBInstanceClass)
}

func TestModifyDBInstance_RefusesAClassNoNodeRuns(t *testing.T) {
	t.Parallel()
	h := newModifyHarness(t)
	seedInstance(t, h.svc, modifiableRecord())
	h.svc.deps.InstanceTypes = armOnly()

	in := modifyInput()
	in.DBInstanceClass = aws.String("db.m5.large")
	in.ApplyImmediately = aws.Bool(true)
	_, err := h.svc.ModifyDBInstance(t.Context(), in, testAccountID)

	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok, "err %v", err)
	assert.Equal(t, awserrors.ErrorInvalidParameterCombination, code)
	rec := h.record(t)
	assert.Equal(t, StatusAvailable, rec.Status)
	assert.Equal(t, "db.t3.medium", rec.DBInstanceClass)
}

// The instance already runs its class, so repeating it asks nothing of EC2.
func TestModifyDBInstance_TheSameClassIsNotChecked(t *testing.T) {
	t.Parallel()
	h := newModifyHarness(t)
	seedInstance(t, h.svc, modifiableRecord())
	types := incompleteFanOut()
	h.svc.deps.InstanceTypes = types

	in := modifyInput()
	in.DBInstanceClass = aws.String("db.t3.medium")
	_, err := h.svc.ModifyDBInstance(t.Context(), in, testAccountID)

	require.NoError(t, err)
	assert.Empty(t, types.asked)
}

func TestModifyDBInstance_AnIncompleteAnswerStaysRetryable(t *testing.T) {
	t.Parallel()
	h := newModifyHarness(t)
	seedInstance(t, h.svc, modifiableRecord())
	h.svc.deps.InstanceTypes = incompleteFanOut()

	in := modifyInput()
	in.DBInstanceClass = aws.String("db.t4g.medium")
	_, err := h.svc.ModifyDBInstance(t.Context(), in, testAccountID)

	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok, "err %v", err)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
	assert.Equal(t, "db.t3.medium", h.record(t).DBInstanceClass)
}
