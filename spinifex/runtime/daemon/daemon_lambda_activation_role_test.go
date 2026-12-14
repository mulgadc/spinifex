//go:build lambdatestlink

//test:in-package — drives the unexported serving start serveLambdaTestLink with readyFixture and serveLambdaSubjects
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwtest"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/codestore"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/execution"
	lambdafunction "github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// presignOnly is a working code store for GetFunction.
type presignOnly struct{}

func (presignOnly) Put(context.Context, codestore.Ref, []byte) (string, error) { return "", nil }
func (presignOnly) PresignGet(_ context.Context, ref codestore.Ref, _ string, _ time.Duration) (string, error) {
	return "https://code.example/" + ref.FunctionID, nil
}

// lambdaGET sends a Lambda API GET through the gateway dispatch and decodes the body.
func lambdaGET(t *testing.T, h *gwtest.Harness, deps lambdaawsapi.Deps, path string) (int, map[string]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	require.NoError(t, h.Dispatch(lambdaawsapi.NewRegistration(deps), lambdaawsapi.ServiceName, rec, httptest.NewRequest(http.MethodGet, path, nil)))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return rec.Code, body, rec.Body.String()
}

// storeFunction records a Pending function whose code is stored, as
// CreateFunction does.
func storeFunction(t *testing.T, client lambdafunction.Client, name, role string) {
	t.Helper()
	rev, err := client.Create(t.Context(), gwtest.AccountID, gwtest.Region, lambdafunction.Record{
		FunctionID: "f-" + name, FunctionName: name, Role: role, Runtime: "provided.al2023",
		Handler: "bootstrap", Timeout: 3, MemorySize: 128, Code: lambdafunction.Code{RevisionID: "rev-" + name},
	})
	require.NoError(t, err)
	_, _, err = client.CodeStored(t.Context(), gwtest.AccountID, gwtest.Region, name, rev, strings.Repeat("a", 64), 9)
	require.NoError(t, err)
}

// The tagged daemon's serving start admits Pending functions through the
// execution role check and runs the activation loop itself: while IAM cannot
// be read a function stays Pending, a lost role fails the function, and a
// trusted role activates, all as the Lambda API reports them.
func TestLambdaTestLinkActivation_ExecutionRoleThroughTheTaggedComposition(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("the test link supports only amd64")
	}
	_, nc, js := testutil.StartTestJetStream(t)
	ctx := t.Context()
	const account = gwtest.AccountID
	svc := lambdafunction.NewMetaService(js)
	serveLambdaSubjects(t, nc, svc, false)
	client := lambdafunction.NewNATSClient(nc)
	h := gwtest.Scoped(gwtest.Statement("Allow", "*", "*"))
	deps := lambdaawsapi.Deps{Meta: client, Codes: func(context.Context) (lambdaawsapi.CodeStore, error) { return presignOnly{}, nil }}
	keptARN := "arn:aws:iam::" + account + ":role/exec"
	lostARN := "arn:aws:iam::" + account + ":role/gone"
	storeFunction(t, client, "kept", keptARN)

	tl, imageDir, pin := readyFixture(t)
	grants, err := execution.Open(ctx, js)
	require.NoError(t, err)
	tl.Node, tl.Grants, tl.WorkDir = "node1", grants, t.TempDir()
	suffix := make([]byte, 8)
	_, err = rand.Read(suffix)
	require.NoError(t, err)
	d := &Daemon{ctx: ctx, node: "node1", lambdaMetaService: svc,
		clusterConfig: &config.ClusterConfig{Nodes: map[string]config.Config{"node1": {}}}}
	d.serveLambdaTestLink(tl, js, lambdaTestLinkServing{
		imageDir: imageDir, imagePin: pin, control: "spinifex-test-" + hex.EncodeToString(suffix),
		gatewayUID: func() (int, error) { return os.Getuid(), nil },
	})
	require.True(t, tl.Serving(), "the fixture serves the test link")

	// IAM has not created its role bucket, so the role cannot be read.
	require.Eventually(t, func() bool {
		_, cfg, _ := lambdaGET(t, h, deps, "/2015-03-31/functions/kept/configuration")
		return cfg["StateReason"] == lambdafunction.ReasonRoleUnchecked
	}, 10*time.Second, 20*time.Millisecond, "the activation loop checks the role at start")
	status, cfg, raw := lambdaGET(t, h, deps, "/2015-03-31/functions/kept/configuration")
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, lambdafunction.StatePending, cfg["State"])
	assert.Equal(t, lambdafunction.ReasonCodeCreating, cfg["StateReasonCode"])
	assert.Equal(t, "Successful", cfg["LastUpdateStatus"])
	assert.NotContains(t, raw, "bucket", "no backend detail reaches the API")

	key, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	iamSvc, err := iamdomain.NewIAMServiceImpl(ctx, nc, key)
	require.NoError(t, err)
	accounts, err := js.KeyValue(ctx, iamdomain.KVBucketAccounts)
	require.NoError(t, err)
	acct, err := json.Marshal(iamdomain.Account{AccountID: account, AccountName: "tenant", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = accounts.Put(ctx, account, acct)
	require.NoError(t, err)
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	for _, name := range []string{"exec", "gone"} {
		_, err := iamSvc.CreateRole(account, &iam.CreateRoleInput{RoleName: aws.String(name), AssumeRolePolicyDocument: aws.String(trust)})
		require.NoError(t, err)
	}
	_, err = iamSvc.DeleteRole(account, &iam.DeleteRoleInput{RoleName: aws.String("gone")})
	require.NoError(t, err)

	// Storing the next function's code wakes the loop for an early pass.
	storeFunction(t, client, "lost", lostARN)
	var lost map[string]any
	require.Eventually(t, func() bool {
		_, fn, _ := lambdaGET(t, h, deps, "/2015-03-31/functions/lost")
		lost, _ = fn["Configuration"].(map[string]any)
		return lost != nil && lost["State"] == lambdafunction.StateFailed
	}, 10*time.Second, 20*time.Millisecond, "the activation loop fails the function whose role is gone")
	assert.Equal(t, lambdafunction.ReasonCodeInsufficientRolePermissions, lost["StateReasonCode"])
	assert.Equal(t, lambdafunction.ReasonRoleCannotBeAssumed, lost["StateReason"])
	assert.Equal(t, "Failed", lost["LastUpdateStatus"])
	assert.Equal(t, lambdafunction.ReasonCodeInsufficientRolePermissions, lost["LastUpdateStatusReasonCode"])
	assert.Equal(t, lambdafunction.ReasonRoleCannotBeAssumed, lost["LastUpdateStatusReason"])
	status, cfg, raw = lambdaGET(t, h, deps, "/2015-03-31/functions/lost/configuration")
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, lost, cfg, "GetFunctionConfiguration matches GetFunction's configuration")

	require.Eventually(t, func() bool {
		_, cfg, _ := lambdaGET(t, h, deps, "/2015-03-31/functions/kept/configuration")
		return cfg["State"] == lambdafunction.StateActive
	}, 10*time.Second, 20*time.Millisecond, "a later successful read activates the trusted function")
	_, cfg, _ = lambdaGET(t, h, deps, "/2015-03-31/functions/kept/configuration")
	assert.Equal(t, "Successful", cfg["LastUpdateStatus"])
	assert.Nil(t, cfg["LastUpdateStatusReason"])
}
