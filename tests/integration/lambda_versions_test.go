//go:build integration && lambdatestlink

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/codestore"
	lambdafunction "github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	awsdispatch "github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/lambda/testlink"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// versionImage is a test boot image; versionImageDigest was computed for it
// independently of the testlink package.
var versionImage = map[string][]byte{testlink.FileKernel: []byte("kernel"), testlink.FileInitrd: []byte("initramfs"), testlink.FileFirmware: []byte("firmware")}

const versionImageDigest = "e4784145d0ab779740de46394eb95823159428bfdb57d3b3ee5728b387692bc1"

// memCodes is an in-memory code store; the versions harness never downloads.
type memCodes struct {
	mu      sync.Mutex
	objects map[codestore.Ref][]byte
}

func (m *memCodes) Put(_ context.Context, ref codestore.Ref, code []byte) (string, error) {
	sum := sha256.Sum256(code)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[ref] = append([]byte(nil), code...)
	return hex.EncodeToString(sum[:]), nil
}

func (m *memCodes) PresignGet(_ context.Context, ref codestore.Ref, _ string, _ time.Duration) (string, error) {
	return "https://codes.invalid/" + ref.FunctionID + "/" + ref.RevisionID, nil
}

// versionsHarness is a signed gateway whose Lambda owner runs on a JetStream
// store this test creates, with versions pinned to the checked test image.
type versionsHarness struct {
	gw      *Gateway
	cli     *lambda.Lambda
	owner   *lambdafunction.MetaService
	js      jetstream.JetStream
	roleARN string
	account string
}

func startVersionsHarness(t *testing.T) *versionsHarness {
	t.Helper()
	dir := t.TempDir()
	for name, b := range versionImage {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o600))
	}
	image, err := testlink.PrepareImage(dir, versionImageDigest)
	require.NoError(t, err)
	t.Cleanup(image.Close)

	_, nc, js := testutil.StartTestJetStream(t)
	owner := lambdafunction.NewMetaService(js)
	require.NoError(t, owner.EnableVersions(image.Digest))
	owner.SetReadiness(func(context.Context, lambdafunction.Record) error { return nil })
	serveOwner(t, nc, owner)

	key, err := masterkey.New(make([]byte, 32))
	require.NoError(t, err)
	roles := &lateRoles{}
	var trusts func(accountID, roleARN string) (bool, error)
	gw := StartGatewayWithServices(t, []awsdispatch.Registration{lambdaawsapi.NewRegistration(lambdaawsapi.Deps{
		Meta: lambdafunction.NewNATSClient(nc),
		Codes: func(context.Context) (lambdaawsapi.CodeStore, error) {
			return &memCodes{objects: map[codestore.Ref][]byte{}}, nil
		},
		Roles:    roles,
		Trusts:   func(accountID, roleARN string) (bool, error) { return trusts(accountID, roleARN) },
		AEAD:     key.AEAD,
		Versions: owner,
		Aliases:  owner,
	})})
	iamSvc, ok := gwfix.DepsOf(gw.Config).IAM.(*iamdomain.IAMServiceImpl)
	require.True(t, ok, "harness IAM service type")
	roles.Resolver = iamdomain.NewRoleResolver(iamSvc)
	trusts = stsdomain.RoleTrusts(iamSvc, "lambda.amazonaws.com")

	role, err := gw.IAMClient(t).CreateRole(&iam.CreateRoleInput{
		RoleName: aws.String("lambda-versions-exec"), AssumeRolePolicyDocument: aws.String(lambdaTrustPolicy),
	})
	require.NoError(t, err)
	roleARN := aws.StringValue(role.Role.Arn)
	return &versionsHarness{gw: gw, cli: lambda.New(gw.session(t)), owner: owner, js: js,
		roleARN: roleARN, account: strings.Split(roleARN, ":")[4]}
}

