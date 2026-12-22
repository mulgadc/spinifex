package awsapi_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func paramNames(t *testing.T, r reply) []string {
	t.Helper()
	require.Equal(t, http.StatusOK, r.status, r.message)
	list := r.body["Parameters"].([]any)
	out := make([]string, len(list))
	for i, p := range list {
		out[i] = p.(map[string]any)["Name"].(string)
	}
	return out
}

func seed(t *testing.T, a *app, params map[string]string) {
	t.Helper()
	for name, typ := range params {
		r := a.put(t, map[string]any{"Name": name, "Type": typ, "Value": "v-" + name})
		require.Equal(t, http.StatusOK, r.status, r.message)
	}
}

func TestGetParametersByPath(t *testing.T) {
	a := newApp(t)
	seed(t, a, map[string]string{"/app/a": "String", "/app/b": "SecureString", "/app/sub/c": "String", "/other/d": "String"})

	r := a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/app"})
	assert.Equal(t, []string{"/app/a", "/app/b"}, paramNames(t, r))
	assert.Contains(t, a.asked, "GetParametersByPath arn:aws:ssm:ap-southeast-2:111122223333:parameter/app")

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/app/", "Recursive": true})
	assert.Equal(t, []string{"/app/a", "/app/b", "/app/sub/c"}, paramNames(t, r))

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/app", "Recursive": true,
		"ParameterFilters": []map[string]any{{"Key": "Type", "Values": []string{"String"}}}})
	assert.Equal(t, []string{"/app/a", "/app/sub/c"}, paramNames(t, r))

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/app", "WithDecryption": true,
		"ParameterFilters": []map[string]any{{"Key": "Type", "Option": "BeginsWith", "Values": []string{"Secure"}}}})
	require.Equal(t, []string{"/app/b"}, paramNames(t, r))
	assert.Equal(t, "v-/app/b", r.body["Parameters"].([]any)[0].(map[string]any)["Value"])
}

func TestGetParametersByPathPages(t *testing.T) {
	a := newApp(t)
	seed(t, a, map[string]string{"/p/1": "String", "/p/2": "String", "/p/3": "String"})

	r := a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p", "MaxResults": 2})
	assert.Equal(t, []string{"/p/1", "/p/2"}, paramNames(t, r))
	token, ok := r.body["NextToken"].(string)
	require.True(t, ok)

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p", "MaxResults": 2, "NextToken": token})
	assert.Equal(t, []string{"/p/3"}, paramNames(t, r))
	assert.NotContains(t, r.body, "NextToken")

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p", "NextToken": "bogus"})
	assert.Equal(t, "InvalidNextToken", r.errorType)
	assert.Equal(t, "The following token is invalid: bogus.", r.message)

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p", "MaxResults": 11})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, "1 validation error detected: Value '11' at 'maxResults' failed to satisfy constraint: Member must have value less than or equal to 10", r.message)
}

func TestGetParametersByPathLabelFilter(t *testing.T) {
	a := newApp(t)
	seed(t, a, map[string]string{"/cfg/a": "String", "/cfg/b": "String"})
	a.put(t, map[string]any{"Name": "/cfg/a", "Value": "v2", "Overwrite": true})
	r := a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/cfg/a", "ParameterVersion": 1, "Labels": []string{"Current"}})
	require.Equal(t, http.StatusOK, r.status, r.message)

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/cfg",
		"ParameterFilters": []map[string]any{{"Key": "Label", "Option": "Equals", "Values": []string{"Current"}}}})
	require.Equal(t, []string{"/cfg/a"}, paramNames(t, r))
	p := r.body["Parameters"].([]any)[0].(map[string]any)
	assert.Equal(t, float64(1), p["Version"], "the labelled version, not the latest")
	assert.NotContains(t, p, "Selector", "AWS sends no Selector for a label filter")
}

func TestGetParametersByPathRefusesFilters(t *testing.T) {
	a := newApp(t)
	r := a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p",
		"ParameterFilters": []map[string]any{{"Key": "Name", "Values": []string{"x"}}}})
	assert.Equal(t, "InvalidFilterKey", r.errorType)
	assert.Equal(t, "The following filter key is not valid: Name. Valid filter keys include: [Type, KeyId, Label].", r.message)

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p",
		"ParameterFilters": []map[string]any{{"Key": "Label", "Option": "BeginsWith", "Values": []string{"c"}}}})
	assert.Equal(t, "InvalidFilterOption", r.errorType)
	assert.Equal(t, "The following filter option is not valid: BeginsWith. Valid options include: [Equals].", r.message)

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p",
		"ParameterFilters": []map[string]any{{"Key": "Type"}}})
	assert.Equal(t, "InvalidFilterValue", r.errorType)
	assert.Equal(t, "The following filter values are missing : null for filter key Type.", r.message)

	r = a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/p",
		"ParameterFilters": []map[string]any{{"Key": "Bogus", "Values": []string{"x"}}}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Contains(t, r.message, "at 'parameterFilters.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern")
}

