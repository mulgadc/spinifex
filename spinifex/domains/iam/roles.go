package iam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/nats-io/nats.go/jetstream"

	iamarn "github.com/mulgadc/bluebottle/pkg/auth"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

const (
	// AWS limits trust policies to 2048 bytes — distinct from the 6144-byte
	// limit applied to managed policy documents.
	maxTrustPolicyDocumentSize = 2048

	defaultMaxSessionDuration = int64(3600)
	minMaxSessionDuration     = int64(3600)
	maxMaxSessionDuration     = int64(43200)

	// Bound on optimistic-concurrency retries when a concurrent writer wins the
	// CAS race on a role record. High enough to absorb the handful of parallel
	// AttachRolePolicy calls Terraform fans out per role.
	roleCASMaxRetries = 16
)

func (s *IAMServiceImpl) CreateRole(accountID string, input *iam.CreateRoleInput) (*iam.CreateRoleOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	if err := validateIAMName("roleName", roleName, 64); err != nil {
		return nil, err
	}

	if err := validatePermissionsBoundary(input.PermissionsBoundary); err != nil {
		return nil, err
	}

	path := "/"
	if input.Path != nil {
		path = *input.Path
		if err := validatePath(path); err != nil {
			return nil, err
		}
	}

	if err := validateDescription(input.Description); err != nil {
		return nil, err
	}
	if err := validateMaxSessionDuration(input.MaxSessionDuration); err != nil {
		return nil, err
	}

	// Carry the reason: a bare code cannot tell a caller which statement or key
	// was refused, and the gateway logs the returned error, so one message
	// serves both the client and the operator.
	if err := validateRoleTrustPolicy(*input.AssumeRolePolicyDocument); err != nil {
		return nil, awserrors.Errorf(awserrors.ErrorIAMMalformedPolicyDocument,
			"trust policy for role %q: %w", roleName, err)
	}

	maxSession := defaultMaxSessionDuration
	if input.MaxSessionDuration != nil {
		maxSession = *input.MaxSessionDuration
	}

	if err := validateTags(input.Tags, foldedKeys); err != nil {
		return nil, err
	}

	roleID, err := generateIAMID("AROA")
	if err != nil {
		return nil, fmt.Errorf("generate role ID: %w", err)
	}

	role := Role{
		RoleName:                 roleName,
		RoleID:                   roleID,
		AccountID:                accountID,
		ARN:                      arn.FormatIAMPath(arn.IAMRole, accountID, path, roleName),
		Path:                     path,
		Description:              aws.StringValue(input.Description),
		AssumeRolePolicyDocument: dropEmptyPrincipalLists(*input.AssumeRolePolicyDocument),
		MaxSessionDuration:       maxSession,
		CreatedAt:                time.Now().UTC().Format(time.RFC3339),
		AttachedPolicies:         []string{},
		Tags:                     copyTags(input.Tags),
	}

	data, err := json.Marshal(role)
	if err != nil {
		return nil, fmt.Errorf("marshal role: %w", err)
	}

	kvKey := accountID + "." + roleName
	if _, err := s.rolesBucket.Create(ctx, kvKey, data); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return nil, awserrors.Errorf(awserrors.ErrorIAMEntityAlreadyExists, "Role with name %s already exists.", roleName)
		}
		return nil, fmt.Errorf("store role: %w", err)
	}

	slog.Info("IAM role created", "accountID", accountID, "roleName", roleName, "roleID", role.RoleID)

	return &iam.CreateRoleOutput{Role: createdRoleToSDK(&role)}, nil
}

func (s *IAMServiceImpl) GetRole(accountID string, input *iam.GetRoleInput) (*iam.GetRoleOutput, error) {
	ctx := context.Background()
	role, err := s.getRole(ctx, accountID, *input.RoleName)
	if err != nil {
		return nil, err
	}

	return &iam.GetRoleOutput{Role: gotRoleToSDK(role)}, nil
}