// serveOwner answers the existing function subjects on the test's own server.
func serveOwner(t *testing.T, nc *nats.Conn, svc *lambdafunction.MetaService) {
	t.Helper()
	sub(t, nc, lambdafunction.SubjectCreate, func(m *nats.Msg) { dispatch(m, svc.Create) })
	sub(t, nc, lambdafunction.SubjectGet, func(m *nats.Msg) { dispatch(m, svc.Get) })
	sub(t, nc, lambdafunction.SubjectCodeStored, func(m *nats.Msg) { dispatch(m, svc.CodeStored) })
	sub(t, nc, lambdafunction.SubjectRollbackCreate, func(m *nats.Msg) { dispatch(m, svc.RollbackCreate) })
	sub(t, nc, lambdafunction.SubjectConfigurationUpdated, func(m *nats.Msg) { dispatch(m, svc.UpdateConfiguration) })
	sub(t, nc, lambdafunction.SubjectDelete, func(m *nats.Msg) { dispatch(m, svc.Delete) })
}

// create makes an Active function with a description and an environment.
func (h *versionsHarness) create(t *testing.T, name string) *lambda.FunctionConfiguration {
	t.Helper()
	out, err := h.cli.CreateFunction(&lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: aws.String("provided.al2023"), Handler: aws.String("bootstrap"),
		Role: aws.String(h.roleARN), Description: aws.String("function description"), MemorySize: aws.Int64(128),
		Code:        &lambda.FunctionCode{ZipFile: lambdaTestZip(t)},
		Environment: &lambda.Environment{Variables: map[string]*string{"MODE": aws.String("versions")}},
	})
	require.NoError(t, err)
	require.NoError(t, h.owner.ActivatePending(t.Context()))
	return out
}

// publish sends a signed PublishVersion and requires HTTP 201.
func (h *versionsHarness) publish(t *testing.T, in *lambda.PublishVersionInput) *lambda.FunctionConfiguration {
	t.Helper()
	req, out := h.cli.PublishVersionRequest(in)
	require.NoError(t, req.Send())
	require.Equal(t, http.StatusCreated, req.HTTPResponse.StatusCode)
	return out
}

func (h *versionsHarness) walk(t *testing.T, cli *lambda.Lambda, name string, maxItems int64, between func(page int)) []string {
	t.Helper()
	var seen []string
	in := &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name), MaxItems: aws.Int64(maxItems)}
	for page := 0; ; page++ {
		out, err := cli.ListVersionsByFunction(in)
		require.NoError(t, err)
		require.LessOrEqual(t, int64(len(out.Versions)), maxItems)
		for _, v := range out.Versions {
			seen = append(seen, aws.StringValue(v.Version))
		}
		if out.NextMarker == nil {
			return seen
		}
		if between != nil {
			between(page)
		}
		in.Marker = out.NextMarker
	}
}

func requireLambdaError(t *testing.T, err error, code, message string) {
	t.Helper()
	var aerr awserr.Error
	require.ErrorAs(t, err, &aerr)
	require.Equal(t, code, aerr.Code())
	if message != "" {
		require.Equal(t, message, aerr.Message())
	}
}

