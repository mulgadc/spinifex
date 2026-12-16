package awsapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/rest"
)

// VersionOwner is what the handlers need of the function owner to publish
// and list numbered versions.
type VersionOwner interface {
	PublishVersion(ctx context.Context, req *function.PublishVersionRequest, accountID string) (*function.PublishVersionResponse, error)
	ListVersions(ctx context.Context, req *function.ListVersionsRequest, accountID string) (*function.ListVersionsResponse, error)
}

var _ VersionOwner = (*function.MetaService)(nil)

// versionRoutes are served only when the composition supplies a VersionOwner.
var versionRoutes = []route{
	{Method: "POST", Pattern: "/2015-03-31/functions/{FunctionName}/versions", Action: "PublishVersion",
		Handler: func(ctx context.Context, d Deps, c *call) (reply, error) {
			return d.publishVersion(ctx, c)
		}},
}

var versionRouter = rest.NewRouter("lambda", append(slices.Clone(routes), versionRoutes...))

// publishVersionBody is the PublishVersion request body.
type publishVersionBody struct {
	CodeSha256  *string `json:"CodeSha256"`
	Description *string `json:"Description"`
	RevisionId  *string `json:"RevisionId"` //nolint:revive // AWS member name
}

func decodePublishVersion(body []byte) (publishVersionBody, error) {
	var in publishVersionBody
	if len(bytes.TrimSpace(body)) == 0 {
		return in, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, invalid("the request body is not a valid PublishVersion document: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return in, invalid("the request body is not a valid PublishVersion document: data follows the object")
	}
	return in, nil
}

func preconditionFailed() error {
	return awserrors.Errorf(awserrors.ErrorPreconditionFailedException,
		"The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id")
}

// publishVersion implements PublishVersion for the unqualified function. One
// retry follows a confirmed revision conflict when the caller did not pin
// RevisionId and the reread record keeps the same function ID.
func (d Deps) publishVersion(ctx context.Context, c *call) (reply, error) {
	in, err := decodePublishVersion(c.Body)
	if err != nil {
		return reply{}, err
	}
	name, q, err := resolveFunctionName(c.Region, c.AccountID, c.Params[0])
	if err != nil {
		return reply{}, err
	}
	if q != "" {
		return reply{}, invalidFunctionName()
	}
	description := aws.StringValue(in.Description)
	if utf8.RuneCountInString(description) > function.MaxVersionDescription {
		return reply{}, awserrors.Errorf(awserrors.ErrorValidationException,
			"1 validation error detected: Value '%s' at 'description' failed to satisfy constraint: Member must have length less than or equal to %d",
			description, function.MaxVersionDescription)
	}
	rec, revision, err := d.lookupTarget(ctx, c, name, "")
	if err != nil {
		return reply{}, err
	}
	functionID := rec.FunctionID
	for attempt := 0; ; attempt++ {
		if rec.AccountID != c.AccountID || rec.Region != c.Region || rec.FunctionName != name {
			return reply{}, serviceError("the function record does not match the request")
		}
		if in.RevisionId != nil && aws.StringValue(in.RevisionId) != strconv.FormatUint(revision, 10) {
			return reply{}, preconditionFailed()
		}
		codeHex, err := matchCodeSHA(in.CodeSha256, rec)
		if err != nil {
			return reply{}, err
		}
		envEqual, err := d.sameEnvironment(ctx, rec)
		if err != nil {
			return reply{}, err
		}
		resp, err := d.Versions.PublishVersion(ctx, &function.PublishVersionRequest{
			Region: c.Region, FunctionName: name, FunctionID: functionID, Revision: revision,
			CodeSHA256: codeHex, Description: description, EnvEqual: envEqual,
		}, c.AccountID)
		if err == nil {
			cfg, err := d.renderVersion(ctx, rec, resp.Version)
			if err != nil {
				return reply{}, err
			}
			return reply{Status: http.StatusCreated, Body: cfg}, nil
		}
		if !errors.Is(err, function.ErrRevisionConflict) || attempt > 0 {
			return reply{}, versionOwnerError(ctx, "publish", functionID, err)
		}
		if in.RevisionId != nil {
			return reply{}, preconditionFailed()
		}
		conflict := err
		if rec, revision, err = d.lookupTarget(ctx, c, name, ""); err != nil {
			return reply{}, err
		}
		if rec.FunctionID != functionID {
			return reply{}, conflict
		}
	}
}

// matchCodeSHA checks an optional base64 CodeSha256 against the record's code
// and returns it as hex for the owner's check at the same revision.
func matchCodeSHA(given *string, rec function.Record) (string, error) {
	if given == nil {
		return "", nil
	}
	current, err := hex.DecodeString(rec.Code.SHA256)
	if err != nil {
		return "", serviceError("could not read the function code digest")
	}
	want := aws.StringValue(given)
	raw, err := base64.StdEncoding.DecodeString(want)
	if err != nil || !bytes.Equal(raw, current) {
		return "", invalid("CodeSHA256 (%s) is different from current CodeSHA256 in $LATEST (%s). Please try again with the CodeSHA256 in $LATEST.",
			want, base64.StdEncoding.EncodeToString(current))
	}
	return rec.Code.SHA256, nil
}

// sameEnvironment reports whether $LATEST's environment equals that of its
// newest version when their ciphertexts differ. The owner accepts the result
// only at the revision the record was read at.
func (d Deps) sameEnvironment(ctx context.Context, rec function.Record) (bool, error) {
	if rec.Published == nil || rec.Published.Source.EnvCipher == rec.EnvCipher {
		return false, nil
	}
	if d.AEAD == nil {
		return false, serviceError("environment decryption is unavailable")
	}
	latest, err := function.OpenEnv(d.AEAD, rec.AccountID, rec.FunctionID, rec.EnvCipher)
	if err != nil {
		slog.ErrorContext(ctx, "Lambda: open environment failed", "function_id", rec.FunctionID, "err", err)
		return false, serviceError("could not read the function environment")
	}
	published, err := function.OpenEnv(d.AEAD, rec.AccountID, rec.FunctionID, rec.Published.Source.EnvCipher)
	if err != nil {
		slog.ErrorContext(ctx, "Lambda: open version environment failed", "function_id", rec.FunctionID, "err", err)
		return false, serviceError("could not read the function environment")
	}
	return maps.Equal(latest, published), nil
}

// versionOwnerError passes an AWS-coded owner refusal through and turns any
// other failure, such as a lost write reply, into a ServiceException.
func versionOwnerError(ctx context.Context, stage, functionID string, err error) error {
	if _, coded := awserrors.ResolveErrorCode(err); coded {
		return err
	}
	slog.ErrorContext(ctx, "Lambda: version owner request failed", "stage", stage, "function_id", functionID, "err", err)
	return serviceError("the function version request did not complete; retry the request")
}

// renderVersion renders version v of rec's function from its own snapshot.
func (d Deps) renderVersion(ctx context.Context, rec function.Record, v function.Version) (*lambda.FunctionConfiguration, error) {
	src := v.Source
	vrec := rec
	vrec.Role, vrec.Runtime, vrec.Handler, vrec.Description = src.Role, src.Runtime, src.Handler, src.Description
	vrec.Timeout, vrec.MemorySize, vrec.EnvCipher = src.Timeout, src.MemorySize, src.EnvCipher
	vrec.Code, vrec.LastModified = v.Code, v.LastModified
	vrec.State, vrec.StateReason, vrec.StateReasonCode = function.StateActive, "", ""
	cfg, err := d.render(ctx, vrec, 0)
	if err != nil {
		return nil, err
	}
	number := strconv.FormatUint(v.Version, 10)
	cfg.Version = aws.String(number)
	cfg.FunctionArn = aws.String(arn.FormatLambdaFunction(rec.Region, rec.AccountID, rec.FunctionName) + ":" + number)
	cfg.RevisionId = aws.String(v.RevisionID)
	if v.Description != "" {
		cfg.Description = aws.String(v.Description)
	}
	return cfg, nil
}

// listNumberedVersions pages $LATEST and the published versions of the
// unqualified function through the owner.
func (d Deps) listNumberedVersions(ctx context.Context, c *call, name string, maxItems int) (reply, error) {
	marker := c.Query.Get("Marker")
	var resp *function.ListVersionsResponse
	err := function.ErrInvalidMarker
	if marker != "" || !c.Query.Has("Marker") {
		resp, err = d.Versions.ListVersions(ctx, &function.ListVersionsRequest{
			Region: c.Region, FunctionName: name, Marker: marker, MaxItems: maxItems,
		}, c.AccountID)
	}
	switch {
	case errors.Is(err, function.ErrNotFound):
		return reply{}, notFound(c.Region, c.AccountID, name)
	case errors.Is(err, function.ErrInvalidMarker):
		return reply{}, invalid("Unable to list function versions for: %s. Invalid marker value: %s.",
			arn.FormatLambdaFunction(c.Region, c.AccountID, name), marker)
	case err != nil:
		return reply{}, versionOwnerError(ctx, "list", "", err)
	}
	rec := resp.Record
	if rec.AccountID != c.AccountID || rec.Region != c.Region || rec.FunctionName != name {
		return reply{}, serviceError("the function record does not match the request")
	}
	out := &lambda.ListVersionsByFunctionOutput{}
	if resp.Latest {
		cfg, err := d.render(ctx, rec, resp.Revision)
		if err != nil {
			return reply{}, err
		}
		cfg.FunctionArn = aws.String(arn.FormatLambdaFunction(rec.Region, rec.AccountID, rec.FunctionName) + ":$LATEST")
		out.Versions = append(out.Versions, listEntry(cfg))
	}
	for _, v := range resp.Versions {
		cfg, err := d.renderVersion(ctx, rec, v)
		if err != nil {
			return reply{}, err
		}
		out.Versions = append(out.Versions, listEntry(cfg))
	}
	if resp.NextMarker != "" {
		out.NextMarker = aws.String(resp.NextMarker)
	}
	return reply{Status: http.StatusOK, Body: out}, nil
}

// listEntry drops the state and last-update members: AWS list entries
// leave them to GetFunction.
func listEntry(cfg *lambda.FunctionConfiguration) *lambda.FunctionConfiguration {
	cfg.State, cfg.StateReason, cfg.StateReasonCode = nil, nil, nil
	cfg.LastUpdateStatus, cfg.LastUpdateStatusReason, cfg.LastUpdateStatusReasonCode = nil, nil, nil
	return cfg
}