func (s *IAMServiceImpl) ListRoles(accountID string, input *iam.ListRolesInput) (*iam.ListRolesOutput, error) {
	ctx := context.Background()
	keys, err := kvstore.Keys(ctx, s.rolesBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return &iam.ListRolesOutput{
				Roles:       []*iam.Role{},
				IsTruncated: aws.Bool(false),
			}, nil
		}
		return nil, fmt.Errorf("list role keys: %w", err)
	}

	pathPrefix := "/"
	if input.PathPrefix != nil {
		pathPrefix = *input.PathPrefix
	}

	keyPrefix := accountID + "."
	// Non-nil: Roles is a required member, and a nil slice marshals to no
	// element at all rather than an empty one.
	roles := []*iam.Role{}
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}

		entry, err := s.rolesBucket.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				slog.Debug("ListRoles: role key disappeared (concurrent delete)", "key", key)
			} else {
				slog.Warn("ListRoles: failed to get role", "key", key, "err", err)
			}
			continue
		}

		var role Role
		if err := json.Unmarshal(entry.Value(), &role); err != nil {
			slog.Warn("ListRoles: failed to unmarshal role", "key", key, "err", err)
			continue
		}

		if !strings.HasPrefix(role.Path, pathPrefix) {
			continue
		}

		roles = append(roles, listedRoleToSDK(&role))
	}

	return &iam.ListRolesOutput{
		Roles:       roles,
		IsTruncated: aws.Bool(false),
	}, nil
}

func (s *IAMServiceImpl) DeleteRole(accountID string, input *iam.DeleteRoleInput) (*iam.DeleteRoleOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName

	role, err := s.getRole(ctx, accountID, roleName)
	if err != nil {
		return nil, err
	}

	if len(role.AttachedPolicies) > 0 {
		return nil, errDetachPoliciesFirst
	}

	if len(role.InlinePolicies) > 0 {
		return nil, errDeletePoliciesFirst
	}

	profiles, err := s.findInstanceProfilesForRole(ctx, accountID, roleName)
	if err != nil {
		return nil, fmt.Errorf("check role instance profiles: %w", err)
	}
	if len(profiles) > 0 {
		return nil, awserrors.Errorf(awserrors.ErrorIAMDeleteConflict, "Cannot delete entity, must remove roles from instance profile first.")
	}

	if err := s.rolesBucket.Delete(ctx, accountID+"."+roleName); err != nil {
		return nil, fmt.Errorf("delete role: %w", err)
	}

	slog.Info("IAM role deleted", "accountID", accountID, "roleName", roleName)

	// Same ordering and failure handling as DeleteUser.
	if s.sessionRevoker != nil {
		revoked, err := s.sessionRevoker.RevokeRoleSessions(ctx, accountID, role.ARN, role.RoleID)
		if err != nil {
			slog.Error("Revoking deleted role's sessions failed; janitor will reap them",
				"accountID", accountID, "roleName", roleName, "revoked", revoked, "err", err)
		} else if revoked > 0 {
			slog.Info("Deleted role's sessions revoked",
				"accountID", accountID, "roleName", roleName, "revoked", revoked)
		}
	}
	return &iam.DeleteRoleOutput{}, nil
}

// validateMaxSessionDuration enforces the role session limit of one to twelve
// hours, in seconds, with the ValidationError AWS returns.
func validateMaxSessionDuration(d *int64) error {
	switch {
	case d == nil:
		return nil
	case *d < minMaxSessionDuration:
		return validationError([]string{fmt.Sprintf("Value at 'maxSessionDuration' failed to satisfy constraint: Member must have value greater than or equal to %d", minMaxSessionDuration)})
	case *d > maxMaxSessionDuration:
		return validationError([]string{fmt.Sprintf("Value at 'maxSessionDuration' failed to satisfy constraint: Member must have value less than or equal to %d", maxMaxSessionDuration)})
	}
	return nil
}

