package awsapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeConnections struct {
	verifyErr error
	account   string
	gets      []string
	pages     []string
}

func (f *fakeConnections) Create(_ context.Context, accountID, name, _ string) (connect.Record, error) {
	f.account = accountID
	return connect.Record{ConnectionID: "conn-1", AccountID: accountID, Name: name, Status: connect.StatusPending}, nil
}

func (f *fakeConnections) Parameters(context.Context, string, string) ([]connect.Parameter, error) {
	return []connect.Parameter{{Name: "ConnectionId", Value: "conn-1"}, {Name: "CaCertificateBody", Value: "QUJD"}}, nil
}

func (f *fakeConnections) Get(_ context.Context, accountID, id string) (connect.Record, error) {
	f.gets = append(f.gets, id)
	switch id {
	case "conn-old":
		return connect.Record{ConnectionID: id, AccountID: accountID, CreatedAt: 1}, nil
	case "conn-new":
		return connect.Record{ConnectionID: id, AccountID: accountID, CreatedAt: 2}, nil
	}
	return connect.Record{}, connect.ErrNotFound
}

func (f *fakeConnections) Page(_ context.Context, accountID, token string, limit int) ([]connect.Record, string, error) {
	f.pages = append(f.pages, fmt.Sprintf("%s/%d", token, limit))
	switch token {
	case "":
		return []connect.Record{{ConnectionID: "conn-new", AccountID: accountID, CreatedAt: 2}}, "0.1", nil
	case "0.1":
		return []connect.Record{{ConnectionID: "conn-old", AccountID: accountID, CreatedAt: 1}}, "", nil
	}
	return nil, "", connect.ErrBadToken
}

func (f *fakeConnections) Delete(context.Context, string, string) (connect.Record, error) {
	return connect.Record{}, connect.ErrNotFound
}

func (f *fakeConnections) Verify(context.Context, string, string, string) (connect.Record, error) {
	return connect.Record{}, f.verifyErr
}

func readyNow(context.Context, string) error { return nil }

// invoke dispatches with a ready cluster unless d names its own readiness.
func invoke(t *testing.T, d awsapi.Deps, action, body string, deny bool) (*httptest.ResponseRecorder, error) {
	t.Helper()
	if d.Ready == nil {
		d.Ready = readyNow
	}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
	w := httptest.NewRecorder()
	err := awsapi.NewRegistration(d).Dispatch(w, dispatch.Invocation{
		Request: r, AccountID: "000000000001", Service: awsapi.ServiceName, Region: "ap-southeast-2",
		Authorize: func(service, act string, resources []string, _ iampolicy.ConditionKeys) error {
			assert.Equal(t, awsapi.ServiceName, service)
			assert.Equal(t, action, act)
			assert.Equal(t, []string{"arn:aws:spinifex-migration:ap-southeast-2:000000000001:connection/*"}, resources)
			if deny {
				return awserrors.Errorf(awserrors.ErrorAccessDeniedException, "denied")
			}
			return nil
		},
	})
	return w, err
}

