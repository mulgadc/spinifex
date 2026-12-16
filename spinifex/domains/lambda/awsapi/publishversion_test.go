package awsapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwtest"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	versionsPath = "/2015-03-31/functions/hello/versions"
	versionPin   = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

// scriptedVersions passes owner calls through to the real owner. before runs
// ahead of call n, and after may replace its error.
type scriptedVersions struct {
	*function.MetaService

	mu     sync.Mutex
	calls  []function.PublishVersionRequest
	before func(n int)
	after  func(n int, err error) error
}

func (s *scriptedVersions) PublishVersion(ctx context.Context, req *function.PublishVersionRequest, accountID string) (*function.PublishVersionResponse, error) {
	s.mu.Lock()
	n := len(s.calls)
	s.calls = append(s.calls, *req)
	before, after := s.before, s.after
	s.mu.Unlock()
	if before != nil {
		before(n)
	}
	resp, err := s.MetaService.PublishVersion(ctx, req, accountID)
	if after != nil {
		if err = after(n, err); err != nil {
			return nil, err
		}
	}
	return resp, err
}

func (s *scriptedVersions) recorded() []function.PublishVersionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]function.PublishVersionRequest(nil), s.calls...)
}

// withVersions enables the owner's versions and routes them through a script.
func (e *env) withVersions(t *testing.T) *scriptedVersions {
	t.Helper()
	require.NoError(t, e.meta.svc.EnableVersions(versionPin))
	owner := &scriptedVersions{MetaService: e.meta.svc}
	e.deps.Versions = owner
	return owner
}

// served creates hello with a function description and activates it.
func (e *env) served(t *testing.T) {
	t.Helper()
	_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("hello", func(b map[string]any) {
		b["Description"] = "function description"
	}))
	require.NoError(t, err)
	e.activate(t)
}

func (e *env) publish(t *testing.T, body map[string]any) (*lambda.FunctionConfiguration, error) {
	t.Helper()
	rec, err := e.do(http.MethodPost, versionsPath, body)
	if err != nil {
		return nil, err
	}
	require.Equal(t, http.StatusCreated, rec.Code)
	var out lambda.FunctionConfiguration
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return &out, nil
}

func (e *env) listVersions(t *testing.T, query string) *lambda.ListVersionsByFunctionOutput {
	t.Helper()
	rec, err := e.do(http.MethodGet, versionsPath+query, nil)
	require.NoError(t, err)
	var out lambda.ListVersionsByFunctionOutput
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return &out
}

func (e *env) setTimeout(t *testing.T, timeout int) {
	t.Helper()
	_, err := e.do(http.MethodPut, "/2015-03-31/functions/hello/configuration", map[string]any{"Timeout": timeout})
	require.NoError(t, err)
}

func (e *env) setEnvironment(t *testing.T, vars map[string]string) {
	t.Helper()
	_, err := e.do(http.MethodPut, "/2015-03-31/functions/hello/configuration",
		map[string]any{"Environment": map[string]any{"Variables": vars}})
	require.NoError(t, err)
}

// revisionID reads hello's current RevisionId.
func (e *env) revisionID(t *testing.T) string {
	t.Helper()
	rec, err := e.do(http.MethodGet, "/2015-03-31/functions/hello/configuration", nil)
	require.NoError(t, err)
	var cfg lambda.FunctionConfiguration
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfg))
	return *cfg.RevisionId
}

// The first PublishVersion of an Active function with stored code answers
// 201 with version 1, as AWS does.
func TestPublishVersion_FirstPublicationIsVersion1(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.withVersions(t)
	e.served(t)

	listed := e.listVersions(t, "")
	require.Len(t, listed.Versions, 1)
	require.Equal(t, "$LATEST", *listed.Versions[0].Version)

	out, err := e.publish(t, map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, "1", *out.Version)
	assert.Equal(t, helloARN+":1", *out.FunctionArn)
	assert.Equal(t, lambda.StateActive, *out.State)
	assert.Equal(t, lambda.LastUpdateStatusSuccessful, *out.LastUpdateStatus)

	listed = e.listVersions(t, "")
	require.Len(t, listed.Versions, 2)
	for _, v := range listed.Versions {
		assert.Nil(t, v.State, "a list entry carries no state")
		assert.Nil(t, v.LastUpdateStatus, "a list entry carries no update status")
	}
}

