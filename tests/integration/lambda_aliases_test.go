//go:build integration && lambdatestlink

package integration

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var aliasRevisionRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sendRaw sends req without the SDK's client-side checks, so the gateway
// sees empty and missing members, and returns the HTTP status.
func sendRaw(req *request.Request) (int, error) {
	req.Handlers.Validate.Clear()
	err := req.Send()
	if req.HTTPResponse == nil {
		return 0, err
	}
	return req.HTTPResponse.StatusCode, err
}

// A signed CreateAlias to a published version or to $LATEST answers 201
// with the alias, as AWS does.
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

	// CreateAlias.toLatest
	edge, status, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("edge"),
		FunctionVersion: aws.String("$LATEST")})
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, status)
	requireAlias(t, edge, aws.StringValue(created.FunctionArn), "edge", "$LATEST", "")
	kept, _, err := h.getAlias("alias-fn", "edge")
	require.NoError(t, err)
	assert.Equal(t, edge, kept)
}

// aliasFixture is a function with versions 1 and 2 published.
func aliasFixture(t *testing.T, h *versionsHarness, name string) string {
	t.Helper()
	created := h.create(t, name)
	h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	_, err := h.cli.UpdateFunctionConfiguration(&lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(name), MemorySize: aws.Int64(256)})
	require.NoError(t, err)
	v2 := h.publish(t, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	require.Equal(t, "2", aws.StringValue(v2.Version))
	return aws.StringValue(created.FunctionArn)
}

func (h *versionsHarness) createAlias(in *lambda.CreateAliasInput) (*lambda.AliasConfiguration, int, error) {
	req, out := h.cli.CreateAliasRequest(in)
	status, err := sendRaw(req)
	return out, status, err
}

func (h *versionsHarness) updateAlias(in *lambda.UpdateAliasInput) (*lambda.AliasConfiguration, int, error) {
	req, out := h.cli.UpdateAliasRequest(in)
	status, err := sendRaw(req)
	return out, status, err
}

func (h *versionsHarness) getAlias(function, name string) (*lambda.AliasConfiguration, int, error) {
	req, out := h.cli.GetAliasRequest(&lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String(name)})
	status, err := sendRaw(req)
	return out, status, err
}

func (h *versionsHarness) deleteAlias(function, name string) (int, error) {
	req, _ := h.cli.DeleteAliasRequest(&lambda.DeleteAliasInput{FunctionName: aws.String(function), Name: aws.String(name)})
	return sendRaw(req)
}

func requireAlias(t *testing.T, out *lambda.AliasConfiguration, fnARN, name, version, description string) {
	t.Helper()
	assert.Equal(t, fnARN+":"+name, aws.StringValue(out.AliasArn))
	assert.Equal(t, name, aws.StringValue(out.Name))
	assert.Equal(t, version, aws.StringValue(out.FunctionVersion))
	require.NotNil(t, out.Description, "Description is present, also when empty")
	assert.Equal(t, description, aws.StringValue(out.Description))
	assert.Regexp(t, aliasRevisionRE, aws.StringValue(out.RevisionId))
	assert.Nil(t, out.RoutingConfig)
}