func TestLambdaVersions_SignedPublication(t *testing.T) {
	h := startVersionsHarness(t)
	created := h.create(t, "versions-fn")
	latest, err := h.cli.GetFunctionConfiguration(&lambda.GetFunctionConfigurationInput{FunctionName: aws.String("versions-fn")})
	require.NoError(t, err)
	arn := aws.StringValue(created.FunctionArn)

	v1 := h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("versions-fn"), Description: aws.String("first")})
	assert.Equal(t, "1", aws.StringValue(v1.Version))
	assert.Equal(t, arn+":1", aws.StringValue(v1.FunctionArn))
	assert.Equal(t, "first", aws.StringValue(v1.Description))
	assert.Equal(t, aws.StringValue(latest.LastModified), aws.StringValue(v1.LastModified))
	assert.Equal(t, aws.StringValue(latest.CodeSha256), aws.StringValue(v1.CodeSha256))
	assert.Equal(t, "versions", aws.StringValue(v1.Environment.Variables["MODE"]))
	assert.Equal(t, lambda.StateActive, aws.StringValue(v1.State))
	assert.Equal(t, lambda.LastUpdateStatusSuccessful, aws.StringValue(v1.LastUpdateStatus))
	require.NotEmpty(t, aws.StringValue(v1.RevisionId))

	again := h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("versions-fn")})
	assert.Equal(t, v1.String(), again.String(), "an unchanged publication returns version 1 as published")

	updated, err := h.cli.UpdateFunctionConfiguration(&lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String("versions-fn"), MemorySize: aws.Int64(256), Description: aws.String("second"),
	})
	require.NoError(t, err)
	v2 := h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("versions-fn")})
	assert.Equal(t, "2", aws.StringValue(v2.Version))
	assert.Equal(t, int64(256), aws.Int64Value(v2.MemorySize))
	assert.Equal(t, "second", aws.StringValue(v2.Description), "a version without a description takes the function's")
	assert.Equal(t, aws.StringValue(updated.LastModified), aws.StringValue(v2.LastModified))
	assert.Equal(t, aws.StringValue(v1.CodeSha256), aws.StringValue(v2.CodeSha256))
	assert.NotEqual(t, aws.StringValue(v1.RevisionId), aws.StringValue(v2.RevisionId))

	listed, err := h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("versions-fn")})
	require.NoError(t, err)
	require.Len(t, listed.Versions, 3)
	for _, v := range listed.Versions {
		assert.Nil(t, v.State, "a list entry carries no state")
		assert.Nil(t, v.StateReasonCode)
		assert.Nil(t, v.LastUpdateStatus, "a list entry carries no update status")
		assert.Nil(t, v.LastUpdateStatusReasonCode)
	}
	assert.Equal(t, listEntry(v1), listed.Versions[1].String(), "version 1 is unchanged by the later update")
	assert.Equal(t, listEntry(v2), listed.Versions[2].String())

	wrong := sha256.Sum256([]byte("other code"))
	wrongSHA := base64.StdEncoding.EncodeToString(wrong[:])
	_, err = h.cli.PublishVersion(&lambda.PublishVersionInput{FunctionName: aws.String("versions-fn"), CodeSha256: aws.String(wrongSHA)})
	requireLambdaError(t, err, lambda.ErrCodeInvalidParameterValueException, "CodeSHA256 ("+wrongSHA+
		") is different from current CodeSHA256 in $LATEST ("+aws.StringValue(v1.CodeSha256)+"). Please try again with the CodeSHA256 in $LATEST.")
	_, err = h.cli.PublishVersion(&lambda.PublishVersionInput{FunctionName: aws.String("versions-fn"), RevisionId: aws.String("999")})
	requireLambdaError(t, err, lambda.ErrCodePreconditionFailedException,
		"The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id")
	_, err = h.cli.PublishVersion(&lambda.PublishVersionInput{FunctionName: aws.String("versions-absent")})
	requireLambdaError(t, err, lambda.ErrCodeResourceNotFoundException, "Function not found: "+strings.TrimSuffix(arn, "versions-fn")+"versions-absent")
	long := strings.Repeat("d", 257)
	_, err = h.cli.PublishVersion(&lambda.PublishVersionInput{FunctionName: aws.String("versions-fn"), Description: aws.String(long)})
	requireLambdaError(t, err, "ValidationException", "1 validation error detected: Value '"+long+
		"' at 'description' failed to satisfy constraint: Member must have length less than or equal to 256")

	before, err := h.cli.GetFunctionConfiguration(&lambda.GetFunctionConfigurationInput{FunctionName: aws.String("versions-fn")})
	require.NoError(t, err)
	for _, body := range []string{`{}{}`, `{"Description":"x"} x`} {
		req, _ := h.cli.PublishVersionRequest(&lambda.PublishVersionInput{FunctionName: aws.String("versions-fn")})
		req.Handlers.Build.PushBack(func(r *request.Request) { r.SetStringBody(body) })
		requireLambdaError(t, req.Send(), lambda.ErrCodeInvalidParameterValueException, "")
	}
	unchanged, err := h.cli.GetFunctionConfiguration(&lambda.GetFunctionConfigurationInput{FunctionName: aws.String("versions-fn")})
	require.NoError(t, err)
	assert.Equal(t, aws.StringValue(before.RevisionId), aws.StringValue(unchanged.RevisionId), "a refused body changes no revision")

	after, err := h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("versions-fn")})
	require.NoError(t, err)
	require.Len(t, after.Versions, 3, "no refused request published")
}

