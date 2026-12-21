package iam

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validTrustPolicy returns a minimal valid trust policy JSON document
// that allows ec2.amazonaws.com to assume the role.
func validTrustPolicy() string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
}

func createTestRole(t *testing.T, svc *IAMServiceImpl, name string) *iam.Role {
	t.Helper()
	out, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String(name),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	require.NoError(t, err)
	return out.Role
}

// ============================================================================
// Role CRUD Tests
// ============================================================================

func TestAttachRolePolicy_Quota(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "quotarole")

	for i := range maxAttachedPoliciesPerRole {
		p := createTestPolicy(t, svc, fmt.Sprintf("RoleQuotaPolicy%d", i))
		_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
			RoleName: aws.String("quotarole"), PolicyArn: p.Arn,
		})
		require.NoError(t, err)
	}

	extra := createTestPolicy(t, svc, "RoleQuotaPolicyExtra")
	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName: aws.String("quotarole"), PolicyArn: extra.Arn,
	})
	requireIAMError(t, err, awserrors.ErrorIAMLimitExceeded,
		"Cannot exceed quota for AttachedPoliciesPerRole: 20")
}

func TestCreateRole(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	out, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("app-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
		Path:                     aws.String("/service-roles/"),
		Description:              aws.String("Role for app servers"),
		MaxSessionDuration:       aws.Int64(7200),
		Tags: []*iam.Tag{
			{Key: aws.String("team"), Value: aws.String("backend")},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, out.Role)
	assert.Equal(t, "app-role", *out.Role.RoleName)
	assert.Equal(t, "/service-roles/", *out.Role.Path)
	assert.Equal(t, "arn:aws:iam::"+testAccountID+":role/service-roles/app-role", *out.Role.Arn)
	require.Greater(t, len(*out.Role.RoleId), 4)
	assert.Equal(t, "AROA", (*out.Role.RoleId)[:4])
	require.Len(t, out.Role.Tags, 1)
	assert.Equal(t, "team", *out.Role.Tags[0].Key)
	assert.Equal(t, "backend", *out.Role.Tags[0].Value)

	got, err := svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("app-role")})
	require.NoError(t, err)
	assert.Equal(t, "Role for app servers", *got.Role.Description)
	assert.Equal(t, int64(7200), *got.Role.MaxSessionDuration)
}

func TestCreateRole_DefaultPath(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	out, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("default-path"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	require.NoError(t, err)
	assert.Equal(t, "/", *out.Role.Path)
	assert.Equal(t, "arn:aws:iam::"+testAccountID+":role/default-path", *out.Role.Arn)
}

func TestCreateRole_DefaultMaxSessionDuration(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("default-session"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	require.NoError(t, err)
	out, err := svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("default-session")})
	require.NoError(t, err)
	assert.Equal(t, defaultMaxSessionDuration, *out.Role.MaxSessionDuration)
}

func TestCreateRole_InvalidName(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	longName := strings.Repeat("a", 65)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String(longName),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorValidationError)
}

func TestCreateRole_InvalidPath(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("badpath-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
		Path:                     aws.String("no-leading-slash/"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorValidationError)
}

func TestCreateRole_PermissionsBoundarySet(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("bounded-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
		PermissionsBoundary:      aws.String("arn:aws:iam::" + testAccountID + ":policy/deny-all"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorValidationError)
	assert.Contains(t, err.Error(), "PermissionsBoundary")

	_, err = svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("bounded-role")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestCreateRole_PermissionsBoundaryAbsent(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	tests := []struct {
		name     string
		roleName string
		boundary *string
	}{
		{name: "nil", roleName: "nil-boundary", boundary: nil},
		{name: "empty string", roleName: "empty-boundary", boundary: aws.String("")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
				RoleName:                 aws.String(tt.roleName),
				AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
				PermissionsBoundary:      tt.boundary,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.roleName, *out.Role.RoleName)
		})
	}
}

// The code alone cannot tell a caller which statement or element was refused,
// so these assert the reason survives to the client, not only the code.
func TestCreateRole_MalformedTrustPolicy_NamesTheReason(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		doc  string
		want []string
	}{
		{
			// sts:AssumeRole is itself one of the two actions Condition blocks are
			// supported on, so this exercises an action outside both, which must
			// still be refused at write time.
			name: "condition-on-an-unsupported-action",
			doc:  `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:GetSessionToken","Condition":{"StringEquals":{"aws:SourceAccount":"000000000001"}}}]}`,
			want: []string{"statement 0", STSActionAssumeRoleWithWebIdentity},
		},
		{
			// sts:AssumeRole is supported, but only for aws:SourceAccount — every
			// other key must still be refused, naming the key and the action.
			name: "unsupported-key-on-assume-role",
			doc:  `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"aws:SourceArn":"arn:aws:ecs:ap-southeast-2:000000000001:*"}}}]}`,
			want: []string{"statement 0", "aws:SourceArn", "sts:AssumeRole"},
		},
		{
			name: "bad-effect",
			doc:  `{"Version":"2012-10-17","Statement":[{"Effect":"Maybe","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`,
			want: []string{"statement 0"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := setupTestIAMService(t)

			_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
				RoleName:                 aws.String("reason-" + tc.name),
				AssumeRolePolicyDocument: aws.String(tc.doc),
			})
			require.Error(t, err)
			code, message, ok := awserrors.ResolveErrorDetail(err)
			require.True(t, ok)
			assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
			for _, want := range tc.want {
				assert.Contains(t, message, want)
			}
			assert.Contains(t, message, "reason-"+tc.name)
		})
	}
}

