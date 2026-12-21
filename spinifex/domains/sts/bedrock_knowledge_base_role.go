package sts

import (
	"context"
	"errors"
	"log/slog"
	"regexp"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// bedrockServicePrincipal is the principal a knowledge base execution role trusts.
const bedrockServicePrincipal = "bedrock.amazonaws.com"

// knowledgeBaseSessionIDRegex copies the knowledge base owner's resource ID
// syntax, kept local so STS does not depend on the owner. It is also a valid
// role session name, so the identifier becomes the session name as given.
var knowledgeBaseSessionIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,62}$`)

// BedrockKnowledgeBaseSessionRequest names the knowledge base operation a
// session is for. Every field is trusted as given: the caller is in-process,
// not authenticated here.
type BedrockKnowledgeBaseSessionRequest struct {
	AccountID string
	RoleARN   string

	// SessionID is the knowledge base ID or the ingest job ID. It becomes the
	// session name, so it never carries a credential.
	SessionID string
}

// AssumeRoleForBedrockKnowledgeBase issues a customer execution-role session for
// bedrock.amazonaws.com, for one knowledge base or ingest job. The session lasts
// the shortest lifetime STS issues. In-process only: it is not on STSService,
// NATS or HTTPS, it does not authenticate its caller, and it serves Bedrock
// knowledge bases alone.
func (s *STSServiceImpl) AssumeRoleForBedrockKnowledgeBase(ctx context.Context, req BedrockKnowledgeBaseSessionRequest) (*sts.AssumeRoleOutput, error) {
	if req.AccountID == "" || req.RoleARN == "" || req.SessionID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if !knowledgeBaseSessionIDRegex.MatchString(req.SessionID) {
		return nil, errors.New(awserrors.ErrorValidationError)
	}

	// The one resolution supplies both the trust evaluated and the RoleID minted,
	// so a replaced role can never be issued under a trust that was not checked.
	roleAccountID, role, err := ResolveRoleByARN(s.iamSvc, req.RoleARN)
	if err != nil {
		if errors.Is(err, ErrRoleUnresolved) {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}
	if roleAccountID != req.AccountID {
		return nil, errors.New(awserrors.ErrorAccessDenied)
	}
	err = evalTrustPolicyFor(aws.StringValue(role.AssumeRolePolicyDocument), "", req.AccountID, []string{bedrockServicePrincipal})
	if err != nil {
		if code, ok := awserrors.ResolveErrorCode(err); ok && code == awserrors.ErrorAccessDenied {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}

	env := assumedRoleEnvelope(role, roleAccountID, req.SessionID, "")
	cred, plainSecret, plainToken, err := s.mintSession(ctx, env, minDurationSeconds)
	if err != nil {
		if errors.Is(err, errAccountNotActive) {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}

	slog.Info("AssumeRoleForBedrockKnowledgeBase success",
		"account_id", req.AccountID,
		"role_arn", req.RoleARN,
		"session_id", req.SessionID,
		"expires_at", cred.ExpiresAt,
	)
	return &sts.AssumeRoleOutput{
		Credentials: &sts.Credentials{
			AccessKeyId:     aws.String(cred.AccessKeyID),
			SecretAccessKey: aws.String(plainSecret),
			SessionToken:    aws.String(plainToken),
			Expiration:      aws.Time(cred.ExpiresAt),
		},
		AssumedRoleUser: &sts.AssumedRoleUser{
			AssumedRoleId: aws.String(cred.AssumedRoleID),
			Arn:           aws.String(cred.AssumedRoleARN),
		},
		PackedPolicySize: aws.Int64(0),
	}, nil
}
