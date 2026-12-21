package iam

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	iamarn "github.com/mulgadc/bluebottle/pkg/auth"
	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awscredentials "github.com/mulgadc/spinifex/spinifex/foundation/aws/credentials"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/migrate"
)

const (
	KVBucketUsers            = "spinifex-iam-users"
	KVBucketAccessKeys       = "spinifex-iam-access-keys"
	KVBucketPolicies         = "spinifex-iam-policies"
	KVBucketAccounts         = "spinifex-accounts"
	KVBucketAccountCounter   = "spinifex-account-counter"
	KVBucketRoles            = "spinifex-iam-roles"
	KVBucketInstanceProfiles = "spinifex-iam-instance-profiles"
	KVBucketGroups           = "spinifex-iam-groups"

	KVBucketUsersVersion            = 1
	KVBucketAccessKeysVersion       = 1
	KVBucketPoliciesVersion         = 1
	KVBucketAccountsVersion         = 1
	KVBucketAccountCounterVersion   = 1
	KVBucketRolesVersion            = 1
	KVBucketInstanceProfilesVersion = 1
	KVBucketGroupsVersion           = 1

	maxAccessKeysPerUser = 2
	maxTagsPerResource   = 50
	maxTagKeyLength      = 128
	maxTagValueLength    = 256
	maxDescriptionLength = 1000

	// LongLivedAccessKeyIDPrefix is the AWS-defined prefix for long-lived IAM access keys.
	// The access-keys bucket rejects writes with any other prefix to prevent silent privilege escalation.
	LongLivedAccessKeyIDPrefix = "AKIA"
)

// putAccessKey writes an access-key record after enforcing the AKIA-prefix
// invariant. All writers to accessKeysBucket MUST go through this helper.
func (s *IAMServiceImpl) putAccessKey(ctx context.Context, accessKeyID string, data []byte) error {
	if !strings.HasPrefix(accessKeyID, LongLivedAccessKeyIDPrefix) {
		return fmt.Errorf("access key ID must start with %q, got %q",
			LongLivedAccessKeyIDPrefix, accessKeyID)
	}
	if _, err := s.accessKeysBucket.Put(ctx, accessKeyID, data); err != nil {
		return err
	}
	return nil
}

// createAccessKey writes an access-key record with CAS semantics (fails if the
// key already exists). Enforces the AKIA-prefix invariant.
func (s *IAMServiceImpl) createAccessKey(ctx context.Context, accessKeyID string, data []byte) error {
	if !strings.HasPrefix(accessKeyID, LongLivedAccessKeyIDPrefix) {
		return fmt.Errorf("access key ID must start with %q, got %q",
			LongLivedAccessKeyIDPrefix, accessKeyID)
	}
	if _, err := s.accessKeysBucket.Create(ctx, accessKeyID, data); err != nil {
		return err
	}
	return nil
}

// IAMServiceImpl implements IAM operations using NATS JetStream KV.
//
// IAMService carries no context: the gateway calls it in-process and vpcd over
// NATS, and neither boundary passes one through. Each exported method therefore
// binds context.Background() for its KV work, which leaves the jetstream
// package's own 5s API timeout in force — the same wait the legacy KV API
// applied. Every helper below it takes the context as its leading parameter, so
// the day the contract gains one only those binding lines change.
type IAMServiceImpl struct {
	js                     jetstream.JetStream
	natsConn               *nats.Conn
	usersBucket            jetstream.KeyValue
	accessKeysBucket       jetstream.KeyValue
	policiesBucket         jetstream.KeyValue
	accountsBucket         jetstream.KeyValue
	accountCounterBucket   jetstream.KeyValue
	rolesBucket            jetstream.KeyValue
	instanceProfilesBucket jetstream.KeyValue
	groupsBucket           jetstream.KeyValue
	key                    *masterkey.Key
	sessionRevoker         SessionRevoker
	recordLocks            recordLocks
	localOIDC              LocalOIDC
	externalOIDC           ExternalOIDCResolver
}

var _ IAMService = (*IAMServiceImpl)(nil)

// SessionRevoker removes the STS session credentials bound to a deleted user or
// role. STS implements it; IAM cannot import STS, so the gateway installs it.
type SessionRevoker interface {
	RevokeUserSessions(ctx context.Context, accountID, userName, userID string) (int, error)
	RevokeRoleSessions(ctx context.Context, accountID, roleARN, roleID string) (int, error)
}

// SetSessionRevoker installs the revoker DeleteUser and DeleteRole call once the
// principal record is gone. Must be called before the service handles requests.
func (s *IAMServiceImpl) SetSessionRevoker(r SessionRevoker) {
	s.sessionRevoker = r
}

// NewIAMServiceImpl creates a new IAM service backed by NATS JetStream KV.
// The context bounds bucket creation and the schema migrations only.
func NewIAMServiceImpl(ctx context.Context, natsConn *nats.Conn, masterKey []byte) (*IAMServiceImpl, error) {
	if builtinManagedPolicyParseErr != nil {
		return nil, fmt.Errorf("init builtin managed policies: %w", builtinManagedPolicyParseErr)
	}
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("master key must be 32 bytes, got %d", len(masterKey))
	}

	js, err := jetstream.New(natsConn)
	if err != nil {
		return nil, fmt.Errorf("get JetStream context: %w", err)
	}

	usersBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketUsers, 10)
	if err != nil {
		return nil, fmt.Errorf("init users bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketUsers, usersBucket, KVBucketUsersVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketUsers, err)
	}

	accessKeysBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketAccessKeys, 5)
	if err != nil {
		return nil, fmt.Errorf("init access keys bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketAccessKeys, accessKeysBucket, KVBucketAccessKeysVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketAccessKeys, err)
	}

	policiesBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketPolicies, 10)
	if err != nil {
		return nil, fmt.Errorf("init policies bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketPolicies, policiesBucket, KVBucketPoliciesVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketPolicies, err)
	}

	accountsBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketAccounts, 5)
	if err != nil {
		return nil, fmt.Errorf("init accounts bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketAccounts, accountsBucket, KVBucketAccountsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketAccounts, err)
	}

	accountCounterBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketAccountCounter, 5)
	if err != nil {
		return nil, fmt.Errorf("init account counter bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketAccountCounter, accountCounterBucket, KVBucketAccountCounterVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketAccountCounter, err)
	}

	rolesBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketRoles, 10)
	if err != nil {
		return nil, fmt.Errorf("init roles bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketRoles, rolesBucket, KVBucketRolesVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketRoles, err)
	}

	instanceProfilesBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketInstanceProfiles, 10)
	if err != nil {
		return nil, fmt.Errorf("init instance profiles bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketInstanceProfiles, instanceProfilesBucket, KVBucketInstanceProfilesVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketInstanceProfiles, err)
	}

	groupsBucket, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketGroups, 10)
	if err != nil {
		return nil, fmt.Errorf("init groups bucket: %w", err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketGroups, groupsBucket, KVBucketGroupsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketGroups, err)
	}

	key, err := masterkey.New(masterKey)
	if err != nil {
		return nil, fmt.Errorf("init master key: %w", err)
	}

	slog.Info("IAM service initialized",
		"users_bucket", KVBucketUsers,
		"access_keys_bucket", KVBucketAccessKeys,
		"policies_bucket", KVBucketPolicies,
		"accounts_bucket", KVBucketAccounts,
		"roles_bucket", KVBucketRoles,
		"instance_profiles_bucket", KVBucketInstanceProfiles,
		"groups_bucket", KVBucketGroups)

	return &IAMServiceImpl{
		js:                     js,
		natsConn:               natsConn,
		usersBucket:            usersBucket,
		accessKeysBucket:       accessKeysBucket,
		policiesBucket:         policiesBucket,
		accountsBucket:         accountsBucket,
		accountCounterBucket:   accountCounterBucket,
		rolesBucket:            rolesBucket,
		instanceProfilesBucket: instanceProfilesBucket,
		groupsBucket:           groupsBucket,
		key:                    key,
	}, nil
}

// copyTags converts SDK IAM tags, already checked by validateTags, into the
// stored Tag slice. Returns a non-nil (possibly empty) slice.
func copyTags(tags []*iam.Tag) []Tag {
	out := make([]Tag, 0, len(tags))
	for _, tag := range tags {
		out = append(out, Tag{Key: *tag.Key, Value: *tag.Value})
	}
	return out
}

