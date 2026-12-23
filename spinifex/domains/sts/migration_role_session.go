package sts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// migrationRoleSessionSeconds is the lifetime of a passed-role session. The
// holder renews it, and each renewal checks the role, trust and job again.
const migrationRoleSessionSeconds int64 = 900

// migrationJobIDRegex is the character set of a migration job ID label.
var migrationJobIDRegex = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// MigrationSessionRequest is the validated role binding of one migration job.
// Every field is trusted as given: the caller is in-process, not authenticated here.
type MigrationSessionRequest struct {
	AccountID   string
	RoleARN     string
	RoleID      string
	SessionName string
	JobID       string
	ClaimEpoch  int64
}

// AssumeRoleForMigration issues a session of a job's passed role for
// migration.spinifex.com, labelled with the job and claim epoch. In-process only:
// it is not on STSService, NATS or HTTPS. check must accept before it returns.
func (s *STSServiceImpl) AssumeRoleForMigration(ctx context.Context, req MigrationSessionRequest, check func(context.Context) error) (*sts.Credentials, error) {
	if err := validateMigrationSessionRequest(req); err != nil {
		return nil, err
	}
	if check == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// The one resolution supplies both the trust evaluated and the RoleID minted,
	// so a role made again under the same ARN is never issued for the old grant.
	roleAccountID, role, err := ResolveRoleByARN(s.iamSvc, req.RoleARN)
	if err != nil {
		if errors.Is(err, ErrRoleUnresolved) {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}
	if roleAccountID != req.AccountID || aws.StringValue(role.RoleId) != req.RoleID {
		return nil, errors.New(awserrors.ErrorAccessDenied)
	}
	err = evalTrustPolicyFor(aws.StringValue(role.AssumeRolePolicyDocument), "", req.AccountID, []string{migrationv1.ServicePrincipal})
	if err != nil {
		if code, ok := awserrors.ResolveErrorCode(err); ok && code == awserrors.ErrorAccessDenied {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}

	env := assumedRoleEnvelope(role, roleAccountID, req.SessionName, "")
	env.MigrationJobID = req.JobID
	env.MigrationClaimEpoch = req.ClaimEpoch
	cred, plainSecret, plainToken, err := s.mintSession(ctx, env, migrationRoleSessionSeconds)
	if err != nil {
		if errors.Is(err, errAccountNotActive) {
			return nil, errors.New(awserrors.ErrorAccessDenied)
		}
		return nil, err
	}

	// The job may have lost its claim or been sealed while the session was minted.
	if err := check(ctx); err != nil {
		if derr := s.sessions.Delete(ctx, cred.AccessKeyID); derr != nil {
			return nil, errors.Join(err, errors.New("delete refused migration session failed"))
		}
		return nil, err
	}

	slog.Info("AssumeRoleForMigration success",
		"account_id", req.AccountID,
		"role_arn", req.RoleARN,
		"migration_id", req.JobID,
		"claim_epoch", req.ClaimEpoch,
		"expires_at", cred.ExpiresAt,
	)
	return &sts.Credentials{
		AccessKeyId:     aws.String(cred.AccessKeyID),
		SecretAccessKey: aws.String(plainSecret),
		SessionToken:    aws.String(plainToken),
		Expiration:      aws.Time(cred.ExpiresAt),
	}, nil
}

// RevokeMigrationSessions deletes every session issued for one claim epoch of
// one job. Sessions of other jobs and epochs on the same role stay valid.
func (s *STSServiceImpl) RevokeMigrationSessions(ctx context.Context, accountID, jobID string, claimEpoch int64) (int, error) {
	if accountID == "" || jobID == "" || claimEpoch <= 0 {
		return 0, fmt.Errorf("revoke migration sessions: %s", awserrors.ErrorMissingParameter)
	}
	return s.deleteSessions(ctx, func(cred *SessionCredential) bool {
		return cred.AccountID == accountID && cred.MigrationJobID == jobID && cred.MigrationClaimEpoch == claimEpoch
	})
}

// ErrMigrationRevokeFailed means a session record of the given keys may
// still exist. The error never names a key.
var ErrMigrationRevokeFailed = errors.New("revoke migration sessions failed")

// RevokeMigrationSessionKeys deletes the session records of the access keys
// that AssumeRoleForMigration returned for one run. A key already gone counts
// as revoked. It reads no other record, so another account's records cannot hold it.
func (s *STSServiceImpl) RevokeMigrationSessionKeys(ctx context.Context, accessKeyIDs []string) error {
	for _, akid := range accessKeyIDs {
		if !strings.HasPrefix(akid, SessionAccessKeyIDPrefix) {
			return fmt.Errorf("revoke migration sessions: %s", awserrors.ErrorValidationError)
		}
	}
	failed := 0
	for _, akid := range accessKeyIDs {
		if err := s.sessions.Delete(ctx, akid); err != nil {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d of %d keys not deleted", ErrMigrationRevokeFailed, failed, len(accessKeyIDs))
	}
	return nil
}

// validateMigrationSessionRequest checks every field before any read or write.
func validateMigrationSessionRequest(req MigrationSessionRequest) error {
	if req.AccountID == "" || req.RoleARN == "" || req.RoleID == "" || req.SessionName == "" || req.JobID == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if !roleSessionNameRegex.MatchString(req.SessionName) || !migrationJobIDRegex.MatchString(req.JobID) || req.ClaimEpoch <= 0 {
		return errors.New(awserrors.ErrorValidationError)
	}
	return nil
}