// Each captured create, get, update and delete case of scen_i, except the
// weighted ones and toLatest, through the signed gateway.
func TestLambdaAliases_SignedCapturedCases(t *testing.T) {
	h := startVersionsHarness(t)
	fnARN := aliasFixture(t, h, "alias-fn")
	absentARN := strings.TrimSuffix(fnARN, "alias-fn") + "absent-fn"
	const namePattern = "(?!^[0-9]+$)([a-zA-Z0-9-_]+)"

	// CreateAlias.happy and .toVersion2
	live, status, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"),
		FunctionVersion: aws.String("1"), Description: aws.String("live alias")})
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, status)
	requireAlias(t, live, fnARN, "live", "1", "live alias")
	beta, status, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("beta"),
		FunctionVersion: aws.String("2")})
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, status)
	requireAlias(t, beta, fnARN, "beta", "2", "")

	refusals := []struct {
		name   string
		in     *lambda.CreateAliasInput
		status int
		code   string
		msg    string
	}{
		{"duplicate", &lambda.CreateAliasInput{Name: aws.String("live"), FunctionVersion: aws.String("1")},
			http.StatusConflict, "ResourceConflictException", "Alias already exists: " + fnARN + ":live"},
		{"versionMissing", &lambda.CreateAliasInput{Name: aws.String("gamma"), FunctionVersion: aws.String("99")},
			http.StatusNotFound, "ResourceNotFoundException", "Function not found: " + fnARN + ":99"},
		{"notFoundFunction", &lambda.CreateAliasInput{FunctionName: aws.String("absent-fn"), Name: aws.String("live"), FunctionVersion: aws.String("1")},
			http.StatusNotFound, "ResourceNotFoundException", "Function not found: " + absentARN + ":1"},
		{"versionOmitted", &lambda.CreateAliasInput{Name: aws.String("gamma")},
			http.StatusBadRequest, "ValidationException", "1 validation error detected: Value null at 'functionVersion' failed to satisfy constraint: Member must not be null"},
		{"nameNumeric", &lambda.CreateAliasInput{Name: aws.String("123"), FunctionVersion: aws.String("1")},
			http.StatusBadRequest, "ValidationException", "1 validation error detected: Value '123' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: " + namePattern},
		{"nameInvalidChars", &lambda.CreateAliasInput{Name: aws.String("bad name!"), FunctionVersion: aws.String("1")},
			http.StatusBadRequest, "ValidationException", "1 validation error detected: Value 'bad name!' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: " + namePattern},
		{"nameTooLong", &lambda.CreateAliasInput{Name: aws.String(strings.Repeat("a", 129)), FunctionVersion: aws.String("1")},
			http.StatusBadRequest, "ValidationException", "1 validation error detected: Value '" + strings.Repeat("a", 129) + "' at 'name' failed to satisfy constraint: Member must have length less than or equal to 128"},
		{"nameEmpty", &lambda.CreateAliasInput{Name: aws.String(""), FunctionVersion: aws.String("1")},
			http.StatusBadRequest, "ValidationException", "2 validation errors detected: Value '' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: " + namePattern +
				"; Value '' at 'name' failed to satisfy constraint: Member must have length greater than or equal to 1"},
		{"descriptionTooLong", &lambda.CreateAliasInput{Name: aws.String("gamma"), FunctionVersion: aws.String("1"), Description: aws.String(strings.Repeat("d", 257))},
			http.StatusBadRequest, "ValidationException", "1 validation error detected: Value '" + strings.Repeat("d", 257) + "' at 'description' failed to satisfy constraint: Member must have length less than or equal to 256"},
	}
	for _, c := range refusals {
		if c.in.FunctionName == nil {
			c.in.FunctionName = aws.String("alias-fn")
		}
		_, status, err := h.createAlias(c.in)
		requireLambdaError(t, err, c.code, c.msg)
		assert.Equal(t, c.status, status, c.name)
	}

	// GetAlias.happy, .notFound and .notFoundFunction
	got, status, err := h.getAlias("alias-fn", "live")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, live, got)
	_, status, err = h.getAlias("alias-fn", "nosuchalias")
	requireLambdaError(t, err, "ResourceNotFoundException", "Cannot find alias arn: "+fnARN+":nosuchalias")
	assert.Equal(t, http.StatusNotFound, status)
	_, _, err = h.getAlias("absent-fn", "live")
	requireLambdaError(t, err, "ResourceNotFoundException", "Cannot find alias arn: "+absentARN+":live")

	// UpdateAlias.happy, .descriptionOnly, .routingClear and .back
	revisions := map[string]bool{aws.StringValue(live.RevisionId): true}
	update := func(in *lambda.UpdateAliasInput, version, description string) *lambda.AliasConfiguration {
		t.Helper()
		in.FunctionName, in.Name = aws.String("alias-fn"), aws.String("live")
		out, status, err := h.updateAlias(in)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, status)
		requireAlias(t, out, fnARN, "live", version, description)
		assert.False(t, revisions[aws.StringValue(out.RevisionId)], "each update gives a new RevisionId")
		revisions[aws.StringValue(out.RevisionId)] = true
		return out
	}
	moved := update(&lambda.UpdateAliasInput{FunctionVersion: aws.String("2"), Description: aws.String("moved"), RevisionId: live.RevisionId}, "2", "moved")
	update(&lambda.UpdateAliasInput{Description: aws.String("desc only")}, "2", "desc only")
	update(&lambda.UpdateAliasInput{RoutingConfig: &lambda.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]*float64{}}}, "2", "desc only")
	back := update(&lambda.UpdateAliasInput{FunctionVersion: aws.String("1")}, "1", "desc only")
	update(&lambda.UpdateAliasInput{FunctionVersion: aws.String("$LATEST")}, "$LATEST", "desc only")
	back = update(&lambda.UpdateAliasInput{FunctionVersion: aws.String("1")}, "1", "desc only")

	// UpdateAlias.revisionMismatch, .notFound and .versionMissing
	_, status, err = h.updateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"),
		FunctionVersion: aws.String("2"), RevisionId: moved.RevisionId})
	requireLambdaError(t, err, "PreconditionFailedException",
		"The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id")
	assert.Equal(t, http.StatusPreconditionFailed, status)
	_, status, err = h.updateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("nosuchalias"), Description: aws.String("x")})
	requireLambdaError(t, err, "ResourceNotFoundException", "Alias not found: "+fnARN+":nosuchalias")
	assert.Equal(t, http.StatusNotFound, status)
	_, _, err = h.updateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), FunctionVersion: aws.String("99")})
	requireLambdaError(t, err, "ResourceNotFoundException", "Function not found: "+fnARN+":99")
	got, _, err = h.getAlias("alias-fn", "live")
	require.NoError(t, err)
	assert.Equal(t, back, got, "a refused update changes nothing")

	// DeleteAlias.happy, GetAlias.afterDelete, DeleteAlias.again and .notFoundFunction
	status, err = h.deleteAlias("alias-fn", "beta")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, status)
	_, _, err = h.getAlias("alias-fn", "beta")
	requireLambdaError(t, err, "ResourceNotFoundException", "Cannot find alias arn: "+fnARN+":beta")
	status, err = h.deleteAlias("alias-fn", "beta")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, status)
	status, err = h.deleteAlias("absent-fn", "live")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, status)
}

