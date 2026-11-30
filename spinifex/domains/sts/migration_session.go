package sts

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/sts"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// migrationSessionSeconds lets one migration copy and apply on one session.
const migrationSessionSeconds int64 = 43200

// MigrationSessionName is the session name of a migration role session.
const MigrationSessionName = "spinifex-migration"

// ContinueSession mints a session for the principal that made a request, so a
// background job can act as that principal after the request returns.
// In-process only: it is not on STSService, NATS or HTTPS.
func (s *STSServiceImpl) ContinueSession(accountID, principalType, userName, roleARN string) (*sts.Credentials, error) {
	ctx := context.Background()
	if accountID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	var env sessionEnvelope
	switch principalType {
	case PrincipalTypeUser:
		if userName == "" {
			return nil, errors.New(awserrors.ErrorMissingParameter)
		}
		out, err := s.iamSvc.GetUser(accountID, &iam.GetUserInput{UserName: aws.String(userName)})
		if err != nil || out == nil || out.User == nil || aws.StringValue(out.User.UserId) == "" {
			return nil, fmt.Errorf("resolve user %s: %w", userName, err)
		}
		env = userEnvelope(accountID, userName, aws.StringValue(out.User.UserId))
	case PrincipalTypeAssumedRole:
		roleAccountID, role, err := ResolveRoleByARN(s.iamSvc, roleARN)
		if err != nil {
			return nil, err
		}
		if roleAccountID != accountID {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		env = assumedRoleEnvelope(role, roleAccountID, MigrationSessionName, "")
	default:
		return nil, awserrors.Errorf(awserrors.ErrorAccessDenied, "a migration must be started by an IAM user or a role session")
	}
	cred, secret, token, err := s.mintSession(ctx, env, migrationSessionSeconds)
	if err != nil {
		if errors.Is(err, errAccountNotActive) {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}
	return &sts.Credentials{
		AccessKeyId:     aws.String(cred.AccessKeyID),
		SecretAccessKey: aws.String(secret),
		SessionToken:    aws.String(token),
		Expiration:      aws.Time(cred.ExpiresAt),
	}, nil
}
