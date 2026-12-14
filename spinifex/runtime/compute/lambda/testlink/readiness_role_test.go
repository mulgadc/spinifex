//go:build lambdatestlink

//test:in-package — reuses the package fixtures writeImage, testImageDigest, controlName and readyOwner
package testlink

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	lambdaPrincipal = "lambda.amazonaws.com"
	trustLambda     = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	trustEC2Only    = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

// roleIAM is a JetStream-backed IAM service holding the function account.
func roleIAM(t *testing.T) *iamdomain.IAMServiceImpl {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	key, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, key)
	require.NoError(t, err)
	kv, err := js.KeyValue(t.Context(), iamdomain.KVBucketAccounts)
	require.NoError(t, err)
	acct, err := json.Marshal(iamdomain.Account{AccountID: readyAccount, AccountName: "tenant", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), readyAccount, acct)
	require.NoError(t, err)
	return svc
}

// pendingWithRole stores a function whose execution role is roleARN and
// leaves it Pending with its code stored, as CreateFunction does.
func pendingWithRole(t *testing.T, svc *function.MetaService, name, roleARN string) {
	t.Helper()
	created, err := svc.Create(t.Context(), &function.CreateRequest{Region: readyRegion, Record: function.Record{
		FunctionID: "id-" + name, FunctionName: name, Role: roleARN,
		Runtime: "provided.al2023", Handler: "bootstrap", Timeout: 3, MemorySize: 128,
		Code: function.Code{RevisionID: "rev-" + name},
	}}, readyAccount)
	require.NoError(t, err)
	_, err = svc.CodeStored(t.Context(), &function.CodeStoredRequest{Region: readyRegion, FunctionName: name,
		Revision: created.Revision, SHA256: testImageDigest, Size: 9}, readyAccount)
	require.NoError(t, err)
	require.Equal(t, function.StatePending, functionState(t, svc, name).State)
}

// A role that Lambda trusted at create, then deleted or no longer trusting
// Lambda before the activation pass, must fail the function, not activate it.
func TestReadiness_ExecutionRoleLostBeforeActivation(t *testing.T) {
	im, err := PrepareImage(writeImage(t), testImageDigest)
	require.NoError(t, err)
	t.Cleanup(im.Close)
	d := &Daemon{Node: "node1", Image: im}
	require.NoError(t, d.ServeControl(t.Context(), controlName(t), os.Getuid()))

	for _, tc := range []struct {
		name   string
		lose   func(t *testing.T, iamSvc *iamdomain.IAMServiceImpl, role string)
		failed bool
	}{
		{"trusted control", func(*testing.T, *iamdomain.IAMServiceImpl, string) {}, false},
		{"role deleted", func(t *testing.T, iamSvc *iamdomain.IAMServiceImpl, role string) {
			_, err := iamSvc.DeleteRole(readyAccount, &iam.DeleteRoleInput{RoleName: aws.String(role)})
			require.NoError(t, err)
		}, true},
		{"lambda trust removed", func(t *testing.T, iamSvc *iamdomain.IAMServiceImpl, role string) {
			_, err := iamSvc.UpdateAssumeRolePolicy(readyAccount, &iam.UpdateAssumeRolePolicyInput{
				RoleName: aws.String(role), PolicyDocument: aws.String(trustEC2Only)})
			require.NoError(t, err)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iamSvc := roleIAM(t)
			trusts := stsdomain.RoleTrusts(iamSvc, lambdaPrincipal)
			out, err := iamSvc.CreateRole(readyAccount, &iam.CreateRoleInput{
				RoleName: aws.String("exec"), AssumeRolePolicyDocument: aws.String(trustLambda)})
			require.NoError(t, err)
			roleARN := aws.StringValue(out.Role.Arn)
			ok, err := trusts(readyAccount, roleARN)
			require.NoError(t, err)
			require.True(t, ok, "the role is trusted when the function is accepted")

			svc := readyOwner(t)
			svc.SetReadiness(d.Readiness(testImageDigest, 1))
			pendingWithRole(t, svc, "hello", roleARN)

			tc.lose(t, iamSvc, "exec")
			ok, err = trusts(readyAccount, roleARN)
			require.NoError(t, err)
			require.Equal(t, !tc.failed, ok, "the role trust before the activation pass")

			require.NoError(t, svc.ActivatePending(t.Context()))
			got := functionState(t, svc, "hello")
			t.Logf("activation wrote State=%q StateReasonCode=%q StateReason=%q", got.State, got.StateReasonCode, got.StateReason)
			if !tc.failed {
				assert.Equal(t, function.StateActive, got.State)
				return
			}
			assert.Equal(t, function.StateFailed, got.State)
			assert.Equal(t, "InsufficientRolePermissions", got.StateReasonCode)
		})
	}
}
