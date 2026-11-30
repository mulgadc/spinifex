package connect

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

// STSReader calls the regional AWS STS endpoint with the session.
type STSReader struct {
	HTTP *http.Client
	// Endpoint replaces the AWS endpoint; empty means AWS.
	Endpoint string
}

var _ IdentityReader = (*STSReader)(nil)

// GetCallerIdentity returns the account and ARN that AWS sees for s.
func (r *STSReader) GetCallerIdentity(ctx context.Context, region string, s issuer.Session) (CallerIdentity, error) {
	cfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(s.AccessKeyID, s.SecretAccessKey, s.SessionToken),
	}
	if r.HTTP != nil {
		cfg.HTTPClient = r.HTTP
	}
	if r.Endpoint != "" {
		cfg.BaseEndpoint = aws.String(r.Endpoint)
	}
	out, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
			e := &AWSError{Step: "STS GetCallerIdentity", Code: apiErr.ErrorCode(), Message: apiErr.ErrorMessage()}
			if respErr, ok := errors.AsType[*awshttp.ResponseError](err); ok {
				e.StatusCode = respErr.HTTPStatusCode()
			}
			return CallerIdentity{}, e
		}
		return CallerIdentity{}, fmt.Errorf("%w: STS: %w", ErrUnreachable, err)
	}
	return CallerIdentity{Account: aws.ToString(out.Account), ARN: aws.ToString(out.Arn)}, nil
}