// Requests this build refuses on purpose: weighted routing, a qualified
// FunctionName and a $LATEST.PUBLISHED target.
func TestLambdaAliases_SignedRefusals(t *testing.T) {
	h := startVersionsHarness(t)
	fnARN := aliasFixture(t, h, "alias-fn")
	weights := &lambda.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]*float64{"1": aws.Float64(0.1)}}
	const weighted = "Weighted alias routing (RoutingConfig.AdditionalVersionWeights) is not supported."

	_, status, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("canary"),
		FunctionVersion: aws.String("2"), RoutingConfig: weights})
	requireLambdaError(t, err, "InvalidParameterValueException", weighted)
	assert.Equal(t, http.StatusBadRequest, status)
	live, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"),
		FunctionVersion: aws.String("1"), RoutingConfig: &lambda.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]*float64{}}})
	require.NoError(t, err, "an empty weight map is accepted")
	requireAlias(t, live, fnARN, "live", "1", "")
	_, _, err = h.updateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), RoutingConfig: weights})
	requireLambdaError(t, err, "InvalidParameterValueException", weighted)

	_, status, err = h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("edge"), FunctionVersion: aws.String("$LATEST.PUBLISHED")})
	requireLambdaError(t, err, "InvalidParameterValueException", "An alias must name $LATEST or a published version; $LATEST.PUBLISHED is not supported")
	assert.Equal(t, http.StatusBadRequest, status)
	_, _, err = h.updateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), FunctionVersion: aws.String("$LATEST.PUBLISHED")})
	requireLambdaError(t, err, "InvalidParameterValueException", "")

	for _, qualified := range []string{"alias-fn:1", "alias-fn:live", fnARN + ":live"} {
		_, _, err = h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String(qualified), Name: aws.String("edge"), FunctionVersion: aws.String("1")})
		requireLambdaError(t, err, "InvalidParameterValueException", "")
		assert.Contains(t, err.Error(), "at 'functionName'")
		_, _, err = h.getAlias(qualified, "live")
		requireLambdaError(t, err, "InvalidParameterValueException", "")
		_, _, err = h.updateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String(qualified), Name: aws.String("live")})
		requireLambdaError(t, err, "InvalidParameterValueException", "")
		_, err = h.deleteAlias(qualified, "live")
		requireLambdaError(t, err, "InvalidParameterValueException", "")
	}
	got, _, err := h.getAlias("alias-fn", "live")
	require.NoError(t, err)
	assert.Equal(t, live, got, "no refusal changed the alias")
}

