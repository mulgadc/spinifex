//go:build lambdatestlink

//test:in-package — reuses the package fixtures writeImage, testImageDigest, controlName and readyOwner
package testlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/stretchr/testify/assert"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

const (
	lambdaPrincipal = "lambda.amazonaws.com"
	trustLambda     = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	trustEC2Only    = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

// trustAllRoles is an execution-role check that trusts every role.
func trustAllRoles(context.Context, string, string) (stsdomain.RoleAnswer, error) {
	return stsdomain.RoleTrusted, nil
}

// readerCheck is the daemon's role check over IAM's attach-only reader.
func readerCheck(js jetstream.JetStream) func(context.Context, string, string) (stsdomain.RoleAnswer, error) {
	roles := iamdomain.NewRoleReader(js)
	return func(ctx context.Context, accountID, roleARN string) (stsdomain.RoleAnswer, error) {
		return stsdomain.CheckServiceRole(ctx, roles, lambdaPrincipal, accountID, roleARN)
	}
}

// servingDaemon serves the pinned test image on one node with the given role check.
func servingDaemon(t *testing.T, check func(context.Context, string, string) (stsdomain.RoleAnswer, error)) *Daemon {
	t.Helper()
	im, err := PrepareImage(writeImage(t), testImageDigest)
	require.NoError(t, err)
	t.Cleanup(im.Close)
	d := &Daemon{Node: "node1", Image: im, ExecutionRole: check}
	require.NoError(t, d.ServeControl(t.Context(), controlName(t), os.Getuid()))
	return d
}

// roleIAM is a JetStream-backed IAM service holding the function account.
func roleIAM(t *testing.T) (*iamdomain.IAMServiceImpl, jetstream.JetStream) {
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
	return svc, js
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
			iamSvc, js := roleIAM(t)
			d := servingDaemon(t, readerCheck(js))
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
			assert.Equal(t, function.ReasonRoleCannotBeAssumed, got.StateReason)
		})
	}
}

// Without a role check, or while the check cannot decide, the function stays
// Pending with a fixed reason; a later decided read activates it.
func TestReadiness_UndecidedRoleCheckStaysPending(t *testing.T) {
	t.Run("no role check", func(t *testing.T) {
		svc := readyOwner(t)
		svc.SetReadiness(servingDaemon(t, nil).Readiness(testImageDigest, 1))
		pendingWithRole(t, svc, "hello", "arn:aws:iam::"+readyAccount+":role/exec")
		require.NoError(t, svc.ActivatePending(t.Context()))
		got := functionState(t, svc, "hello")
		assert.Equal(t, function.StatePending, got.State)
		assert.Equal(t, function.ReasonCodeCreating, got.StateReasonCode)
		assert.Equal(t, function.ReasonRoleUnchecked, got.StateReason)
	})

	t.Run("outage then recovery", func(t *testing.T) {
		answer, cause := stsdomain.RoleUnknown, errors.New("nats: timeout reading spinifex-iam-roles")
		var seen []string
		check := func(_ context.Context, accountID, roleARN string) (stsdomain.RoleAnswer, error) {
			seen = append(seen, accountID+" "+roleARN)
			return answer, cause
		}
		svc := readyOwner(t)
		svc.SetReadiness(servingDaemon(t, check).Readiness(testImageDigest, 1))
		roleARN := "arn:aws:iam::" + readyAccount + ":role/team/exec"
		pendingWithRole(t, svc, "hello", roleARN)

		require.NoError(t, svc.ActivatePending(t.Context()))
		got := functionState(t, svc, "hello")
		assert.Equal(t, function.StatePending, got.State)
		assert.Equal(t, function.ReasonCodeCreating, got.StateReasonCode)
		assert.Equal(t, function.ReasonRoleUnchecked, got.StateReason)
		assert.NotContains(t, got.StateReason, "nats", "backend errors stay out of function state")
		assert.Equal(t, []string{readyAccount + " " + roleARN}, seen, "the check gets the stored account and exact role ARN")

		answer, cause = stsdomain.RoleTrusted, nil
		require.NoError(t, svc.ActivatePending(t.Context()))
		assert.Equal(t, function.StateActive, functionState(t, svc, "hello").State)
	})

	t.Run("null condition operator", func(t *testing.T) {
		iamSvc, js := roleIAM(t)
		out, err := iamSvc.CreateRole(readyAccount, &iam.CreateRoleInput{RoleName: aws.String("exec"),
			AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":null}}]}`)})
		require.NoError(t, err)
		svc := readyOwner(t)
		svc.SetReadiness(servingDaemon(t, readerCheck(js)).Readiness(testImageDigest, 1))
		pendingWithRole(t, svc, "hello", aws.StringValue(out.Role.Arn))
		require.NoError(t, svc.ActivatePending(t.Context()))
		got := functionState(t, svc, "hello")
		assert.Equal(t, function.StatePending, got.State)
		assert.Equal(t, function.ReasonRoleUnchecked, got.StateReason)
	})
}

// Image, handler and node conditions still decide first; a function the test
// link cannot run never reaches the role check.
func TestReadiness_RoleCheckedOnlyWhenOtherwiseReady(t *testing.T) {
	calls := 0
	d := servingDaemon(t, func(context.Context, string, string) (stsdomain.RoleAnswer, error) {
		calls++
		return stsdomain.RoleRefused, errors.New("role does not exist")
	})
	svc := readyOwner(t)
	svc.SetReadiness(d.Readiness(testImageDigest, 2))
	pendingWithRole(t, svc, "hello", "arn:aws:iam::"+readyAccount+":role/exec")
	require.NoError(t, svc.ActivatePending(t.Context()))
	assert.Equal(t, function.StatePending, functionState(t, svc, "hello").State)
	assert.Zero(t, calls)
}

// The role check's error can quote stored policy text, so neither the warning
// nor the function state carries it; the warning names the function only.
func TestReadiness_RoleCheckErrorStaysOutOfLogsAndState(t *testing.T) {
	const marker = "synthetic-backend-marker-6b1f"
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, answer := range []stsdomain.RoleAnswer{stsdomain.RoleRefused, stsdomain.RoleUnknown} {
		svc := readyOwner(t)
		svc.SetReadiness(servingDaemon(t, func(context.Context, string, string) (stsdomain.RoleAnswer, error) {
			return answer, errors.New("trust policy version " + marker)
		}).Readiness(testImageDigest, 1))
		pendingWithRole(t, svc, "hello", "arn:aws:iam::"+readyAccount+":role/exec")
		require.NoError(t, svc.ActivatePending(t.Context()))
		got := functionState(t, svc, "hello")
		assert.NotContains(t, got.StateReason, marker)
		assert.NotContains(t, got.StateReasonCode, marker)
	}
	assert.Contains(t, logs.String(), "execution role refused before activation")
	assert.Contains(t, logs.String(), "execution role check incomplete")
	assert.Contains(t, logs.String(), "function_id=id-hello")
	assert.NotContains(t, logs.String(), marker)
}
