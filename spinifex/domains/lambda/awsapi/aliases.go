package awsapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/rest"
)

// AliasOwner is what the handlers need of the function owner to keep the
// aliases of a function.
type AliasOwner interface {
	CreateAlias(ctx context.Context, req *function.CreateAliasRequest, accountID string) (*function.Alias, error)
	GetAlias(ctx context.Context, req *function.GetAliasRequest, accountID string) (*function.Alias, error)
	UpdateAlias(ctx context.Context, req *function.UpdateAliasRequest, accountID string) (*function.Alias, error)
	DeleteAlias(ctx context.Context, req *function.DeleteAliasRequest, accountID string) error
}

var _ AliasOwner = (*function.MetaService)(nil)

// aliasRoutes are served only when the composition supplies an AliasOwner.
var aliasRoutes = []route{
	{Method: "POST", Pattern: "/2015-03-31/functions/{FunctionName}/aliases", Action: "CreateAlias",
		Handler: func(ctx context.Context, d Deps, c *call) (reply, error) {
			return d.createAlias(ctx, c)
		}},
	{Method: "GET", Pattern: "/2015-03-31/functions/{FunctionName}/aliases/{Name}", Action: "GetAlias",
		Handler: func(ctx context.Context, d Deps, c *call) (reply, error) {
			return d.getAlias(ctx, c)
		}},
	{Method: "PUT", Pattern: "/2015-03-31/functions/{FunctionName}/aliases/{Name}", Action: "UpdateAlias",
		Handler: func(ctx context.Context, d Deps, c *call) (reply, error) {
			return d.updateAlias(ctx, c)
		}},
	{Method: "DELETE", Pattern: "/2015-03-31/functions/{FunctionName}/aliases/{Name}", Action: "DeleteAlias",
		Handler: func(ctx context.Context, d Deps, c *call) (reply, error) {
			return d.deleteAlias(ctx, c)
		}},
}

var (
	aliasRouter        = rest.NewRouter("lambda", append(slices.Clone(routes), aliasRoutes...))
	versionAliasRouter = rest.NewRouter("lambda", append(append(slices.Clone(routes), versionRoutes...), aliasRoutes...))
)

const (
	aliasNamePattern    = `(?!^[0-9]+$)([a-zA-Z0-9-_]+)`
	aliasVersionPattern = `(\$LATEST(\.PUBLISHED)?|[0-9]+)`
	maxAliasNameLen     = 128
	maxAliasVersionLen  = 1024
)

var (
	aliasNameCharsRE = regexp.MustCompile(`^[a-zA-Z0-9-_]+$`)
	aliasDigitsRE    = regexp.MustCompile(`^[0-9]+$`)
	aliasVersionRE   = regexp.MustCompile(`^` + aliasVersionPattern + `$`)
)

// routingConfig is the alias RoutingConfig member. Only an empty weight map
// is accepted.
type routingConfig struct {
	AdditionalVersionWeights map[string]*float64 `json:"AdditionalVersionWeights"`
}

type createAliasBody struct {
	Name            *string        `json:"Name"`
	FunctionVersion *string        `json:"FunctionVersion"`
	Description     *string        `json:"Description"`
	RoutingConfig   *routingConfig `json:"RoutingConfig"`
}

type updateAliasBody struct {
	FunctionVersion *string        `json:"FunctionVersion"`
	Description     *string        `json:"Description"`
	RoutingConfig   *routingConfig `json:"RoutingConfig"`
	RevisionId      *string        `json:"RevisionId"` //nolint:revive // AWS member name
}

func decodeAliasBody(action string, body []byte, into any) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return invalid("the request body is not a valid %s document: %v", action, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return invalid("the request body is not a valid %s document: data follows the object", action)
	}
	return nil
}

// validationErrors collects constraint failures into one AWS
// ValidationException message.
type validationErrors []string