// The 101st alias is refused on the wire with HTTP 400, not as a 500.
func TestLambdaAliases_SignedLimit(t *testing.T) {
	h := startVersionsHarness(t)
	aliasFixture(t, h, "alias-fn")
	for i := range 100 {
		_, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"),
			Name: aws.String("a" + strconv.Itoa(i)), FunctionVersion: aws.String("1")})
		require.NoError(t, err, i)
	}
	_, status, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("over"), FunctionVersion: aws.String("1")})
	requireLambdaError(t, err, "AliasLimitExceededException", "")
	assert.Equal(t, http.StatusBadRequest, status)
	_, err = h.deleteAlias("alias-fn", "a0")
	require.NoError(t, err)
	_, _, err = h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("over"), FunctionVersion: aws.String("1")})
	require.NoError(t, err, "a delete frees a place")
}

// userClient signs as a new IAM user that has one inline policy.
func (h *versionsHarness) userClient(t *testing.T, user, policy string) *lambda.Lambda {
	t.Helper()
	iamCli := h.gw.IAMClient(t)
	_, err := iamCli.CreateUser(&iam.CreateUserInput{UserName: aws.String(user)})
	require.NoError(t, err)
	_, err = iamCli.PutUserPolicy(&iam.PutUserPolicyInput{UserName: aws.String(user), PolicyName: aws.String("aliases"), PolicyDocument: aws.String(policy)})
	require.NoError(t, err)
	key, err := iamCli.CreateAccessKey(&iam.CreateAccessKeyInput{UserName: aws.String(user)})
	require.NoError(t, err)
	sess, err := session.NewSession(&aws.Config{
		Region: aws.String(testRegion), Endpoint: aws.String(h.gw.Server.URL), DisableSSL: aws.Bool(true), MaxRetries: aws.Int(0),
		Credentials: credentials.NewStaticCredentials(aws.StringValue(key.AccessKey.AccessKeyId), aws.StringValue(key.AccessKey.SecretAccessKey), ""),
	})
	require.NoError(t, err)
	return lambda.New(sess)
}

func lambdaErrorCode(err error) string {
	var aerr awserr.Error
	if errors.As(err, &aerr) {
		return aerr.Code()
	}
	return ""
}

const aliasActions = `["lambda:CreateAlias","lambda:GetAlias","lambda:UpdateAlias","lambda:DeleteAlias","lambda:GetFunction"]`

// All four alias actions authorize against the unqualified function ARN, so a
// policy on the alias ARN alone does not allow them.
func TestLambdaAliases_SignedAuthorization(t *testing.T) {
	h := startVersionsHarness(t)
	fnARN := aliasFixture(t, h, "alias-fn")
	_, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), FunctionVersion: aws.String("1")})
	require.NoError(t, err)

	allowed := h.userClient(t, "alias-admin",
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":`+aliasActions+`,"Resource":"`+fnARN+`"}]}`)
	require.Eventually(t, func() bool {
		_, err = allowed.GetFunction(&lambda.GetFunctionInput{FunctionName: aws.String("alias-fn")})
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "the policy takes effect")
	_, err = allowed.CreateAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("beta"), FunctionVersion: aws.String("2")})
	require.NoError(t, err)
	_, err = allowed.GetAlias(&lambda.GetAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live")})
	require.NoError(t, err)
	_, err = allowed.UpdateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), Description: aws.String("x")})
	require.NoError(t, err)
	_, err = allowed.DeleteAlias(&lambda.DeleteAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("beta")})
	require.NoError(t, err)

	// A qualified GetFunction authorizes against the alias ARN, so a not-found
	// answer shows that the scoped policy is in effect.
	scoped := h.userClient(t, "alias-scoped",
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":`+aliasActions+`,"Resource":"`+fnARN+`:live"}]}`)
	require.Eventually(t, func() bool {
		_, err = scoped.GetFunction(&lambda.GetFunctionInput{FunctionName: aws.String("alias-fn:live")})
		return lambdaErrorCode(err) == "ResourceNotFoundException"
	}, 5*time.Second, 50*time.Millisecond, "the scoped policy takes effect")
	_, err = scoped.CreateAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live2"), FunctionVersion: aws.String("1")})
	requireLambdaError(t, err, "AccessDenied", "")
	_, err = scoped.GetAlias(&lambda.GetAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live")})
	requireLambdaError(t, err, "AccessDenied", "")
	_, err = scoped.UpdateAlias(&lambda.UpdateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), Description: aws.String("y")})
	requireLambdaError(t, err, "AccessDenied", "")
	_, err = scoped.DeleteAlias(&lambda.DeleteAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live")})
	requireLambdaError(t, err, "AccessDenied", "")
	got, _, err := h.getAlias("alias-fn", "live")
	require.NoError(t, err)
	assert.Equal(t, "x", aws.StringValue(got.Description), "the denied update changed nothing")
}

