//go:build lambdatestlink

//test:in-package — drives the unexported daemon composition lambdaActivationReadiness and serveLambdaSubjects
package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwtest"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/codestore"
	lambdafunction "github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/lambda/testlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// servingTestLink prepares a small pinned image and serves the control socket,
// so the test link's own readiness conditions pass on one node.
func servingTestLink(t *testing.T) (*testlink.Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	sums := map[string]testlink.FileSum{}
	for name, b := range map[string][]byte{testlink.FileKernel: []byte("kernel"), testlink.FileInitrd: []byte("initramfs"), testlink.FileFirmware: []byte("firmware")} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o600))
		sum := sha256.Sum256(b)
		sums[name] = testlink.FileSum{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b))}
	}
	pin, err := testlink.ImageDigest(sums)
	require.NoError(t, err)
	im, err := testlink.PrepareImage(dir, pin)
	require.NoError(t, err)
	t.Cleanup(im.Close)
	suffix := make([]byte, 8)
	_, err = rand.Read(suffix)
	require.NoError(t, err)
	tl := &testlink.Daemon{Node: "node1", Image: im}
	require.NoError(t, tl.ServeControl(t.Context(), "spinifex-test-"+hex.EncodeToString(suffix), os.Getuid()))
	return tl, pin
}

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

// The daemon's tagged readiness reads the execution role through IAM: while
// IAM cannot be read the function stays Pending, a lost role fails the
// function, and a trusted role activates, all as the Lambda API reports them.
func TestLambdaTestLinkActivation_ExecutionRoleThroughTheTaggedComposition(t *testing.T) {
	_, nc, js := testutil.StartTestJetStream(t)
	ctx := t.Context()
	const account, region = gwtest.AccountID, gwtest.Region
	svc := lambdafunction.NewMetaService(js)
	serveLambdaSubjects(t, nc, svc, false)
	tl, pin := servingTestLink(t)
	svc.SetReadiness(lambdaActivationReadiness(tl, js, pin, 1))

	client := lambdafunction.NewNATSClient(nc)
	h := gwtest.Scoped(gwtest.Statement("Allow", "*", "*"))
	deps := lambdaawsapi.Deps{Meta: client, Codes: func(context.Context) (lambdaawsapi.CodeStore, error) { return presignOnly{}, nil }}
	keptARN := "arn:aws:iam::" + account + ":role/exec"
	lostARN := "arn:aws:iam::" + account + ":role/gone"
	for name, role := range map[string]string{"kept": keptARN, "lost": lostARN} {
		rev, err := client.Create(ctx, account, region, lambdafunction.Record{
			FunctionID: "f-" + name, FunctionName: name, Role: role, Runtime: "provided.al2023",
			Handler: "bootstrap", Timeout: 3, MemorySize: 128, Code: lambdafunction.Code{RevisionID: "rev-" + name},
		})
		require.NoError(t, err)
		_, _, err = client.CodeStored(ctx, account, region, name, rev, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 9)
		require.NoError(t, err)
	}

	// IAM has not created its role bucket, so the role cannot be read.
	require.NoError(t, svc.ActivatePending(ctx))
	status, cfg, raw := lambdaGET(t, h, deps, "/2015-03-31/functions/kept/configuration")
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, lambdafunction.StatePending, cfg["State"])
	assert.Equal(t, lambdafunction.ReasonCodeCreating, cfg["StateReasonCode"])
	assert.Equal(t, lambdafunction.ReasonRoleUnchecked, cfg["StateReason"])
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

	require.NoError(t, svc.ActivatePending(ctx))
	status, fn, raw := lambdaGET(t, h, deps, "/2015-03-31/functions/lost")
	require.Equal(t, http.StatusOK, status, raw)
	lost, ok := fn["Configuration"].(map[string]any)
	require.True(t, ok, raw)
	assert.Equal(t, lambdafunction.StateFailed, lost["State"])
	assert.Equal(t, lambdafunction.ReasonCodeInsufficientRolePermissions, lost["StateReasonCode"])
	assert.Equal(t, lambdafunction.ReasonRoleCannotBeAssumed, lost["StateReason"])

	status, cfg, raw = lambdaGET(t, h, deps, "/2015-03-31/functions/kept/configuration")
	require.Equal(t, http.StatusOK, status, raw)
	assert.Equal(t, lambdafunction.StateActive, cfg["State"], "a later successful read activates the trusted function")
}