func TestUpdateAssumeRolePolicy_MalformedTrustPolicy_NamesTheReason(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "update-reason")

	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("update-reason"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:GetSessionToken","Condition":{"StringEquals":{"aws:SourceAccount":"000000000001"}}}]}`),
	})
	require.Error(t, err)
	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, "update-reason")
	assert.Contains(t, message, STSActionAssumeRoleWithWebIdentity)
}

func TestCreateRole_MalformedTrustPolicy_InvalidJSON(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("badtrust"),
		AssumeRolePolicyDocument: aws.String(`{not valid json`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_WrongVersion(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("wrongversion"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_NoStatements(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("nostmts"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[]}`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_MissingPrincipal(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("noprincipal"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole"}]}`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_BadEffect(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("bad-effect"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Maybe","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_TooLarge(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	// Pad the Sid to push the doc past 2048 bytes.
	pad := strings.Repeat("a", maxTrustPolicyDocumentSize)
	doc := `{"Version":"2012-10-17","Statement":[{"Sid":"` + pad + `","Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("toolarge"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_TrustPolicy_DenyEffectAccepted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"sts:AssumeRole"}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("deny-role"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.NoError(t, err)
}

// The bounds and messages are the ones AWS returned; both calls check the
// value before the trust policy or the role lookup.
func TestRole_MaxSessionDurationBounds(t *testing.T) {
	t.Parallel()
	const (
		tooShort = "1 validation error detected: Value at 'maxSessionDuration' failed to satisfy constraint: Member must have value greater than or equal to 3600"
		tooLong  = "1 validation error detected: Value at 'maxSessionDuration' failed to satisfy constraint: Member must have value less than or equal to 43200"
	)
	cases := []struct {
		seconds int64
		wantMsg string
	}{
		{900, tooShort},
		{3599, tooShort},
		{3600, ""},
		{43200, ""},
		{43201, tooLong},
	}
	for _, tc := range cases {
		t.Run(strconv.FormatInt(tc.seconds, 10), func(t *testing.T) {
			t.Parallel()
			svc := setupTestIAMService(t)
			if tc.wantMsg != "" {
				_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
					RoleName: aws.String("r"), AssumeRolePolicyDocument: aws.String("{"), MaxSessionDuration: aws.Int64(tc.seconds),
				})
				requireIAMError(t, err, awserrors.ErrorValidationError, tc.wantMsg)
				_, err = svc.UpdateRole(testAccountID, &iam.UpdateRoleInput{RoleName: aws.String("missing"), MaxSessionDuration: aws.Int64(tc.seconds)})
				requireIAMError(t, err, awserrors.ErrorValidationError, tc.wantMsg)
				return
			}
			_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
				RoleName: aws.String("r"), AssumeRolePolicyDocument: aws.String(validTrustPolicy()), MaxSessionDuration: aws.Int64(tc.seconds),
			})
			require.NoError(t, err)
			_, err = svc.UpdateRole(testAccountID, &iam.UpdateRoleInput{RoleName: aws.String("r"), MaxSessionDuration: aws.Int64(tc.seconds)})
			require.NoError(t, err)
		})
	}
}

func TestCreateRole_Duplicate(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "dup-role")

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("dup-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMEntityAlreadyExists)
}

func TestGetRole(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "get-role")

	out, err := svc.GetRole(testAccountID, &iam.GetRoleInput{
		RoleName: aws.String("get-role"),
	})
	require.NoError(t, err)
	assert.Equal(t, "get-role", *out.Role.RoleName)
	assert.Equal(t, validTrustPolicy(), *out.Role.AssumeRolePolicyDocument)
}

func TestGetRole_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.GetRole(testAccountID, &iam.GetRoleInput{
		RoleName: aws.String("ghost"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestListRoles(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	createTestRole(t, svc, "role1")
	createTestRole(t, svc, "role2")
	createTestRole(t, svc, "role3")

	out, err := svc.ListRoles(testAccountID, &iam.ListRolesInput{})
	require.NoError(t, err)
	assert.Len(t, out.Roles, 3)

	names := make(map[string]bool)
	for _, r := range out.Roles {
		names[*r.RoleName] = true
	}
	assert.True(t, names["role1"])
	assert.True(t, names["role2"])
	assert.True(t, names["role3"])
}

func TestListRoles_Empty(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	out, err := svc.ListRoles(testAccountID, &iam.ListRolesInput{})
	require.NoError(t, err)
	assert.Empty(t, out.Roles)
}

func TestListRoles_PathPrefix(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("svc-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
		Path:                     aws.String("/service-roles/"),
	})
	require.NoError(t, err)

	_, err = svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("admin-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
		Path:                     aws.String("/admins/"),
	})
	require.NoError(t, err)

	out, err := svc.ListRoles(testAccountID, &iam.ListRolesInput{
		PathPrefix: aws.String("/service-roles/"),
	})
	require.NoError(t, err)
	assert.Len(t, out.Roles, 1)
	assert.Equal(t, "svc-role", *out.Roles[0].RoleName)
}

func TestDeleteRole(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "del-role")

	_, err := svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{
		RoleName: aws.String("del-role"),
	})
	require.NoError(t, err)

	_, err = svc.GetRole(testAccountID, &iam.GetRoleInput{
		RoleName: aws.String("del-role"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestDeleteRole_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{
		RoleName: aws.String("ghost"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestDeleteRole_WithAttachedPolicies(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "attached-role")
	policy := createTestPolicy(t, svc, "RolePolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	_, err = svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{
		RoleName: role.RoleName,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMDeleteConflict)
}

func TestDeleteRole_InInstanceProfile(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "inprofile-role")

	_, err := svc.CreateInstanceProfile(testAccountID, &iam.CreateInstanceProfileInput{
		InstanceProfileName: aws.String("inprofile"),
	})
	require.NoError(t, err)

	_, err = svc.AddRoleToInstanceProfile(testAccountID, &iam.AddRoleToInstanceProfileInput{
		InstanceProfileName: aws.String("inprofile"),
		RoleName:            aws.String("inprofile-role"),
	})
	require.NoError(t, err)

	_, err = svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{
		RoleName: aws.String("inprofile-role"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMDeleteConflict)
}

func TestUpdateRole(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "upd-role")

	_, err := svc.UpdateRole(testAccountID, &iam.UpdateRoleInput{
		RoleName:           aws.String("upd-role"),
		Description:        aws.String("updated description"),
		MaxSessionDuration: aws.Int64(14400),
	})
	require.NoError(t, err)

	out, err := svc.GetRole(testAccountID, &iam.GetRoleInput{
		RoleName: aws.String("upd-role"),
	})
	require.NoError(t, err)
	assert.Equal(t, "updated description", *out.Role.Description)
	assert.Equal(t, int64(14400), *out.Role.MaxSessionDuration)
}

func TestUpdateRole_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.UpdateRole(testAccountID, &iam.UpdateRoleInput{
		RoleName:    aws.String("ghost"),
		Description: aws.String("never"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestUpdateRoleDescription(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("desc-role"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
		MaxSessionDuration:       aws.Int64(7200),
		Tags:                     []*iam.Tag{{Key: aws.String("team"), Value: aws.String("infra")}},
	})
	require.NoError(t, err)

	out, err := svc.UpdateRoleDescription(testAccountID, &iam.UpdateRoleDescriptionInput{
		RoleName:    aws.String("desc-role"),
		Description: aws.String("new description"),
	})
	require.NoError(t, err)
	got, err := svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("desc-role")})
	require.NoError(t, err)
	assert.Equal(t, "new description", *got.Role.Description)
	assert.Equal(t, &iam.Role{
		Path:                     got.Role.Path,
		RoleName:                 got.Role.RoleName,
		RoleId:                   got.Role.RoleId,
		Arn:                      got.Role.Arn,
		CreateDate:               got.Role.CreateDate,
		AssumeRolePolicyDocument: got.Role.AssumeRolePolicyDocument,
		Description:              aws.String("new description"),
	}, out.Role, "AWS omits MaxSessionDuration, Tags and RoleLastUsed from this output")

	_, err = svc.UpdateRoleDescription(testAccountID, &iam.UpdateRoleDescriptionInput{
		RoleName:    aws.String("desc-role"),
		Description: aws.String(""),
	})
	require.NoError(t, err)
	got, err = svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("desc-role")})
	require.NoError(t, err)
	assert.Empty(t, aws.StringValue(got.Role.Description))
}

func TestUpdateRoleDescription_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.UpdateRoleDescription(testAccountID, &iam.UpdateRoleDescriptionInput{
		RoleName:    aws.String("ghost"),
		Description: aws.String("never"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestUpdateAssumeRolePolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "trust-role")

	newDoc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("trust-role"),
		PolicyDocument: aws.String(newDoc),
	})
	require.NoError(t, err)

	out, err := svc.GetRole(testAccountID, &iam.GetRoleInput{
		RoleName: aws.String("trust-role"),
	})
	require.NoError(t, err)
	assert.Equal(t, newDoc, *out.Role.AssumeRolePolicyDocument)
}

func TestUpdateAssumeRolePolicy_Malformed(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "trust-role-malformed")

	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("trust-role-malformed"),
		PolicyDocument: aws.String(`{bogus`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestUpdateAssumeRolePolicy_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("ghost"),
		PolicyDocument: aws.String(validTrustPolicy()),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

// ============================================================================
// Role Policy Attachment Tests
// ============================================================================

func TestAttachRolePolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "attachtarget")
	policy := createTestPolicy(t, svc, "AttachPolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	require.Len(t, out.AttachedPolicies, 1)
	assert.Equal(t, *policy.Arn, *out.AttachedPolicies[0].PolicyArn)
	assert.Equal(t, "AttachPolicy", *out.AttachedPolicies[0].PolicyName)
}

func TestAttachRolePolicy_Idempotent(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "idempotent")
	policy := createTestPolicy(t, svc, "IdempotentPolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	_, err = svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	assert.Len(t, out.AttachedPolicies, 1, "duplicate attach should not double-count")
}

func TestAttachRolePolicy_PolicyNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "needspolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  aws.String("needspolicy"),
		PolicyArn: aws.String("arn:aws:iam::" + testAccountID + ":policy/Ghost"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestAttachRolePolicy_RoleNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	policy := createTestPolicy(t, svc, "OrphanPolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  aws.String("ghost"),
		PolicyArn: policy.Arn,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestAttachRolePolicy_AWSManagedPolicyNotSeeded(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "eks-node-role")
	// AWS-managed ARN with no backing policy in the store — stock EKS tooling
	// attaches these. Must round-trip opaquely, not fail NoSuchEntity.
	const managedARN = "arn:aws:iam::aws:policy/service-role/AmazonEKS_CNI_Policy"

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: aws.String(managedARN),
	})
	require.NoError(t, err)

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	require.Len(t, out.AttachedPolicies, 1)
	assert.Equal(t, managedARN, *out.AttachedPolicies[0].PolicyArn)
	assert.Equal(t, "AmazonEKS_CNI_Policy", *out.AttachedPolicies[0].PolicyName)

	_, err = svc.DetachRolePolicy(testAccountID, &iam.DetachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: aws.String(managedARN),
	})
	require.NoError(t, err)

	out, err = svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	assert.Empty(t, out.AttachedPolicies)
}

func TestAttachRolePolicy_MalformedAWSManagedPolicyRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "malformed-managed-policy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: aws.String("arn:aws:iam::aws:policy/"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	assert.Empty(t, out.AttachedPolicies)
}

func TestDetachRolePolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "detach-role")
	policy := createTestPolicy(t, svc, "DetachPolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	_, err = svc.DetachRolePolicy(testAccountID, &iam.DetachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	assert.Empty(t, out.AttachedPolicies)
}

func TestDetachRolePolicy_NotAttached(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "detach-empty")
	policy := createTestPolicy(t, svc, "NotAttachedPolicy")

	_, err := svc.DetachRolePolicy(testAccountID, &iam.DetachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

// TestAttachRolePolicy_ConcurrentDistinctPolicies reproduces the env19
// lost-update: Terraform attaches the three EKS managed policies to one node
// role in parallel. A blind read-modify-Put kept only one (the others raced
// from the same revision and clobbered each other); the CAS path must persist
// all three.
func TestAttachRolePolicy_ConcurrentDistinctPolicies(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "eks-node-role")

	arns := []string{
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
		"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
		"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
	}

	var wg sync.WaitGroup
	errs := make([]error, len(arns))
	for i, arn := range arns {
		wg.Add(1)
		go func(i int, arn string) {
			defer wg.Done()
			_, errs[i] = svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
				RoleName:  role.RoleName,
				PolicyArn: aws.String(arn),
			})
		}(i, arn)
	}
	wg.Wait()

	for i, err := range errs {
		require.NoErrorf(t, err, "attach %s", arns[i])
	}

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	got := make([]string, 0, len(out.AttachedPolicies))
	for _, p := range out.AttachedPolicies {
		got = append(got, *p.PolicyArn)
	}
	assert.ElementsMatch(t, arns, got, "all concurrently-attached policies must persist")
}

// A recorded ARN whose policy cannot be read must fail the call, not shorten
// the list. Reporting it as not attached makes a client delete its own record
// of the attachment while DeleteRole keeps refusing on the same field, so the
// attachment can never be cleared through the API.
func TestListAttachedRolePolicies_UnreadablePolicyIsAnError(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "unreadable-attach")
	policy := createTestPolicy(t, svc, "UnreadablePolicy")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	// DeletePolicy refuses while the policy is attached, so the only way to this
	// state is the bucket directly — which is the point: it models a failed read.
	require.NoError(t, svc.policiesBucket.Delete(t.Context(), testAccountID+".UnreadablePolicy"))

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.Error(t, err, "an unresolvable attached ARN must not be dropped")
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), *policy.Arn, "the error must name the ARN it could not read")

	// The attachment is still recorded, which is what DeleteRole refuses on.
	_, err = svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{RoleName: role.RoleName})
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMDeleteConflict)
}

// AWS-managed ARNs are stored without a policy record by design, so they must
// still round-trip once an unreadable ARN is an error.
func TestListAttachedRolePolicies_AWSManagedNeedsNoRecord(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "aws-managed-attach")
	const arn = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: aws.String(arn),
	})
	require.NoError(t, err)

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	require.Len(t, out.AttachedPolicies, 1)
	assert.Equal(t, arn, *out.AttachedPolicies[0].PolicyArn)
	assert.Equal(t, "AmazonEKSClusterPolicy", *out.AttachedPolicies[0].PolicyName)
}

func TestListAttachedRolePolicies_Empty(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "empty-attach")

	out, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{
		RoleName: role.RoleName,
	})
	require.NoError(t, err)
	assert.Empty(t, out.AttachedPolicies)
}

// ============================================================================
// GetRolePolicies (gateway enforcement resolver)
// ============================================================================

func TestGetRolePolicies(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "eval-role")
	p1 := createTestPolicy(t, svc, "RolePolicy1")
	p2 := createTestPolicy(t, svc, "RolePolicy2")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: p1.Arn,
	})
	require.NoError(t, err)
	_, err = svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: p2.Arn,
	})
	require.NoError(t, err)

	docs, err := svc.GetRolePolicies(testAccountID, "eval-role")
	require.NoError(t, err)
	require.Len(t, docs, 2)
	for _, doc := range docs {
		assert.Equal(t, "2012-10-17", doc.Version)
		require.Len(t, doc.Statement, 1)
		assert.Equal(t, "Allow", doc.Statement[0].Effect)
		assert.Contains(t, doc.Statement[0].Action, "ec2:DescribeInstances")
	}
}

func TestGetRolePolicies_NoPolicies(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "bare-role")

	docs, err := svc.GetRolePolicies(testAccountID, "bare-role")
	require.NoError(t, err)
	assert.Empty(t, docs)
}

func TestGetRolePolicies_NonexistentRole(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.GetRolePolicies(testAccountID, "ghost-role")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

// TestGetRolePolicies_UnresolvablePolicy locks the fail-closed contract: a role
// referencing an attached policy ARN that can no longer be resolved must return
// an error so the gateway denies rather than evaluating a partial policy set.
func TestGetRolePolicies_UnresolvablePolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "dangling-role")

	// Overwrite the role record with an attachment to a policy that does not
	// exist, simulating a managed policy deleted out from under a live
	// attachment.
	role, err := svc.getRole(t.Context(), testAccountID, "dangling-role")
	require.NoError(t, err)
	role.AttachedPolicies = []string{"arn:aws:iam::" + testAccountID + ":policy/Ghost"}
	data, err := json.Marshal(role)
	require.NoError(t, err)
	_, err = svc.rolesBucket.Put(t.Context(), testAccountID+".dangling-role", data)
	require.NoError(t, err)

	_, err = svc.GetRolePolicies(testAccountID, "dangling-role")
	assert.Error(t, err)
}

// TestGetRolePolicies_AWSManagedResolved proves a stock EKS node role — whose
// grants come entirely from AWS-managed policies — resolves to the builtin
// grant documents, so assumed-role authorization honours them instead of
// denying every call.
func TestGetRolePolicies_AWSManagedResolved(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "eks-node-role")

	for _, arn := range []string{
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
		"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
		"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
	} {
		_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
			RoleName:  role.RoleName,
			PolicyArn: aws.String(arn),
		})
		require.NoError(t, err)
	}

	docs, err := svc.GetRolePolicies(testAccountID, "eks-node-role")
	require.NoError(t, err)
	require.Len(t, docs, 3)
	assert.True(t, policiesGrant(docs, "ec2:DescribeInstances"), "WorkerNodePolicy")
	assert.True(t, policiesGrant(docs, "ecr:GetAuthorizationToken"), "ECR ReadOnly")
	assert.True(t, policiesGrant(docs, "ec2:CreateNetworkInterface"), "CNI")
}

// TestGetRolePolicies_UnmodeledManagedSkipped proves an AWS-managed ARN Spinifex
// does not model resolves to no grant (fail-closed deny) rather than erroring
// the whole request.
func TestGetRolePolicies_UnmodeledManagedSkipped(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "unknown-managed-role")
	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: aws.String("arn:aws:iam::aws:policy/SomeUnmodeledPolicy"),
	})
	require.NoError(t, err)

	docs, err := svc.GetRolePolicies(testAccountID, "unknown-managed-role")
	require.NoError(t, err)
	assert.Empty(t, docs)
}

// policiesGrant reports whether any statement across docs allows action.
func policiesGrant(docs []PolicyDocument, action string) bool {
	for _, d := range docs {
		for _, st := range d.Statement {
			if slices.Contains(st.Action, action) {
				return true
			}
		}
	}
	return false
}

// ============================================================================
// Inline Role Policy Tests (Put / Get / Delete / List)
// ============================================================================

// inlineDenyDocument returns a valid inline policy document that denies an action.
func inlineDenyDocument() string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:DeleteObject","Resource":"*"}]}`
}

func TestPutRolePolicy_RoundTrip(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "inline-role")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("inline-role"),
		PolicyName:     aws.String("AllowDescribe"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	require.NoError(t, err)

	out, err := svc.GetRolePolicy(testAccountID, &iam.GetRolePolicyInput{
		RoleName:   aws.String("inline-role"),
		PolicyName: aws.String("AllowDescribe"),
	})
	require.NoError(t, err)
	assert.Equal(t, "inline-role", *out.RoleName)
	assert.Equal(t, "AllowDescribe", *out.PolicyName)
	assert.Equal(t, validPolicyDocument(), *out.PolicyDocument)
}

func TestPutRolePolicy_IdempotentOverwrite(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "overwrite-role")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("overwrite-role"),
		PolicyName:     aws.String("Policy"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	require.NoError(t, err)

	_, err = svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("overwrite-role"),
		PolicyName:     aws.String("Policy"),
		PolicyDocument: aws.String(inlineDenyDocument()),
	})
	require.NoError(t, err)

	out, err := svc.GetRolePolicy(testAccountID, &iam.GetRolePolicyInput{
		RoleName:   aws.String("overwrite-role"),
		PolicyName: aws.String("Policy"),
	})
	require.NoError(t, err)
	assert.Equal(t, inlineDenyDocument(), *out.PolicyDocument)

	list, err := svc.ListRolePolicies(testAccountID, &iam.ListRolePoliciesInput{
		RoleName: aws.String("overwrite-role"),
	})
	require.NoError(t, err)
	assert.Len(t, list.PolicyNames, 1, "overwrite must not duplicate the name")
}

func TestPutRolePolicy_InvalidName(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "badname-role")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("badname-role"),
		PolicyName:     aws.String("bad name"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorValidationError)
}

func TestPutRolePolicy_MalformedDocument(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "malformed-role")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("malformed-role"),
		PolicyName:     aws.String("Bad"),
		PolicyDocument: aws.String(`{not valid json`),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestPutRolePolicy_RoleNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("ghost"),
		PolicyName:     aws.String("Policy"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestGetRolePolicy_UnknownName(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "get-unknown")

	_, err := svc.GetRolePolicy(testAccountID, &iam.GetRolePolicyInput{
		RoleName:   aws.String("get-unknown"),
		PolicyName: aws.String("missing"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestGetRolePolicy_RoleNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.GetRolePolicy(testAccountID, &iam.GetRolePolicyInput{
		RoleName:   aws.String("ghost"),
		PolicyName: aws.String("Policy"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestListRolePolicies_Sorted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "list-role")

	for _, name := range []string{"Charlie", "Alpha", "Bravo"} {
		_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
			RoleName:       aws.String("list-role"),
			PolicyName:     aws.String(name),
			PolicyDocument: aws.String(validPolicyDocument()),
		})
		require.NoError(t, err)
	}

	out, err := svc.ListRolePolicies(testAccountID, &iam.ListRolePoliciesInput{
		RoleName: aws.String("list-role"),
	})
	require.NoError(t, err)
	require.False(t, *out.IsTruncated)
	got := make([]string, 0, len(out.PolicyNames))
	for _, n := range out.PolicyNames {
		got = append(got, *n)
	}
	assert.Equal(t, []string{"Alpha", "Bravo", "Charlie"}, got)
}

func TestListRolePolicies_Empty(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "empty-inline")

	out, err := svc.ListRolePolicies(testAccountID, &iam.ListRolePoliciesInput{
		RoleName: aws.String("empty-inline"),
	})
	require.NoError(t, err)
	assert.NotNil(t, out.PolicyNames)
	assert.Empty(t, out.PolicyNames)
	assert.False(t, *out.IsTruncated)
}

func TestListRolePolicies_RoleNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.ListRolePolicies(testAccountID, &iam.ListRolePoliciesInput{
		RoleName: aws.String("ghost"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestDeleteRolePolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "del-inline")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("del-inline"),
		PolicyName:     aws.String("Doomed"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	require.NoError(t, err)

	_, err = svc.DeleteRolePolicy(testAccountID, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String("del-inline"),
		PolicyName: aws.String("Doomed"),
	})
	require.NoError(t, err)

	_, err = svc.GetRolePolicy(testAccountID, &iam.GetRolePolicyInput{
		RoleName:   aws.String("del-inline"),
		PolicyName: aws.String("Doomed"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)

	list, err := svc.ListRolePolicies(testAccountID, &iam.ListRolePoliciesInput{
		RoleName: aws.String("del-inline"),
	})
	require.NoError(t, err)
	assert.Empty(t, list.PolicyNames)
}

func TestDeleteRolePolicy_DoubleDelete(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "double-del")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("double-del"),
		PolicyName:     aws.String("Once"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	require.NoError(t, err)

	_, err = svc.DeleteRolePolicy(testAccountID, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String("double-del"),
		PolicyName: aws.String("Once"),
	})
	require.NoError(t, err)

	_, err = svc.DeleteRolePolicy(testAccountID, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String("double-del"),
		PolicyName: aws.String("Once"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestDeleteRolePolicy_RoleNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	_, err := svc.DeleteRolePolicy(testAccountID, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String("ghost"),
		PolicyName: aws.String("Policy"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMNoSuchEntity)
}

func TestDeleteRole_WithInlinePolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "inline-conflict")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("inline-conflict"),
		PolicyName:     aws.String("Blocker"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	require.NoError(t, err)

	_, err = svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{
		RoleName: aws.String("inline-conflict"),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMDeleteConflict)

	// Succeeds once the inline policy is removed.
	_, err = svc.DeleteRolePolicy(testAccountID, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String("inline-conflict"),
		PolicyName: aws.String("Blocker"),
	})
	require.NoError(t, err)

	_, err = svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{
		RoleName: aws.String("inline-conflict"),
	})
	require.NoError(t, err)
}

// TestGetRolePolicies_Inline proves the enforcement resolver walks inline
// policies, not just managed attachments, so an inline statement is evaluated.
func TestGetRolePolicies_Inline(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "inline-eval")

	_, err := svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("inline-eval"),
		PolicyName:     aws.String("InlineAllow"),
		PolicyDocument: aws.String(validPolicyDocument()),
	})
	require.NoError(t, err)

	docs, err := svc.GetRolePolicies(testAccountID, "inline-eval")
	require.NoError(t, err)
	require.Len(t, docs, 1)
	assert.True(t, policiesGrant(docs, "ec2:DescribeInstances"))
}

// TestGetRolePolicies_ManagedAndInline proves managed and inline documents both
// surface from the resolver in one combined set.
func TestGetRolePolicies_ManagedAndInline(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	role := createTestRole(t, svc, "combined-eval")
	policy := createTestPolicy(t, svc, "ManagedAllow")

	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{
		RoleName:  role.RoleName,
		PolicyArn: policy.Arn,
	})
	require.NoError(t, err)

	_, err = svc.PutRolePolicy(testAccountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String("combined-eval"),
		PolicyName:     aws.String("InlineDeny"),
		PolicyDocument: aws.String(inlineDenyDocument()),
	})
	require.NoError(t, err)

	docs, err := svc.GetRolePolicies(testAccountID, "combined-eval")
	require.NoError(t, err)
	require.Len(t, docs, 2)
	assert.True(t, policiesGrant(docs, "ec2:DescribeInstances"), "managed Allow surfaced")
	assert.True(t, policiesGrant(docs, "s3:DeleteObject"), "inline doc surfaced")
}

// ============================================================================
// Account Scoping
// ============================================================================

func TestRoles_AccountScoping(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	accA, err := svc.CreateAccount("Org A")
	require.NoError(t, err)
	accB, err := svc.CreateAccount("Org B")
	require.NoError(t, err)

	// Same role name in two accounts should not collide.
	_, err = svc.CreateRole(accA.AccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("shared-name"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	require.NoError(t, err)

	_, err = svc.CreateRole(accB.AccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("shared-name"),
		AssumeRolePolicyDocument: aws.String(validTrustPolicy()),
	})
	require.NoError(t, err)

	// Each account sees only its own role.
	listA, err := svc.ListRoles(accA.AccountID, &iam.ListRolesInput{})
	require.NoError(t, err)
	require.Len(t, listA.Roles, 1)
	assert.Contains(t, *listA.Roles[0].Arn, accA.AccountID)

	listB, err := svc.ListRoles(accB.AccountID, &iam.ListRolesInput{})
	require.NoError(t, err)
	require.Len(t, listB.Roles, 1)
	assert.Contains(t, *listB.Roles[0].Arn, accB.AccountID)

	// Account A cannot delete Account B's role with the same name — wait,
	// they share the name but live under different KV prefixes. Deleting in
	// A leaves B intact.
	_, err = svc.DeleteRole(accA.AccountID, &iam.DeleteRoleInput{
		RoleName: aws.String("shared-name"),
	})
	require.NoError(t, err)

	_, err = svc.GetRole(accB.AccountID, &iam.GetRoleInput{
		RoleName: aws.String("shared-name"),
	})
	require.NoError(t, err, "Account B's role must survive Account A's delete")
}

// ============================================================================
// Trust Policy Validator — rejected fields (Condition / NotPrincipal /
// NotAction / empty Action / empty Principal). These must fail loudly at
// write time because v1 does not evaluate the rejected fields at runtime,
// and silently accepting them would turn an unenforced-Condition or
// universe-allow NotPrincipal into a security hole.
// ============================================================================

func TestCreateRole_MalformedTrustPolicy_ConditionRejected_StringEquals(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:ExternalId":"abc"}}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("with-externalid"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_ConditionRejected_IpAddress(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole","Condition":{"IpAddress":{"aws:SourceIp":"10.0.0.0/8"}}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("with-sourceip"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

// A StringEquals condition on aws:SourceAccount for sts:AssumeRole is accepted
// at write time, where before every Condition on that action was refused
// outright regardless of key.
func TestCreateRole_TrustPolicy_SourceAccountAccepted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"aws:SourceAccount":"` + testAccountID + `"}}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("with-sourceaccount"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.NoError(t, err)
}

// The ECS module's own aws:SourceArn condition is refused with a message
// naming the key, not a bare MalformedPolicyDocument.
func TestCreateRole_MalformedTrustPolicy_SourceArnRejected_NamesTheKey(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"ArnLike":{"aws:SourceArn":"arn:aws:ecs:ap-southeast-2:` + testAccountID + `:*"}}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("with-sourcearn"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.Error(t, err)

	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, "aws:SourceArn")
	assert.Contains(t, message, "sts:AssumeRole")
}

// TestCreateRole_MalformedTrustPolicy_SourceArnUnderStringEquals_NamesTheKey
// exercises the key-rejection branch directly: StringEquals is the supported
// operator, so the refusal must come from the key itself, not the operator.
func TestCreateRole_MalformedTrustPolicy_SourceArnUnderStringEquals_NamesTheKey(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"aws:SourceArn":"arn:aws:ecs:ap-southeast-2:` + testAccountID + `:*"}}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("with-sourcearn-stringequals"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.Error(t, err)

	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, "aws:SourceArn")
	assert.Contains(t, message, "StringEquals")
	assert.Contains(t, message, "sts:AssumeRole")
}

func TestCreateRole_TrustPolicy_EmptyConditionAccepted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	// Condition: {} is trivially empty — no field actually present at
	// runtime — so the rejection must not fire.
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole","Condition":{}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("empty-cond-obj"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.NoError(t, err)
}

func TestCreateRole_TrustPolicy_NullConditionAccepted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole","Condition":null}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("null-cond"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.NoError(t, err)
}