// listAliases sends a signed ListAliases and returns the raw body too, to
// show which members are on the wire.
func (h *versionsHarness) listAliases(in *lambda.ListAliasesInput) (*lambda.ListAliasesOutput, string, int, error) {
	req, out := h.cli.ListAliasesRequest(in)
	var raw []byte
	req.Handlers.Unmarshal.PushFront(func(r *request.Request) {
		raw, _ = io.ReadAll(r.HTTPResponse.Body)
		r.HTTPResponse.Body = io.NopCloser(bytes.NewReader(raw))
	})
	status, err := sendRaw(req)
	return out, string(raw), status, err
}

func aliasNames(out *lambda.ListAliasesOutput) []string {
	names := []string{}
	for _, a := range out.Aliases {
		names = append(names, aws.StringValue(a.Name))
	}
	return names
}

// The captured ListAliases cases on an unweighted fixture: the weighted
// canary of the capture is left out.
func TestLambdaAliases_SignedListCapturedCases(t *testing.T) {
	h := startVersionsHarness(t)
	fnARN := aliasFixture(t, h, "alias-fn")
	absentARN := strings.TrimSuffix(fnARN, "alias-fn") + "absent-fn"
	beta, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("beta"), FunctionVersion: aws.String("2")})
	require.NoError(t, err)
	edge, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("edge"), FunctionVersion: aws.String("$LATEST")})
	require.NoError(t, err)
	live, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"),
		FunctionVersion: aws.String("1"), Description: aws.String("desc only")})
	require.NoError(t, err)

	// ListAliases.happy: name order and the same members as GetAlias.
	out, raw, status, err := h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn")})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []*lambda.AliasConfiguration{beta, edge, live}, out.Aliases)
	assert.Nil(t, out.NextMarker)
	assert.NotContains(t, raw, "NextMarker")

	// ListAliases.maxItems1: NextMarker is the last returned name.
	out, _, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), MaxItems: aws.Int64(1)})
	require.NoError(t, err)
	assert.Equal(t, []string{"beta"}, aliasNames(out))
	assert.Equal(t, "beta", aws.StringValue(out.NextMarker))

	// ListAliases.filterVersion and .filterVersionNone
	out, _, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), FunctionVersion: aws.String("1")})
	require.NoError(t, err)
	assert.Equal(t, []*lambda.AliasConfiguration{live}, out.Aliases)
	out, _, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), FunctionVersion: aws.String("$LATEST")})
	require.NoError(t, err)
	assert.Equal(t, []*lambda.AliasConfiguration{edge}, out.Aliases, "the filter matches the $LATEST target")
	out, raw, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), FunctionVersion: aws.String("99")})
	require.NoError(t, err)
	assert.Empty(t, out.Aliases)
	assert.Contains(t, raw, `"Aliases":[]`, "an empty list is on the wire, not omitted")

	// ListAliases.markerGarbage
	out, raw, status, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), Marker: aws.String("not-a-marker")})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Empty(t, out.Aliases)
	assert.Contains(t, raw, `"Aliases":[]`)

	// ListAliases.maxItems0, .maxItems10001 and .notFound
	_, _, status, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), MaxItems: aws.Int64(0)})
	requireLambdaError(t, err, "ValidationException",
		"1 validation error detected: Value '0' at 'maxItems' failed to satisfy constraint: Member must have value greater than or equal to 1")
	assert.Equal(t, http.StatusBadRequest, status)
	_, _, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), MaxItems: aws.Int64(10001)})
	requireLambdaError(t, err, "ValidationException",
		"1 validation error detected: Value '10001' at 'maxItems' failed to satisfy constraint: Member must have value less than or equal to 10000")
	_, _, status, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("absent-fn")})
	requireLambdaError(t, err, "ResourceNotFoundException", "Function not found: "+absentARN)
	assert.Equal(t, http.StatusNotFound, status)

	// Refusals this build makes on purpose.
	_, _, status, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), FunctionVersion: aws.String("one")})
	requireLambdaError(t, err, "InvalidParameterValueException", "The FunctionVersion one is not valid; it must be $LATEST or a version number.")
	assert.Equal(t, http.StatusBadRequest, status)
	for _, qualified := range []string{"alias-fn:1", fnARN + ":live"} {
		_, _, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String(qualified)})
		requireLambdaError(t, err, "InvalidParameterValueException", "")
		assert.Contains(t, err.Error(), "at 'functionName'")
	}
}