func (v *validationErrors) addf(format string, args ...any) {
	*v = append(*v, fmt.Sprintf(format, args...))
}

func (v *validationErrors) err() error {
	switch len(*v) {
	case 0:
		return nil
	case 1:
		return awserrors.Errorf(awserrors.ErrorValidationException, "1 validation error detected: %s", (*v)[0])
	}
	return awserrors.Errorf(awserrors.ErrorValidationException, "%d validation errors detected: %s", len(*v), strings.Join(*v, "; "))
}

func (v *validationErrors) required(field string, value *string) bool {
	if value == nil {
		v.addf("Value null at '%s' failed to satisfy constraint: Member must not be null", field)
		return false
	}
	return true
}

func (v *validationErrors) aliasName(name string) {
	if !aliasNameCharsRE.MatchString(name) || aliasDigitsRE.MatchString(name) {
		v.addf("Value '%s' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: %s", name, aliasNamePattern)
	}
	if name == "" {
		v.addf("Value '%s' at 'name' failed to satisfy constraint: Member must have length greater than or equal to 1", name)
	}
	if utf8.RuneCountInString(name) > maxAliasNameLen {
		v.addf("Value '%s' at 'name' failed to satisfy constraint: Member must have length less than or equal to %d", name, maxAliasNameLen)
	}
}

func (v *validationErrors) aliasVersion(version string) {
	if !aliasVersionRE.MatchString(version) {
		v.addf("Value '%s' at 'functionVersion' failed to satisfy constraint: Member must satisfy regular expression pattern: %s", version, aliasVersionPattern)
	}
	if version == "" {
		v.addf("Value '%s' at 'functionVersion' failed to satisfy constraint: Member must have length greater than or equal to 1", version)
	}
	if len(version) > maxAliasVersionLen {
		v.addf("Value '%s' at 'functionVersion' failed to satisfy constraint: Member must have length less than or equal to %d", version, maxAliasVersionLen)
	}
}

func (v *validationErrors) aliasDescription(description *string) {
	if description != nil && utf8.RuneCountInString(*description) > function.MaxAliasDescription {
		v.addf("Value '%s' at 'description' failed to satisfy constraint: Member must have length less than or equal to %d",
			*description, function.MaxAliasDescription)
	}
}

// refuseWeights refuses weighted routing, which this build does not support.
func refuseWeights(rc *routingConfig) error {
	if rc != nil && len(rc.AdditionalVersionWeights) > 0 {
		return invalid("Weighted alias routing (RoutingConfig.AdditionalVersionWeights) is not supported.")
	}
	return nil
}

// aliasFunctionName resolves the unqualified function an alias action names.
func aliasFunctionName(c *call) (string, error) {
	name, q, err := resolveFunctionName(c.Region, c.AccountID, c.Params[0])
	if err != nil {
		return "", err
	}
	if q != "" {
		return "", invalidFunctionName()
	}
	return name, nil
}

// aliasOwnerError passes an AWS-coded owner refusal through and turns any
// other failure, such as a lost write reply, into a ServiceException.
func aliasOwnerError(ctx context.Context, action, name string, err error) error {
	if _, coded := awserrors.ResolveErrorCode(err); coded {
		return err
	}
	slog.ErrorContext(ctx, "Lambda: alias owner request failed", "action", action, "function", name, "err", err)
	return serviceError("the function alias request did not complete; retry the request")
}

func aliasConfiguration(c *call, name string, a *function.Alias) *lambda.AliasConfiguration {
	return &lambda.AliasConfiguration{
		AliasArn:        aws.String(arn.FormatLambdaFunction(c.Region, c.AccountID, name) + ":" + a.Name),
		Name:            aws.String(a.Name),
		FunctionVersion: aws.String(a.Target),
		Description:     aws.String(a.Description),
		RevisionId:      aws.String(a.RevisionID),
	}
}

