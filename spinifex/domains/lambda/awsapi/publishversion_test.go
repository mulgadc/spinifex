package awsapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first PublishVersion of an Active function with stored code answers
// 201 with version 1, as AWS does.
func TestPublishVersion_FirstPublicationIsVersion1(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("hello", nil))
	require.NoError(t, err)
	e.activate(t)

	rec, err := e.do(http.MethodGet, "/2015-03-31/functions/hello/versions", nil)
	require.NoError(t, err)
	var listed lambda.ListVersionsByFunctionOutput
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed.Versions, 1)
	require.Equal(t, "$LATEST", *listed.Versions[0].Version)
	require.Equal(t, lambda.StateActive, *listed.Versions[0].State)

	rec, err = e.do(http.MethodPost, "/2015-03-31/functions/hello/versions", map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rec.Code)
	var out lambda.FunctionConfiguration
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "1", *out.Version)
}
