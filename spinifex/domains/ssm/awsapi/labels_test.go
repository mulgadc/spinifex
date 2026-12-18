package awsapi_test

import (
	"net/http"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLabelParameterVersion(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/l", "Type": "String", "Value": "one"})
	a.put(t, map[string]any{"Name": "/l", "Value": "two", "Overwrite": true})

	r := a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "Labels": []string{"prod", "1bad", "awsx"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, map[string]any{"InvalidLabels": []any{"1bad", "awsx"}, "ParameterVersion": float64(2)}, r.body, "the latest version by default")
	assert.Contains(t, a.asked, "LabelParameterVersion arn:aws:ssm:ap-southeast-2:111122223333:parameter/l")

	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "ParameterVersion": 1, "Labels": []string{"prod"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, map[string]any{"InvalidLabels": []any{}, "ParameterVersion": float64(1)}, r.body)

	r = a.get(t, map[string]any{"Name": "/l:prod"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, "one", r.body["Parameter"].(map[string]any)["Value"], "the label moved to version 1")

	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "ParameterVersion": 9, "Labels": []string{"x"}})
	assert.Equal(t, "ParameterVersionNotFound", r.errorType)

	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/missing", "Labels": []string{"x"}})
	assert.Equal(t, "ParameterNotFound", r.errorType)

	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "arn:aws:ssm:ap-southeast-2:111122223333:parameter/l", "Labels": []string{"viaarn"}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, awsapi.ARNNotSupportedMessage, r.message)

	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "Labels": []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}})
	assert.Equal(t, "1 validation error detected: Value '[a, b, c, d, e, f, g, h, i, j, k]' at 'labels' failed to satisfy constraint: Member must have length less than or equal to 10", r.message)

	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, "1 validation error detected: Value null at 'labels' failed to satisfy constraint: Member must not be null", r.message)
}

func TestLabelLimit(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/l", "Type": "String", "Value": "one"})
	r := a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "Labels": []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	r = a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "Labels": []string{"k"}})
	assert.Equal(t, "ParameterVersionLabelLimitExceeded", r.errorType)
}

func TestUnlabelParameterVersion(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/l", "Type": "String", "Value": "one"})
	a.call(t, awsapi.OpLabelParameterVersion, map[string]any{"Name": "/l", "Labels": []string{"prod", "blue"}})

	r := a.call(t, awsapi.OpUnlabelParameterVersion, map[string]any{"Name": "/l", "ParameterVersion": 1, "Labels": []string{"prod", "green"}})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, map[string]any{"InvalidLabels": []any{"green"}, "RemovedLabels": []any{"prod"}}, r.body)
	assert.Contains(t, a.asked, "UnlabelParameterVersion arn:aws:ssm:ap-southeast-2:111122223333:parameter/l")

	r = a.get(t, map[string]any{"Name": "/l:prod"})
	assert.Equal(t, "ParameterVersionNotFound", r.errorType)

	r = a.call(t, awsapi.OpUnlabelParameterVersion, map[string]any{"Name": "/l", "Labels": []string{"blue"}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, "1 validation error detected: Value null at 'parameterVersion' failed to satisfy constraint: Member must not be null", r.message)

	r = a.call(t, awsapi.OpUnlabelParameterVersion, map[string]any{"Name": "arn:aws:ssm:ap-southeast-2:111122223333:parameter/l", "ParameterVersion": 1, "Labels": []string{"blue"}})
	assert.Equal(t, awsapi.ARNNotSupportedMessage, r.message)

	r = a.call(t, awsapi.OpUnlabelParameterVersion, map[string]any{"Name": "/l", "ParameterVersion": 5, "Labels": []string{"blue"}})
	assert.Equal(t, "ParameterVersionNotFound", r.errorType)
}