// A PublishVersion body with data after the JSON object is refused before
// the owner runs.
func TestPublishVersion_RefusesTrailingData(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.withVersions(t)
	e.served(t)
	for _, body := range []string{`{}{}`, `{} x`, `{"Description":"a"}]`} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, versionsPath, strings.NewReader(body))
		err := e.h.Dispatch(awsapi.NewRegistration(e.deps), awsapi.ServiceName, rec, req)
		testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	}
	assert.Empty(t, owner.recorded())
	_, err := e.publish(t, map[string]any{"Description": "a"})
	require.NoError(t, err, "whitespace after the object is accepted")
}

func TestPublishVersion_UnroutedWithoutAVersionOwner(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	require.NoError(t, e.meta.svc.EnableVersions(versionPin))
	e.served(t)
	_, err := e.do(http.MethodPost, versionsPath, map[string]any{})
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidAction)
	_, err = e.do(http.MethodGet, versionsPath+"?Marker=x", nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	require.Len(t, e.listVersions(t, "").Versions, 1)
}

func TestRegistration_VersionOwnerAddsOnlyPublishVersion(t *testing.T) {
	t.Parallel()
	plain := awsapi.NewRegistration(awsapi.Deps{})
	versioned := awsapi.NewRegistration(awsapi.Deps{Versions: &scriptedVersions{}})
	publish := func() *http.Request { return httptest.NewRequest(http.MethodPost, versionsPath, nil) }
	assert.Empty(t, plain.ResolveAction(publish()))
	assert.Equal(t, "PublishVersion", versioned.ResolveAction(publish()))
	assert.NotContains(t, plain.Inventory.Registered, "PublishVersion")
	assert.ElementsMatch(t, append([]string{"PublishVersion"}, plain.Inventory.Registered...), versioned.Inventory.Registered)
	assert.Equal(t, "ListVersionsByFunction", versioned.ResolveAction(httptest.NewRequest(http.MethodGet, versionsPath, nil)))
}

func TestPublishVersion_CapturedErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.withVersions(t)
	e.served(t)
	current := codeSHA(testZip)

	_, err := e.publish(t, map[string]any{"CodeSha256": codeSHA(updateZip)})
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	assert.Equal(t, "CodeSHA256 ("+codeSHA(updateZip)+") is different from current CodeSHA256 in $LATEST ("+current+
		"). Please try again with the CodeSHA256 in $LATEST.", errMessage(err))

	_, err = e.publish(t, map[string]any{"RevisionId": "999"})
	testutil.RequireAWSCode(t, err, awserrors.ErrorPreconditionFailedException)
	assert.Equal(t, "The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id", errMessage(err))

	long := strings.Repeat("d", 257)
	_, err = e.publish(t, map[string]any{"Description": long})
	testutil.RequireAWSCode(t, err, awserrors.ErrorValidationException)
	assert.Equal(t, "1 validation error detected: Value '"+long+"' at 'description' failed to satisfy constraint: Member must have length less than or equal to 256", errMessage(err))

	_, err = e.do(http.MethodPost, "/2015-03-31/functions/absent/versions", map[string]any{})
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	assert.Equal(t, "Function not found: arn:aws:lambda:"+gwtest.Region+":"+gwtest.AccountID+":function:absent", errMessage(err))

	_, err = e.do(http.MethodPost, "/2015-03-31/functions/hello:1/versions", map[string]any{})
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	_, err = e.do(http.MethodPost, versionsPath, map[string]any{"Publish": true})
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	require.Len(t, e.listVersions(t, "").Versions, 1, "no refused request published")

	out, err := e.publish(t, map[string]any{"CodeSha256": current, "RevisionId": e.revisionID(t), "Description": strings.Repeat("é", 256)})
	require.NoError(t, err)
	assert.Equal(t, "1", *out.Version)
}