func (s *IAMServiceImpl) UpdateRole(accountID string, input *iam.UpdateRoleInput) (*iam.UpdateRoleOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	if err := validateDescription(input.Description); err != nil {
		return nil, err
	}
	if err := validateMaxSessionDuration(input.MaxSessionDuration); err != nil {
		return nil, err
	}

	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		if input.Description != nil {
			role.Description = *input.Description
		}
		if input.MaxSessionDuration != nil {
			role.MaxSessionDuration = *input.MaxSessionDuration
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM role updated", "accountID", accountID, "roleName", roleName)
	return &iam.UpdateRoleOutput{}, nil
}

// UpdateRoleDescription is the older single-field form of UpdateRole; unlike
// UpdateRole it returns the updated role.
func (s *IAMServiceImpl) UpdateRoleDescription(accountID string, input *iam.UpdateRoleDescriptionInput) (*iam.UpdateRoleDescriptionOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	if err := validateDescription(input.Description); err != nil {
		return nil, err
	}

	var role *Role
	err := s.updateRoleCAS(ctx, accountID, roleName, func(r *Role) (bool, error) {
		r.Description = *input.Description
		role = r
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM role description updated", "accountID", accountID, "roleName", roleName)
	return &iam.UpdateRoleDescriptionOutput{Role: describedRoleToSDK(role)}, nil
}

func (s *IAMServiceImpl) UpdateAssumeRolePolicy(accountID string, input *iam.UpdateAssumeRolePolicyInput) (*iam.UpdateAssumeRolePolicyOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName

	if err := validateRoleTrustPolicy(*input.PolicyDocument); err != nil {
		return nil, awserrors.Errorf(awserrors.ErrorIAMMalformedPolicyDocument,
			"trust policy for role %q: %w", roleName, err)
	}

	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		role.AssumeRolePolicyDocument = dropEmptyPrincipalLists(*input.PolicyDocument)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM role trust policy updated", "accountID", accountID, "roleName", roleName)
	return &iam.UpdateAssumeRolePolicyOutput{}, nil
}

func (s *IAMServiceImpl) AttachRolePolicy(accountID string, input *iam.AttachRolePolicyInput) (*iam.AttachRolePolicyOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	policyARN := *input.PolicyArn

	if err := s.attachablePolicy(ctx, accountID, policyARN); err != nil {
		return nil, err
	}

	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		return attachPolicyARNWithinQuota(&role.AttachedPolicies, policyARN, maxAttachedPoliciesPerRole, "AttachedPoliciesPerRole")
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy attached to role", "accountID", accountID, "roleName", roleName, "policyArn", policyARN)
	return &iam.AttachRolePolicyOutput{}, nil
}

func (s *IAMServiceImpl) DetachRolePolicy(accountID string, input *iam.DetachRolePolicyInput) (*iam.DetachRolePolicyOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	policyARN := *input.PolicyArn

	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		return true, detachPolicyARN(&role.AttachedPolicies, policyARN)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy detached from role", "accountID", accountID, "roleName", roleName, "policyArn", policyARN)
	return &iam.DetachRolePolicyOutput{}, nil
}

func (s *IAMServiceImpl) ListAttachedRolePolicies(accountID string, input *iam.ListAttachedRolePoliciesInput) (*iam.ListAttachedRolePoliciesOutput, error) {
	ctx := context.Background()
	role, err := s.getRole(ctx, accountID, *input.RoleName)
	if err != nil {
		return nil, err
	}

	attached, err := s.attachedPolicies(ctx, accountID, role.AttachedPolicies, aws.StringValue(input.PathPrefix))
	if err != nil {
		return nil, err
	}

	return &iam.ListAttachedRolePoliciesOutput{
		AttachedPolicies: attached,
		IsTruncated:      aws.Bool(false),
	}, nil
}

// PutRolePolicy embeds an inline policy document in a role, keyed by PolicyName.
// Idempotent upsert: a same-name policy is overwritten, mirroring AWS.
func (s *IAMServiceImpl) PutRolePolicy(accountID string, input *iam.PutRolePolicyInput) (*iam.PutRolePolicyOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	policyName := *input.PolicyName
	policyDoc := *input.PolicyDocument

	if err := validateInlinePolicy("role", roleName, policyName, policyDoc); err != nil {
		return nil, err
	}

	// An unchanged document writes nothing: converge loops re-assert the same
	// policy on every pass, and each write would burn a KV revision.
	changed := false
	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		changed = role.InlinePolicies[policyName] != policyDoc
		if !changed {
			return false, nil
		}
		return true, putInlinePolicy(&role.InlinePolicies, "role", roleName, rolePolicySizeQuota, policyName, policyDoc)
	})
	if err != nil {
		return nil, err
	}

	if changed {
		slog.Info("IAM inline policy put on role", "accountID", accountID, "roleName", roleName, "policyName", policyName)
	}
	return &iam.PutRolePolicyOutput{}, nil
}

// GetRolePolicy returns a role's inline policy document by name, as raw JSON.
func (s *IAMServiceImpl) GetRolePolicy(accountID string, input *iam.GetRolePolicyInput) (*iam.GetRolePolicyOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	policyName := *input.PolicyName

	role, err := s.getRole(ctx, accountID, roleName)
	if err != nil {
		return nil, err
	}

	doc, ok := role.InlinePolicies[policyName]
	if !ok {
		return nil, noSuchEntity("role policy", policyName)
	}

	return &iam.GetRolePolicyOutput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(policyName),
		PolicyDocument: aws.String(doc),
	}, nil
}

