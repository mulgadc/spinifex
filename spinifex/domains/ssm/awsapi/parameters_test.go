package awsapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/audit"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccount = "111122223333"
	testRegion  = "ap-southeast-2"
	testCaller  = "arn:aws:iam::111122223333:user/leo"
)

// app serves the SSM registration over the real parameter store, rendering
// errors as the gateway does. The actions the caller is denied are set per
// test; ingress authentication itself is not under test here.
type app struct {
	url    string
	denied map[string]bool
	store  awsapi.Parameters
	reg    dispatch.Registration
	asked  []string

	// inspect, when set, sees each request's context once it is answered.
	inspect func(context.Context)
}

func newApp(t *testing.T) *app {
	t.Helper()
	clustersize.DeclareForTest(t, 1)
	_, _, js := testutil.StartTestJetStream(t)
	store, err := ssm.Open(context.Background(), js, bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	a := &app{denied: map[string]bool{}}
	a.store = store
	a.wrap(func(p awsapi.Parameters) awsapi.Parameters { return p })
	srv := httptest.NewServer(audit.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := a.reg.Dispatch(w, dispatch.Invocation{
			Request: r, AccountID: testAccount, Region: testRegion, Service: awsapi.ServiceName,
			Authorize: a.authorize,
			Actor: func() (dispatch.Actor, error) {
				return dispatch.Actor{AccountID: testAccount, CallerARN: testCaller}, nil
			},
		})
		if err != nil {
			writeError(w, a.reg, err)
		}
		if a.inspect != nil {
			a.inspect(r.Context())
		}
	})))
	t.Cleanup(srv.Close)
	a.url = srv.URL
	return a
}

// wrap serves fn's view of the store, for a test that needs a call to fail.
func (a *app) wrap(fn func(awsapi.Parameters) awsapi.Parameters) {
	a.reg = awsapi.NewRegistration(awsapi.Deps{Parameters: fn(a.store)})
}

func (a *app) authorize(_, action string, resources []string, _ iampolicy.ConditionKeys) error {
	for _, r := range resources {
		a.asked = append(a.asked, action+" "+r)
	}
	if a.denied[action] {
		return &dispatch.PolicyDenialError{Action: action}
	}
	return nil
}

// writeError renders err as the gateway's JSON 1.1 error, sending the SSM
// model's codes unsuffixed.
func writeError(w http.ResponseWriter, reg dispatch.Registration, err error) {
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	if !ok {
		code = reg.InternalErrorCode
	}
	meta := awserrors.LookupErrorMessage(awsapi.ServiceName, code)
	if msg == "" {
		msg = meta.Message
	}
	envelope.WriteJSON(w, envelope.ProtocolJSON11, envelope.JSONError{
		Code: code, Verbatim: slices.Contains(reg.ModelErrorCodes, code), Message: msg, Status: meta.HTTPCode,
	})
}

type reply struct {
	status    int
	errorType string
	message   string
	body      map[string]any
}