func TestPublishVersion_UnchangedAndChangedPublication(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.withVersions(t)
	e.served(t)

	first, err := e.publish(t, map[string]any{"Description": "first"})
	require.NoError(t, err)
	assert.Equal(t, "first", *first.Description)
	again, err := e.publish(t, map[string]any{"Description": "ignored"})
	require.NoError(t, err)
	assert.Equal(t, first, again, "an unchanged publication returns version 1 as it was published")

	e.setEnvironment(t, map[string]string{"MODE": "1"})
	withEnv, err := e.publish(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "2", *withEnv.Version)
	assert.Equal(t, "1", *withEnv.Environment.Variables["MODE"])
	assert.Equal(t, "function description", *withEnv.Description)
	sealed, _ := e.record(t, "hello")
	e.setEnvironment(t, map[string]string{"MODE": "1"})
	resealed, _ := e.record(t, "hello")
	require.NotEqual(t, sealed.EnvCipher, resealed.EnvCipher)
	same, err := e.publish(t, nil)
	require.NoError(t, err)
	assert.Equal(t, withEnv, same, "equal variables under a new ciphertext are unchanged")

	e.setTimeout(t, 9)
	changed, err := e.publish(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "3", *changed.Version)
	assert.Equal(t, int64(9), *changed.Timeout)
	assert.NotEqual(t, *same.RevisionId, *changed.RevisionId)
}

func TestPublishVersion_RetriesOneRevisionConflictForTheSameFunction(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.withVersions(t)
	e.served(t)
	owner.before = func(n int) {
		if n == 0 {
			e.setTimeout(t, 11)
		}
	}

	out, err := e.publish(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "1", *out.Version)
	assert.Equal(t, int64(11), *out.Timeout, "the retry reads the record again")
	calls := owner.recorded()
	require.Len(t, calls, 2)
	assert.Equal(t, calls[0].FunctionID, calls[1].FunctionID)
	assert.NotEqual(t, calls[0].Revision, calls[1].Revision)
}

func TestPublishVersion_DoesNotRetryOtherwise(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		pending bool
		pinned  bool
		before  func(e *env, t *testing.T, n int)
		after   func(e *env, t *testing.T, n int, err error) error
		code    string
		calls   int
	}{
		"pinned revision": {
			pinned: true,
			before: func(e *env, t *testing.T, n int) { e.setTimeout(t, 11) },
			code:   awserrors.ErrorPreconditionFailedException, calls: 1,
		},
		"a state conflict then a revision change": {
			pending: true,
			after: func(e *env, t *testing.T, n int, err error) error {
				e.activate(t)
				return err
			},
			code: awserrors.ErrorResourceConflictException, calls: 1,
		},
		"a lost acknowledgement": {
			after: func(e *env, t *testing.T, n int, err error) error {
				require.NoError(t, err)
				return errors.New("nats: timeout")
			},
			code: awserrors.ErrorServiceException, calls: 1,
		},
		"a second revision conflict": {
			before: func(e *env, t *testing.T, n int) { e.setTimeout(t, 11+n) },
			code:   awserrors.ErrorResourceConflictException, calls: 2,
		},
		"a recreated function": {
			before: func(e *env, t *testing.T, n int) {
				if n == 0 {
					_, err := e.do(http.MethodDelete, "/2015-03-31/functions/hello", nil)
					require.NoError(t, err)
					e.served(t)
				}
			},
			code: awserrors.ErrorResourceConflictException, calls: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			owner := e.withVersions(t)
			_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("hello", nil))
			require.NoError(t, err)
			if !tc.pending {
				e.activate(t)
			}
			original, _ := e.record(t, "hello")
			var body map[string]any
			if tc.pinned {
				body = map[string]any{"RevisionId": e.revisionID(t)}
			}
			if tc.before != nil {
				owner.before = func(n int) { tc.before(e, t, n) }
			}
			if tc.after != nil {
				owner.after = func(n int, err error) error { return tc.after(e, t, n, err) }
			}
			_, err = e.publish(t, body)
			testutil.RequireAWSCode(t, err, tc.code)
			calls := owner.recorded()
			require.Len(t, calls, tc.calls)
			for _, c := range calls {
				assert.Equal(t, original.FunctionID, c.FunctionID, "every attempt is pinned to the function read first")
			}
		})
	}
}