// DeleteRolePolicy removes a role's inline policy by name. A missing name yields
// NoSuchEntity, matching AWS.
func (s *IAMServiceImpl) DeleteRolePolicy(accountID string, input *iam.DeleteRolePolicyInput) (*iam.DeleteRolePolicyOutput, error) {
	ctx := context.Background()
	roleName := *input.RoleName
	policyName := *input.PolicyName

	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		return true, deleteInlinePolicy(role.InlinePolicies, "role policy", policyName)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM inline policy deleted from role", "accountID", accountID, "roleName", roleName, "policyName", policyName)
	return &iam.DeleteRolePolicyOutput{}, nil
}

// ListRolePolicies returns the names of a role's inline policies, sorted for
// deterministic output. Returns the whole list; the gateway pages it.
func (s *IAMServiceImpl) ListRolePolicies(accountID string, input *iam.ListRolePoliciesInput) (*iam.ListRolePoliciesOutput, error) {
	ctx := context.Background()
	role, err := s.getRole(ctx, accountID, *input.RoleName)
	if err != nil {
		return nil, err
	}

	return &iam.ListRolePoliciesOutput{
		PolicyNames: inlinePolicyNames(role.InlinePolicies),
		IsTruncated: aws.Bool(false),
	}, nil
}

// TagRole upserts tags on a role under CAS, like the other role writers.
func (s *IAMServiceImpl) TagRole(accountID string, input *iam.TagRoleInput) (*iam.TagRoleOutput, error) {
	ctx := context.Background()
	if err := validateTags(input.Tags, foldedKeys); err != nil {
		return nil, err
	}

	roleName := *input.RoleName
	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		return true, applyTags(&role.Tags, input.Tags, foldedKeys)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM role tagged", "accountID", accountID, "roleName", roleName)
	return &iam.TagRoleOutput{}, nil
}

// UntagRole removes the named tag keys from a role; unknown keys are a no-op.
func (s *IAMServiceImpl) UntagRole(accountID string, input *iam.UntagRoleInput) (*iam.UntagRoleOutput, error) {
	if err := validateTagKeys(input.TagKeys); err != nil {
		return nil, err
	}
	ctx := context.Background()
	roleName := *input.RoleName
	err := s.updateRoleCAS(ctx, accountID, roleName, func(role *Role) (bool, error) {
		role.Tags = removeTagKeys(role.Tags, input.TagKeys, foldedKeys)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM role untagged", "accountID", accountID, "roleName", roleName)
	return &iam.UntagRoleOutput{}, nil
}

// ListRoleTags returns a role's tags, all of them; the gateway pages the list.
func (s *IAMServiceImpl) ListRoleTags(accountID string, input *iam.ListRoleTagsInput) (*iam.ListRoleTagsOutput, error) {
	ctx := context.Background()
	role, err := s.getRole(ctx, accountID, *input.RoleName)
	if err != nil {
		return nil, err
	}
	return &iam.ListRoleTagsOutput{
		Tags:        tagsToSDK(role.Tags),
		IsTruncated: aws.Bool(false),
	}, nil
}

// GetRolePolicies resolves the managed and inline policy documents for a role.
// Used by the gateway for policy evaluation. Fails closed: any unresolvable
// policy returns an error so the caller denies access rather than using a partial set.
func (s *IAMServiceImpl) GetRolePolicies(accountID, roleName string) ([]PolicyDocument, error) {
	ctx := context.Background()
	role, err := s.getRole(ctx, accountID, roleName)
	if err != nil {
		return nil, err
	}

	var docs []PolicyDocument
	for _, arn := range role.AttachedPolicies {
		doc, include, err := s.resolveAttachedPolicy(ctx, accountID, arn)
		if err != nil {
			return nil, err // fail closed
		}
		if include {
			docs = append(docs, doc)
		}
	}

	for name, raw := range role.InlinePolicies {
		var doc PolicyDocument
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return nil, fmt.Errorf("parse inline policy %s: %w", name, err) // fail closed
		}
		docs = append(docs, doc)
	}

	return docs, nil
}

// managedPolicyNameFromARN returns the final path segment of an AWS-managed
// policy ARN, e.g. .../service-role/AmazonEKS_CNI_Policy -> AmazonEKS_CNI_Policy.
// Display-only, so an unparseable ARN falls back to itself rather than erroring.
func managedPolicyNameFromARN(arn string) string {
	if _, name, err := iamarn.ParsePolicyARN(arn); err == nil {
		return name
	}
	return arn
}

func (s *IAMServiceImpl) getRole(ctx context.Context, accountID, roleName string) (*Role, error) {
	return readRole(ctx, s.rolesBucket, accountID, roleName)
}

// readRole reads and decodes one stored role; a missing role is NoSuchEntity.
func readRole(ctx context.Context, roles jetstream.KeyValue, accountID, roleName string) (*Role, error) {
	entry, err := roles.Get(ctx, accountID+"."+roleName)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, noSuchEntity("role", roleName)
		}
		return nil, fmt.Errorf("get role: %w", err)
	}

	var role Role
	if err := json.Unmarshal(entry.Value(), &role); err != nil {
		return nil, fmt.Errorf("unmarshal role: %w", err)
	}
	return &role, nil
}