func (a *app) call(t *testing.T, op string, req any) reply {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	r, err := http.NewRequest(http.MethodPost, a.url, bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("X-Amz-Target", awsapi.TargetPrefix+op)
	r.Header.Set("Content-Type", envelope.JSONContentType)
	resp, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	out := reply{status: resp.StatusCode, body: map[string]any{}}
	require.NoError(t, json.Unmarshal(raw, &out.body), "%s", raw)
	if typ, ok := out.body["__type"].(string); ok {
		out.errorType = typ
		out.message, _ = out.body["message"].(string)
	}
	return out
}

func (a *app) put(t *testing.T, req map[string]any) reply {
	t.Helper()
	return a.call(t, awsapi.OpPutParameter, req)
}

func (a *app) get(t *testing.T, req map[string]any) reply {
	t.Helper()
	return a.call(t, awsapi.OpGetParameter, req)
}

func TestPutThenGet(t *testing.T) {
	a := newApp(t)
	r := a.put(t, map[string]any{"Name": "/app/db/host", "Type": "String", "Value": "db.internal"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, map[string]any{"Tier": "Standard", "Version": float64(1)}, r.body)
	assert.Equal(t, []string{"PutParameter arn:aws:ssm:ap-southeast-2:111122223333:parameter/app/db/host"}, a.asked)

	r = a.get(t, map[string]any{"Name": "/app/db/host"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	p := r.body["Parameter"].(map[string]any)
	assert.Equal(t, "arn:aws:ssm:ap-southeast-2:111122223333:parameter/app/db/host", p["ARN"])
	assert.Equal(t, "/app/db/host", p["Name"])
	assert.Equal(t, "String", p["Type"])
	assert.Equal(t, "text", p["DataType"])
	assert.Equal(t, "db.internal", p["Value"])
	assert.Equal(t, float64(1), p["Version"])
	assert.IsType(t, float64(0), p["LastModifiedDate"])
	assert.NotContains(t, p, "Selector")
}

func TestGetBySelectorAndARN(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/app/x", "Type": "String", "Value": "v1"})
	a.put(t, map[string]any{"Name": "/app/x", "Value": "v2", "Overwrite": true})

	r := a.get(t, map[string]any{"Name": "/app/x:1"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	p := r.body["Parameter"].(map[string]any)
	assert.Equal(t, "v1", p["Value"])
	assert.Equal(t, ":1", p["Selector"])

	r = a.get(t, map[string]any{"Name": "arn:aws:ssm:ap-southeast-2:111122223333:parameter/app/x"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	p = r.body["Parameter"].(map[string]any)
	assert.Equal(t, "v2", p["Value"])
	assert.Equal(t, "/app/x", p["Name"], "a read by ARN returns the name")
	assert.NotContains(t, p, "Selector")

	r = a.get(t, map[string]any{"Name": "arn:aws:ssm:ap-southeast-2:444455556666:parameter/app/x"})
	assert.Equal(t, "AccessDeniedException", r.errorType, "no parameter is shared between accounts")
}

func TestSecureStringNeedsWithDecryption(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/app/pw", "Type": "SecureString", "Value": "hunter2"})

	r := a.get(t, map[string]any{"Name": "/app/pw"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.NotEqual(t, "hunter2", r.body["Parameter"].(map[string]any)["Value"])

	r = a.get(t, map[string]any{"Name": "/app/pw", "WithDecryption": true})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, "hunter2", r.body["Parameter"].(map[string]any)["Value"])
}

func TestModelErrorsKeepTheirNames(t *testing.T) {
	a := newApp(t)
	r := a.get(t, map[string]any{"Name": "/missing"})
	assert.Equal(t, http.StatusBadRequest, r.status)
	assert.Equal(t, "ParameterNotFound", r.errorType)
	assert.Contains(t, r.body, "message")
	assert.Empty(t, r.body["message"], "AWS sends ParameterNotFound with an empty message")

	a.put(t, map[string]any{"Name": "/dup", "Type": "String", "Value": "v"})
	r = a.put(t, map[string]any{"Name": "/dup", "Type": "String", "Value": "v"})
	assert.Equal(t, "ParameterAlreadyExists", r.errorType)

	r = a.get(t, map[string]any{"Name": "/dup:9"})
	assert.Equal(t, "ParameterVersionNotFound", r.errorType)
}

// The refusals real AWS returned on 2026-12-18; see the ssm package for the
// commands.
func TestPutRefusalsCarryTheAWSMessage(t *testing.T) {
	a := newApp(t)

	r := a.put(t, map[string]any{"Name": "/test/tags", "Type": "String", "Value": "v", "Overwrite": true, "Tags": []map[string]string{{"Key": "k", "Value": "v"}}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.TagsWithOverwriteMessage, r.message)

	r = a.put(t, map[string]any{"Name": "/test/plain", "Type": "String", "Value": "s", "KeyId": "alias/aws/ssm"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.KeyIDWithoutSecureStringMessage, r.message)

	r = a.put(t, map[string]any{"Name": "/test/secure2", "Type": "SecureString", "Value": "s", "KeyId": "alias/does-not-exist"})
	assert.Equal(t, "InvalidKeyId", r.errorType)
	assert.True(t, strings.HasPrefix(r.message, "Alias arn:aws:kms:ap-southeast-2:111122223333:alias/does-not-exist is not found. (Service: AWSKMS; Status Code: 400; Error Code: NotFoundException; Request ID: "), r.message)

	r = a.put(t, map[string]any{"Name": "/test/badtag", "Type": "String", "Value": "v", "Tags": []map[string]string{{"Key": "a#", "Value": "v"}, {"Key": "b#", "Value": "v"}}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, `2 validation errors detected: Value 'a#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$; Value 'b#' at 'tags.2.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$`, r.message)

	tags := make([]map[string]string, 51)
	for i := range tags {
		tags[i] = map[string]string{"Key": "k" + strings.Repeat("x", i), "Value": "v"}
	}
	r = a.put(t, map[string]any{"Name": "/test/tags51", "Type": "String", "Value": "v", "Tags": tags})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.TooManyTagsOnPutMessage, r.message)

	r = a.get(t, map[string]any{"Name": "/test/tags51"})
	assert.Equal(t, "ParameterNotFound", r.errorType, "no refusal created a parameter")
}

func TestPutChecksShapeBeforeAnythingElse(t *testing.T) {
	a := newApp(t)
	r := a.put(t, map[string]any{"Type": "Bogus"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, "3 validation errors detected: Value null at 'name' failed to satisfy constraint: Member must not be null; Value 'Bogus' at 'type' failed to satisfy constraint: Member must satisfy enum value set: [SecureString, StringList, String]; Value null at 'value' failed to satisfy constraint: Member must not be null", r.message)
	assert.Empty(t, a.asked, "a malformed request is not authorized")
}

// The message real AWS returned on 2026-12-18; see putParameterInput.check.
func TestPutReportsFailuresInAWSOrder(t *testing.T) {
	a := newApp(t)
	long := strings.Repeat("0", 1025)
	r := a.put(t, map[string]any{"Name": "/test/order", "Value": "v", "Type": "Bogus", "Tier": "Bogus", "Description": long})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, "3 validation errors detected: Value 'Bogus' at 'tier' failed to satisfy constraint: Member must satisfy enum value set: [Advanced, Intelligent-Tiering, Standard]; Value '"+long+"' at 'description' failed to satisfy constraint: Member must have length less than or equal to 1024; Value 'Bogus' at 'type' failed to satisfy constraint: Member must satisfy enum value set: [SecureString, StringList, String]", r.message)

	r = a.put(t, map[string]any{"Name": "/test/notype", "Value": "v"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.TypeRequiredMessage, r.message)

	r = a.put(t, map[string]any{"Name": "/test/t", "Type": "String", "Value": "v", "Tags": []map[string]any{{"Key": "k#"}}})
	assert.Equal(t, "2 validation errors detected: Value null at 'tags.1.member.value' failed to satisfy constraint: Member must not be null; Value 'k#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*)$", r.message)
}

func TestDeniedCallerGetsAccessDenied(t *testing.T) {
	a := newApp(t)
	a.denied[awsapi.OpPutParameter] = true
	r := a.put(t, map[string]any{"Name": "/app/x", "Type": "String", "Value": "v"})
	assert.Equal(t, "AccessDeniedException", r.errorType)

	a.denied = map[string]bool{}
	r = a.get(t, map[string]any{"Name": "/app/x"})
	assert.Equal(t, "ParameterNotFound", r.errorType, "the denied put wrote nothing")
}

func TestUnknownOperation(t *testing.T) {
	a := newApp(t)
	r := a.call(t, "NoSuchAction", map[string]any{})
	assert.Equal(t, "UnknownOperationException", r.errorType)
}

func TestNilStoreIsAnInternalError(t *testing.T) {
	reg := awsapi.NewRegistration(awsapi.Deps{})
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	r.Header.Set("X-Amz-Target", awsapi.TargetPrefix+awsapi.OpGetParameter)
	err := reg.Dispatch(httptest.NewRecorder(), dispatch.Invocation{Request: r, AccountID: testAccount, Region: testRegion})
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorSSMInternalServerError, code, "%v", errors.Unwrap(err))
}

// Inputs this version does not support, or that AWS refuses, fail with a code
// and store nothing.
func TestPutRefusalsStoreNothing(t *testing.T) {
	a := newApp(t)
	expiration := `[{"Type":"Expiration","Version":"1.0","Attributes":{"Timestamp":"2020-01-01T00:00:00Z"}}]`
	for name, tc := range map[string]struct {
		edit map[string]any
		code string
	}{
		"policies":              {map[string]any{"Policies": expiration}, "InvalidPolicyTypeException"},
		"advanced tier":         {map[string]any{"Tier": "Advanced"}, "ValidationException"},
		"large and intelligent": {map[string]any{"Tier": "Intelligent-Tiering", "Value": strings.Repeat("x", 4097)}, "ValidationException"},
		"image data type":       {map[string]any{"DataType": "aws:ec2:image"}, "ValidationException"},
		"unknown data type":     {map[string]any{"DataType": "bogus"}, "ValidationException"},
		"value too long":        {map[string]any{"Value": strings.Repeat("x", 4097)}, "ValidationException"},
		"empty value":           {map[string]any{"Value": ""}, "ValidationException"},
		"trailing slash":        {map[string]any{"Name": "/p/"}, "ValidationException"},
		"empty level":           {map[string]any{"Name": "/p//q"}, "ValidationException"},
		"system tag":            {map[string]any{"Tags": []any{map[string]any{"Key": "aws:x", "Value": "v"}}}, "ValidationException"},
	} {
		req := map[string]any{"Name": "/p", "Type": "String", "Value": "v"}
		maps.Copy(req, tc.edit)
		r := a.call(t, "PutParameter", req)
		assert.Equal(t, tc.code, r.errorType, name)
		assert.Empty(t, a.call(t, "DescribeParameters", map[string]any{}).body["Parameters"], name)
		a.call(t, "DeleteParameter", map[string]any{"Name": req["Name"]})
	}
}