func TestGetParameterHistory(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/h", "Type": "SecureString", "Value": "one", "Description": "first"})
	a.put(t, map[string]any{"Name": "/h", "Value": "two", "Overwrite": true})
	a.put(t, map[string]any{"Name": "/h", "Value": "three", "Overwrite": true})
	a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/h", "ParameterVersion": 2, "Labels": []string{"prod"}})

	r := a.call(t, awsapi.OpGetParameterHistory, map[string]any{"Name": "/h", "WithDecryption": true, "MaxResults": 2})
	require.Equal(t, http.StatusOK, r.status, r.message)
	ps := r.body["Parameters"].([]any)
	require.Len(t, ps, 2)
	v1, v2 := ps[0].(map[string]any), ps[1].(map[string]any)
	assert.Equal(t, float64(1), v1["Version"])
	assert.Equal(t, "one", v1["Value"])
	assert.Equal(t, "first", v1["Description"])
	assert.Equal(t, "alias/aws/ssm", v1["KeyId"])
	assert.Equal(t, testCaller, v1["LastModifiedUser"])
	assert.Equal(t, []any{}, v1["Policies"])
	assert.Equal(t, []any{}, v1["Labels"], "AWS sends an empty Labels list")
	assert.Equal(t, []any{"prod"}, v2["Labels"])

	r = a.call(t, awsapi.OpGetParameterHistory, map[string]any{"Name": "/h", "MaxResults": 2, "NextToken": r.body["NextToken"]})
	require.Equal(t, http.StatusOK, r.status, r.message)
	ps = r.body["Parameters"].([]any)
	require.Len(t, ps, 1)
	assert.Equal(t, float64(3), ps[0].(map[string]any)["Version"])
	assert.NotEqual(t, "three", ps[0].(map[string]any)["Value"], "no decryption asked")

	r = a.call(t, awsapi.OpGetParameterHistory, map[string]any{"Name": "/missing"})
	assert.Equal(t, "ParameterNotFound", r.errorType)

	r = a.call(t, awsapi.OpGetParameterHistory, map[string]any{"Name": "/h:1"})
	assert.Equal(t, "ParameterNotFound", r.errorType)

	r = a.call(t, awsapi.OpGetParameterHistory, map[string]any{"Name": "/h", "MaxResults": 51})
	assert.Equal(t, "1 validation error detected: Value '51' at 'maxResults' failed to satisfy constraint: Member must have value less than or equal to 50", r.message)
}

func TestDescribeParameters(t *testing.T) {
	a := newApp(t)
	seed(t, a, map[string]string{"/prod/db": "SecureString", "/prod/api/key": "String", "/dev/db": "String", "root": "StringList"})
	r := a.call(t, awsapi.OpAddTagsToResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "/dev/db", "Tags": []map[string]string{{"Key": "env", "Value": "dev"}}})
	require.Equal(t, http.StatusOK, r.status, r.message)

	describe := func(filters ...map[string]any) []string {
		return paramNames(t, a.call(t, awsapi.OpDescribeParameters, map[string]any{"ParameterFilters": filters}))
	}
	assert.Equal(t, []string{"/dev/db", "/prod/api/key", "/prod/db", "root"}, describe())
	assert.Equal(t, []string{"/prod/db"}, describe(map[string]any{"Key": "Name", "Values": []string{"/prod/db"}}), "Name defaults to Equals")
	assert.Equal(t, []string{"/prod/api/key", "/prod/db"}, describe(map[string]any{"Key": "Name", "Option": "BeginsWith", "Values": []string{"/prod"}}))
	assert.Equal(t, []string{"/dev/db", "/prod/db"}, describe(map[string]any{"Key": "Name", "Option": "Contains", "Values": []string{"db"}}))
	assert.Equal(t, []string{"/prod/db"}, describe(map[string]any{"Key": "Path", "Values": []string{"/prod"}}))
	assert.Equal(t, []string{"/prod/api/key", "/prod/db"}, describe(map[string]any{"Key": "Path", "Option": "Recursive", "Values": []string{"/prod"}}))
	assert.Equal(t, []string{"/dev/db"}, describe(map[string]any{"Key": "tag:env", "Values": []string{"dev"}}))
	assert.Equal(t, []string{"root"}, describe(map[string]any{"Key": "Type", "Values": []string{"StringList"}}))
	assert.Equal(t, []string{"/prod/db"}, describe(map[string]any{"Key": "KeyId", "Values": []string{"alias/aws/ssm"}}))

	r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"Filters": []map[string]any{{"Key": "Type", "Values": []string{"SecureString"}}}})
	assert.Equal(t, []string{"/prod/db"}, paramNames(t, r), "the deprecated Filters still filter")
	p := r.body["Parameters"].([]any)[0].(map[string]any)
	assert.Equal(t, "arn:aws:ssm:ap-southeast-2:111122223333:parameter/prod/db", p["ARN"])
	assert.Equal(t, "Standard", p["Tier"])
	assert.NotContains(t, p, "Value", "metadata carries no value")

	r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"Shared": true})
	assert.Empty(t, paramNames(t, r))

	r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"ParameterFilters": []map[string]any{{"Key": "Label", "Values": []string{"x"}}}})
	assert.Equal(t, "InvalidFilterKey", r.errorType)
	assert.Equal(t, "The following filter key is not valid: Label. Valid filter keys include: [Path, Name, Type, KeyId, Tier, DataType].", r.message)

	r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"ParameterFilters": []map[string]any{{"Key": "Type", "Option": "Contains", "Values": []string{"String"}}}})
	assert.Equal(t, "The following filter option is not valid: Contains. Valid options include: [BeginsWith, Equals].", r.message)

	r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"ParameterFilters": []map[string]any{{"Key": "Path", "Option": "Equals", "Values": []string{"/test"}}}})
	assert.Equal(t, "The following filter option is not valid: Equals. Valid options include: [Recursive, OneLevel].", r.message)

	r = a.call(t, awsapi.OpDescribeParameters, map[string]any{"Filters": []map[string]any{{"Key": "Bogus", "Values": []string{"x"}}}})
	assert.Equal(t, "1 validation error detected: Value 'Bogus' at 'filters.1.member.key' failed to satisfy constraint: Member must satisfy enum value set: [Name, KeyId, Type]", r.message)
	assert.Contains(t, a.asked, "DescribeParameters *")
}