// updateRoleCAS applies mutate to a role under optimistic concurrency: read the
// record with its revision, mutate, then Update guarded by that revision,
// retrying when a concurrent writer wins the race. A blind read-modify-Put
// loses updates when callers (e.g. Terraform attaching several managed policies
// to one role at once) write the same record concurrently. mutate reports
// whether it changed the record; a false return commits nothing.
func (s *IAMServiceImpl) updateRoleCAS(ctx context.Context, accountID, roleName string, mutate func(*Role) (bool, error)) error {
	defer s.recordLocks.lock("role/" + accountID + "." + roleName)()
	_, err := kvstore.Update(ctx, s.rolesBucket, accountID+"."+roleName, kvstore.CASConfig{
		Attempts: roleCASMaxRetries,
		NotFound: noSuchEntity("role", roleName),
		Exhausted: func(string, int) error {
			// Only a CAS conflict reaches here, so the role is contended rather than
			// broken; say so, or the caller's InternalError has no cause anywhere.
			slog.Error("IAM role CAS retries exhausted under contention",
				"accountID", accountID, "roleName", roleName, "attempts", roleCASMaxRetries)
			return errors.New(awserrors.ErrorIAMConcurrentModification)
		},
	}, mutate)
	return err
}

// findInstanceProfilesForRole scans the instance-profiles bucket for any
// profile in the account that references the given role. Fails closed on
// per-key Get or unmarshal errors so DeleteRole cannot succeed while a
// real-but-unreadable reference exists.
func (s *IAMServiceImpl) findInstanceProfilesForRole(ctx context.Context, accountID, roleName string) ([]*InstanceProfile, error) {
	keys, err := kvstore.Keys(ctx, s.instanceProfilesBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list instance profile keys: %w", err)
	}

	keyPrefix := accountID + "."
	var profiles []*InstanceProfile
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}

		entry, err := s.instanceProfilesBucket.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				slog.Debug("findInstanceProfilesForRole: profile key disappeared", "key", key)
				continue
			}
			return nil, fmt.Errorf("get instance profile %q: %w", key, err)
		}
		var profile InstanceProfile
		if err := json.Unmarshal(entry.Value(), &profile); err != nil {
			return nil, fmt.Errorf("unmarshal instance profile %q: %w", key, err)
		}
		if profile.RoleName == roleName {
			p := profile
			profiles = append(profiles, &p)
		}
	}
	return profiles, nil
}

// roleToSDK is the field set AWS returns for a role embedded in an instance
// profile. Each role action adds to it: AWS returns a different set per call.
func roleToSDK(r *Role) *iam.Role {
	return &iam.Role{
		RoleName:                 aws.String(r.RoleName),
		RoleId:                   aws.String(r.RoleID),
		Arn:                      aws.String(r.ARN),
		Path:                     aws.String(r.Path),
		AssumeRolePolicyDocument: aws.String(r.AssumeRolePolicyDocument),
		CreateDate:               aws.Time(parseCreatedAt(r.CreatedAt)),
	}
}

