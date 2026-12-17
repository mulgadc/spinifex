package awsapi

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// The length limits of an IAM role ARN.
const (
	minRoleARNBytes = 20
	maxRoleARNBytes = 2048
)

type authorizeKey struct{}

func withAuthorize(ctx context.Context, f dispatch.AuthorizeFunc) context.Context {
	return context.WithValue(ctx, authorizeKey{}, f)
}

func cannotAssume() error {
	return awserrors.Errorf(awserrors.ErrorValidationException,
		"The role defined by ServiceRoleArn cannot be assumed by the migration service.")
}

func iamUnavailable() error {
	return awserrors.WithRetryAfter(awserrors.Errorf(awserrors.ErrorServiceUnavailable,
		"The IAM service is not available; try again."), 5*time.Second)
}

// validServiceRole checks the form of a role ARN in the caller's account. It
// reads nothing, so a malformed role is refused before any other check.
func validServiceRole(accountID, roleARN string) error {
	if len(roleARN) < minRoleARNBytes || len(roleARN) > maxRoleARNBytes {
		return awserrors.Errorf(awserrors.ErrorValidationException,
			"ServiceRoleArn must be from %d to %d characters.", minRoleARNBytes, maxRoleARNBytes)
	}
	name, ok := strings.CutPrefix(roleARN, "arn:aws:iam::"+accountID+":role/")
	if !ok || len(accountID) != 12 || strings.Trim(accountID, "0123456789") != "" || !validRolePath(name) {
		return cannotAssume()
	}
	return nil
}

// validRolePath accepts an IAM role path and name.
func validRolePath(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.Contains(s, "//") {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("+=,.@_-/", c) {
			return false
		}
	}
	return true
}

// roleDelegate checks that the caller may pass a role to the migration
// service and that the role trusts the service. The two IAM reads must see
// the same role ID, so a role made again between them is refused.
func (d Deps) roleDelegate(ctx context.Context, accountID string) run.RoleDelegate {
	authorize, _ := ctx.Value(authorizeKey{}).(dispatch.AuthorizeFunc)
	return func(ctx context.Context, roleARN string) (run.RoleBinding, error) {
		if d.Roles == nil || d.Trust == nil || authorize == nil {
			return run.RoleBinding{}, iamUnavailable()
		}
		var denied error
		check := func(service, action string, resources []string, keys iampolicy.ConditionKeys) error {
			denied = authorize(service, action, resources, keys)
			return denied
		}
		role, err := passrole.Check(d.Roles, check, accountID, roleARN, migrationv1.ServicePrincipal)
		switch {
		case errors.Is(err, passrole.ErrMalformed), errors.Is(err, passrole.ErrForeignAccount), errors.Is(err, passrole.ErrNotFound):
			return run.RoleBinding{}, cannotAssume()
		case err != nil && denied != nil && errors.Is(err, denied):
			return run.RoleBinding{}, err
		case err != nil:
			slog.WarnContext(ctx, "spinifex-migration role check failed: IAM role read", "err", err)
			return run.RoleBinding{}, iamUnavailable()
		}
		id, err := d.Trust(accountID, role.ARN)
		switch {
		case errors.Is(err, passrole.ErrUntrusted):
			return run.RoleBinding{}, cannotAssume()
		case err != nil:
			slog.WarnContext(ctx, "spinifex-migration role check failed: IAM trust read", "err", err)
			return run.RoleBinding{}, iamUnavailable()
		case id == "" || id != role.ID:
			return run.RoleBinding{}, cannotAssume()
		}
		return run.RoleBinding{RoleARN: role.ARN, RoleID: role.ID}, nil
	}
}