// tagsToSDK converts stored Tags into the SDK shape.
func tagsToSDK(tags []Tag) []*iam.Tag {
	if len(tags) == 0 {
		return nil
	}
	out := make([]*iam.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, &iam.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}

// Tag key and value patterns from the IAM model, as AWS enforces them.
var (
	tagKeyPattern   = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]+$`)
	tagValuePattern = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)
)

// keyCase is how a resource type compares tag keys: AWS ignores case on users
// and roles, and matches exactly on policies, instance profiles and OIDC
// providers.
type keyCase bool

const (
	exactKeys  keyCase = false
	foldedKeys keyCase = true
)

func (c keyCase) norm(key string) string {
	if c == foldedKeys {
		return strings.ToLower(key)
	}
	return key
}

// validateTags enforces the AWS IAM tag limits on request input: the model's
// list length and its null, length (in characters) and pattern constraints on
// every key and value, then no reserved aws: prefix and no duplicate keys as
// keys compares them.
func validateTags(tags []*iam.Tag, keys keyCase) error {
	var violations []string
	if len(tags) > maxTagsPerResource {
		violations = append(violations, fmt.Sprintf("Value at 'tags' failed to satisfy constraint: Member must have length less than or equal to %d", maxTagsPerResource))
	}
	for i, tag := range tags {
		field := fmt.Sprintf("tags.%d.member", i+1)
		if tag == nil {
			tag = &iam.Tag{}
		}
		violations = append(violations, tagMemberViolations(field+".key", tag.Key, 1, maxTagKeyLength, tagKeyPattern)...)
		violations = append(violations, tagMemberViolations(field+".value", tag.Value, 0, maxTagValueLength, tagValuePattern)...)
	}
	if err := validationError(violations); err != nil {
		return err
	}
	for _, tag := range tags {
		if strings.HasPrefix(strings.ToLower(*tag.Key), "aws:") {
			return awserrors.Errorf(awserrors.ErrorIAMInvalidInput, "Tag keys beginning with aws: are reserved for system use.")
		}
	}
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		key := keys.norm(*tag.Key)
		if _, dup := seen[key]; dup {
			return awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
				"Duplicate tag keys found. Please note that Tag keys are case insensitive.")
		}
		seen[key] = struct{}{}
	}
	return nil
}

// validateTagKeys enforces the model constraints on an untag request's key
// list. AWS reports every bad key as one violation of the list.
func validateTagKeys(keys []*string) error {
	var violations []string
	if len(keys) > maxTagsPerResource {
		violations = append(violations, fmt.Sprintf("Value at 'tagKeys' failed to satisfy constraint: Member must have length less than or equal to %d", maxTagsPerResource))
	}
	for _, key := range keys {
		if key == nil || len(tagMemberViolations("", key, 1, maxTagKeyLength, tagKeyPattern)) > 0 {
			violations = append(violations, fmt.Sprintf("Value at 'tagKeys' failed to satisfy constraint: Member must satisfy constraint: "+
				"[Member must have length less than or equal to %d, Member must have length greater than or equal to 1, "+
				"Member must satisfy regular expression pattern: %s, Member must not be null]", maxTagKeyLength, modelPattern(tagKeyPattern)))
			break
		}
	}
	return validationError(violations)
}

// validationError renders model-constraint violations as the single
// ValidationError AWS returns for them, or nil when there are none.
func validationError(violations []string) error {
	if len(violations) == 0 {
		return nil
	}
	noun := "errors"
	if len(violations) == 1 {
		noun = "error"
	}
	return awserrors.Errorf(awserrors.ErrorValidationError,
		"%d validation %s detected: %s", len(violations), noun, strings.Join(violations, "; "))
}

// tagMemberViolations checks one tag key or value. AWS leaves the value out of
// tag violation messages, so these name only the member.
func tagMemberViolations(field string, value *string, minLen, maxLen int, pattern *regexp.Regexp) []string {
	prefix := "Value at '" + field + "' failed to satisfy constraint: Member must "
	if value == nil {
		return []string{prefix + "not be null"}
	}
	var out []string
	if n := utf8.RuneCountInString(*value); n < minLen {
		out = append(out, fmt.Sprintf("%shave length greater than or equal to %d", prefix, minLen))
	} else if n > maxLen {
		out = append(out, fmt.Sprintf("%shave length less than or equal to %d", prefix, maxLen))
	}
	if !pattern.MatchString(*value) {
		out = append(out, prefix+"satisfy regular expression pattern: "+modelPattern(pattern))
	}
	return out
}

// modelPattern renders a compiled tag pattern as the model writes it.
func modelPattern(pattern *regexp.Regexp) string {
	return strings.TrimSuffix(strings.TrimPrefix(pattern.String(), "^"), "$")
}

// mergeTags upserts add into existing by key, matching AWS semantics: a
// repeated key, as keys compares them, is overwritten in place with the new
// key's case; new keys append in input order.
func mergeTags(existing []Tag, add []*iam.Tag, keys keyCase) []Tag {
	out := slices.Clone(existing)
	for _, tag := range add {
		if tag.Key == nil {
			continue
		}
		next := Tag{Key: *tag.Key, Value: aws.StringValue(tag.Value)}
		idx := slices.IndexFunc(out, func(t Tag) bool { return keys.norm(t.Key) == keys.norm(next.Key) })
		if idx >= 0 {
			out[idx] = next
		} else {
			out = append(out, next)
		}
	}
	return out
}

// removeTagKeys drops the named keys from existing, as match compares them;
// unknown keys are silently ignored, matching AWS.
func removeTagKeys(existing []Tag, keys []*string, match keyCase) []Tag {
	drop := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k != nil {
			drop[match.norm(*k)] = struct{}{}
		}
	}
	out := make([]Tag, 0, len(existing))
	for _, t := range existing {
		if _, gone := drop[match.norm(t.Key)]; !gone {
			out = append(out, t)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// User CRUD
// ---------------------------------------------------------------------------

func (s *IAMServiceImpl) CreateUser(accountID string, input *iam.CreateUserInput) (*iam.CreateUserOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	if err := validateIAMName("userName", userName, 64); err != nil {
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

	if err := validateTags(input.Tags, foldedKeys); err != nil {
		return nil, err
	}

	userID, err := generateIAMID("AIDA")
	if err != nil {
		return nil, fmt.Errorf("generate user ID: %w", err)
	}

	kvKey := accountID + "." + userName
	user := User{
		UserName:         userName,
		UserID:           userID,
		AccountID:        accountID,
		ARN:              arn.FormatIAMPath(arn.IAMUser, accountID, path, userName),
		Path:             path,
		CreatedAt:        time.Now().UTC().Format(time.RFC3339),
		AccessKeys:       []string{},
		Tags:             copyTags(input.Tags),
		AttachedPolicies: []string{},
		Groups:           []string{},
	}

	data, err := json.Marshal(user)
	if err != nil {
		return nil, fmt.Errorf("marshal user: %w", err)
	}

	// Atomic create — fails if key already exists (race-safe)
	if _, err := s.usersBucket.Create(ctx, kvKey, data); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return nil, awserrors.Errorf(awserrors.ErrorIAMEntityAlreadyExists, "User with name %s already exists.", userName)
		}
		return nil, fmt.Errorf("store user: %w", err)
	}

	slog.Info("IAM user created", "accountID", accountID, "userName", userName, "userID", user.UserID)

	createdAt := parseCreatedAt(user.CreatedAt)
	return &iam.CreateUserOutput{
		User: &iam.User{
			UserName:   aws.String(user.UserName),
			UserId:     aws.String(user.UserID),
			Arn:        aws.String(user.ARN),
			Path:       aws.String(user.Path),
			CreateDate: aws.Time(createdAt),
			Tags:       tagsToSDK(user.Tags),
		},
	}, nil
}

func (s *IAMServiceImpl) GetUser(accountID string, input *iam.GetUserInput) (*iam.GetUserOutput, error) {
	ctx := context.Background()
	user, err := s.getUser(ctx, accountID, *input.UserName)
	if err != nil {
		return nil, err
	}

	createdAt := parseCreatedAt(user.CreatedAt)
	return &iam.GetUserOutput{
		User: &iam.User{
			UserName:   aws.String(user.UserName),
			UserId:     aws.String(user.UserID),
			Arn:        aws.String(user.ARN),
			Path:       aws.String(user.Path),
			CreateDate: aws.Time(createdAt),
			Tags:       tagsToSDK(user.Tags),
		},
	}, nil
}

func (s *IAMServiceImpl) ListUsers(accountID string, input *iam.ListUsersInput) (*iam.ListUsersOutput, error) {
	ctx := context.Background()
	keys, err := kvstore.Keys(ctx, s.usersBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return &iam.ListUsersOutput{
				Users:       []*iam.User{},
				IsTruncated: aws.Bool(false),
			}, nil
		}
		return nil, fmt.Errorf("list user keys: %w", err)
	}

	pathPrefix := "/"
	if input.PathPrefix != nil {
		pathPrefix = *input.PathPrefix
	}

	keyPrefix := accountID + "."
	// Non-nil: Users is a required member, and a nil slice marshals to no
	// element at all rather than an empty one.
	users := []*iam.User{}
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}

		entry, err := s.usersBucket.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				slog.Debug("ListUsers: user key disappeared (concurrent delete)", "key", key)
			} else {
				slog.Warn("ListUsers: failed to get user", "key", key, "err", err)
			}
			continue
		}

		var user User
		if err := json.Unmarshal(entry.Value(), &user); err != nil {
			slog.Warn("ListUsers: failed to unmarshal user", "key", key, "err", err)
			continue
		}

		if !strings.HasPrefix(user.Path, pathPrefix) {
			continue
		}

		createdAt := parseCreatedAt(user.CreatedAt)
		users = append(users, &iam.User{
			UserName:   aws.String(user.UserName),
			UserId:     aws.String(user.UserID),
			Arn:        aws.String(user.ARN),
			Path:       aws.String(user.Path),
			CreateDate: aws.Time(createdAt),
		})
	}

	return &iam.ListUsersOutput{
		Users:       users,
		IsTruncated: aws.Bool(false),
	}, nil
}

func (s *IAMServiceImpl) DeleteUser(accountID string, input *iam.DeleteUserInput) (*iam.DeleteUserOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	kvKey := accountID + "." + userName

	user, err := s.getUser(ctx, accountID, userName)
	if err != nil {
		return nil, err
	}

	// A key ID with no key entry is invisible to ListAccessKeys, so it must not
	// block the delete either; removing the user record drops it.
	for _, keyID := range user.AccessKeys {
		if _, err := s.accessKeysBucket.Get(ctx, keyID); err == nil {
			return nil, awserrors.Errorf(awserrors.ErrorIAMDeleteConflict, "Cannot delete entity, must delete access keys first.")
		} else if !errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, fmt.Errorf("get access key: %w", err)
		}
		slog.Warn("DeleteUser: ignoring access key ID with no key entry",
			"accountID", accountID, "userName", userName, "accessKeyID", keyID)
	}
	if len(user.AttachedPolicies) > 0 {
		return nil, errDetachPoliciesFirst
	}
	for _, groupName := range user.Groups {
		if _, err := s.getGroup(ctx, accountID, groupName); err == nil {
			return nil, awserrors.Errorf(awserrors.ErrorIAMDeleteConflict, "Cannot delete entity, must remove users from group first.")
		} else if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorIAMNoSuchEntity {
			return nil, fmt.Errorf("get group: %w", err)
		}
		slog.Warn("DeleteUser: ignoring group name with no group record",
			"accountID", accountID, "userName", userName, "groupName", groupName)
	}
	if len(user.InlinePolicies) > 0 {
		return nil, errDeletePoliciesFirst
	}

	if err := s.usersBucket.Delete(ctx, kvKey); err != nil {
		return nil, fmt.Errorf("delete user: %w", err)
	}

	slog.Info("IAM user deleted", "accountID", accountID, "userName", userName)

	// Revoked after the delete so a racing mint either writes before the scan or
	// fails to resolve the user. A failure keeps the delete; the janitor retries.
	if s.sessionRevoker != nil {
		revoked, err := s.sessionRevoker.RevokeUserSessions(ctx, accountID, userName, user.UserID)
		if err != nil {
			slog.Error("Revoking deleted user's sessions failed; janitor will reap them",
				"accountID", accountID, "userName", userName, "revoked", revoked, "err", err)
		} else if revoked > 0 {
			slog.Info("Deleted user's sessions revoked",
				"accountID", accountID, "userName", userName, "revoked", revoked)
		}
	}
	return &iam.DeleteUserOutput{}, nil
}

// UpdateUser applies NewPath and NewUserName to a user. A rename moves the
// record to its new key, keeping its ID, access keys, groups and policies.
func (s *IAMServiceImpl) UpdateUser(accountID string, input *iam.UpdateUserInput) (*iam.UpdateUserOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	if input.NewUserName != nil {
		if err := validateIAMName("newUserName", *input.NewUserName, 64); err != nil {
			return nil, err
		}
	}
	if input.NewPath != nil {
		if err := validatePath(*input.NewPath); err != nil {
			return nil, err
		}
	}

	newName := aws.StringValue(input.NewUserName)
	var err error
	if newName == "" || newName == userName {
		err = s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
			if input.NewPath == nil || *input.NewPath == u.Path {
				return false, nil
			}
			u.Path = *input.NewPath
			u.ARN = arn.FormatIAMPath(arn.IAMUser, accountID, u.Path, u.UserName)
			return true, nil
		})
	} else {
		err = s.renameUser(ctx, accountID, userName, newName, input.NewPath)
	}
	if err != nil {
		return nil, err
	}

	slog.Info("IAM user updated", "accountID", accountID, "userName", userName, "newUserName", newName)
	return &iam.UpdateUserOutput{}, nil
}

// renameUser writes the user under newName and repoints its access keys before
// deleting the old record at the revision it read. A racing writer of the old
// record makes that delete fail, so the rename is undone and retried.
func (s *IAMServiceImpl) renameUser(ctx context.Context, accountID, oldName, newName string, newPath *string) error {
	oldKey, newKey := accountID+"."+oldName, accountID+"."+newName
	first, second := oldKey, newKey
	if second < first {
		first, second = second, first
	}
	defer s.recordLocks.lock("user/" + first)()
	defer s.recordLocks.lock("user/" + second)()

	for range roleCASMaxRetries {
		entry, err := s.usersBucket.Get(ctx, oldKey)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return errors.New(awserrors.ErrorIAMNoSuchEntity)
			}
			return fmt.Errorf("get user: %w", err)
		}
		var user User
		if err := json.Unmarshal(entry.Value(), &user); err != nil {
			return fmt.Errorf("unmarshal user: %w", err)
		}
		user.UserName = newName
		if newPath != nil {
			user.Path = *newPath
		}
		user.ARN = arn.FormatIAMPath(arn.IAMUser, accountID, user.Path, newName)
		data, err := json.Marshal(user)
		if err != nil {
			return fmt.Errorf("marshal user: %w", err)
		}

		newRev, err := s.usersBucket.Create(ctx, newKey, data)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyExists) {
				return errors.New(awserrors.ErrorIAMEntityAlreadyExists)
			}
			return fmt.Errorf("store renamed user: %w", err)
		}
		err = s.setAccessKeysOwner(ctx, accountID, user.AccessKeys, newName)
		if err == nil {
			err = s.usersBucket.Delete(ctx, oldKey, jetstream.LastRevision(entry.Revision()))
			if err == nil {
				return nil
			}
		}
		// A failed rollback changed state, so it must not answer the 409 that
		// says nothing changed. undoRenameUser logs the cause.
		if s.undoRenameUser(ctx, accountID, user.AccessKeys, oldName, newKey, newRev) != nil {
			return errors.New(awserrors.ErrorServerInternal)
		}
		if !errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
			return fmt.Errorf("rename user: %w", err)
		}
	}
	slog.Error("IAM user rename lost every revision race on the old record",
		"accountID", accountID, "userName", oldName, "attempts", roleCASMaxRetries)
	return errors.New(awserrors.ErrorIAMConcurrentModification)
}

// setAccessKeysOwner points each access key at userName. A listed key with no
// record is skipped, as ListAccessKeys skips it.
func (s *IAMServiceImpl) setAccessKeysOwner(ctx context.Context, accountID string, keyIDs []string, userName string) error {
	for _, keyID := range keyIDs {
		cfg := iamRecordCASConfig("access key", accountID, keyID)
		cfg.NotFound = nil
		_, err := kvstore.Update(ctx, s.accessKeysBucket, keyID, cfg, func(ak *AccessKey) (bool, error) {
			if ak.UserName == userName {
				return false, nil
			}
			ak.UserName = userName
			return true, nil
		})
		if err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
			return fmt.Errorf("repoint access key %s: %w", keyID, err)
		}
	}
	return nil
}

// undoRenameUser returns the access keys to oldName and drops the record
// written under the new name, unless a writer has changed it since. It
// returns the first step that failed.
func (s *IAMServiceImpl) undoRenameUser(ctx context.Context, accountID string, keyIDs []string, oldName, newKey string, newRev uint64) error {
	keysErr := s.setAccessKeysOwner(ctx, accountID, keyIDs, oldName)
	if keysErr != nil {
		slog.Error("Rollback failed: access keys left on renamed user", "accountID", accountID, "userName", oldName, "err", keysErr)
	}
	recordErr := s.usersBucket.Delete(ctx, newKey, jetstream.LastRevision(newRev))
	if recordErr != nil {
		slog.Error("Rollback failed: renamed user record left behind", "accountID", accountID, "userName", oldName, "key", newKey, "err", recordErr)
	}
	return cmp.Or(keysErr, recordErr)
}

// ---------------------------------------------------------------------------
// Access Key Lifecycle
// ---------------------------------------------------------------------------

func (s *IAMServiceImpl) CreateAccessKey(accountID string, input *iam.CreateAccessKeyInput) (*iam.CreateAccessKeyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName

	user, err := s.getUser(ctx, accountID, userName)
	if err != nil {
		return nil, err
	}

	if len(user.AccessKeys) >= maxAccessKeysPerUser {
		return nil, errors.New(awserrors.ErrorIAMLimitExceeded)
	}

	accessKeyID, err := generateAccessKeyID()
	if err != nil {
		return nil, fmt.Errorf("generate access key ID: %w", err)
	}
	secretAccessKey, err := awscredentials.GenerateAWSSecretKey()
	if err != nil {
		return nil, fmt.Errorf("generate secret key: %w", err)
	}

	encryptedSecret, err := s.key.EncryptBase64(secretAccessKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt secret: %w", err)
	}

	ak := AccessKey{
		AccessKeyID:     accessKeyID,
		SecretAccessKey: encryptedSecret,
		UserName:        userName,
		AccountID:       accountID,
		Status:          AccessKeyStatusActive,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	}

	akData, err := json.Marshal(ak)
	if err != nil {
		return nil, fmt.Errorf("marshal access key: %w", err)
	}

	if err := s.putAccessKey(ctx, accessKeyID, akData); err != nil {
		return nil, fmt.Errorf("store access key: %w", err)
	}

	err = s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		if len(u.AccessKeys) >= maxAccessKeysPerUser {
			return false, errors.New(awserrors.ErrorIAMLimitExceeded)
		}
		u.AccessKeys = append(u.AccessKeys, accessKeyID)
		return true, nil
	})
	if err != nil {
		if rbErr := s.accessKeysBucket.Delete(ctx, accessKeyID); rbErr != nil {
			slog.Error("Rollback failed: orphaned access key", "accessKeyID", accessKeyID, "err", rbErr)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return nil, err
	}

	slog.Info("IAM access key created", "accountID", accountID, "userName", userName, "accessKeyID", accessKeyID)

	createdAt := parseCreatedAt(ak.CreatedAt)
	return &iam.CreateAccessKeyOutput{
		AccessKey: &iam.AccessKey{
			AccessKeyId:     aws.String(accessKeyID),
			SecretAccessKey: aws.String(secretAccessKey), // plaintext — only time it's returned
			UserName:        aws.String(userName),
			Status:          aws.String(AccessKeyStatusActive),
			CreateDate:      aws.Time(createdAt),
		},
	}, nil
}

func (s *IAMServiceImpl) ListAccessKeys(accountID string, input *iam.ListAccessKeysInput) (*iam.ListAccessKeysOutput, error) {
	ctx := context.Background()
	user, err := s.getUser(ctx, accountID, *input.UserName)
	if err != nil {
		return nil, err
	}

	// Non-nil: AccessKeyMetadata is a required member, and a nil slice marshals
	// to no element at all rather than an empty one.
	metadata := []*iam.AccessKeyMetadata{}
	for _, keyID := range user.AccessKeys {
		entry, err := s.accessKeysBucket.Get(ctx, keyID)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				slog.Debug("ListAccessKeys: access key disappeared (concurrent delete)", "keyID", keyID)
			} else {
				slog.Warn("ListAccessKeys: failed to get access key", "keyID", keyID, "err", err)
			}
			continue
		}

		var ak AccessKey
		if err := json.Unmarshal(entry.Value(), &ak); err != nil {
			slog.Warn("ListAccessKeys: failed to unmarshal access key", "keyID", keyID, "err", err)
			continue
		}

		createdAt := parseCreatedAt(ak.CreatedAt)
		metadata = append(metadata, &iam.AccessKeyMetadata{
			AccessKeyId: aws.String(ak.AccessKeyID),
			UserName:    aws.String(ak.UserName),
			Status:      aws.String(ak.Status),
			CreateDate:  aws.Time(createdAt),
		})
	}

	return &iam.ListAccessKeysOutput{
		AccessKeyMetadata: metadata,
		IsTruncated:       aws.Bool(false),
	}, nil
}

func (s *IAMServiceImpl) DeleteAccessKey(accountID string, input *iam.DeleteAccessKeyInput) (*iam.DeleteAccessKeyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	accessKeyID := *input.AccessKeyId

	// Update user record first to avoid orphaning the reference on crash.
	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		idx := slices.Index(u.AccessKeys, accessKeyID)
		if idx < 0 {
			return false, awserrors.Errorf(awserrors.ErrorIAMNoSuchEntity, "The Access Key with id %s cannot be found.", accessKeyID)
		}
		u.AccessKeys = slices.Delete(u.AccessKeys, idx, idx+1)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	if err := s.accessKeysBucket.Delete(ctx, accessKeyID); err != nil {
		return nil, fmt.Errorf("delete access key: %w", err)
	}

	slog.Info("IAM access key deleted", "accountID", accountID, "userName", userName, "accessKeyID", accessKeyID)
	return &iam.DeleteAccessKeyOutput{}, nil
}

func (s *IAMServiceImpl) UpdateAccessKey(accountID string, input *iam.UpdateAccessKeyInput) (*iam.UpdateAccessKeyOutput, error) {
	ctx := context.Background()
	status := *input.Status
	if status != AccessKeyStatusActive && status != AccessKeyStatusInactive {
		// AWS lists Expired, which the v1 SDK's StatusType_Values omits.
		return nil, enumViolation("status", []string{"Expired", AccessKeyStatusActive, AccessKeyStatusInactive})
	}

	accessKeyID := *input.AccessKeyId

	entry, err := s.accessKeysBucket.Get(ctx, accessKeyID)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, errors.New(awserrors.ErrorIAMNoSuchEntity)
		}
		return nil, fmt.Errorf("get access key: %w", err)
	}

	var ak AccessKey
	if err := json.Unmarshal(entry.Value(), &ak); err != nil {
		return nil, fmt.Errorf("unmarshal access key: %w", err)
	}

	if ak.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorIAMNoSuchEntity)
	}

	ak.Status = status
	data, err := json.Marshal(ak)
	if err != nil {
		return nil, fmt.Errorf("marshal access key: %w", err)
	}

	if err := s.putAccessKey(ctx, accessKeyID, data); err != nil {
		return nil, fmt.Errorf("update access key: %w", err)
	}

	slog.Info("IAM access key updated", "accountID", accountID, "accessKeyID", accessKeyID, "status", status)
	return &iam.UpdateAccessKeyOutput{}, nil
}

// ---------------------------------------------------------------------------
// Auth (internal — used by SigV4 middleware and bootstrap)
// ---------------------------------------------------------------------------

// LookupAccessKey retrieves an access key by its ID. Returns the full record
// including the encrypted secret, for use by the SigV4 middleware.
func (s *IAMServiceImpl) LookupAccessKey(accessKeyID string) (*AccessKey, error) {
	ctx := context.Background()
	entry, err := s.accessKeysBucket.Get(ctx, accessKeyID)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, errors.New(awserrors.ErrorIAMNoSuchEntity)
		}
		return nil, fmt.Errorf("lookup access key: %w", err)
	}

	var ak AccessKey
	if err := json.Unmarshal(entry.Value(), &ak); err != nil {
		return nil, fmt.Errorf("unmarshal access key: %w", err)
	}
	return &ak, nil
}

// DecryptSecret decrypts a base64-encoded AES-256-GCM ciphertext using the
// master key loaded at startup.
func (s *IAMServiceImpl) DecryptSecret(ciphertext string) (string, error) {
	return s.key.DecryptBase64(ciphertext)
}

// EncryptSecret encrypts plaintext to a base64-encoded AES-256-GCM ciphertext
// using the same master key DecryptSecret reads, so a value it produces is
// storable anywhere an access-key secret already is.
func (s *IAMServiceImpl) EncryptSecret(plaintext string) (string, error) {
	return s.key.EncryptBase64(plaintext)
}

// SeedBootstrap seeds the system root user and optional admin account into NATS KV.
// Uses conditional create for multi-node safety; first node wins, others skip silently.
func (s *IAMServiceImpl) SeedBootstrap(data *BootstrapData) error {
	ctx := context.Background()
	// --- Seed system account (000000000000) ---
	systemAccount := Account{
		AccountID:   awsidentifiers.GlobalAccountID,
		AccountName: "system",
		Status:      AccountStatusActive,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	accountData, err := json.Marshal(systemAccount)
	if err != nil {
		return fmt.Errorf("marshal system account: %w", err)
	}
	if _, err := s.accountsBucket.Create(ctx, awsidentifiers.GlobalAccountID, accountData); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("seed system account: %w", err)
	}

	kvKey := awsidentifiers.GlobalAccountID + ".root"
	rootUser := User{
		UserName:         "root",
		UserID:           "AIDAAAAAAAAAAAAAAAAA",
		AccountID:        awsidentifiers.GlobalAccountID,
		ARN:              arn.FormatIAMRoot(awsidentifiers.GlobalAccountID),
		Path:             "/",
		CreatedAt:        time.Now().UTC().Format(time.RFC3339),
		AccessKeys:       []string{data.AccessKeyID},
		Tags:             []Tag{},
		AttachedPolicies: []string{},
		Groups:           []string{},
	}

	userData, err := json.Marshal(rootUser)
	if err != nil {
		return fmt.Errorf("marshal root user: %w", err)
	}

	// Conditional create — fails if key already exists (another node seeded first)
	_, err = s.usersBucket.Create(ctx, kvKey, userData)
	if errors.Is(err, jetstream.ErrKeyExists) {
		slog.Info("Root user already seeded by another node, skipping")
	} else if err != nil {
		return fmt.Errorf("seed root user: %w", err)
	}

	// Create access key entry (also conditional)
	ak := AccessKey{
		AccessKeyID:     data.AccessKeyID,
		SecretAccessKey: data.EncryptedSecret,
		UserName:        "root",
		AccountID:       awsidentifiers.GlobalAccountID,
		Status:          AccessKeyStatusActive,
		CreatedAt:       rootUser.CreatedAt,
	}

	akData, err := json.Marshal(ak)
	if err != nil {
		return fmt.Errorf("marshal root access key: %w", err)
	}

	err = s.createAccessKey(ctx, data.AccessKeyID, akData)
	if errors.Is(err, jetstream.ErrKeyExists) {
		slog.Info("Root access key already seeded by another node, skipping")
	} else if err != nil {
		return fmt.Errorf("seed root access key: %w", err)
	} else {
		slog.Info("System root user seeded", "accountID", awsidentifiers.GlobalAccountID, "accessKeyID", data.AccessKeyID)
	}

	// --- Seed admin account (000000000001) if present ---
	if data.Admin != nil && data.Admin.AccessKeyID == "" {
		// An admin block carrying no access key cannot be seeded, and returning an
		// error here takes the gateway down for as long as the file stays on disk —
		// it is read again on every restart, so the node never recovers on its own.
		// A node serving the API without the operator account is a problem someone
		// can fix; one that will not start is not.
		slog.Error("bootstrap admin block has no access key, skipping admin seeding",
			"accountID", data.Admin.AccountID,
			"hint", "re-run `spx admin init` on the first node to reissue admin credentials")
	} else if data.Admin != nil {
		if err := s.seedAdminAccount(ctx, data.Admin); err != nil {
			return fmt.Errorf("seed admin account: %w", err)
		}
	}

	return nil
}

// seedAdminAccount creates the default admin account, user, access key,
// AdministratorAccess policy, and sets the account counter to 2.
func (s *IAMServiceImpl) seedAdminAccount(ctx context.Context, admin *AdminBootstrapData) error {
	now := time.Now().UTC().Format(time.RFC3339)

	// Create admin account record
	account := Account{
		AccountID:   admin.AccountID,
		AccountName: admin.AccountName,
		Status:      AccountStatusActive,
		CreatedAt:   now,
	}
	accountData, err := json.Marshal(account)
	if err != nil {
		return fmt.Errorf("marshal admin account: %w", err)
	}
	if _, err := s.accountsBucket.Create(ctx, admin.AccountID, accountData); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("store admin account: %w", err)
	}

	// Set account counter to 2 so next CreateAccount gets 000000000002
	if _, err := s.accountCounterBucket.Create(ctx, "next_id", []byte("2")); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("seed account counter: %w", err)
	}

	// Create AdministratorAccess policy
	policyARN := arn.FormatIAMPath(arn.IAMPolicy, admin.AccountID, "/", "AdministratorAccess")
	policyDoc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	policyID, err := generateIAMID("ANPA")
	if err != nil {
		return fmt.Errorf("generate policy ID: %w", err)
	}
	policy := Policy{
		PolicyName:     "AdministratorAccess",
		PolicyID:       policyID,
		ARN:            policyARN,
		Path:           "/",
		Description:    "Full administrator access",
		PolicyDocument: policyDoc,
		CreatedAt:      now,
		DefaultVersion: "v1",
		Tags:           []Tag{},
	}
	policyData, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("marshal admin policy: %w", err)
	}
	policyKVKey := admin.AccountID + ".AdministratorAccess"
	if _, err := s.policiesBucket.Create(ctx, policyKVKey, policyData); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("store admin policy: %w", err)
	}

	// Create admin user (with policy already attached)
	adminUserID, err := generateIAMID("AIDA")
	if err != nil {
		return fmt.Errorf("generate admin user ID: %w", err)
	}
	kvKey := admin.AccountID + "." + admin.UserName
	adminUser := User{
		UserName:         admin.UserName,
		UserID:           adminUserID,
		AccountID:        admin.AccountID,
		ARN:              arn.FormatIAMPath(arn.IAMUser, admin.AccountID, "/", admin.UserName),
		Path:             "/",
		CreatedAt:        now,
		AccessKeys:       []string{admin.AccessKeyID},
		Tags:             []Tag{},
		AttachedPolicies: []string{policyARN},
		Groups:           []string{},
	}

	userData, err := json.Marshal(adminUser)
	if err != nil {
		return fmt.Errorf("marshal admin user: %w", err)
	}
	if _, err := s.usersBucket.Create(ctx, kvKey, userData); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("store admin user: %w", err)
	}

	// Create admin access key
	ak := AccessKey{
		AccessKeyID:     admin.AccessKeyID,
		SecretAccessKey: admin.EncryptedSecret,
		UserName:        admin.UserName,
		AccountID:       admin.AccountID,
		Status:          AccessKeyStatusActive,
		CreatedAt:       now,
	}
	akData, err := json.Marshal(ak)
	if err != nil {
		return fmt.Errorf("marshal admin access key: %w", err)
	}
	if err := s.createAccessKey(ctx, admin.AccessKeyID, akData); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("store admin access key: %w", err)
	}

	slog.Info("Admin account seeded", "accountID", admin.AccountID, "userName", admin.UserName, "accessKeyID", admin.AccessKeyID)

	// Publish account creation event so the daemon creates a default VPC for
	// this account. Without this, the admin account has no default VPC/subnet
	// and the user must create one manually.
	if s.natsConn != nil {
		evt, err := json.Marshal(struct {
			AccountID   string `json:"account_id"`
			AccountName string `json:"account_name"`
		}{AccountID: admin.AccountID, AccountName: admin.AccountName})
		if err != nil {
			slog.Warn("Failed to marshal account creation event", "accountID", admin.AccountID, "error", err)
			return nil
		}
		if err := s.natsConn.Publish("iam.account.created", evt); err != nil {
			slog.Warn("Failed to publish account creation event for admin account", "accountID", admin.AccountID, "error", err)
		}
	}

	return nil
}

// IsEmpty returns true if the users bucket has no entries.
func (s *IAMServiceImpl) IsEmpty() (bool, error) {
	ctx := context.Background()
	keys, err := kvstore.Keys(ctx, s.usersBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return true, nil
		}
		return false, fmt.Errorf("check users bucket: %w", err)
	}
	for _, key := range keys {
		if key != kvstore.VersionKey {
			return false, nil
		}
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// Account Operations
// ---------------------------------------------------------------------------

// CreateAccount creates a new account with a sequentially assigned 12-digit ID using a CAS loop.
func (s *IAMServiceImpl) CreateAccount(name string) (*Account, error) {
	ctx := context.Background()
	if name == "" {
		return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput, "The account name must not be empty.")
	}

	var accountID string
	for {
		entry, err := s.accountCounterBucket.Get(ctx, "next_id")
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			// First account ever; 000000000000 is the global account.
			accountID = fmt.Sprintf("%012d", 1)
			if _, err := s.accountCounterBucket.Create(ctx, "next_id", []byte("2")); err != nil {
				if errors.Is(err, jetstream.ErrKeyExists) {
					continue // Another node raced us, retry
				}
				return nil, fmt.Errorf("init account counter: %w", err)
			}
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read account counter: %w", err)
		}

		nextID, err := strconv.ParseInt(string(entry.Value()), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse account counter: %w", err)
		}
		accountID = fmt.Sprintf("%012d", nextID)

		newVal := []byte(strconv.FormatInt(nextID+1, 10))
		if _, err := s.accountCounterBucket.Update(ctx, "next_id", newVal, entry.Revision()); err != nil {
			if errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
				continue // CAS conflict, retry
			}
			return nil, fmt.Errorf("update account counter: %w", err)
		}
		break
	}

	account := Account{
		AccountID:   accountID,
		AccountName: name,
		Status:      AccountStatusActive,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
	}

	data, err := json.Marshal(account)
	if err != nil {
		return nil, fmt.Errorf("marshal account: %w", err)
	}

	if _, err := s.accountsBucket.Create(ctx, accountID, data); err != nil {
		return nil, fmt.Errorf("store account: %w", err)
	}

	slog.Info("Account created", "accountID", accountID, "name", name)

	if s.natsConn != nil {
		evt, err := json.Marshal(struct {
			AccountID   string `json:"account_id"`
			AccountName string `json:"account_name"`
		}{AccountID: accountID, AccountName: name})
		if err != nil {
			slog.Error("Failed to marshal account creation event", "accountID", accountID, "error", err)
		} else if err := s.natsConn.Publish("iam.account.created", evt); err != nil {
			slog.Error("Failed to publish account creation event", "accountID", accountID, "error", err)
		}
	}

	return &account, nil
}

// GetAccount retrieves an account by its 12-digit ID.
func (s *IAMServiceImpl) GetAccount(accountID string) (*Account, error) {
	ctx := context.Background()
	entry, err := s.accountsBucket.Get(ctx, accountID)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, errors.New(awserrors.ErrorIAMNoSuchEntity)
		}
		return nil, fmt.Errorf("get account: %w", err)
	}

	var account Account
	if err := json.Unmarshal(entry.Value(), &account); err != nil {
		return nil, fmt.Errorf("unmarshal account: %w", err)
	}
	return &account, nil
}

// ListAccounts returns all accounts.
func (s *IAMServiceImpl) ListAccounts() ([]*Account, error) {
	ctx := context.Background()
	keys, err := kvstore.Keys(ctx, s.accountsBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return []*Account{}, nil
		}
		return nil, fmt.Errorf("list account keys: %w", err)
	}

	accounts := make([]*Account, 0, len(keys))
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		entry, err := s.accountsBucket.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return nil, fmt.Errorf("get account %s: %w", key, err)
		}

		var account Account
		if err := json.Unmarshal(entry.Value(), &account); err != nil {
			slog.Warn("ListAccounts: failed to unmarshal account", "key", key, "err", err)
			continue
		}
		accounts = append(accounts, &account)
	}
	return accounts, nil
}

// UndeletableAccountIDs are the two accounts no teardown may ever remove: the
// internal system account and the super admin. Held here rather than only in
// the caller so a new caller cannot bypass the rule by forgetting it.
var UndeletableAccountIDs = map[string]string{
	"000000000000": "system",
	"000000000001": "super admin",
}

// ErrAccountUndeletable reports a refusal to delete a protected account. It is
// deliberately distinct from a permissions error: no credential grants it.
var ErrAccountUndeletable = errors.New("account is protected and cannot be deleted")

// ErrQuiesceSuperseded reports that another deletion operation, or a holder
// with a higher fence, owns the account's termination.
var ErrQuiesceSuperseded = errors.New("account termination is owned by another operation or a newer fence")

// ErrUseQuiesceAccount reports an attempt to enter TERMINATING without an
// operation: only QuiesceAccount may, so every termination has an owner.
var ErrUseQuiesceAccount = errors.New("an account can only be set TERMINATING through QuiesceAccount")

// QuiesceAccount moves the account to TERMINATING on behalf of one deletion
// operation and returns the account's generation. It is idempotent for the
// same operation and refuses a lower fence or a different operation, so a
// superseded job holder cannot act on the account.
func (s *IAMServiceImpl) QuiesceAccount(accountID, operationID string, fence uint64) (uint64, error) {
	if operationID == "" || fence == 0 {
		return 0, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
			"QuiesceAccount needs an operation id and a fence of at least 1.")
	}
	if reason, protected := UndeletableAccountIDs[accountID]; protected {
		return 0, fmt.Errorf("%s (%s) cannot be %s: %w", accountID, reason, AccountStatusTerminating, ErrAccountUndeletable)
	}

	account, err := kvstore.Update(context.Background(), s.accountsBucket, accountID,
		kvstore.CASConfig{NotFound: errors.New(awserrors.ErrorIAMNoSuchEntity)},
		func(a *Account) (bool, error) {
			if a.Status != AccountStatusTerminating {
				a.Status = AccountStatusTerminating
				a.Generation++
				a.TerminationOp = &TerminationOp{OperationID: operationID, Fence: fence}
				return true, nil
			}
			switch current := a.TerminationOp; {
			case current == nil:
				a.TerminationOp = &TerminationOp{OperationID: operationID, Fence: fence}
				return true, nil
			case current.OperationID != operationID || fence < current.Fence:
				return false, fmt.Errorf("account %s is owned by operation %s at fence %d: %w",
					accountID, current.OperationID, current.Fence, ErrQuiesceSuperseded)
			case fence > current.Fence:
				a.TerminationOp = &TerminationOp{OperationID: operationID, Fence: fence}
				return true, nil
			}
			return false, nil
		})
	if err != nil {
		if errors.Is(err, kvstore.ErrWrite) || errors.Is(err, kvstore.ErrRead) || errors.Is(err, kvstore.ErrDecode) {
			return 0, fmt.Errorf("store account quiesce: %w", err)
		}
		return 0, err
	}

	slog.Info("Account quiesced", "accountID", accountID, "operation_id", operationID, "fence", fence, "generation", account.Generation)
	return account.Generation, nil
}

// SetAccountStatus writes a new status and returns the updated account. It
// refuses to move an account out of TERMINATING: teardown has already begun
// destroying data, so restoring service would hand back a hollowed-out account.
// The two protected accounts are never moved off ACTIVE, because control-plane
// credentials for them skip the account-admission check downstream.
func (s *IAMServiceImpl) SetAccountStatus(accountID, status string) (*Account, error) {
	switch status {
	case AccountStatusActive, AccountStatusSuspended, AccountStatusTerminating:
	default:
		return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
			"Account status %q is invalid. It must be one of %s, %s or %s.",
			status, AccountStatusActive, AccountStatusSuspended, AccountStatusTerminating)
	}

	if reason, protected := UndeletableAccountIDs[accountID]; protected && status != AccountStatusActive {
		return nil, fmt.Errorf("%s (%s) cannot be %s: %w", accountID, reason, status, ErrAccountUndeletable)
	}
	if status == AccountStatusTerminating {
		return nil, fmt.Errorf("account %s: %w", accountID, ErrUseQuiesceAccount)
	}

	account, err := kvstore.Update(context.Background(), s.accountsBucket, accountID,
		kvstore.CASConfig{NotFound: errors.New(awserrors.ErrorIAMNoSuchEntity)},
		func(a *Account) (bool, error) {
			if a.Status == AccountStatusTerminating && status != AccountStatusTerminating {
				return false, fmt.Errorf("account %s is terminating: %w", accountID, ErrAccountUndeletable)
			}
			if a.Status == status {
				return false, nil
			}
			a.Status = status
			a.Generation++
			return true, nil
		})
	if err != nil {
		if errors.Is(err, kvstore.ErrWrite) || errors.Is(err, kvstore.ErrRead) || errors.Is(err, kvstore.ErrDecode) {
			return nil, fmt.Errorf("store account status: %w", err)
		}
		return nil, err
	}

	slog.Info("Account status changed", "accountID", accountID, "status", status, "generation", account.Generation)
	return account, nil
}

// DeleteAccount removes the account record itself. It is the last step of a
// teardown and does nothing about the account's resources — a caller that has
// not emptied the account first strands every resource it owned, because the
// ownership record is what attributes them.
func (s *IAMServiceImpl) DeleteAccount(accountID, operationID string, fence uint64) error {
	if reason, protected := UndeletableAccountIDs[accountID]; protected {
		return fmt.Errorf("%s (%s): %w", accountID, reason, ErrAccountUndeletable)
	}

	ctx := context.Background()
	var account Account
	for attempt := 0; ; attempt++ {
		entry, err := s.accountsBucket.Get(ctx, accountID)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return errors.New(awserrors.ErrorIAMNoSuchEntity)
			}
			return fmt.Errorf("get account: %w", err)
		}
		account = Account{}
		if err := json.Unmarshal(entry.Value(), &account); err != nil {
			return fmt.Errorf("unmarshal account: %w", err)
		}
		if account.Status != AccountStatusTerminating {
			return fmt.Errorf("account %s is %s, not %s: %w",
				accountID, account.Status, AccountStatusTerminating, ErrAccountUndeletable)
		}
		if current := account.TerminationOp; current == nil || current.OperationID != operationID || current.Fence != fence {
			return fmt.Errorf("account %s is not terminating under operation %s at fence %d: %w",
				accountID, operationID, fence, ErrQuiesceSuperseded)
		}

		err = s.accountsBucket.Delete(ctx, accountID, jetstream.LastRevision(entry.Revision()))
		if err == nil {
			break
		}
		// The record moved between the read and the delete: re-read, and the
		// checks above decide whether this holder still owns it.
		if attempt < 3 && errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		return fmt.Errorf("delete account: %w", err)
	}
	slog.Info("Account deleted", "accountID", accountID, "name", account.AccountName, "operation_id", operationID, "fence", fence)

	if s.natsConn != nil {
		evt, err := json.Marshal(struct {
			AccountID   string `json:"account_id"`
			AccountName string `json:"account_name"`
		}{AccountID: accountID, AccountName: account.AccountName})
		if err != nil {
			slog.Error("Failed to marshal account deletion event", "accountID", accountID, "error", err)
		} else if err := s.natsConn.Publish("iam.account.deleted", evt); err != nil {
			slog.Error("Failed to publish account deletion event", "accountID", accountID, "error", err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Policy CRUD
// ---------------------------------------------------------------------------

func (s *IAMServiceImpl) CreatePolicy(accountID string, input *iam.CreatePolicyInput) (*iam.CreatePolicyOutput, error) {
	ctx := context.Background()
	policyName := *input.PolicyName
	if err := validateIAMName("policyName", policyName, 128); err != nil {
		return nil, err
	}

	kvKey := accountID + "." + policyName

	if err := validateDescription(input.Description); err != nil {
		return nil, err
	}
	path := "/"
	if input.Path != nil {
		path = *input.Path
		if err := validatePolicyPath(path); err != nil {
			return nil, err
		}
	}

	if err := checkPolicyDocumentLength(*input.PolicyDocument); err != nil {
		return nil, err
	}
	if _, err := ValidatePolicyDocument(*input.PolicyDocument); err != nil {
		return nil, awserrors.Errorf(awserrors.ErrorIAMMalformedPolicyDocument,
			"policy %q: %w", policyName, err)
	}
	if err := checkManagedPolicySize(*input.PolicyDocument); err != nil {
		return nil, err
	}

	if err := validateTags(input.Tags, exactKeys); err != nil {
		return nil, err
	}

	newPolicyID, err := generateIAMID("ANPA")
	if err != nil {
		return nil, fmt.Errorf("generate policy ID: %w", err)
	}
	policy := Policy{
		PolicyName:     policyName,
		PolicyID:       newPolicyID,
		ARN:            arn.FormatIAMPath(arn.IAMPolicy, accountID, path, policyName),
		Path:           path,
		Description:    aws.StringValue(input.Description),
		PolicyDocument: *input.PolicyDocument,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		DefaultVersion: "v1",
		Tags:           copyTags(input.Tags),
	}

	data, err := json.Marshal(policy)
	if err != nil {
		return nil, fmt.Errorf("marshal policy: %w", err)
	}

	if _, err := s.policiesBucket.Create(ctx, kvKey, data); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return nil, awserrors.Errorf(awserrors.ErrorIAMEntityAlreadyExists,
				"A policy called %s already exists. Duplicate names are not allowed.", policyName)
		}
		return nil, fmt.Errorf("store policy: %w", err)
	}

	slog.Info("IAM policy created", "accountID", accountID, "policyName", policyName, "policyID", policy.PolicyID)

	// CreatePolicy omits Description even when it was supplied.
	out := policyToSDK(&policy, 0)
	out.Tags = tagsToSDK(policy.Tags)
	return &iam.CreatePolicyOutput{Policy: out}, nil
}

func (s *IAMServiceImpl) GetPolicy(accountID string, input *iam.GetPolicyInput) (*iam.GetPolicyOutput, error) {
	ctx := context.Background()
	policy, ok := builtinManagedPolicy(*input.PolicyArn)
	if !ok {
		var err error
		if policy, err = s.getPolicyByARN(ctx, accountID, *input.PolicyArn); err != nil {
			return nil, err
		}
	}

	counts, err := s.buildAttachmentCounts(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("check policy attachments: %w", err)
	}

	out := policyToSDK(policy, counts[policy.ARN])
	out.Description = aws.String(policy.Description)
	out.Tags = tagsToSDK(policy.Tags)
	if ok {
		out.Tags = []*iam.Tag{} // AWS renders an empty Tags list for its own policies.
	}
	return &iam.GetPolicyOutput{Policy: out}, nil
}

func (s *IAMServiceImpl) ListPolicies(accountID string, input *iam.ListPoliciesInput) (*iam.ListPoliciesOutput, error) {
	ctx := context.Background()
	if err := checkEnum("scope", input.Scope, policyScopeValues); err != nil {
		return nil, err
	}
	if err := checkEnum("policyUsageFilter", input.PolicyUsageFilter, policyUsageValues); err != nil {
		return nil, err
	}
	keys, err := kvstore.Keys(ctx, s.policiesBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return &iam.ListPoliciesOutput{
				Policies:    []*iam.Policy{},
				IsTruncated: aws.Bool(false),
			}, nil
		}
		return nil, fmt.Errorf("list policy keys: %w", err)
	}

	attachCounts, err := s.buildAttachmentCounts(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("build attachment counts: %w", err)
	}

	keyPrefix := accountID + "."
	pathPrefix := aws.StringValue(input.PathPrefix)
	scope := aws.StringValue(input.Scope)
	onlyAttached := aws.BoolValue(input.OnlyAttached)
	usageFilter := aws.StringValue(input.PolicyUsageFilter)
	policies := []*iam.Policy{}
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}

		entry, err := s.policiesBucket.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				slog.Debug("ListPolicies: policy key disappeared (concurrent delete)", "key", key)
			} else {
				slog.Warn("ListPolicies: failed to get policy", "key", key, "err", err)
			}
			continue
		}

		var policy Policy
		if err := json.Unmarshal(entry.Value(), &policy); err != nil {
			slog.Warn("ListPolicies: failed to unmarshal policy", "key", key, "err", err)
			continue
		}

		if !strings.HasPrefix(policy.Path, pathPrefix) || !policyInScope(policy.ARN, scope) {
			continue
		}
		if onlyAttached && attachCounts[policy.ARN] == 0 {
			continue
		}

		// ListPolicies carries neither Tags nor Description.
		// Every managed policy can be a permissions policy, so PermissionsPolicy
		// keeps unattached ones; OnlyAttached alone filters on attachment.
		out := policyToSDK(&policy, attachCounts[policy.ARN])
		if usageFilter == iam.PolicyUsageTypePermissionsBoundary && aws.Int64Value(out.PermissionsBoundaryUsageCount) == 0 {
			continue
		}
		policies = append(policies, out)
	}

	return &iam.ListPoliciesOutput{
		Policies:    policies,
		IsTruncated: aws.Bool(false),
	}, nil
}

// policyToSDK is the field set every policy action returns. Permissions
// boundaries are rejected, so no policy is ever in use as one.
func policyToSDK(p *Policy, attachmentCount int64) *iam.Policy {
	updatedAt := p.UpdatedAt
	if updatedAt == "" {
		updatedAt = p.CreatedAt
	}
	return &iam.Policy{
		PolicyName:                    aws.String(p.PolicyName),
		PolicyId:                      aws.String(p.PolicyID),
		Arn:                           aws.String(p.ARN),
		Path:                          aws.String(p.Path),
		DefaultVersionId:              aws.String(p.DefaultVersion),
		CreateDate:                    aws.Time(parseCreatedAt(p.CreatedAt)),
		UpdateDate:                    aws.Time(parseCreatedAt(updatedAt)),
		AttachmentCount:               aws.Int64(attachmentCount),
		PermissionsBoundaryUsageCount: aws.Int64(0),
		IsAttachable:                  aws.Bool(true),
	}
}

// policyInScope applies ListPolicies' Scope: Local is customer-managed, AWS is
// arn:aws:iam::aws:policy/..., and All (or unset) keeps both.
func policyInScope(policyARN, scope string) bool {
	awsManaged := iamarn.IsAWSManagedPolicyARN(policyARN)
	switch scope {
	case iam.PolicyScopeTypeLocal:
		return !awsManaged
	case iam.PolicyScopeTypeAws:
		return awsManaged
	default:
		return true
	}
}

func (s *IAMServiceImpl) DeletePolicy(accountID string, input *iam.DeletePolicyInput) (*iam.DeletePolicyOutput, error) {
	ctx := context.Background()
	policyARN := *input.PolicyArn
	key, cfg, err := policyCASTarget(accountID, policyARN)
	if err != nil {
		return nil, err
	}

	// Revision-guarded, so a version created after the checks cannot be deleted unseen.
	policy, err := kvstore.DeleteIf(ctx, s.policiesBucket, key, cfg, func(p *Policy) error {
		if p.ARN != policyARN {
			return policyNotFound(policyARN)
		}
		if len(p.OtherVersions) > 0 {
			return awserrors.Errorf(awserrors.ErrorIAMDeleteConflict,
				"This policy has more than one version. Before you delete a policy, you must delete the policy's versions. The default version is deleted with the policy.")
		}
		counts, err := s.buildAttachmentCounts(ctx, accountID)
		if err != nil {
			return fmt.Errorf("check policy attachments: %w", err)
		}
		if counts[p.ARN] > 0 {
			return awserrors.Errorf(awserrors.ErrorIAMDeleteConflict, "Cannot delete a policy attached to entities.")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy deleted", "accountID", accountID, "policyName", policy.PolicyName)
	return &iam.DeletePolicyOutput{}, nil
}

// ListEntitiesForPolicy reports every user, role, and group that has the given
// policy attached. A customer-managed PolicyArn must resolve to a stored Policy
// record; an AWS-managed ARN (never provisioned locally, but attachable and
// stored opaquely on the principal's AttachedPolicies) is used as-is against
// the attachment traversal.
func (s *IAMServiceImpl) ListEntitiesForPolicy(accountID string, input *iam.ListEntitiesForPolicyInput) (*iam.ListEntitiesForPolicyOutput, error) {
	ctx := context.Background()
	policyARN := *input.PolicyArn

	empty := &iam.ListEntitiesForPolicyOutput{
		PolicyUsers:  make([]*iam.PolicyUser, 0),
		PolicyRoles:  make([]*iam.PolicyRole, 0),
		PolicyGroups: make([]*iam.PolicyGroup, 0),
		IsTruncated:  aws.Bool(false),
	}

	if err := checkEnum("policyUsageFilter", input.PolicyUsageFilter, policyUsageValues); err != nil {
		return nil, err
	}

	entityFilter := aws.StringValue(input.EntityFilter)
	switch entityFilter {
	case "", iam.EntityTypeUser, iam.EntityTypeRole, iam.EntityTypeGroup,
		iam.EntityTypeLocalManagedPolicy, iam.EntityTypeAwsmanagedPolicy:
		// valid
	default:
		return nil, enumViolation("entityFilter", iam.EntityType_Values())
	}

	// A customer-managed policy must exist before any filter can answer empty;
	// AWS-managed ARNs are not provisioned locally and still resolve through
	// the attachment traversal.
	if err := s.attachablePolicy(ctx, accountID, policyARN); err != nil {
		return nil, err
	}

	// Permissions boundaries are rejected outright at policy-attachment time,
	// so no entity ever uses a policy that way. The correct answer is empty.
	if aws.StringValue(input.PolicyUsageFilter) == iam.PolicyUsageTypePermissionsBoundary {
		return empty, nil
	}

	// LocalManagedPolicy/AWSManagedPolicy describe the policy's own management
	// type, not an entity kind this call returns, so no user/role/group ever
	// matches one of those two filter values.
	if entityFilter == iam.EntityTypeLocalManagedPolicy || entityFilter == iam.EntityTypeAwsmanagedPolicy {
		return empty, nil
	}

	pathPrefix := aws.StringValue(input.PathPrefix)
	if pathPrefix == "" {
		pathPrefix = "/"
	}

	attachments, err := s.buildPolicyAttachments(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("list entities for policy: %w", err)
	}

	out := empty
	for _, ref := range attachments[policyARN] {
		if !strings.HasPrefix(ref.path, pathPrefix) {
			continue
		}
		if entityFilter != "" && entityFilter != ref.kind {
			continue
		}
		switch ref.kind {
		case iam.EntityTypeUser:
			out.PolicyUsers = append(out.PolicyUsers, &iam.PolicyUser{UserId: aws.String(ref.id), UserName: aws.String(ref.name)})
		case iam.EntityTypeRole:
			out.PolicyRoles = append(out.PolicyRoles, &iam.PolicyRole{RoleId: aws.String(ref.id), RoleName: aws.String(ref.name)})
		case iam.EntityTypeGroup:
			out.PolicyGroups = append(out.PolicyGroups, &iam.PolicyGroup{GroupId: aws.String(ref.id), GroupName: aws.String(ref.name)})
		}
	}

	return out, nil
}

// ---------------------------------------------------------------------------
// Policy Attachment
// ---------------------------------------------------------------------------

func (s *IAMServiceImpl) AttachUserPolicy(accountID string, input *iam.AttachUserPolicyInput) (*iam.AttachUserPolicyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	policyARN := *input.PolicyArn

	if err := s.attachablePolicy(ctx, accountID, policyARN); err != nil {
		return nil, err
	}

	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		return attachPolicyARN(&u.AttachedPolicies, policyARN), nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy attached to user", "accountID", accountID, "userName", userName, "policyArn", policyARN)
	return &iam.AttachUserPolicyOutput{}, nil
}

func (s *IAMServiceImpl) DetachUserPolicy(accountID string, input *iam.DetachUserPolicyInput) (*iam.DetachUserPolicyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	policyARN := *input.PolicyArn

	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		return true, detachPolicyARN(&u.AttachedPolicies, policyARN)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy detached from user", "accountID", accountID, "userName", userName, "policyArn", policyARN)
	return &iam.DetachUserPolicyOutput{}, nil
}

// attachedPolicies resolves an identity's attached policy ARNs for the
// ListAttached*Policies calls, keeping those whose path starts with pathPrefix.
//
// Fails closed on an unresolvable ARN. Dropping one reports the policy as not
// attached, which no AWS response can say while the attachment is recorded, and
// leaves Delete{Role,User,Group} refusing on a field the caller has been told
// is empty.
func (s *IAMServiceImpl) attachedPolicies(ctx context.Context, accountID string, arns []string, pathPrefix string) ([]*iam.AttachedPolicy, error) {
	attached := []*iam.AttachedPolicy{}
	for _, arn := range arns {
		// AWS-managed ARNs have no KV entry; report them from the ARN itself so
		// attach/list round-trips instead of silently dropping them.
		if iamarn.IsAWSManagedPolicyARN(arn) {
			if strings.HasPrefix(policyPathFromARN(arn), pathPrefix) {
				attached = append(attached, &iam.AttachedPolicy{
					PolicyArn:  aws.String(arn),
					PolicyName: aws.String(managedPolicyNameFromARN(arn)),
				})
			}
			continue
		}
		policy, err := s.getPolicyByARN(ctx, accountID, arn)
		if err != nil {
			// DeletePolicy refuses while the policy is attached, so a recorded ARN
			// with no readable policy is a failed read or a broken invariant, never
			// a state the API can reach.
			slog.Error("attached policy could not be read",
				"accountID", accountID, "policyArn", arn, "err", err)
			return nil, fmt.Errorf("resolve attached policy %q: %w", arn, err)
		}
		if !strings.HasPrefix(policy.Path, pathPrefix) {
			continue
		}
		attached = append(attached, &iam.AttachedPolicy{
			PolicyArn:  aws.String(policy.ARN),
			PolicyName: aws.String(policy.PolicyName),
		})
	}
	return attached, nil
}

// policyPathFromARN returns the path of a policy ARN, e.g.
// arn:aws:iam::aws:policy/service-role/Name -> /service-role/.
func policyPathFromARN(arn string) string {
	_, resource, _ := strings.Cut(arn, ":policy")
	return resource[:strings.LastIndex(resource, "/")+1]
}

func (s *IAMServiceImpl) ListAttachedUserPolicies(accountID string, input *iam.ListAttachedUserPoliciesInput) (*iam.ListAttachedUserPoliciesOutput, error) {
	ctx := context.Background()
	user, err := s.getUser(ctx, accountID, *input.UserName)
	if err != nil {
		return nil, err
	}

	attached, err := s.attachedPolicies(ctx, accountID, user.AttachedPolicies, aws.StringValue(input.PathPrefix))
	if err != nil {
		return nil, err
	}

	return &iam.ListAttachedUserPoliciesOutput{
		AttachedPolicies: attached,
		IsTruncated:      aws.Bool(false),
	}, nil
}

// ---------------------------------------------------------------------------
// User inline policies
// ---------------------------------------------------------------------------

// PutUserPolicy embeds an inline policy document in a user, keyed by PolicyName.
// Idempotent upsert: a same-name policy is overwritten, mirroring AWS.
func (s *IAMServiceImpl) PutUserPolicy(accountID string, input *iam.PutUserPolicyInput) (*iam.PutUserPolicyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	policyName := *input.PolicyName
	policyDoc := *input.PolicyDocument

	if err := validateInlinePolicy("user", userName, policyName, policyDoc); err != nil {
		return nil, err
	}

	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		return true, putInlinePolicy(&u.InlinePolicies, "user", userName, userPolicySizeQuota, policyName, policyDoc)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM inline policy put on user", "accountID", accountID, "userName", userName, "policyName", policyName)
	return &iam.PutUserPolicyOutput{}, nil
}

// GetUserPolicy returns a user's inline policy document by name as a raw JSON
// string, matching the in-repo convention used by GetGroupPolicy.
func (s *IAMServiceImpl) GetUserPolicy(accountID string, input *iam.GetUserPolicyInput) (*iam.GetUserPolicyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	policyName := *input.PolicyName

	user, err := s.getUser(ctx, accountID, userName)
	if err != nil {
		return nil, err
	}

	doc, ok := user.InlinePolicies[policyName]
	if !ok {
		return nil, noSuchEntity("user policy", policyName)
	}

	return &iam.GetUserPolicyOutput{
		UserName:       aws.String(userName),
		PolicyName:     aws.String(policyName),
		PolicyDocument: aws.String(doc),
	}, nil
}

// DeleteUserPolicy removes a user's inline policy by name. A missing name
// yields NoSuchEntity, matching AWS.
func (s *IAMServiceImpl) DeleteUserPolicy(accountID string, input *iam.DeleteUserPolicyInput) (*iam.DeleteUserPolicyOutput, error) {
	ctx := context.Background()
	userName := *input.UserName
	policyName := *input.PolicyName

	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		return true, deleteInlinePolicy(u.InlinePolicies, "user policy", policyName)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM inline policy deleted from user", "accountID", accountID, "userName", userName, "policyName", policyName)
	return &iam.DeleteUserPolicyOutput{}, nil
}

// ListUserPolicies returns the names of a user's inline policies, sorted for
// deterministic output. Returns the whole list; the gateway pages it.
func (s *IAMServiceImpl) ListUserPolicies(accountID string, input *iam.ListUserPoliciesInput) (*iam.ListUserPoliciesOutput, error) {
	ctx := context.Background()
	user, err := s.getUser(ctx, accountID, *input.UserName)
	if err != nil {
		return nil, err
	}

	return &iam.ListUserPoliciesOutput{
		PolicyNames: inlinePolicyNames(user.InlinePolicies),
		IsTruncated: aws.Bool(false),
	}, nil
}

// ---------------------------------------------------------------------------
// User + policy tagging
// ---------------------------------------------------------------------------

// TagUser upserts tags on a user.
func (s *IAMServiceImpl) TagUser(accountID string, input *iam.TagUserInput) (*iam.TagUserOutput, error) {
	ctx := context.Background()
	if err := validateTags(input.Tags, foldedKeys); err != nil {
		return nil, err
	}

	userName := *input.UserName
	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		return true, applyTags(&u.Tags, input.Tags, foldedKeys)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM user tagged", "accountID", accountID, "userName", userName)
	return &iam.TagUserOutput{}, nil
}

// UntagUser removes the named tag keys from a user; unknown keys are a no-op.
func (s *IAMServiceImpl) UntagUser(accountID string, input *iam.UntagUserInput) (*iam.UntagUserOutput, error) {
	if err := validateTagKeys(input.TagKeys); err != nil {
		return nil, err
	}
	ctx := context.Background()
	userName := *input.UserName
	err := s.updateUserCAS(ctx, accountID, userName, func(u *User) (bool, error) {
		u.Tags = removeTagKeys(u.Tags, input.TagKeys, foldedKeys)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM user untagged", "accountID", accountID, "userName", userName)
	return &iam.UntagUserOutput{}, nil
}

// ListUserTags returns a user's tags, all of them; the gateway pages the list.
func (s *IAMServiceImpl) ListUserTags(accountID string, input *iam.ListUserTagsInput) (*iam.ListUserTagsOutput, error) {
	ctx := context.Background()
	user, err := s.getUser(ctx, accountID, *input.UserName)
	if err != nil {
		return nil, err
	}
	return &iam.ListUserTagsOutput{
		Tags:        tagsToSDK(user.Tags),
		IsTruncated: aws.Bool(false),
	}, nil
}

// TagPolicy upserts tags on a customer-managed policy under CAS, so a stale
// record cannot undo a concurrent change of default version.
func (s *IAMServiceImpl) TagPolicy(accountID string, input *iam.TagPolicyInput) (*iam.TagPolicyOutput, error) {
	ctx := context.Background()
	if err := validateTags(input.Tags, exactKeys); err != nil {
		return nil, err
	}

	err := s.updatePolicyCAS(ctx, accountID, *input.PolicyArn, func(policy *Policy) (bool, error) {
		return true, applyTags(&policy.Tags, input.Tags, exactKeys)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy tagged", "accountID", accountID, "policyArn", *input.PolicyArn)
	return &iam.TagPolicyOutput{}, nil
}

// UntagPolicy removes the named tag keys from a policy; unknown keys are a no-op.
func (s *IAMServiceImpl) UntagPolicy(accountID string, input *iam.UntagPolicyInput) (*iam.UntagPolicyOutput, error) {
	if err := validateTagKeys(input.TagKeys); err != nil {
		return nil, err
	}
	ctx := context.Background()
	err := s.updatePolicyCAS(ctx, accountID, *input.PolicyArn, func(policy *Policy) (bool, error) {
		policy.Tags = removeTagKeys(policy.Tags, input.TagKeys, exactKeys)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("IAM policy untagged", "accountID", accountID, "policyArn", *input.PolicyArn)
	return &iam.UntagPolicyOutput{}, nil
}

// ListPolicyTags returns a policy's tags, all of them; the gateway pages the list.
func (s *IAMServiceImpl) ListPolicyTags(accountID string, input *iam.ListPolicyTagsInput) (*iam.ListPolicyTagsOutput, error) {
	ctx := context.Background()
	policy, err := s.getPolicyByARN(ctx, accountID, *input.PolicyArn)
	if err != nil {
		return nil, err
	}
	return &iam.ListPolicyTagsOutput{
		Tags:        tagsToSDK(policy.Tags),
		IsTruncated: aws.Bool(false),
	}, nil
}

// GetUserPolicies resolves all policy documents attached to a user.
// Used internally by the gateway for policy evaluation.
func (s *IAMServiceImpl) GetUserPolicies(accountID, userName string) ([]PolicyDocument, error) {
	ctx := context.Background()
	user, err := s.getUser(ctx, accountID, userName)
	if err != nil {
		return nil, err
	}

	var docs []PolicyDocument
	// Direct user-attached managed policies.
	for _, arn := range user.AttachedPolicies {
		doc, include, err := s.resolveAttachedPolicy(ctx, accountID, arn)
		if err != nil {
			// Fail closed: unresolvable policy means we cannot make a safe access decision.
			return nil, err
		}
		if include {
			docs = append(docs, doc)
		}
	}

	// Direct user-inline policies. A malformed document fails closed so a broken
	// inline grant denies rather than silently permitting, mirroring the
	// group-inline handling below.
	for name, raw := range user.InlinePolicies {
		var doc PolicyDocument
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return nil, fmt.Errorf("parse user inline policy %s/%s: %w", userName, name, err)
		}
		docs = append(docs, doc)
	}

	// Group-inherited managed policies. A membership to a deleted group is inert
	// (AWS makes that state impossible by refusing to delete a non-empty group),
	// so a missing group is skipped with a warn and the user keeps their other
	// grants — never over-permitting. A missing/corrupt policy within a
	// resolvable group still fails closed, mirroring the direct-policy handling.
	for _, groupName := range user.Groups {
		group, err := s.getGroup(ctx, accountID, groupName)
		if err != nil {
			if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorIAMNoSuchEntity {
				slog.Warn("GetUserPolicies: member references missing group; skipping",
					"accountID", accountID, "user", userName, "group", groupName)
				continue
			}
			return nil, err // transient/corrupt → fail closed
		}
		for _, arn := range group.AttachedPolicies {
			doc, include, err := s.resolveAttachedPolicy(ctx, accountID, arn)
			if err != nil {
				return nil, err // fail closed
			}
			if include {
				docs = append(docs, doc)
			}
		}
		// Group-inherited inline policies. A malformed document within a
		// resolvable group fails closed, mirroring GetRolePolicies.
		for name, raw := range group.InlinePolicies {
			var doc PolicyDocument
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				return nil, fmt.Errorf("parse group inline policy %s/%s: %w", groupName, name, err)
			}
			docs = append(docs, doc)
		}
	}

	return docs, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func (s *IAMServiceImpl) getPolicyByARN(ctx context.Context, accountID, policyARN string) (*Policy, error) {
	var policy *Policy
	_, _, err := iamarn.ResolvePolicyARN(policyARN, func(_, policyName string) (string, error) {
		kvKey := accountID + "." + policyName
		entry, err := s.policiesBucket.Get(ctx, kvKey)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return "", policyNotFound(policyARN)
			}
			return "", fmt.Errorf("get policy: %w", err)
		}
		var p Policy
		if err := json.Unmarshal(entry.Value(), &p); err != nil {
			return "", fmt.Errorf("unmarshal policy: %w", err)
		}
		policy = &p
		return p.ARN, nil
	})
	switch {
	case errors.Is(err, iamarn.ErrInvalidPolicyARN):
		// NoSuchEntity is the response contract, so log the parse reason —
		// otherwise a malformed ARN is indistinguishable from a missing policy.
		slog.Debug("getPolicyByARN: unparseable policy ARN",
			"accountID", accountID, "policyArn", policyARN, "err", err)
		return nil, policyNotFound(policyARN)
	case errors.Is(err, iamarn.ErrPolicyARNMismatch):
		return nil, policyNotFound(policyARN)
	case err != nil:
		return nil, err
	}
	return policy, nil
}

// entityRef identifies one principal record found to have a given policy
// attached. It carries enough of the stored record to serve both attachment
// counts and ListEntitiesForPolicy without a second lookup.
type entityRef struct {
	kind string // iam.EntityTypeUser, iam.EntityTypeRole, or iam.EntityTypeGroup
	name string
	id   string
	path string
}

// attachedPrincipal is the bucket-agnostic shape buildPolicyAttachments needs
// out of a User, Role, or Group record.
type attachedPrincipal struct {
	name     string
	id       string
	path     string
	attached []string
}

// buildPolicyAttachments scans the users, roles, and groups buckets once and
// returns, for every attached policy ARN, every principal that attaches it.
// GetPolicy, ListPolicies, and DeletePolicy only need the count, but
// ListEntitiesForPolicy needs the identities, so one traversal serves both
// rather than keeping a count-only copy that would drift from this one. This
// triples an already O(principals) scan on every GetPolicy, ListPolicies, and
// DeletePolicy call; acceptable at current scale, but worth knowing about
// before assuming any of those three got slower for an unrelated reason.
func (s *IAMServiceImpl) buildPolicyAttachments(ctx context.Context, accountID string) (map[string][]entityRef, error) {
	attachments := make(map[string][]entityRef)

	scans := []struct {
		bucket jetstream.KeyValue
		kind   string
		decode func([]byte) (attachedPrincipal, error)
	}{
		{s.usersBucket, iam.EntityTypeUser, func(data []byte) (attachedPrincipal, error) {
			var u User
			err := json.Unmarshal(data, &u)
			return attachedPrincipal{name: u.UserName, id: u.UserID, path: u.Path, attached: u.AttachedPolicies}, err
		}},
		{s.rolesBucket, iam.EntityTypeRole, func(data []byte) (attachedPrincipal, error) {
			var r Role
			err := json.Unmarshal(data, &r)
			return attachedPrincipal{name: r.RoleName, id: r.RoleID, path: r.Path, attached: r.AttachedPolicies}, err
		}},
		{s.groupsBucket, iam.EntityTypeGroup, func(data []byte) (attachedPrincipal, error) {
			var g Group
			err := json.Unmarshal(data, &g)
			return attachedPrincipal{name: g.GroupName, id: g.GroupID, path: g.Path, attached: g.AttachedPolicies}, err
		}},
	}

	keyPrefix := accountID + "."
	for _, scan := range scans {
		keys, err := kvstore.Keys(ctx, scan.bucket)
		if err != nil {
			if errors.Is(err, jetstream.ErrNoKeysFound) {
				continue
			}
			return nil, fmt.Errorf("build policy attachments (%s): %w", scan.kind, err)
		}

		for _, key := range keys {
			if key == kvstore.VersionKey {
				continue
			}
			if !strings.HasPrefix(key, keyPrefix) {
				continue
			}

			entry, err := scan.bucket.Get(ctx, key)
			if err != nil {
				if errors.Is(err, jetstream.ErrKeyNotFound) {
					slog.Debug("buildPolicyAttachments: key disappeared (concurrent delete)", "kind", scan.kind, "key", key)
					continue
				}
				slog.Warn("buildPolicyAttachments: failed to get record", "kind", scan.kind, "key", key, "err", err)
				continue
			}

			principal, err := scan.decode(entry.Value())
			if err != nil {
				slog.Warn("buildPolicyAttachments: failed to unmarshal record", "kind", scan.kind, "key", key, "err", err)
				continue
			}

			for _, policyARN := range principal.attached {
				attachments[policyARN] = append(attachments[policyARN], entityRef{
					kind: scan.kind,
					name: principal.name,
					id:   principal.id,
					path: principal.path,
				})
			}
		}
	}

	return attachments, nil
}

// buildAttachmentCounts derives per-policy attachment counts from the shared
// traversal so GetPolicy, ListPolicies, and DeletePolicy don't carry their own
// copy of the count-only logic.
func (s *IAMServiceImpl) buildAttachmentCounts(ctx context.Context, accountID string) (map[string]int64, error) {
	attachments, err := s.buildPolicyAttachments(ctx, accountID)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(attachments))
	for policyARN, refs := range attachments {
		counts[policyARN] = int64(len(refs))
	}
	return counts, nil
}

// noSuchEntity is NoSuchEntity with AWS's message naming the missing user,
// role, group or inline policy, e.g. "The role with name X cannot be found.".
func noSuchEntity(kind, name string) error {
	return awserrors.Errorf(awserrors.ErrorIAMNoSuchEntity, "The %s with name %s cannot be found.", kind, name)
}

// policyNotFound is NoSuchEntity with AWS's message for a managed policy ARN
// that names no stored policy, or none attached to the entity.
func policyNotFound(policyARN string) error {
	return awserrors.Errorf(awserrors.ErrorIAMNoSuchEntity, "Policy %s was not found.", policyARN)
}

// oidcProviderNotFound is NoSuchEntity with AWS's message for a missing OIDC provider.
func oidcProviderNotFound(providerARN string) error {
	return awserrors.Errorf(awserrors.ErrorIAMNoSuchEntity, "OpenIDConnect Provider not found for arn %s", providerARN)
}

// The DeleteConflict messages AWS shares across users, roles and groups.
var (
	errDetachPoliciesFirst = awserrors.Errorf(awserrors.ErrorIAMDeleteConflict, "Cannot delete entity, must detach all policies first.")
	errDeletePoliciesFirst = awserrors.Errorf(awserrors.ErrorIAMDeleteConflict, "Cannot delete entity, must delete policies first.")
)

// attachablePolicy refuses, with AWS's attach message, a customer-managed ARN
// naming no stored policy. AWS-managed ARNs are never provisioned, so they
// attach opaquely and resolve through builtinManagedPolicyDoc at evaluation.
func (s *IAMServiceImpl) attachablePolicy(ctx context.Context, accountID, policyARN string) error {
	if iamarn.IsAWSManagedPolicyARN(policyARN) {
		return nil
	}
	_, err := s.getPolicyByARN(ctx, accountID, policyARN)
	if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorIAMNoSuchEntity {
		return awserrors.Errorf(awserrors.ErrorIAMNoSuchEntity, "Policy %s does not exist or is not attachable.", policyARN)
	}
	return err
}

func (s *IAMServiceImpl) getUser(ctx context.Context, accountID, userName string) (*User, error) {
	kvKey := accountID + "." + userName
	entry, err := s.usersBucket.Get(ctx, kvKey)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, noSuchEntity("user", userName)
		}
		return nil, fmt.Errorf("get user: %w", err)
	}

	var user User
	if err := json.Unmarshal(entry.Value(), &user); err != nil {
		return nil, fmt.Errorf("unmarshal user: %w", err)
	}
	return &user, nil
}

// updateUserCAS applies mutate to a user under optimistic concurrency, like
// updateRoleCAS. Every writer of a user record must use it: one blind Put can
// restore a policy or group membership that a concurrent writer removed.
func (s *IAMServiceImpl) updateUserCAS(ctx context.Context, accountID, userName string, mutate func(*User) (bool, error)) error {
	defer s.recordLocks.lock("user/" + accountID + "." + userName)()
	_, err := kvstore.Update(ctx, s.usersBucket, accountID+"."+userName, iamRecordCASConfig("user", accountID, userName), mutate)
	return err
}

// iamRecordCASConfig is the CAS policy for an IAM user, group or OIDC provider
// record: a missing record is NoSuchEntity and exhausted retries are logged.
func iamRecordCASConfig(kind, accountID, name string) kvstore.CASConfig {
	notFound := noSuchEntity(kind, name)
	if kind == "oidc-provider" {
		notFound = oidcProviderNotFound(name)
	}
	return kvstore.CASConfig{
		Attempts: roleCASMaxRetries,
		NotFound: notFound,
		Exhausted: func(string, int) error {
			slog.Error("IAM record CAS retries exhausted under contention",
				"kind", kind, "accountID", accountID, "name", name, "attempts", roleCASMaxRetries)
			return errors.New(awserrors.ErrorIAMConcurrentModification)
		},
	}
}

func generateIAMID(prefix string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand failure: %w", err)
	}
	return prefix + strings.ToUpper(hex.EncodeToString(b))[:17], nil
}

func generateAccessKeyID() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand failure: %w", err)
	}
	return LongLivedAccessKeyIDPrefix + strings.ToUpper(hex.EncodeToString(b)), nil
}

func parseCreatedAt(raw string) time.Time {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		slog.Warn("parseCreatedAt: invalid RFC3339", "raw", raw, "err", err)
	}
	return t
}

// maxPolicyDocumentLength is AWS's API bound on a PolicyDocument parameter. The
// per-type limits below are the quotas a valid document is held to.
const maxPolicyDocumentLength = 131072

// AWS's policy size quotas, in characters excluding white space. Inline limits
// apply to the sum of an entity's inline policies.
const (
	managedPolicySizeQuota = 6144
	userPolicySizeQuota    = 2048
	groupPolicySizeQuota   = 5120
	rolePolicySizeQuota    = 10240
)

// policySize is a document's size as AWS counts it against the quotas: its
// characters, leaving out white space.
func policySize(doc string) int {
	n := 0
	for _, r := range doc {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// checkPolicyDocumentLength refuses a PolicyDocument parameter over AWS's API
// bound with the ValidationError AWS returns, before the document is parsed.
func checkPolicyDocumentLength(doc string) error {
	if utf8.RuneCountInString(doc) > maxPolicyDocumentLength {
		return lengthViolation("policyDocument", fmt.Sprintf("less than or equal to %d", maxPolicyDocumentLength))
	}
	return nil
}

// checkManagedPolicySize refuses a managed policy document over its quota.
func checkManagedPolicySize(doc string) error {
	if policySize(doc) > managedPolicySizeQuota {
		return awserrors.Errorf(awserrors.ErrorIAMLimitExceeded, "Cannot exceed quota for PolicySize: %d", managedPolicySizeQuota)
	}
	return nil
}

// checkInlinePolicySize refuses putting doc as policyName when the entity's
// inline policies would then exceed quota in total. A policy of the same name
// is replaced, so only the new document counts.
func checkInlinePolicySize(entityType, entityName string, quota int, inline map[string]string, policyName, doc string) error {
	total := policySize(doc)
	for name, existing := range inline {
		if name != policyName {
			total += policySize(existing)
		}
	}
	if total > quota {
		return awserrors.Errorf(awserrors.ErrorIAMLimitExceeded,
			"Maximum policy size of %d bytes exceeded for %s %s", quota, entityType, entityName)
	}
	return nil
}

// isIAMNameChar returns true if c is allowed in IAM user/policy names.
func isIAMNameChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '+' || c == '=' || c == ',' || c == '.' || c == '@' || c == '-' || c == '_'
}

// validateIAMName checks an IAM entity or policy name, refusing it with the
// message AWS gives, which names the failing parameter.
func validateIAMName(field, name string, maxLen int) error {
	if len(name) == 0 {
		return lengthViolation(field, "greater than or equal to 1")
	}
	if len(name) > maxLen {
		return lengthViolation(field, fmt.Sprintf("less than or equal to %d", maxLen))
	}
	for i := range len(name) {
		if !isIAMNameChar(name[i]) {
			return awserrors.Errorf(awserrors.ErrorValidationError,
				"The specified value for %s is invalid. It must contain only alphanumeric characters and/or the following: +=,.@_-", field)
		}
	}
	return nil
}

// validateDescription enforces the 1000-character limit on a role or policy
// description.
func validateDescription(description *string) error {
	if description != nil && utf8.RuneCountInString(*description) > maxDescriptionLength {
		return lengthViolation("description", fmt.Sprintf("less than or equal to %d", maxDescriptionLength))
	}
	return nil
}

// lengthViolation is the ValidationError AWS returns for a member outside its
// length bounds; IAM leaves the value out of the message.
func lengthViolation(field, bound string) error {
	return validationError([]string{fmt.Sprintf("Value at '%s' failed to satisfy constraint: Member must have length %s", field, bound)})
}

// Enum values in the order AWS lists them in a violation, not the model's.
var (
	policyScopeValues = []string{iam.PolicyScopeTypeAll, iam.PolicyScopeTypeLocal, iam.PolicyScopeTypeAws}
	policyUsageValues = []string{iam.PolicyUsageTypePermissionsBoundary, iam.PolicyUsageTypePermissionsPolicy}
)

// checkEnum refuses an optional member set to a value outside allowed.
func checkEnum(field string, value *string, allowed []string) error {
	if value == nil || slices.Contains(allowed, *value) {
		return nil
	}
	return enumViolation(field, allowed)
}

func enumViolation(field string, allowed []string) error {
	return awserrors.Errorf(awserrors.ErrorValidationError,
		"1 validation error detected: Value at '%s' failed to satisfy constraint: Member must satisfy enum value set: [%s]", field, strings.Join(allowed, ", "))
}

// validatePermissionsBoundary rejects a boundary the evaluator cannot enforce.
// Storing an identity with an unenforced boundary would widen access silently,
// so the create fails visibly instead.
func validatePermissionsBoundary(boundary *string) error {
	if aws.StringValue(boundary) == "" {
		return nil
	}
	return awserrors.Errorf(awserrors.ErrorValidationError,
		"PermissionsBoundary is not supported in this release; omit it and scope the identity with its attached policies instead")
}

// The Path shapes AWS accepts. Identity paths (users, roles, groups, instance
// profiles) must fit the IAM model pattern, any ASCII character from ! (0x21)
// through ~ (0x7E) between the slashes, slashes included. AWS then refuses,
// with a second message, every character outside letters, digits, slashes
// and + = , . @ _ -. Policy paths allow only segments of that character set
// joined by single slashes.
var (
	identityPathModelPattern = regexp.MustCompile(`^(/|/[\x21-\x7E]+/)$`)
	identityPathPattern      = regexp.MustCompile(`^[A-Za-z0-9+=,.@_/-]+$`)
	policyPathPattern        = regexp.MustCompile(`^((/[A-Za-z0-9.,+@=_-]+)*)/$`)
)

const (
	pathShapeMessage             = "The specified value for path is invalid. It must begin and end with / and contain only alphanumeric characters and/or / characters."
	identityPathCharacterMessage = "The specified value for path is invalid. It must begin and end with / and must be alphanumeric, including the following common characters: equal (=), comma (,), period (.), at (@), and hyphen (-)"
)

func validatePath(path string) error {
	if !identityPathModelPattern.MatchString(path) {
		return awserrors.Errorf(awserrors.ErrorValidationError, pathShapeMessage)
	}
	if !identityPathPattern.MatchString(path) {
		return awserrors.Errorf(awserrors.ErrorValidationError, identityPathCharacterMessage)
	}
	return validatePathLength(path)
}

func validatePolicyPath(path string) error {
	if !policyPathPattern.MatchString(path) {
		return awserrors.Errorf(awserrors.ErrorValidationError, pathShapeMessage)
	}
	return validatePathLength(path)
}

func validatePathLength(path string) error {
	if len(path) > 512 {
		return lengthViolation("path", "less than or equal to 512")
	}
	return nil
}

// ValidatePolicyDocument parses and validates an IAM policy document JSON string.
func ValidatePolicyDocument(docJSON string) (*PolicyDocument, error) {
	if len(docJSON) > maxPolicyDocumentLength {
		return nil, fmt.Errorf("policy document exceeds maximum length of %d", maxPolicyDocumentLength)
	}

	var doc PolicyDocument
	if err := json.Unmarshal([]byte(docJSON), &doc); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	if doc.Version != iampolicy.Version2012 && doc.Version != iampolicy.Version2008 {
		return nil, fmt.Errorf("unsupported policy version: %q", doc.Version)
	}
	// Under 2008-10-17 a ${...} reference is literal text, so it cannot be unresolvable.
	resolvesVariables := doc.Version == iampolicy.Version2012

	if len(doc.Statement) == 0 {
		return nil, fmt.Errorf("policy must contain at least one statement")
	}

	for i, stmt := range doc.Statement {
		if stmt.Effect != PolicyEffectAllow && stmt.Effect != PolicyEffectDeny {
			return nil, fmt.Errorf("statement %d: Effect must be Allow or Deny, got %q", i, stmt.Effect)
		}
		if err := validateSelectorPair(i, "Action", stmt.Action, stmt.NotAction); err != nil {
			return nil, err
		}
		if err := validateSelectorPair(i, "Resource", stmt.Resource, stmt.NotResource); err != nil {
			return nil, err
		}
		if err := validateSelectorEntries(i, stmt); err != nil {
			return nil, err
		}
		if err := validateStatementRestrictions(i, stmt, resolvesVariables); err != nil {
			return nil, err
		}
	}

	return &doc, nil
}

// validateSelectorPair requires exactly one of a selector and its Not form, as
// AWS does: a statement naming both, or neither, is malformed.
func validateSelectorPair(i int, name string, positive, negative StringOrArr) error {
	switch {
	case len(positive) > 0 && len(negative) > 0:
		return fmt.Errorf("statement %d: %s and Not%s cannot both be specified", i, name, name)
	case len(positive) == 0 && len(negative) == 0:
		return fmt.Errorf("statement %d: %s is required (or Not%s)", i, name, name)
	}
	return nil
}

// validateSelectorEntries rejects entries AWS rejects as malformed. A bad entry
// in Action only grants less, but the same entry in NotAction excludes nothing
// and so grants everything.
func validateSelectorEntries(i int, stmt Statement) error {
	for field, actions := range map[string]StringOrArr{"Action": stmt.Action, "NotAction": stmt.NotAction} {
		for _, action := range actions {
			vendor, name, found := strings.Cut(action, ":")
			if action != "*" && (!found || vendor == "" || name == "") {
				return fmt.Errorf("statement %d: %s %q: Actions/Conditions must be prefaced by a vendor, e.g. iam, sdb, ec2", i, field, action)
			}
		}
	}
	for field, resources := range map[string]StringOrArr{"Resource": stmt.Resource, "NotResource": stmt.NotResource} {
		for _, resource := range resources {
			if resource != "*" && !strings.HasPrefix(resource, "arn:") {
				return fmt.Errorf("statement %d: %s %q must be in ARN format or \"*\"", i, field, resource)
			}
		}
	}
	return nil
}

// validateStatementRestrictions rejects the clauses the evaluator cannot enforce,
// so an identity policy is never accepted with an inert restriction on it.
// Conditions inside the supported allowlist are accepted and enforced. Policy
// variables are checked only when the document's Version resolves them.
func validateStatementRestrictions(i int, stmt Statement, resolvesVariables bool) error {
	if isRawJSONNonEmpty(stmt.Principal) {
		return fmt.Errorf("statement %d: Principal is not valid on an identity policy; use a resource or trust policy instead", i)
	}
	if resolvesVariables {
		for _, resource := range stmt.Resource {
			if err := validatePolicyVariables(i, "Resource", resource); err != nil {
				return err
			}
		}
		for _, resource := range stmt.NotResource {
			if err := validatePolicyVariables(i, "NotResource", resource); err != nil {
				return err
			}
		}
	}
	for op, keys := range stmt.Condition {
		for key, values := range keys {
			if !iampolicy.SupportedCondition(op, key) {
				return fmt.Errorf("statement %d: Condition operator %q on key %q is not supported in this release%s", i, op, key, unsupportedConditionKeyReason(key))
			}
			if err := validateConditionValues(i, op, key, values, resolvesVariables); err != nil {
				return err
			}
		}
	}
	return nil
}

// unsupportedConditionKeyReason names why a specific rejected key cannot be
// enforced, for the keys that have a recorded divergence. Empty for any other
// unsupported key, leaving the base message unchanged.
func unsupportedConditionKeyReason(key string) string {
	switch {
	case key == "aws:SourceArn":
		return "; no server-side binding exists from a caller's session to the ARN of the resource that invoked it — see docs/specs/platform/rfc0-7_aws-divergence.md"
	case strings.HasPrefix(key, "aws:RequestTag/"):
		return "; request-tag values are not resolved at any policy door yet — see docs/specs/platform/rfc0-7_aws-divergence.md"
	default:
		return ""
	}
}

// validateConditionValues rejects leaf values the matcher can only ever compare
// false. An allowlisted operator over an unparseable value is still an inert
// restriction, which is the failure this validation exists to prevent.
func validateConditionValues(i int, op, key string, values ConditionValue, resolvesVariables bool) error {
	if len(values) == 0 {
		return fmt.Errorf("statement %d: Condition operator %q on key %q has no value", i, op, key)
	}
	// An IfExists form takes its base operator's values.
	base, _ := iampolicy.BaseOperator(op)
	for _, v := range values {
		// Only the string and ARN operators expand variables; a reference in a Bool,
		// Null, IpAddress, date or numeric value is already rejected as unparseable below.
		switch base {
		case iampolicy.OpIPAddress, iampolicy.OpNotIPAddress, iampolicy.OpBool, iampolicy.OpNull,
			iampolicy.OpDateEquals, iampolicy.OpDateNotEquals, iampolicy.OpDateLessThan,
			iampolicy.OpDateLessThanEquals, iampolicy.OpDateGreaterThan, iampolicy.OpDateGreaterThanEquals,
			iampolicy.OpNumericEquals, iampolicy.OpNumericNotEquals, iampolicy.OpNumericLessThan,
			iampolicy.OpNumericLessThanEquals, iampolicy.OpNumericGreaterThan, iampolicy.OpNumericGreaterThanEquals:
		default:
			if resolvesVariables {
				if err := validatePolicyVariables(i, fmt.Sprintf("Condition %s on key %q", op, key), v); err != nil {
					return err
				}
			}
		}
		switch base {
		case iampolicy.OpArnEquals, iampolicy.OpArnLike, iampolicy.OpArnNotEquals, iampolicy.OpArnNotLike:
			if _, ok := iampolicy.SplitARN(v); !ok {
				return fmt.Errorf("statement %d: Condition %s on key %q: %q is not an ARN of six colon-separated components",
					i, op, key, v)
			}
		case iampolicy.OpIPAddress, iampolicy.OpNotIPAddress:
			if _, prefixErr := netip.ParsePrefix(v); prefixErr != nil {
				if _, addrErr := netip.ParseAddr(v); addrErr != nil {
					return fmt.Errorf("statement %d: Condition %s on key %q: %q is not a valid IP address or CIDR block",
						i, op, key, v)
				}
			}
		case iampolicy.OpBool, iampolicy.OpNull:
			if !strings.EqualFold(v, "true") && !strings.EqualFold(v, "false") {
				return fmt.Errorf("statement %d: Condition %s on key %q: %q is not true or false", i, op, key, v)
			}
		case iampolicy.OpDateEquals, iampolicy.OpDateNotEquals, iampolicy.OpDateLessThan,
			iampolicy.OpDateLessThanEquals, iampolicy.OpDateGreaterThan, iampolicy.OpDateGreaterThanEquals:
			if _, err := iampolicy.ParseDate(v); err != nil {
				return fmt.Errorf("statement %d: Condition %s on key %q: %q is not an ISO 8601 date or epoch seconds",
					i, op, key, v)
			}
		case iampolicy.OpNumericEquals, iampolicy.OpNumericNotEquals, iampolicy.OpNumericLessThan,
			iampolicy.OpNumericLessThanEquals, iampolicy.OpNumericGreaterThan, iampolicy.OpNumericGreaterThanEquals:
			if _, err := iampolicy.ParseNumber(v); err != nil {
				return fmt.Errorf("statement %d: Condition %s on key %q: %q is not a number", i, op, key, v)
			}
		}
	}
	return nil
}

// supportedVariableList renders the substitutable keys for an error message,
// read from the evaluator's registry so the advice cannot go stale. The keys are
// copied into the rendered form rather than rewritten in place, since the
// registry owns nothing the caller may modify.
func supportedVariableList() string {
	keys := iampolicy.SubstitutableKeys()
	refs := make([]string, 0, len(keys))
	for _, key := range keys {
		refs = append(refs, iampolicy.VariablePrefix+key+"}")
	}
	return strings.Join(refs, ", ")
}

// validatePolicyVariables rejects a ${...} reference the evaluator can never
// resolve, naming the field it sits in. Such a pattern selects nothing on an
// Allow and everything it named on a Deny, so the policy would be stored meaning
// something other than what it reads as.
func validatePolicyVariables(i int, field, value string) error {
	switch key, fault := iampolicy.UnresolvableVariable(value); fault {
	case iampolicy.VariableUnterminated:
		return fmt.Errorf("statement %d: %s: %q has an unterminated policy variable reference: "+
			"%q is missing its closing brace", i, field, value, iampolicy.VariablePrefix+key)
	case iampolicy.VariableUnknownKey:
		return fmt.Errorf("statement %d: %s: %q references policy variable %q, which no request supplies; "+
			"the supported variables are %s", i, field, value, key, supportedVariableList())
	default:
		return nil
	}
}

// summaryQuotaDefaults holds the static SummaryMap entries returned by
// GetAccountSummary, at AWS's defaults. Unmodelled resource types report 0 so
// audit tooling finds every key; real per-account counts are overlaid at call time.
var summaryQuotaDefaults = map[string]int64{
	// Account-wide quotas (AWS defaults).
	"UsersQuota":               5000,
	"GroupsQuota":              300,
	"RolesQuota":               1000,
	"PoliciesQuota":            1500,
	"InstanceProfilesQuota":    1000,
	"ServerCertificatesQuota":  20,
	"PolicyVersionsInUseQuota": 10000,

	// Per-principal quotas (AWS defaults).
	"AccessKeysPerUserQuota":          maxAccessKeysPerUser,
	"GroupsPerUserQuota":              10,
	"AttachedPoliciesPerUserQuota":    10,
	"AttachedPoliciesPerGroupQuota":   10,
	"AttachedPoliciesPerRoleQuota":    10,
	"SigningCertificatesPerUserQuota": 2,
	"UserPolicySizeQuota":             userPolicySizeQuota,
	"GroupPolicySizeQuota":            groupPolicySizeQuota,
	"PolicySizeQuota":                 managedPolicySizeQuota,
	"VersionsPerPolicyQuota":          5,
	"AssumeRolePolicySizeQuota":       maxTrustPolicyDocumentSize,
	"RolePolicySizeQuota":             rolePolicySizeQuota,

	// AWS's default: STS global endpoint tokens valid only in default Regions.
	"GlobalEndpointTokenVersion": 1,

	// Resource types Spinifex does not model — reported as 0.
	"MFADevices":                        0,
	"MFADevicesInUse":                   0,
	"AccountMFAEnabled":                 0,
	"ServerCertificates":                0,
	"PolicyVersionsInUse":               0,
	"AccountAccessKeysPresent":          0,
	"AccountPasswordPresent":            0,
	"AccountSigningCertificatesPresent": 0,
}

// countBucket counts the keys in bucket that start with prefix, without a
// Get/unmarshal so it stays cheap with many resources. The version key is
// skipped and an empty bucket counts as zero.
func countBucket(ctx context.Context, bucket jetstream.KeyValue, prefix string) (int64, error) {
	keys, err := kvstore.Keys(ctx, bucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return 0, nil
		}
		return 0, err
	}

	var count int64
	for _, key := range keys {
		if key == kvstore.VersionKey {
			continue
		}
		if strings.HasPrefix(key, prefix) {
			count++
		}
	}
	return count, nil
}

// GetAccountSummary returns account-wide IAM usage counts plus AWS-parity quota
// values as a SummaryMap. Counts are scoped to accountID by key prefix; quota
// values are static informational constants (see summaryQuotaDefaults).
func (s *IAMServiceImpl) GetAccountSummary(accountID string, _ *iam.GetAccountSummaryInput) (*iam.GetAccountSummaryOutput, error) {
	ctx := context.Background()
	counted := map[string]jetstream.KeyValue{
		"Users":            s.usersBucket,
		"Groups":           s.groupsBucket,
		"Roles":            s.rolesBucket,
		"Policies":         s.policiesBucket,
		"InstanceProfiles": s.instanceProfilesBucket,
	}

	summary := make(map[string]*int64, len(summaryQuotaDefaults)+len(counted))
	for key, value := range summaryQuotaDefaults {
		summary[key] = aws.Int64(value)
	}
	for key, bucket := range counted {
		n, err := countBucket(ctx, bucket, accountID+".")
		if err != nil {
			return nil, fmt.Errorf("count %s: %w", key, err)
		}
		summary[key] = aws.Int64(n)
	}

	providers, err := s.countOIDCProviders(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("count Providers: %w", err)
	}
	summary["Providers"] = aws.Int64(providers)

	return &iam.GetAccountSummaryOutput{SummaryMap: summary}, nil
}

// ListAccountAliases returns no aliases, which is what AWS returns for an account
// that has none. Spinifex does not serve CreateAccountAlias.
func (s *IAMServiceImpl) ListAccountAliases(_ string, _ *iam.ListAccountAliasesInput) (*iam.ListAccountAliasesOutput, error) {
	return &iam.ListAccountAliasesOutput{AccountAliases: []*string{}}, nil
}

// countOIDCProviders counts the account's OIDC providers. AWS also counts SAML
// providers under Providers; Spinifex has none.
func (s *IAMServiceImpl) countOIDCProviders(ctx context.Context, accountID string) (int64, error) {
	kv, err := s.js.KeyValue(ctx, IAMAccountBucketName(accountID))
	if err != nil {
		if errors.Is(err, jetstream.ErrBucketNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("open IAM account bucket: %w", err)
	}
	return countBucket(ctx, kv, oidcProvidersKeyPrefix)
}