// createdRoleToSDK is CreateRole's shape, which omits Description and
// MaxSessionDuration even when they were supplied.
func createdRoleToSDK(r *Role) *iam.Role {
	out := roleToSDK(r)
	out.Tags = tagsToSDK(r.Tags)
	return out
}

// describedRoleToSDK is UpdateRoleDescription's shape, which carries no
// MaxSessionDuration, Tags or RoleLastUsed.
func describedRoleToSDK(r *Role) *iam.Role {
	out := roleToSDK(r)
	if r.Description != "" {
		out.Description = aws.String(r.Description)
	}
	return out
}

// listedRoleToSDK is ListRoles' shape, which carries no Tags or RoleLastUsed.
func listedRoleToSDK(r *Role) *iam.Role {
	out := roleToSDK(r)
	if r.Description != "" {
		out.Description = aws.String(r.Description)
	}
	out.MaxSessionDuration = aws.Int64(r.MaxSessionDuration)
	return out
}

// gotRoleToSDK is GetRole's shape. RoleLastUsed is always empty, which is what
// AWS returns for a role that has never been used.
func gotRoleToSDK(r *Role) *iam.Role {
	out := listedRoleToSDK(r)
	out.Tags = tagsToSDK(r.Tags)
	out.RoleLastUsed = &iam.RoleLastUsed{}
	return out
}

// STSActionAssumeRoleWithWebIdentity is one of the two actions that may carry a Condition block.
const STSActionAssumeRoleWithWebIdentity = "sts:AssumeRoleWithWebIdentity"

// stsActionAssumeRole mirrors domains/sts's unexported constant of the same value.
// Duplicated rather than imported: domains/sts imports this package, not the reverse.
const stsActionAssumeRole = "sts:AssumeRole"

// conditionKeySourceAccount is the only condition key accepted on the sts:AssumeRole
// trust-policy path. stsdomain.assumeRoleConditionsHold is the evaluator that must
// accept exactly this key for this action — the two lists must never drift apart, or
// a stored condition becomes a security control nothing enforces.
const conditionKeySourceAccount = "aws:SourceAccount"

// validateRoleTrustPolicy checks a trust policy that a caller writes to a role.
func validateRoleTrustPolicy(docJSON string) error {
	doc, err := ValidateTrustPolicyDocument(docJSON)
	if err != nil {
		return err
	}
	return CheckTrustPolicySharedIssuers(doc)
}

// ValidateTrustPolicyDocument parses and validates an AssumeRolePolicyDocument JSON string.
// Rejects NotPrincipal and NotAction at write time. Condition blocks are accepted only on the
// two actions STS evaluates conditions for — any wider shape would be silently ignored at runtime.
func ValidateTrustPolicyDocument(docJSON string) (*TrustPolicyDocument, error) {
	if len(docJSON) > maxTrustPolicyDocumentSize {
		return nil, fmt.Errorf("trust policy exceeds maximum size of %d bytes", maxTrustPolicyDocumentSize)
	}

	var doc TrustPolicyDocument
	if err := json.Unmarshal([]byte(docJSON), &doc); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	if doc.Version != "2012-10-17" {
		return nil, fmt.Errorf("unsupported trust policy version: %q", doc.Version)
	}

	if len(doc.Statement) == 0 {
		return nil, fmt.Errorf("trust policy must contain at least one statement")
	}

	for i, stmt := range doc.Statement {
		if stmt.Effect != PolicyEffectAllow && stmt.Effect != PolicyEffectDeny {
			return nil, fmt.Errorf("statement %d: Effect must be Allow or Deny, got %q", i, stmt.Effect)
		}
		if !isRawJSONNonEmpty(stmt.Principal) {
			return nil, fmt.Errorf("statement %d: Principal is required", i)
		}
		if len(stmt.Action) == 0 {
			return nil, fmt.Errorf("statement %d: Action is required", i)
		}
		for j, a := range stmt.Action {
			if a == "" {
				return nil, fmt.Errorf("statement %d: Action element %d must not be empty", i, j)
			}
		}
		if isRawJSONNonEmpty(stmt.Condition) {
			if err := validateWebIdentityCondition(i, stmt); err != nil {
				return nil, err
			}
		}
		if isRawJSONNonEmpty(stmt.NotPrincipal) {
			return nil, fmt.Errorf("statement %d: trust policy NotPrincipal blocks are not supported in this release; use Principal with an explicit allow-list instead", i)
		}
		if len(stmt.NotAction) > 0 {
			return nil, fmt.Errorf("statement %d: trust policy NotAction blocks are not supported in this release", i)
		}
	}

	return &doc, nil
}