func TestCreateRole_MalformedTrustPolicy_NotPrincipalRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","NotPrincipal":{"AWS":"arn:aws:iam::123456789012:user/Bob"},"Action":"sts:AssumeRole"}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("notprincipal"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_NotActionRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"NotAction":["sts:AssumeRole"]}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("notaction"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_EmptyActionElement(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	// len(Action) > 0, but the single element is empty — the original
	// validator only checked length, so this would slip through.
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":[""]}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("emptyaction"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_EmptyPrincipalObject(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{},"Action":"sts:AssumeRole"}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("emptyprincipal-obj"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_EmptyPrincipalArray(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":[],"Action":"sts:AssumeRole"}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("emptyprincipal-arr"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestCreateRole_MalformedTrustPolicy_MultiStatementOneForbidden(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	// First statement is clean; the second carries a Condition. The whole
	// document must be rejected — not just the offending statement skipped.
	doc := `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole"},` +
		`{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:ExternalId":"abc"}}}` +
		`]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("multi-forbidden"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestUpdateAssumeRolePolicy_ConditionRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "update-cond")

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:ExternalId":"abc"}}}]}`
	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("update-cond"),
		PolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestUpdateAssumeRolePolicy_NotPrincipalRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "update-notprincipal")

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","NotPrincipal":{"AWS":"arn:aws:iam::123456789012:user/Bob"},"Action":"sts:AssumeRole"}]}`
	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("update-notprincipal"),
		PolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

func TestUpdateAssumeRolePolicy_NotActionRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "update-notaction")

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"NotAction":["sts:AssumeRole"]}]}`
	_, err := svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("update-notaction"),
		PolicyDocument: aws.String(doc),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMMalformedPolicyDocument)
}

// The message is the one AWS returned for a 1001-character description, which
// it checks before the role lookup and the trust policy.
func TestRoleAndPolicy_DescriptionLength(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	const msg = "1 validation error detected: Value at 'description' failed to satisfy constraint: Member must have length less than or equal to 1000"
	tooLong := aws.String(strings.Repeat("é", maxDescriptionLength+1))

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName: aws.String("r"), AssumeRolePolicyDocument: aws.String("{"), Description: tooLong,
	})
	requireIAMError(t, err, awserrors.ErrorValidationError, msg)
	_, err = svc.UpdateRole(testAccountID, &iam.UpdateRoleInput{RoleName: aws.String("missing"), Description: tooLong})
	requireIAMError(t, err, awserrors.ErrorValidationError, msg)
	_, err = svc.UpdateRoleDescription(testAccountID, &iam.UpdateRoleDescriptionInput{RoleName: aws.String("missing"), Description: tooLong})
	requireIAMError(t, err, awserrors.ErrorValidationError, msg)
	_, err = svc.CreatePolicy(testAccountID, &iam.CreatePolicyInput{
		PolicyName: aws.String("p"), PolicyDocument: aws.String("{"), Description: tooLong,
	})
	requireIAMError(t, err, awserrors.ErrorValidationError, msg)

	atMax := aws.String(strings.Repeat("é", maxDescriptionLength))
	_, err = svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName: aws.String("r"), AssumeRolePolicyDocument: aws.String(validTrustPolicy()), Description: atMax,
	})
	require.NoError(t, err)
	_, err = svc.UpdateRole(testAccountID, &iam.UpdateRoleInput{RoleName: aws.String("r"), Description: atMax})
	require.NoError(t, err)
	_, err = svc.CreatePolicy(testAccountID, &iam.CreatePolicyInput{
		PolicyName: aws.String("p"), PolicyDocument: aws.String(validPolicyDocument()), Description: atMax,
	})
	require.NoError(t, err)
}

func TestDeleteRole_RevokesSessionsOnceRecordIsGone(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	revoker := &recordingRevoker{svc: svc}
	svc.SetSessionRevoker(revoker)
	role := createTestRole(t, svc, "retired")

	_, err := svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{RoleName: role.RoleName})
	require.NoError(t, err)

	require.Len(t, revoker.calls, 1)
	assert.Equal(t, revocation{testAccountID, aws.StringValue(role.Arn), aws.StringValue(role.RoleId), true}, revoker.calls[0])
}

func TestDeleteRole_ConflictDoesNotRevoke(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	revoker := &recordingRevoker{svc: svc}
	svc.SetSessionRevoker(revoker)
	role := createTestRole(t, svc, "attached")
	policy := createTestPolicy(t, svc, "RolePolicy")
	_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{RoleName: role.RoleName, PolicyArn: policy.Arn})
	require.NoError(t, err)

	_, err = svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{RoleName: role.RoleName})
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorIAMDeleteConflict)
	assert.Empty(t, revoker.calls, "a role that survives the delete keeps its sessions")
}

func TestDeleteRole_RevocationFailureKeepsDelete(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	revoker := &recordingRevoker{svc: svc, err: errors.New("jetstream unavailable")}
	svc.SetSessionRevoker(revoker)
	role := createTestRole(t, svc, "retired")

	_, err := svc.DeleteRole(testAccountID, &iam.DeleteRoleInput{RoleName: role.RoleName})
	require.NoError(t, err)
	require.Len(t, revoker.calls, 1)

	_, err = svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: role.RoleName})
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity))
}

func webIdentityTrustDoc(action, condition string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::` + testAccountID + `:oidc-provider/oidc.eks.au-mel-1.amazonaws.com/id/ABCDEF"},"Action":"` + action + `","Condition":` + condition + `}]}`
}