func TestPublishVersion_LostAcknowledgementLeavesTheVersionVisible(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.withVersions(t)
	e.served(t)
	owner.after = func(n int, err error) error {
		if n == 0 {
			return errors.New("nats: timeout")
		}
		return err
	}
	_, err := e.publish(t, nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	listed := e.listVersions(t, "")
	require.Len(t, listed.Versions, 2)
	again, err := e.publish(t, nil)
	require.NoError(t, err)
	again.State, again.StateReason, again.StateReasonCode = nil, nil, nil
	again.LastUpdateStatus, again.LastUpdateStatusReason, again.LastUpdateStatusReasonCode = nil, nil, nil
	assert.Equal(t, *listed.Versions[1], *again, "an unchanged retry returns the accepted version")
}

func TestListVersionsByFunction_NumberedPages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.withVersions(t)
	e.served(t)
	_, err := e.publish(t, map[string]any{"Description": "one"})
	require.NoError(t, err)
	e.setTimeout(t, 9)
	_, err = e.publish(t, nil)
	require.NoError(t, err)

	all := e.listVersions(t, "")
	require.Len(t, all.Versions, 3)
	assert.Equal(t, []string{"$LATEST", "1", "2"}, []string{*all.Versions[0].Version, *all.Versions[1].Version, *all.Versions[2].Version})
	assert.Equal(t, helloARN+":$LATEST", *all.Versions[0].FunctionArn)
	assert.Equal(t, helloARN+":2", *all.Versions[2].FunctionArn)
	assert.Equal(t, "one", *all.Versions[1].Description)
	assert.Equal(t, "function description", *all.Versions[2].Description, "a version without a description takes the function's")
	assert.Nil(t, all.NextMarker)

	first := e.listVersions(t, "?MaxItems=1")
	require.Len(t, first.Versions, 1)
	assert.Equal(t, "$LATEST", *first.Versions[0].Version)
	require.NotNil(t, first.NextMarker)

	_, err = e.do(http.MethodGet, versionsPath+"?Marker=not-a-marker", nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	assert.Equal(t, "Unable to list function versions for: "+helloARN+". Invalid marker value: not-a-marker.", errMessage(err))
	_, err = e.do(http.MethodGet, versionsPath+"?Marker=", nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	for _, bad := range []string{"0", "10001"} {
		_, err = e.do(http.MethodGet, versionsPath+"?MaxItems="+bad, nil)
		testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	}

	qualified, err := e.do(http.MethodGet, "/2015-03-31/functions/hello:$LATEST/versions", nil)
	require.NoError(t, err)
	var latestOnly lambda.ListVersionsByFunctionOutput
	require.NoError(t, json.Unmarshal(qualified.Body.Bytes(), &latestOnly))
	require.Len(t, latestOnly.Versions, 1, "an explicit $LATEST keeps its $LATEST-only result")
	kept := *latestOnly.Versions[0]
	assert.Equal(t, lambda.StateActive, *kept.State, "the qualified response is unchanged")
	kept.State, kept.LastUpdateStatus = nil, nil
	assert.Equal(t, *all.Versions[0], kept)
}

func TestListVersionsByFunction_QualifiedPolicyCannotListNumbered(t *testing.T) {
	t.Parallel()
	e := newEnv(t,
		gwtest.Statement("Allow", "lambda:ListVersionsByFunction", helloARN+":$LATEST"),
		gwtest.Statement("Allow", "lambda:CreateFunction", "*"),
		gwtest.Statement("Allow", "lambda:PublishVersion", helloARN),
		gwtest.Statement("Allow", "iam:PassRole", "*"))
	e.withVersions(t)
	e.served(t)
	_, err := e.publish(t, nil)
	require.NoError(t, err)

	rec, err := e.do(http.MethodGet, "/2015-03-31/functions/hello:$LATEST/versions", nil)
	require.NoError(t, err)
	var out lambda.ListVersionsByFunctionOutput
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out.Versions, 1)
	assert.Equal(t, "$LATEST", *out.Versions[0].Version)
	_, err = e.do(http.MethodGet, versionsPath, nil)
	gwtest.AssertDenied(t, err)
}

func TestPublishVersion_AuthorizesTheUnqualifiedFunction(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, statements ...iamdomain.Statement) error {
		e := newEnv(t, append(statements, gwtest.Statement("Allow", "lambda:CreateFunction", "*"), gwtest.Statement("Allow", "iam:PassRole", "*"))...)
		owner := e.withVersions(t)
		e.served(t)
		_, err := e.do(http.MethodPost, versionsPath, map[string]any{})
		if err != nil {
			assert.Empty(t, owner.recorded(), "a refused request never reaches the owner")
		}
		return err
	}
	require.NoError(t, run(t, gwtest.Statement("Allow", "lambda:PublishVersion", helloARN)))
	gwtest.AssertDenied(t, run(t, gwtest.Statement("Allow", "lambda:PublishVersion", helloARN+":$LATEST")))
	gwtest.AssertDenied(t, run(t, gwtest.Statement("Allow", "lambda:PublishVersion", helloARN),
		gwtest.Statement("Deny", "lambda:PublishVersion", helloARN)))
}