// listEntry renders cfg as a ListVersionsByFunction entry, which omits the
// state and last-update members.
func listEntry(cfg *lambda.FunctionConfiguration) string {
	c := *cfg
	c.State, c.StateReason, c.StateReasonCode = nil, nil, nil
	c.LastUpdateStatus, c.LastUpdateStatusReason, c.LastUpdateStatusReasonCode = nil, nil, nil
	return c.String()
}

func TestLambdaVersions_SignedListing(t *testing.T) {
	h := startVersionsHarness(t)
	created := h.create(t, "list-fn")
	advance := func(memory int64) {
		_, err := h.cli.UpdateFunctionConfiguration(&lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String("list-fn"), MemorySize: aws.Int64(memory)})
		require.NoError(t, err)
		h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("list-fn")})
	}
	h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("list-fn")})
	advance(256)

	all, err := h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("list-fn")})
	require.NoError(t, err)
	require.Len(t, all.Versions, 3)
	assert.Equal(t, aws.StringValue(created.FunctionArn)+":$LATEST", aws.StringValue(all.Versions[0].FunctionArn))
	assert.Nil(t, all.NextMarker)
	assert.Equal(t, []string{"$LATEST", "1", "2"}, h.walk(t, h.cli, "list-fn", 50, nil))

	first, err := h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("list-fn"), MaxItems: aws.Int64(1)})
	require.NoError(t, err)
	require.Len(t, first.Versions, 1)
	assert.Equal(t, "$LATEST", aws.StringValue(first.Versions[0].Version))
	require.NotNil(t, first.NextMarker)
	marker := first.NextMarker

	// A version published during the walk stays outside it; the captured head
	// is read back from its archive.
	walked := h.walk(t, h.cli, "list-fn", 1, func(page int) {
		if page == 0 {
			advance(512)
		}
	})
	assert.Equal(t, []string{"$LATEST", "1", "2"}, walked)

	_, err = h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("list-fn"), Marker: aws.String("not-a-marker")})
	requireLambdaError(t, err, lambda.ErrCodeInvalidParameterValueException, "Unable to list function versions for: "+
		aws.StringValue(created.FunctionArn)+". Invalid marker value: not-a-marker.")

	h.create(t, "other-fn")
	h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("other-fn")})
	_, err = h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("other-fn"), Marker: marker})
	requireLambdaError(t, err, lambda.ErrCodeInvalidParameterValueException, "")

	get, err := h.cli.GetFunctionConfiguration(&lambda.GetFunctionConfigurationInput{FunctionName: aws.String("list-fn")})
	require.NoError(t, err)
	oldID := functionID(t, h, "list-fn")
	_, err = h.cli.DeleteFunction(&lambda.DeleteFunctionInput{FunctionName: aws.String("list-fn")})
	require.NoError(t, err)
	hkv, err := h.js.KeyValue(t.Context(), lambdafunction.KVHistoryBucket(h.account))
	require.NoError(t, err)
	entry, err := hkv.Get(t.Context(), lambdafunction.KVVersionKey(testRegion, oldID, 3))
	require.NoError(t, err, "deletion archives the newest version")
	var kept lambdafunction.Version
	require.NoError(t, json.Unmarshal(entry.Value(), &kept))
	assert.Equal(t, oldID, kept.FunctionID)
	assert.NotEmpty(t, kept.Code.RevisionID, "cleanup can find the deleted function's artifact")
	assert.Equal(t, aws.StringValue(get.CodeSha256), base64.StdEncoding.EncodeToString(mustHex(t, kept.Code.SHA256)))

	h.create(t, "list-fn")
	recreated := h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("list-fn")})
	assert.Equal(t, "4", aws.StringValue(recreated.Version), "a recreated name never reuses a version number")
	_, err = h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("list-fn"), Marker: marker})
	requireLambdaError(t, err, lambda.ErrCodeInvalidParameterValueException, "")
	assert.Equal(t, []string{"$LATEST", "4"}, h.walk(t, h.cli, "list-fn", 1, nil))
}

