// package iam_test, not iam: an in-package test importing
// the shared mock package would create an import cycle, since the mock
// package itself imports iam for the interface compile check.
package iam_test

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	iammock "github.com/mulgadc/spinifex/spinifex/domains/iam/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRoleAcct   = "000000000007"
	testRoleName   = "spinifex-system-role"
	testPolicyName = "spinifex-system-internal"
	testPolicyDoc  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["svc:DoThing"],"Resource":"*"}]}`
)

// TestEnsureSystemInstanceProfile_CreatesAll asserts the role (EC2 trust), inline
// policy, and instance profile are all created and the profile ARN is returned.
func TestEnsureSystemInstanceProfile_CreatesAll(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	arn, err := iamdomain.EnsureSystemInstanceProfile(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:iam::"+testRoleAcct+":instance-profile/"+testRoleName, arn)

	assert.Equal(t, 1, f.CreateRoleCalls)
	assert.Equal(t, 1, f.CreateInstanceProfileCalls)
	assert.Equal(t, 1, f.AddRoleToInstanceProfileCalls)
	assert.Contains(t, f.LastTrustDoc, "ec2.amazonaws.com")
	assert.Equal(t, testPolicyDoc, f.RolePolicies[testRoleName])
	require.NotNil(t, f.Profiles[testRoleName])
	assert.Len(t, f.Profiles[testRoleName].Roles, 1)
}

// TestEnsureSystemInstanceProfile_Idempotent asserts a re-run against existing
// role+profile creates nothing new but still re-asserts the inline policy.
func TestEnsureSystemInstanceProfile_Idempotent(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	_, err := iamdomain.EnsureSystemInstanceProfile(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)

	_, err = iamdomain.EnsureSystemInstanceProfile(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)
	assert.Equal(t, 1, f.CreateRoleCalls, "role created once")
	assert.Equal(t, 1, f.CreateInstanceProfileCalls, "profile created once")
	assert.Equal(t, 1, f.AddRoleToInstanceProfileCalls, "role attached once")
}

// TestConvergeSystemRolePolicy_RewritesExistingRole asserts an account that
// already carries the role picks up a changed document.
func TestConvergeSystemRolePolicy_RewritesExistingRole(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	_, err := iamdomain.EnsureSystemInstanceProfile(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)

	const updated = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["svc:DoThing","sts:AssumeRole"],"Resource":"*"}]}`
	require.NoError(t, iamdomain.ConvergeSystemRolePolicy(f, testRoleAcct, testRoleName, testPolicyName, updated))
	assert.Equal(t, updated, f.RolePolicies[testRoleName])
}

// TestConvergeSystemRolePolicy_AbsentRoleIsNotProvisioned is the property that
// keeps a fleet-wide converge pass from writing IAM entities into accounts that
// never launched capacity: no role means nothing to converge.
func TestConvergeSystemRolePolicy_AbsentRoleIsNotProvisioned(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	require.NoError(t, iamdomain.ConvergeSystemRolePolicy(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc))

	assert.Zero(t, f.CreateRoleCalls)
	assert.Zero(t, f.CreateInstanceProfileCalls)
	assert.Empty(t, f.PolicyCalls)
	assert.NotContains(t, f.RolePolicies, testRoleName)
}

// TestConvergeSystemRolePolicy_PropagatesPutFailure keeps a failed write a
// failure: swallowing it reports a converged fleet that is not converged.
func TestConvergeSystemRolePolicy_PropagatesPutFailure(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	_, err := iamdomain.EnsureSystemInstanceProfile(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)

	f.PutRolePolicyErr = assert.AnError
	err = iamdomain.ConvergeSystemRolePolicy(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
}

// seedCustomerRole stores a role the way a customer's CreateRole leaves it: it
// exists under the system role's name but carries no system description.
func seedCustomerRole(f *iammock.SystemInstanceRoleEnsurer, name string) {
	f.Roles[name] = &iam.Role{
		RoleName: aws.String(name),
		Arn:      aws.String("arn:aws:iam::" + testRoleAcct + ":role/" + name),
	}
}

// TestConvergeSystemRolePolicy_LeavesCustomerRoleUnchanged: a role the customer
// created under the system name is theirs, so the converge writes nothing to it.
func TestConvergeSystemRolePolicy_LeavesCustomerRoleUnchanged(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	seedCustomerRole(f, testRoleName)

	require.NoError(t, iamdomain.ConvergeSystemRolePolicy(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc))
	assert.Empty(t, f.PolicyCalls)
	assert.NotContains(t, f.RolePolicies, testRoleName)
}

// TestEnsureSystemInstanceProfile_LeavesCustomerRoleUnchanged: launching capacity
// uses the customer's role as it is and still returns a usable profile.
func TestEnsureSystemInstanceProfile_LeavesCustomerRoleUnchanged(t *testing.T) {
	t.Parallel()
	f := iammock.New()
	seedCustomerRole(f, testRoleName)

	arn, err := iamdomain.EnsureSystemInstanceProfile(f, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:iam::"+testRoleAcct+":instance-profile/"+testRoleName, arn)
	assert.Zero(t, f.CreateRoleCalls)
	assert.Empty(t, f.PolicyCalls)
	assert.NotContains(t, f.RolePolicies, testRoleName)
}

// racingCustomerCreate makes the role appear between the system path's GetRole
// and its CreateRole, as a customer's concurrent CreateRole would.
type racingCustomerCreate struct {
	*iammock.SystemInstanceRoleEnsurer
}

func (r racingCustomerCreate) CreateRole(accountID string, in *iam.CreateRoleInput) (*iam.CreateRoleOutput, error) {
	seedCustomerRole(r.SystemInstanceRoleEnsurer, aws.StringValue(in.RoleName))
	return r.SystemInstanceRoleEnsurer.CreateRole(accountID, in)
}

// TestEnsureSystemInstanceProfile_LostCreateRaceToCustomer: losing the create to
// a customer role is not ownership, so no policy is written to it.
func TestEnsureSystemInstanceProfile_LostCreateRaceToCustomer(t *testing.T) {
	t.Parallel()
	f := iammock.New()

	_, err := iamdomain.EnsureSystemInstanceProfile(racingCustomerCreate{f}, testRoleAcct, testRoleName, testPolicyName, testPolicyDoc)
	require.NoError(t, err)
	assert.Empty(t, f.PolicyCalls)
}
