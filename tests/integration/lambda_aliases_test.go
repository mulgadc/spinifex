//go:build integration && lambdatestlink

package integration

import (
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A signed CreateAlias to a published version answers 201 with the alias,
// as AWS does.
func TestLambdaAliases_SignedCreate(t *testing.T) {
	h := startVersionsHarness(t)
	created := h.create(t, "alias-fn")
	v1 := h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String("alias-fn")})
	require.Equal(t, "1", aws.StringValue(v1.Version))

	got, err := h.cli.GetFunction(&lambda.GetFunctionInput{FunctionName: aws.String("alias-fn")})
	require.NoError(t, err, "the harness serves the function")
	require.Equal(t, aws.StringValue(created.FunctionArn), aws.StringValue(got.Configuration.FunctionArn))

	req, out := h.cli.CreateAliasRequest(&lambda.CreateAliasInput{
		FunctionName: aws.String("alias-fn"), Name: aws.String("live"), FunctionVersion: aws.String("1"),
	})
	err = req.Send()
	status := 0
	if req.HTTPResponse != nil {
		status = req.HTTPResponse.StatusCode
	}
	require.NoError(t, err, "CreateAlias returned HTTP %d", status)
	require.Equal(t, http.StatusCreated, status)
	assert.Equal(t, aws.StringValue(created.FunctionArn)+":live", aws.StringValue(out.AliasArn))
	assert.Equal(t, "live", aws.StringValue(out.Name))
	assert.Equal(t, "1", aws.StringValue(out.FunctionVersion))
	assert.NotEmpty(t, aws.StringValue(out.RevisionId))
}