// createAlias implements CreateAlias for the unqualified function.
func (d Deps) createAlias(ctx context.Context, c *call) (reply, error) {
	var in createAliasBody
	if err := decodeAliasBody("CreateAlias", c.Body, &in); err != nil {
		return reply{}, err
	}
	name, err := aliasFunctionName(c)
	if err != nil {
		return reply{}, err
	}
	var v validationErrors
	if v.required("name", in.Name) {
		v.aliasName(*in.Name)
	}
	if v.required("functionVersion", in.FunctionVersion) {
		v.aliasVersion(*in.FunctionVersion)
	}
	v.aliasDescription(in.Description)
	if err := v.err(); err != nil {
		return reply{}, err
	}
	if err := refuseWeights(in.RoutingConfig); err != nil {
		return reply{}, err
	}
	a, err := d.Aliases.CreateAlias(ctx, &function.CreateAliasRequest{
		Region: c.Region, FunctionName: name, Name: *in.Name,
		FunctionVersion: *in.FunctionVersion, Description: aws.StringValue(in.Description),
	}, c.AccountID)
	if err != nil {
		return reply{}, aliasOwnerError(ctx, "create", name, err)
	}
	return reply{Status: http.StatusCreated, Body: aliasConfiguration(c, name, a)}, nil
}

// pathAlias resolves the function and the alias name in the request path.
func pathAlias(c *call) (name, alias string, err error) {
	if name, err = aliasFunctionName(c); err != nil {
		return "", "", err
	}
	var v validationErrors
	v.aliasName(c.Params[1])
	return name, c.Params[1], v.err()
}

// getAlias implements GetAlias.
func (d Deps) getAlias(ctx context.Context, c *call) (reply, error) {
	name, alias, err := pathAlias(c)
	if err != nil {
		return reply{}, err
	}
	a, err := d.Aliases.GetAlias(ctx, &function.GetAliasRequest{Region: c.Region, FunctionName: name, Name: alias}, c.AccountID)
	if err != nil {
		return reply{}, aliasOwnerError(ctx, "get", name, err)
	}
	return reply{Status: http.StatusOK, Body: aliasConfiguration(c, name, a)}, nil
}

// updateAlias implements UpdateAlias. An omitted member keeps its value.
func (d Deps) updateAlias(ctx context.Context, c *call) (reply, error) {
	var in updateAliasBody
	if err := decodeAliasBody("UpdateAlias", c.Body, &in); err != nil {
		return reply{}, err
	}
	name, alias, err := pathAlias(c)
	if err != nil {
		return reply{}, err
	}
	var v validationErrors
	if in.FunctionVersion != nil {
		v.aliasVersion(*in.FunctionVersion)
	}
	v.aliasDescription(in.Description)
	if err := v.err(); err != nil {
		return reply{}, err
	}
	if err := refuseWeights(in.RoutingConfig); err != nil {
		return reply{}, err
	}
	a, err := d.Aliases.UpdateAlias(ctx, &function.UpdateAliasRequest{
		Region: c.Region, FunctionName: name, Name: alias,
		FunctionVersion: in.FunctionVersion, Description: in.Description, RevisionID: aws.StringValue(in.RevisionId),
	}, c.AccountID)
	if err != nil {
		return reply{}, aliasOwnerError(ctx, "update", name, err)
	}
	return reply{Status: http.StatusOK, Body: aliasConfiguration(c, name, a)}, nil
}

// deleteAlias implements DeleteAlias. An absent alias or function is success.
func (d Deps) deleteAlias(ctx context.Context, c *call) (reply, error) {
	name, alias, err := pathAlias(c)
	if err != nil {
		return reply{}, err
	}
	if err := d.Aliases.DeleteAlias(ctx, &function.DeleteAliasRequest{Region: c.Region, FunctionName: name, Name: alias}, c.AccountID); err != nil {
		return reply{}, aliasOwnerError(ctx, "delete", name, err)
	}
	return reply{Status: http.StatusNoContent}, nil
}
