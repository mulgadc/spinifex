package awsapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func names(t *testing.T, v any) []string {
	t.Helper()
	list, ok := v.([]any)
	require.True(t, ok, "%v", v)
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = x.(string)
	}
	return out
}

func TestGetParametersSortsAndListsInvalid(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/b", "Type": "String", "Value": "B"})
	a.put(t, map[string]any{"Name": "/a", "Type": "SecureString", "Value": "A"})
	a.put(t, map[string]any{"Name": "/a", "Value": "A2", "Overwrite": true})

	r := a.call(t, awsapi.OpGetParameters, map[string]any{"Names": []string{"/zzz", "/b", "/a:1", "/a:9", "/missing"}, "WithDecryption": true})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, []string{"/a:9", "/missing", "/zzz"}, names(t, r.body["InvalidParameters"]))
	ps := r.body["Parameters"].([]any)
	require.Len(t, ps, 2)
	first, second := ps[0].(map[string]any), ps[1].(map[string]any)
	assert.Equal(t, "/a", first["Name"])
	assert.Equal(t, "A", first["Value"], "decrypted version 1")
	assert.Equal(t, ":1", first["Selector"])
	assert.Equal(t, "/b", second["Name"])
	var asked []string
	for _, q := range a.asked {
		if strings.HasPrefix(q, awsapi.OpGetParameters+" ") {
			asked = append(asked, q)
		}
	}
	assert.Len(t, asked, 5, "every named parameter is authorized, found or not")

	r = a.call(t, awsapi.OpGetParameters, map[string]any{"Names": []string{"/b"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, []string{}, names(t, r.body["InvalidParameters"]), "an empty list is still sent")
}

func TestGetParametersDeniesTheWholeRequest(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/a", "Type": "String", "Value": "A"})
	a.denied[awsapi.OpGetParameters] = true
	r := a.call(t, awsapi.OpGetParameters, map[string]any{"Names": []string{"/a"}})
	assert.Equal(t, "AccessDeniedException", r.errorType)
}

func TestNamesListConstraints(t *testing.T) {
	a := newApp(t)
	r := a.call(t, awsapi.OpGetParameters, map[string]any{})
	assert.Equal(t, "1 validation error detected: Value null at 'names' failed to satisfy constraint: Member must not be null", r.message)

	eleven := make([]string, 11)
	for i := range eleven {
		eleven[i] = "/p" + strings.Repeat("x", i)
	}
	r = a.call(t, awsapi.OpDeleteParameters, map[string]any{"Names": eleven})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Contains(t, r.message, "at 'names' failed to satisfy constraint: Member must have length less than or equal to 10")
	assert.Empty(t, a.asked)
}

func TestDeleteParameter(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/app/x", "Type": "String", "Value": "v"})

	r := a.call(t, awsapi.OpDeleteParameter, map[string]any{"Name": " /app/x "})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, map[string]any{}, r.body)
	assert.Contains(t, a.asked, "DeleteParameter arn:aws:ssm:ap-southeast-2:111122223333:parameter/app/x")

	r = a.call(t, awsapi.OpDeleteParameter, map[string]any{"Name": "/app/x"})
	assert.Equal(t, "ParameterNotFound", r.errorType)
	assert.Contains(t, r.body, "message")
	assert.Empty(t, r.body["message"])

	a.put(t, map[string]any{"Name": "/app/y", "Type": "String", "Value": "v"})
	r = a.call(t, awsapi.OpDeleteParameter, map[string]any{"Name": "arn:aws:ssm:ap-southeast-2:111122223333:parameter/app/y"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, awsapi.ARNNotSupportedMessage, r.message)
	r = a.get(t, map[string]any{"Name": "/app/y"})
	assert.Equal(t, http.StatusOK, r.status, "the refused delete removed nothing")

	r = a.put(t, map[string]any{"Name": "/app/x", "Type": "String", "Value": "again"})
	assert.Equal(t, float64(1), r.body["Version"], "a deleted name starts again at version 1")
}

// Replays the delete-parameters call made against real AWS on 2026-12-18.
func TestDeleteParametersSortsBothLists(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/test/sel", "Type": "String", "Value": "v"})
	a.put(t, map[string]any{"Name": "/test/a", "Type": "String", "Value": "v"})

	r := a.call(t, awsapi.OpDeleteParameters, map[string]any{"Names": []string{"/test/sel", "/test/order", "/test/notype", "/test/a"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, []string{"/test/a", "/test/sel"}, names(t, r.body["DeletedParameters"]))
	assert.Equal(t, []string{"/test/notype", "/test/order"}, names(t, r.body["InvalidParameters"]))

	r = a.get(t, map[string]any{"Name": "/test/sel"})
	assert.Equal(t, "ParameterNotFound", r.errorType)
}

// Replays the name refusals captured from real AWS on 2026-12-19.
func TestNameRefusalsMatchAWS(t *testing.T) {
	a := newApp(t)
	r := a.put(t, map[string]any{"Name": "/test/bad#", "Type": "String", "Value": "v"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.InvalidNameMessage, r.message)

	r = a.get(t, map[string]any{"Name": "/test/a b"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.InvalidNameMessage, r.message)

	r = a.put(t, map[string]any{"Name": "arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/viaarn", "Type": "String", "Value": "v"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.NotFullyQualifiedMessage, r.message)

	a.put(t, map[string]any{"Name": "test-x", "Type": "String", "Value": "v"})
	r = a.call(t, awsapi.OpDeleteParameters, map[string]any{"Names": []string{"arn:aws:ssm:ap-southeast-2:111122223333:parameter/test-x"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Empty(t, names(t, r.body["DeletedParameters"]))
	assert.Equal(t, []string{"arn:aws:ssm:ap-southeast-2:111122223333:parameter/test-x"}, names(t, r.body["InvalidParameters"]))
}

// Replays the root-name reads captured from real AWS on 2026-12-19.
func TestRootNameReadsEchoTheRequestedForm(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "test-x", "Type": "String", "Value": "v"})

	r := a.get(t, map[string]any{"Name": "test-x"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, "test-x", r.body["Parameter"].(map[string]any)["Name"])

	r = a.get(t, map[string]any{"Name": "/test-x"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	p := r.body["Parameter"].(map[string]any)
	assert.Equal(t, "/test-x", p["Name"])
	assert.Equal(t, "arn:aws:ssm:ap-southeast-2:111122223333:parameter/test-x", p["ARN"])

	for _, v := range []string{"test-x", "/test-x"} {
		r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"ParameterFilters": []map[string]any{{"Key": "Name", "Values": []string{v}}}})
		require.Equal(t, http.StatusOK, r.status, r.message)
		ps := r.body["Parameters"].([]any)
		require.Len(t, ps, 1, v)
		assert.Equal(t, "test-x", ps[0].(map[string]any)["Name"], "describe keeps the created form")
	}

	r = a.get(t, map[string]any{"Name": "/test/bad#"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, ssm.InvalidNameMessage, r.message)

	r = a.call(t, awsapi.OpGetParameters, map[string]any{"Names": []string{"/test-x"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, "/test-x", r.body["Parameters"].([]any)[0].(map[string]any)["Name"])

	r = a.call(t, awsapi.OpGetParameters, map[string]any{"Names": []string{"test-x", "/test/bad#"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, "test-x", r.body["Parameters"].([]any)[0].(map[string]any)["Name"])
	assert.Equal(t, []string{"/test/bad#"}, names(t, r.body["InvalidParameters"]))
}

func TestRepeatedNamesAreAnsweredOnce(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/x", "Type": "String", "Value": "v"})
	names := map[string]any{"Names": []string{"/x", "/none", "/x", "/none"}}

	r := a.call(t, awsapi.OpGetParameters, names)
	assert.Len(t, r.body["Parameters"], 1)
	assert.Equal(t, []any{"/none"}, r.body["InvalidParameters"])

	r = a.call(t, awsapi.OpDeleteParameters, names)
	assert.Equal(t, []any{"/x"}, r.body["DeletedParameters"])
	assert.Equal(t, []any{"/none"}, r.body["InvalidParameters"])
}