func TestCreateRole_TrustPolicy_WebIdentityStringLikeAccepted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := webIdentityTrustDoc("sts:AssumeRoleWithWebIdentity",
		`{"StringEquals":{"oidc.eks.au-mel-1.amazonaws.com/id/ABCDEF:aud":"sts.amazonaws.com"},"StringLike":{"oidc.eks.au-mel-1.amazonaws.com/id/ABCDEF:sub":"system:serviceaccount:kube-system:*"}}`)
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("irsa-stringlike"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.NoError(t, err)
}

func TestCreateRole_TrustPolicy_WebIdentityStringNotEqualsRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := webIdentityTrustDoc("sts:AssumeRoleWithWebIdentity",
		`{"StringNotEquals":{"oidc.eks.au-mel-1.amazonaws.com/id/ABCDEF:sub":"system:serviceaccount:default:bad"}}`)
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("irsa-notequals"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.Error(t, err)

	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, "StringNotEquals")
}

func TestCreateRole_TrustPolicy_AssumeRoleStringLikeRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)

	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringLike":{"aws:SourceAccount":"` + testAccountID + `"}}}]}`
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("assume-stringlike"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.Error(t, err)

	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, "StringLike")
}

func TestTrustPolicy_DropsEmptyPrincipalLists(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	sent := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":[],"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"aws:SourceAccount":123456789012}}}]}`
	want := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"aws:SourceAccount":123456789012}}}]}`

	created, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("empty-principal"),
		AssumeRolePolicyDocument: aws.String(sent),
	})
	require.NoError(t, err)
	assert.JSONEq(t, want, *created.Role.AssumeRolePolicyDocument)
	assert.Contains(t, *created.Role.AssumeRolePolicyDocument, `:123456789012}`, "numbers keep their literal form")
	got, err := svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("empty-principal")})
	require.NoError(t, err)
	assert.JSONEq(t, want, *got.Role.AssumeRolePolicyDocument)

	roleARN := "arn:aws:iam::" + testAccountID + ":role/other"
	_, err = svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
		RoleName:       aws.String("empty-principal"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"` + roleARN + `","Service":[]},"Action":"sts:AssumeRole"}]}`),
	})
	require.NoError(t, err)
	got, err = svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("empty-principal")})
	require.NoError(t, err)
	assert.JSONEq(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"`+roleARN+`"},"Action":"sts:AssumeRole"}]}`, *got.Role.AssumeRolePolicyDocument)
}

// AWS answers an identity with nothing attached with an empty AttachedPolicies
// element; a nil slice marshals to no element at all.
func TestListAttachedPolicies_NoneAttachedIsEmptyNotNil(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "bare-role")
	createTestUser(t, svc, "bare-user")
	createTestGroup(t, svc, "bare-group")

	roleOut, err := svc.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String("bare-role")})
	require.NoError(t, err)
	assert.Equal(t, []*iam.AttachedPolicy{}, roleOut.AttachedPolicies)

	userOut, err := svc.ListAttachedUserPolicies(testAccountID, &iam.ListAttachedUserPoliciesInput{UserName: aws.String("bare-user")})
	require.NoError(t, err)
	assert.Equal(t, []*iam.AttachedPolicy{}, userOut.AttachedPolicies)

	groupOut, err := svc.ListAttachedGroupPolicies(testAccountID, &iam.ListAttachedGroupPoliciesInput{GroupName: aws.String("bare-group")})
	require.NoError(t, err)
	assert.Equal(t, []*iam.AttachedPolicy{}, groupOut.AttachedPolicies)
}