// A MaxItems=1 walk returns each alias once in name order, also when an
// alias is created between pages, and the list follows the function ID.
func TestLambdaAliases_SignedListWalkAndRecreation(t *testing.T) {
	h := startVersionsHarness(t)
	aliasFixture(t, h, "alias-fn")
	for _, name := range []string{"delta", "alpha", "charlie", "bravo"} {
		_, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String(name), FunctionVersion: aws.String("1")})
		require.NoError(t, err)
	}
	walk := func(between func(page int)) []string {
		t.Helper()
		var seen []string
		in := &lambda.ListAliasesInput{FunctionName: aws.String("alias-fn"), MaxItems: aws.Int64(1)}
		for page := 0; ; page++ {
			out, _, _, err := h.listAliases(in)
			require.NoError(t, err)
			require.LessOrEqual(t, len(out.Aliases), 1)
			seen = append(seen, aliasNames(out)...)
			require.Less(t, page, 10, "the walk ends")
			if out.NextMarker == nil {
				return seen
			}
			if between != nil {
				between(page)
			}
			in.Marker = out.NextMarker
		}
	}
	assert.Equal(t, []string{"alpha", "bravo", "charlie", "delta"}, walk(nil))
	walked := walk(func(page int) {
		if page == 1 {
			_, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("echo"), FunctionVersion: aws.String("2")})
			require.NoError(t, err)
		}
	})
	assert.Equal(t, []string{"alpha", "bravo", "charlie", "delta", "echo"}, walked, "an alias created after the marker is read once")

	// DeleteFunction.aliasesAfter and .recreatedAliases
	_, err := h.cli.DeleteFunction(&lambda.DeleteFunctionInput{FunctionName: aws.String("alias-fn")})
	require.NoError(t, err)
	_, _, _, err = h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn")})
	requireLambdaError(t, err, "ResourceNotFoundException", "")
	h.create(t, "alias-fn")
	out, raw, _, err := h.listAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn")})
	require.NoError(t, err)
	assert.Empty(t, out.Aliases, "a recreated name does not inherit the aliases")
	assert.Contains(t, raw, `"Aliases":[]`)
}

// ListAliases authorizes against the unqualified function ARN.
func TestLambdaAliases_SignedListAuthorization(t *testing.T) {
	h := startVersionsHarness(t)
	fnARN := aliasFixture(t, h, "alias-fn")
	_, _, err := h.createAlias(&lambda.CreateAliasInput{FunctionName: aws.String("alias-fn"), Name: aws.String("live"), FunctionVersion: aws.String("1")})
	require.NoError(t, err)
	const actions = `["lambda:ListAliases","lambda:GetFunction"]`

	allowed := h.userClient(t, "alias-lister", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":`+actions+`,"Resource":"`+fnARN+`"}]}`)
	require.Eventually(t, func() bool {
		_, err = allowed.GetFunction(&lambda.GetFunctionInput{FunctionName: aws.String("alias-fn")})
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "the policy takes effect")
	out, err := allowed.ListAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn")})
	require.NoError(t, err)
	assert.Len(t, out.Aliases, 1)

	scoped := h.userClient(t, "alias-scoped-lister", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":`+actions+`,"Resource":"`+fnARN+`:live"}]}`)
	require.Eventually(t, func() bool {
		_, err = scoped.GetFunction(&lambda.GetFunctionInput{FunctionName: aws.String("alias-fn:live")})
		return lambdaErrorCode(err) == "ResourceNotFoundException"
	}, 5*time.Second, 50*time.Millisecond, "the scoped policy takes effect")
	_, err = scoped.ListAliases(&lambda.ListAliasesInput{FunctionName: aws.String("alias-fn")})
	requireLambdaError(t, err, "AccessDenied", "")
}