// validateWebIdentityCondition gates Condition blocks to the two actions STS
// evaluates conditions for: sts:AssumeRoleWithWebIdentity (StringEquals and
// StringLike, plus ForAnyValue:StringEquals on {iss}:amr) and sts:AssumeRole
// (aws:SourceAccount, StringEquals only). Other operators are rejected at write
// time — accepting a condition nothing evaluates would store a control that never fires.
func validateWebIdentityCondition(i int, stmt TrustStatement) error {
	var action string
	if len(stmt.Action) == 1 {
		action = stmt.Action[0]
	}
	if action != STSActionAssumeRoleWithWebIdentity && action != stsActionAssumeRole {
		return fmt.Errorf("statement %d: trust policy Condition blocks are only supported on statements whose Action is exactly [%q] or [%q]; v1 does not evaluate conditions for other actions", i, STSActionAssumeRoleWithWebIdentity, stsActionAssumeRole)
	}

	var ops map[string]map[string]json.RawMessage
	if err := json.Unmarshal(stmt.Condition, &ops); err != nil {
		return fmt.Errorf("statement %d: Condition must be a JSON object of operator to key/value: %w", i, err)
	}

	if action == STSActionAssumeRoleWithWebIdentity {
		for op, keys := range ops {
			switch {
			case op == "StringEquals" || op == "StringLike":
			case op == ConditionForAnyValueStringEquals && MethodConditions:
				if err := validateMethodCondition(stmt, keys); err != nil {
					return fmt.Errorf("statement %d: %w", i, err)
				}
			default:
				return fmt.Errorf("statement %d: Condition operator %q on action %q is not supported in this release; supported operators are %s", i, op, action, webIdentityOperators)
			}
		}
		return nil
	}

	// action == stsActionAssumeRole: the evaluator (stsdomain.assumeRoleConditionsHold)
	// enforces only aws:SourceAccount under StringEquals; name the offending
	// operator, key and action rather than a bare "malformed" refusal.
	for op, keys := range ops {
		if op != "StringEquals" {
			return fmt.Errorf("statement %d: Condition operator %q on key %q for action %q is not supported in this release; only StringEquals is supported", i, op, conditionKeysJoined(keys), action)
		}
		for key := range keys {
			if key != conditionKeySourceAccount {
				return fmt.Errorf("statement %d: Condition key %q with operator %q for action %q is not supported in this release; only %q is supported — see docs/specs/platform/rfc0-7_aws-divergence.md", i, key, op, action, conditionKeySourceAccount)
			}
		}
	}
	return nil
}

// conditionKeysJoined names the keys under a rejected operator so the error
// message identifies what was written, not just that the operator is wrong.
func conditionKeysJoined(keys map[string]json.RawMessage) string {
	names := slices.Sorted(maps.Keys(keys))
	return strings.Join(names, ", ")
}

// dropEmptyPrincipalLists removes principal types whose value is an empty list
// ("AWS": []), as AWS does when it stores a trust policy. A document with nothing
// to drop, or whose Principal would be left empty, is returned unchanged.
func dropEmptyPrincipalLists(docJSON string) string {
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(docJSON))
	dec.UseNumber()
	if dec.Decode(&doc) != nil {
		return docJSON
	}
	stmts, _ := doc["Statement"].([]any)
	changed := false
	for _, s := range stmts {
		stmt, _ := s.(map[string]any)
		principal, ok := stmt["Principal"].(map[string]any)
		if !ok {
			continue
		}
		kept := maps.Clone(principal)
		maps.DeleteFunc(kept, func(_ string, v any) bool {
			list, isList := v.([]any)
			return isList && len(list) == 0
		})
		if len(kept) == len(principal) || len(kept) == 0 {
			continue
		}
		stmt["Principal"] = kept
		changed = true
	}
	if !changed {
		return docJSON
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return docJSON
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// isRawJSONNonEmpty reports whether a json.RawMessage carries a meaningful value.
// Whitespace, null, and empty object/array all count as empty.
func isRawJSONNonEmpty(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "{}", "[]":
		return false
	default:
		return true
	}
}
