package sts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mulgadc/bluebottle/pkg/auth"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// StoredRoleReader reads one stored role; a missing role is NoSuchEntity.
type StoredRoleReader interface {
	Role(ctx context.Context, accountID, roleName string) (*iamdomain.Role, error)
}

var _ StoredRoleReader = (*iamdomain.RoleReader)(nil)

// RoleAnswer is the outcome of a service role check.
type RoleAnswer int

const (
	// RoleUnknown means the check could not decide: the read failed, timed
	// out or was cancelled, or the stored role was incomplete or unreadable.
	RoleUnknown RoleAnswer = iota
	// RoleTrusted means the exact role exists and its trust lets the service in.
	RoleTrusted
	// RoleRefused means the ARN is malformed or foreign, the role is gone, its
	// stored ARN differs, or its trust policy refuses the service.
	RoleRefused
)

// serviceRoleLookupTimeout bounds one role read inside a service check.
const serviceRoleLookupTimeout = 5 * time.Second

// CheckServiceRole decides whether service may assume roleARN for accountID
// now. The returned error explains a RoleUnknown or RoleRefused answer for
// logs only; it may hold backend detail.
func CheckServiceRole(ctx context.Context, roles StoredRoleReader, service, accountID, roleARN string) (RoleAnswer, error) {
	roleAccount, roleName, err := auth.ParseRoleARN(roleARN)
	if err != nil {
		return RoleRefused, fmt.Errorf("malformed role ARN: %w", err)
	}
	if roleAccount != accountID {
		return RoleRefused, errors.New("role ARN names another account")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, serviceRoleLookupTimeout)
	defer cancel()
	role, err := roles.Role(lookupCtx, accountID, roleName)
	if ctxErr := lookupCtx.Err(); ctxErr != nil {
		return RoleUnknown, fmt.Errorf("role lookup ended: %w", ctxErr)
	}
	switch {
	case err != nil && awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity):
		return RoleRefused, errors.New("role does not exist")
	case err != nil:
		return RoleUnknown, fmt.Errorf("read role: %w", err)
	case role == nil || role.ARN == "" || role.RoleID == "" || role.AssumeRolePolicyDocument == "":
		return RoleUnknown, errors.New("incomplete role record")
	case role.ARN != roleARN:
		return RoleRefused, errors.New("role ARN is not the stored ARN")
	}
	if err := readableTrust(role.AssumeRolePolicyDocument); err != nil {
		return RoleUnknown, err
	}
	err = ServiceTrusts(role.AssumeRolePolicyDocument, service, accountID)
	if err == nil {
		return RoleTrusted, nil
	}
	if code, ok := awserrors.ResolveErrorCode(err); ok && code == awserrors.ErrorAccessDenied {
		return RoleRefused, errors.New("trust policy refuses the service")
	}
	return RoleUnknown, fmt.Errorf("evaluate trust policy: %w", err)
}

// readableTrust refuses a trust document the evaluator would misread: one that
// does not validate, or an explicit Condition with no operator or no keys.
func readableTrust(doc string) error {
	parsed, err := iamdomain.ValidateTrustPolicyDocument(doc)
	if err != nil {
		return fmt.Errorf("stored trust policy invalid: %w", err)
	}
	for _, stmt := range parsed.Statement {
		if len(stmt.Condition) == 0 {
			continue
		}
		var ops map[string]json.RawMessage
		if err := json.Unmarshal(stmt.Condition, &ops); err != nil {
			return fmt.Errorf("stored trust condition unreadable: %w", err)
		}
		if len(ops) == 0 {
			return errors.New("stored trust condition has no operators")
		}
		for _, raw := range ops {
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(raw, &keys); err != nil || len(keys) == 0 {
				return errors.New("stored trust condition operator has no keys")
			}
		}
	}
	return nil
}