// A policy names a path without a trailing slash, so a request that adds one
// must be authorized on the same ARN or a Deny on the path does not match.
func TestGetParametersByPathAuthorizesTheNormalizedPath(t *testing.T) {
	a := newApp(t)
	a.call(t, "PutParameter", map[string]any{"Name": "/app/secret", "Type": "String", "Value": "v"})
	for _, path := range []string{"/app", "/app/"} {
		a.asked = nil
		a.call(t, "GetParametersByPath", map[string]any{"Path": path})
		assert.Equal(t, []string{"GetParametersByPath arn:aws:ssm:ap-southeast-2:111122223333:parameter/app"}, a.asked, path)
	}
}

type failingGets struct{ awsapi.Parameters }

func (failingGets) Get(context.Context, string, string, string, ssm.Selector) (ssm.Parameter, error) {
	return ssm.Parameter{}, ssm.ErrUnavailable
}

// A label that cannot be looked up is an error, not a parameter without one.
func TestLabelFilterReportsAStoreFailure(t *testing.T) {
	a := newApp(t)
	seed(t, a, map[string]string{"/cfg/a": "String"})
	a.wrap(func(p awsapi.Parameters) awsapi.Parameters { return failingGets{p} })
	r := a.call(t, awsapi.OpGetParametersByPath, map[string]any{"Path": "/cfg",
		"ParameterFilters": []map[string]any{{"Key": "Label", "Values": []string{"Current"}}}})
	assert.Equal(t, "InternalServerError", r.errorType)
}

func TestDescribeParametersRefusesFilters(t *testing.T) {
	a := newApp(t)
	name := map[string]any{"Key": "Name", "Values": []string{"/a"}}
	path := map[string]any{"Key": "Path", "Values": []string{"/a"}}
	for want, req := range map[string]map[string]any{
		"You can use either Filters or ParameterFilters in a single request.":                                         {"Filters": []any{name}, "ParameterFilters": []any{name}},
		"Path and Name filters cannot be used in the same request":                                                    {"ParameterFilters": []any{name, path}},
		"The following filter value is not valid: Bogus. Valid values include: [String, StringList, SecureString].":    {"ParameterFilters": []any{map[string]any{"Key": "Type", "Values": []string{"Bogus"}}}},
		"The following filter option is not valid: BeginsWith. Valid options include: [Equals].":                       {"ParameterFilters": []any{map[string]any{"Key": "Tier", "Option": "BeginsWith", "Values": []string{"S"}}}},
	} {
		assert.Equal(t, want, a.call(t, awsapi.OpDescribeParameters, req).message)
	}
}

func TestDescribeParametersPagesByTen(t *testing.T) {
	a := newApp(t)
	for i := range 11 {
		a.put(t, map[string]any{"Name": fmt.Sprintf("/p/%02d", i), "Type": "String", "Value": "v"})
	}
	r := a.call(t, awsapi.OpDescribeParameters, map[string]any{})
	assert.Len(t, r.body["Parameters"], 10)
	assert.NotEmpty(t, r.body["NextToken"])
}