func TestDispatch_CreateConnection(t *testing.T) {
	f := &fakeConnections{}
	w, err := invoke(t, awsapi.Deps{Connections: f}, "CreateConnection", `{"Name":"aws-account","ClientToken":"t"}`, false)
	require.NoError(t, err)
	var out struct {
		Connection   awsapi.Connection          `json:"Connection"`
		TemplateBody string                     `json:"TemplateBody"`
		Parameters   []awsapi.TemplateParameter `json:"Parameters"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, "conn-1", out.Connection.ConnectionId)
	assert.Equal(t, connect.TemplateFileName, out.Connection.TemplateFileName)
	assert.Equal(t, awsapi.CreateStackURL, out.Connection.CreateStackUrl)
	assert.Contains(t, out.TemplateBody, "AWSTemplateFormatVersion")
	assert.NotEmpty(t, out.Parameters)
	assert.Equal(t, "000000000001", f.account, "the account comes from the caller, never the body")
}

type describeOut struct {
	Connections []awsapi.Connection `json:"Connections"`
	NextToken   string              `json:"NextToken"`
}

func describeConnections(t *testing.T, f *fakeConnections, body string) (describeOut, error) {
	t.Helper()
	var out describeOut
	w, err := invoke(t, awsapi.Deps{Connections: f}, "DescribeConnections", body, false)
	if err != nil {
		return out, err
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out, nil
}

// Named IDs are read by key, newest first, and no page is read.
func TestDispatch_DescribeConnectionsReadsNamedIDs(t *testing.T) {
	f := &fakeConnections{}
	out, err := describeConnections(t, f, `{"ConnectionIds":["conn-old","conn-new"]}`)
	require.NoError(t, err)
	require.Len(t, out.Connections, 2)
	assert.Equal(t, "conn-new", out.Connections[0].ConnectionId)
	assert.Empty(t, out.NextToken)
	assert.Equal(t, []string{"conn-old", "conn-new"}, f.gets)
	assert.Empty(t, f.pages, "named IDs read no page")

	_, err = describeConnections(t, f, `{"ConnectionIds":["conn-none"]}`)
	assert.ErrorContains(t, err, "does not exist")
}

// Without IDs, the handler returns one page and passes the token through.
func TestDispatch_DescribeConnectionsPages(t *testing.T) {
	f := &fakeConnections{}
	out, err := describeConnections(t, f, `{"MaxResults":1}`)
	require.NoError(t, err)
	require.Len(t, out.Connections, 1)
	assert.Equal(t, "conn-new", out.Connections[0].ConnectionId)
	assert.Equal(t, "0.1", out.NextToken)

	out, err = describeConnections(t, f, `{"NextToken":"0.1"}`)
	require.NoError(t, err)
	assert.Equal(t, "conn-old", out.Connections[0].ConnectionId)
	assert.Empty(t, out.NextToken)
	assert.Equal(t, []string{"/1", "0.1/100"}, f.pages)

	_, err = describeConnections(t, f, `{"NextToken":"9.9"}`)
	assert.ErrorContains(t, err, "NextToken is not valid")
	_, err = describeConnections(t, f, `{"MaxResults":101}`)
	assert.ErrorContains(t, err, "MaxResults")
}

func TestDispatch_Errors(t *testing.T) {
	tests := []struct {
		name      string
		deps      awsapi.Deps
		action    string
		body      string
		deny      bool
		wantCode  string
		wantInMsg string
	}{
		{name: "policy denies", deps: awsapi.Deps{Connections: &fakeConnections{}}, action: "CreateConnection", body: `{"Name":"a"}`, deny: true, wantCode: awserrors.ErrorAccessDeniedException},
		{name: "unknown action", deps: awsapi.Deps{Connections: &fakeConnections{}}, action: "Nope", wantCode: awserrors.ErrorInvalidAction},
		{name: "no service", deps: awsapi.Deps{}, action: "CreateConnection", wantCode: awserrors.ErrorServiceUnavailable},
		{name: "missing name", deps: awsapi.Deps{Connections: &fakeConnections{}}, action: "CreateConnection", body: `{}`, wantCode: awserrors.ErrorValidationException, wantInMsg: "Name is required"},
		{name: "bad json", deps: awsapi.Deps{Connections: &fakeConnections{}}, action: "CreateConnection", body: `{`, wantCode: awserrors.ErrorSerializationException},
		{name: "not found", deps: awsapi.Deps{Connections: &fakeConnections{}}, action: "GetConnectionTemplate", body: `{"ConnectionId":"conn-x"}`, wantCode: awserrors.ErrorResourceNotFoundException},
		{
			name: "bad code", action: "VerifyConnection", body: `{"ConnectionId":"conn-1","ConnectionCode":"x"}`,
			deps:     awsapi.Deps{Connections: &fakeConnections{verifyErr: fmt.Errorf("%w: must start with", connect.ErrInvalidCode)}},
			wantCode: awserrors.ErrorValidationException, wantInMsg: "must start with",
		},
		{
			name: "AWS refusal", action: "VerifyConnection", body: `{"ConnectionId":"conn-1","ConnectionCode":"x"}`,
			deps:     awsapi.Deps{Connections: &fakeConnections{verifyErr: &connect.AWSError{Step: "IAM Roles Anywhere CreateSession", StatusCode: 403, Code: "AccessDeniedException", Message: "Unable to assume role"}}},
			wantCode: awserrors.ErrorValidationException, wantInMsg: "HTTP 403 AccessDeniedException: Unable to assume role",
		},
		{
			name: "AWS unreachable", action: "VerifyConnection", body: `{"ConnectionId":"conn-1","ConnectionCode":"x"}`,
			deps:     awsapi.Deps{Connections: &fakeConnections{verifyErr: fmt.Errorf("%w: STS: dial tcp: timeout", connect.ErrUnreachable)}},
			wantCode: awserrors.ErrorServiceUnavailable, wantInMsg: "dial tcp",
		},
		{
			name: "account sealed", action: "VerifyConnection", body: `{"ConnectionId":"conn-1","ConnectionCode":"x"}`,
			deps:     awsapi.Deps{Connections: &fakeConnections{verifyErr: accounttermination.ErrSealed}},
			wantCode: awserrors.ErrorValidationException, wantInMsg: "The account is being closed.",
		},
		{
			name: "account seal unknown", action: "VerifyConnection", body: `{"ConnectionId":"conn-1","ConnectionCode":"x"}`,
			deps:     awsapi.Deps{Connections: &fakeConnections{verifyErr: fmt.Errorf("%w: nats: timeout", accounttermination.ErrUnknown)}},
			wantCode: awserrors.ErrorServiceUnavailable, wantInMsg: "could not be confirmed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := invoke(t, tc.deps, tc.action, tc.body, tc.deny)
			code, msg, ok := awserrors.ResolveErrorDetail(err)
			require.True(t, ok, "unresolved error %v", err)
			assert.Equal(t, tc.wantCode, code)
			assert.Contains(t, msg, tc.wantInMsg)
			assert.NotContains(t, msg, "nats", "the refusal names no internal cause")
		})
	}
}

type foundConnections struct{ fakeConnections }

func (*foundConnections) Get(_ context.Context, _, id string) (connect.Record, error) {
	return connect.Record{ConnectionID: id}, nil
}

func TestDispatch_GetConnectionTemplateQuickCreate(t *testing.T) {
	deps := awsapi.Deps{Connections: &foundConnections{}, ConnectTemplateURL: "https://bucket.s3.amazonaws.com/t.yaml"}
	w, err := invoke(t, deps, "GetConnectionTemplate", `{"ConnectionId":"conn-1","Region":"ap-southeast-2"}`, false)
	require.NoError(t, err)
	var out struct {
		TemplateBody   string                     `json:"TemplateBody"`
		StackName      string                     `json:"StackName"`
		QuickCreateUrl string                     `json:"QuickCreateUrl"`
		Parameters     []awsapi.TemplateParameter `json:"Parameters"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Contains(t, out.QuickCreateUrl, "https://ap-southeast-2.console.aws.amazon.com/cloudformation/home?region=ap-southeast-2#/stacks/quickcreate?")
	assert.Contains(t, out.QuickCreateUrl, "stackName=spinifex-migration-conn-1")
	assert.Equal(t, "spinifex-migration-conn-1", out.StackName)
	assert.Contains(t, out.TemplateBody, "Parameters:")
	assert.Len(t, out.Parameters, 2)

	w, err = invoke(t, deps, "GetConnectionTemplate", `{"ConnectionId":"conn-1"}`, false)
	require.NoError(t, err)
	assert.NotContains(t, w.Body.String(), "QuickCreateUrl")

	_, err = invoke(t, deps, "GetConnectionTemplate", `{"ConnectionId":"conn-1","Region":"x; id"}`, false)
	require.Error(t, err)

	noURL := awsapi.Deps{Connections: &foundConnections{}}
	w, err = invoke(t, noURL, "GetConnectionTemplate", `{"ConnectionId":"conn-1","Region":"ap-southeast-2"}`, false)
	require.NoError(t, err)
	assert.NotContains(t, w.Body.String(), "QuickCreateUrl", "no hosted template means no link")
}
