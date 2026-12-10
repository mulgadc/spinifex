// Package iam implements IAM: users, groups, roles, policies, access
// keys, instance profiles and OIDC providers, persisted in JetStream KV with
// secrets sealed under the deployment master key.
package iam

import (
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
)

// IAMService defines the interface for IAM operations.
type IAMService interface {
	// User CRUD — account-scoped
	CreateUser(accountID string, input *iam.CreateUserInput) (*iam.CreateUserOutput, error)
	GetUser(accountID string, input *iam.GetUserInput) (*iam.GetUserOutput, error)
	ListUsers(accountID string, input *iam.ListUsersInput) (*iam.ListUsersOutput, error)
	DeleteUser(accountID string, input *iam.DeleteUserInput) (*iam.DeleteUserOutput, error)
	UpdateUser(accountID string, input *iam.UpdateUserInput) (*iam.UpdateUserOutput, error)

	// Access key lifecycle — account-scoped
	CreateAccessKey(accountID string, input *iam.CreateAccessKeyInput) (*iam.CreateAccessKeyOutput, error)
	ListAccessKeys(accountID string, input *iam.ListAccessKeysInput) (*iam.ListAccessKeysOutput, error)
	DeleteAccessKey(accountID string, input *iam.DeleteAccessKeyInput) (*iam.DeleteAccessKeyOutput, error)
	UpdateAccessKey(accountID string, input *iam.UpdateAccessKeyInput) (*iam.UpdateAccessKeyOutput, error)

	// Policy CRUD — account-scoped
	CreatePolicy(accountID string, input *iam.CreatePolicyInput) (*iam.CreatePolicyOutput, error)
	GetPolicy(accountID string, input *iam.GetPolicyInput) (*iam.GetPolicyOutput, error)
	GetPolicyVersion(accountID string, input *iam.GetPolicyVersionInput) (*iam.GetPolicyVersionOutput, error)
	ListPolicyVersions(accountID string, input *iam.ListPolicyVersionsInput) (*iam.ListPolicyVersionsOutput, error)
	CreatePolicyVersion(accountID string, input *iam.CreatePolicyVersionInput) (*iam.CreatePolicyVersionOutput, error)
	SetDefaultPolicyVersion(accountID string, input *iam.SetDefaultPolicyVersionInput) (*iam.SetDefaultPolicyVersionOutput, error)
	DeletePolicyVersion(accountID string, input *iam.DeletePolicyVersionInput) (*iam.DeletePolicyVersionOutput, error)
	ListPolicies(accountID string, input *iam.ListPoliciesInput) (*iam.ListPoliciesOutput, error)
	DeletePolicy(accountID string, input *iam.DeletePolicyInput) (*iam.DeletePolicyOutput, error)
	ListEntitiesForPolicy(accountID string, input *iam.ListEntitiesForPolicyInput) (*iam.ListEntitiesForPolicyOutput, error)

	// Policy attachment — account-scoped
	AttachUserPolicy(accountID string, input *iam.AttachUserPolicyInput) (*iam.AttachUserPolicyOutput, error)
	DetachUserPolicy(accountID string, input *iam.DetachUserPolicyInput) (*iam.DetachUserPolicyOutput, error)
	ListAttachedUserPolicies(accountID string, input *iam.ListAttachedUserPoliciesInput) (*iam.ListAttachedUserPoliciesOutput, error)

	// User inline policies — account-scoped
	PutUserPolicy(accountID string, input *iam.PutUserPolicyInput) (*iam.PutUserPolicyOutput, error)
	GetUserPolicy(accountID string, input *iam.GetUserPolicyInput) (*iam.GetUserPolicyOutput, error)
	DeleteUserPolicy(accountID string, input *iam.DeleteUserPolicyInput) (*iam.DeleteUserPolicyOutput, error)
	ListUserPolicies(accountID string, input *iam.ListUserPoliciesInput) (*iam.ListUserPoliciesOutput, error)

	// Role CRUD — account-scoped
	CreateRole(accountID string, input *iam.CreateRoleInput) (*iam.CreateRoleOutput, error)
	GetRole(accountID string, input *iam.GetRoleInput) (*iam.GetRoleOutput, error)
	ListRoles(accountID string, input *iam.ListRolesInput) (*iam.ListRolesOutput, error)
	DeleteRole(accountID string, input *iam.DeleteRoleInput) (*iam.DeleteRoleOutput, error)
	UpdateRole(accountID string, input *iam.UpdateRoleInput) (*iam.UpdateRoleOutput, error)
	UpdateRoleDescription(accountID string, input *iam.UpdateRoleDescriptionInput) (*iam.UpdateRoleDescriptionOutput, error)
	UpdateAssumeRolePolicy(accountID string, input *iam.UpdateAssumeRolePolicyInput) (*iam.UpdateAssumeRolePolicyOutput, error)

	// Role policies — managed + inline — account-scoped
	AttachRolePolicy(accountID string, input *iam.AttachRolePolicyInput) (*iam.AttachRolePolicyOutput, error)
	DetachRolePolicy(accountID string, input *iam.DetachRolePolicyInput) (*iam.DetachRolePolicyOutput, error)
	ListAttachedRolePolicies(accountID string, input *iam.ListAttachedRolePoliciesInput) (*iam.ListAttachedRolePoliciesOutput, error)
	PutRolePolicy(accountID string, input *iam.PutRolePolicyInput) (*iam.PutRolePolicyOutput, error)
	GetRolePolicy(accountID string, input *iam.GetRolePolicyInput) (*iam.GetRolePolicyOutput, error)
	DeleteRolePolicy(accountID string, input *iam.DeleteRolePolicyInput) (*iam.DeleteRolePolicyOutput, error)
	ListRolePolicies(accountID string, input *iam.ListRolePoliciesInput) (*iam.ListRolePoliciesOutput, error)

	// Group CRUD — account-scoped
	CreateGroup(accountID string, input *iam.CreateGroupInput) (*iam.CreateGroupOutput, error)
	GetGroup(accountID string, input *iam.GetGroupInput) (*iam.GetGroupOutput, error)
	ListGroups(accountID string, input *iam.ListGroupsInput) (*iam.ListGroupsOutput, error)
	DeleteGroup(accountID string, input *iam.DeleteGroupInput) (*iam.DeleteGroupOutput, error)

	// Group membership — account-scoped
	AddUserToGroup(accountID string, input *iam.AddUserToGroupInput) (*iam.AddUserToGroupOutput, error)
	RemoveUserFromGroup(accountID string, input *iam.RemoveUserFromGroupInput) (*iam.RemoveUserFromGroupOutput, error)
	ListGroupsForUser(accountID string, input *iam.ListGroupsForUserInput) (*iam.ListGroupsForUserOutput, error)

	// Group policy attachment — account-scoped
	AttachGroupPolicy(accountID string, input *iam.AttachGroupPolicyInput) (*iam.AttachGroupPolicyOutput, error)
	DetachGroupPolicy(accountID string, input *iam.DetachGroupPolicyInput) (*iam.DetachGroupPolicyOutput, error)
	ListAttachedGroupPolicies(accountID string, input *iam.ListAttachedGroupPoliciesInput) (*iam.ListAttachedGroupPoliciesOutput, error)

	// Group inline policies — account-scoped
	PutGroupPolicy(accountID string, input *iam.PutGroupPolicyInput) (*iam.PutGroupPolicyOutput, error)
	GetGroupPolicy(accountID string, input *iam.GetGroupPolicyInput) (*iam.GetGroupPolicyOutput, error)
	DeleteGroupPolicy(accountID string, input *iam.DeleteGroupPolicyInput) (*iam.DeleteGroupPolicyOutput, error)
	ListGroupPolicies(accountID string, input *iam.ListGroupPoliciesInput) (*iam.ListGroupPoliciesOutput, error)

	// Instance profile CRUD — account-scoped
	CreateInstanceProfile(accountID string, input *iam.CreateInstanceProfileInput) (*iam.CreateInstanceProfileOutput, error)
	GetInstanceProfile(accountID string, input *iam.GetInstanceProfileInput) (*iam.GetInstanceProfileOutput, error)
	ListInstanceProfiles(accountID string, input *iam.ListInstanceProfilesInput) (*iam.ListInstanceProfilesOutput, error)
	DeleteInstanceProfile(accountID string, input *iam.DeleteInstanceProfileInput) (*iam.DeleteInstanceProfileOutput, error)
	ListInstanceProfilesForRole(accountID string, input *iam.ListInstanceProfilesForRoleInput) (*iam.ListInstanceProfilesForRoleOutput, error)

	// Instance profile ↔ role binding — account-scoped
	AddRoleToInstanceProfile(accountID string, input *iam.AddRoleToInstanceProfileInput) (*iam.AddRoleToInstanceProfileOutput, error)
	RemoveRoleFromInstanceProfile(accountID string, input *iam.RemoveRoleFromInstanceProfileInput) (*iam.RemoveRoleFromInstanceProfileOutput, error)

	// OIDC identity-provider registry — account-scoped. Registers a cluster
	// issuer as a trusted federated IdP so STS AssumeRoleWithWebIdentity will
	// honour tokens it signs (IRSA).
	CreateOpenIDConnectProvider(accountID string, input *iam.CreateOpenIDConnectProviderInput) (*iam.CreateOpenIDConnectProviderOutput, error)
	GetOpenIDConnectProvider(accountID string, input *iam.GetOpenIDConnectProviderInput) (*iam.GetOpenIDConnectProviderOutput, error)
	ListOpenIDConnectProviders(accountID string, input *iam.ListOpenIDConnectProvidersInput) (*iam.ListOpenIDConnectProvidersOutput, error)
	DeleteOpenIDConnectProvider(accountID string, input *iam.DeleteOpenIDConnectProviderInput) (*iam.DeleteOpenIDConnectProviderOutput, error)
	UpdateOpenIDConnectProviderThumbprint(accountID string, input *iam.UpdateOpenIDConnectProviderThumbprintInput) (*iam.UpdateOpenIDConnectProviderThumbprintOutput, error)

	// Resource tagging — account-scoped
	TagUser(accountID string, input *iam.TagUserInput) (*iam.TagUserOutput, error)
	UntagUser(accountID string, input *iam.UntagUserInput) (*iam.UntagUserOutput, error)
	ListUserTags(accountID string, input *iam.ListUserTagsInput) (*iam.ListUserTagsOutput, error)
	TagRole(accountID string, input *iam.TagRoleInput) (*iam.TagRoleOutput, error)
	UntagRole(accountID string, input *iam.UntagRoleInput) (*iam.UntagRoleOutput, error)
	ListRoleTags(accountID string, input *iam.ListRoleTagsInput) (*iam.ListRoleTagsOutput, error)
	TagPolicy(accountID string, input *iam.TagPolicyInput) (*iam.TagPolicyOutput, error)
	UntagPolicy(accountID string, input *iam.UntagPolicyInput) (*iam.UntagPolicyOutput, error)
	ListPolicyTags(accountID string, input *iam.ListPolicyTagsInput) (*iam.ListPolicyTagsOutput, error)
	TagInstanceProfile(accountID string, input *iam.TagInstanceProfileInput) (*iam.TagInstanceProfileOutput, error)
	UntagInstanceProfile(accountID string, input *iam.UntagInstanceProfileInput) (*iam.UntagInstanceProfileOutput, error)
	ListInstanceProfileTags(accountID string, input *iam.ListInstanceProfileTagsInput) (*iam.ListInstanceProfileTagsOutput, error)
	TagOpenIDConnectProvider(accountID string, input *iam.TagOpenIDConnectProviderInput) (*iam.TagOpenIDConnectProviderOutput, error)
	UntagOpenIDConnectProvider(accountID string, input *iam.UntagOpenIDConnectProviderInput) (*iam.UntagOpenIDConnectProviderOutput, error)
	ListOpenIDConnectProviderTags(accountID string, input *iam.ListOpenIDConnectProviderTagsInput) (*iam.ListOpenIDConnectProviderTagsOutput, error)

	// ResolveInstanceProfile dereferences a RunInstancesInput.IamInstanceProfile
	// reference (name or ARN) to the canonical InstanceProfile record. Used by
	// EC2 paths only. Cross-account ARNs are rejected as a defence-in-depth
	// check; the gateway also enforces this and returns AccessDenied.
	ResolveInstanceProfile(accountID, nameOrARN string) (*InstanceProfile, error)

	// CanonicalResourceARN resolves a name-addressed IAM object to the ARN
	// persisted on its record, preserving the object's full path.
	CanonicalResourceARN(accountID string, kind arn.IAMResourceType, name string) (string, error)

	// Policy evaluation (internal — used by gateway enforcement)
	GetUserPolicies(accountID, userName string) ([]PolicyDocument, error)
	// GetRolePolicies resolves an assumed-role session's permission policies for
	// gateway enforcement. Resolves both managed attachments and embedded inline
	// policies.
	GetRolePolicies(accountID, roleName string) ([]PolicyDocument, error)

	// Auth (internal — used by SigV4 middleware and bootstrap, not exposed via gateway)
	LookupAccessKey(accessKeyID string) (*AccessKey, error)
	DecryptSecret(ciphertext string) (string, error)
	EncryptSecret(plaintext string) (string, error)
	SeedBootstrap(data *BootstrapData) error
	IsEmpty() (bool, error)

	// Account operations
	CreateAccount(name string) (*Account, error)
	GetAccount(accountID string) (*Account, error)
	ListAccounts() ([]*Account, error)
	SetAccountStatus(accountID, status string) (*Account, error)

	// GetAccountSummary returns account-wide IAM usage counts plus AWS-parity
	// quota values as a SummaryMap. Read-only and account-scoped.
	GetAccountSummary(accountID string, input *iam.GetAccountSummaryInput) (*iam.GetAccountSummaryOutput, error)

	// ListAccountAliases lists the account's aliases. Spinifex has no account
	// aliases, so every account has none.
	ListAccountAliases(accountID string, input *iam.ListAccountAliasesInput) (*iam.ListAccountAliasesOutput, error)
}