func TestLambdaVersions_SignedListRefusesAMissingOrInvalidArchive(t *testing.T) {
	h := startVersionsHarness(t)
	for _, name := range []string{"missing-fn", "invalid-fn"} {
		h.create(t, name)
		h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
		_, err := h.cli.UpdateFunctionConfiguration(&lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(name), MemorySize: aws.Int64(256)})
		require.NoError(t, err)
		h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	}
	hkv, err := h.js.KeyValue(t.Context(), lambdafunction.KVHistoryBucket(h.account))
	require.NoError(t, err)
	require.NoError(t, hkv.Purge(t.Context(), lambdafunction.KVVersionKey(testRegion, functionID(t, h, "missing-fn"), 1)))
	_, err = hkv.Put(t.Context(), lambdafunction.KVVersionKey(testRegion, functionID(t, h, "invalid-fn"), 1), []byte(`{"formatVersion":1}`))
	require.NoError(t, err)

	for _, name := range []string{"missing-fn", "invalid-fn"} {
		_, err = h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name)})
		requireLambdaError(t, err, lambda.ErrCodeServiceException, "")
		latest, err := h.cli.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name + ":$LATEST")})
		require.NoError(t, err, "the explicit $LATEST list does not read the archive")
		require.Len(t, latest.Versions, 1)
	}
}

func TestLambdaVersions_QualifiedPolicyCannotListNumberedVersions(t *testing.T) {
	h := startVersionsHarness(t)
	created := h.create(t, "scoped-fn")
	h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("scoped-fn")})
	arn := aws.StringValue(created.FunctionArn)

	iamCli := h.gw.IAMClient(t)
	_, err := iamCli.CreateUser(&iam.CreateUserInput{UserName: aws.String("latest-reader")})
	require.NoError(t, err)
	_, err = iamCli.PutUserPolicy(&iam.PutUserPolicyInput{
		UserName: aws.String("latest-reader"), PolicyName: aws.String("latest-only"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"lambda:ListVersionsByFunction","Resource":"` + arn + `:$LATEST"}]}`),
	})
	require.NoError(t, err)
	key, err := iamCli.CreateAccessKey(&iam.CreateAccessKeyInput{UserName: aws.String("latest-reader")})
	require.NoError(t, err)
	sess, err := session.NewSession(&aws.Config{
		Region: aws.String(testRegion), Endpoint: aws.String(h.gw.Server.URL), DisableSSL: aws.Bool(true), MaxRetries: aws.Int(0),
		Credentials: credentials.NewStaticCredentials(aws.StringValue(key.AccessKey.AccessKeyId), aws.StringValue(key.AccessKey.SecretAccessKey), ""),
	})
	require.NoError(t, err)
	reader := lambda.New(sess)

	var latest *lambda.ListVersionsByFunctionOutput
	require.Eventually(t, func() bool {
		latest, err = reader.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("scoped-fn:$LATEST")})
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	require.Len(t, latest.Versions, 1, "the qualified list keeps its $LATEST-only result")
	assert.Equal(t, "$LATEST", aws.StringValue(latest.Versions[0].Version))
	_, err = reader.ListVersionsByFunction(&lambda.ListVersionsByFunctionInput{FunctionName: aws.String("scoped-fn")})
	requireLambdaError(t, err, "AccessDenied", "")
	_, err = reader.PublishVersion(&lambda.PublishVersionInput{FunctionName: aws.String("scoped-fn")})
	requireLambdaError(t, err, "AccessDenied", "")
}

func functionID(t *testing.T, h *versionsHarness, name string) string {
	t.Helper()
	kv, err := h.js.KeyValue(t.Context(), lambdafunction.KVAccountBucket(h.account))
	require.NoError(t, err)
	entry, err := kv.Get(t.Context(), lambdafunction.KVFunctionKey(testRegion, name))
	require.NoError(t, err)
	var stored lambdafunction.Record
	require.NoError(t, json.Unmarshal(entry.Value(), &stored))
	return stored.FunctionID
}
