package awsapi_test

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	iamawsapi "github.com/mulgadc/spinifex/spinifex/domains/iam/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAccountID = "000000000000"

// listStub serves fixed lists in whatever order the test gives, as the KV
// bucket does, and counts service calls.
type listStub struct {
	iamdomain.IAMService

	users    []string
	versions []string
	entities func() *iam.ListEntitiesForPolicyOutput
	calls    int
}

func (s *listStub) ListUsers(_ string, _ *iam.ListUsersInput) (*iam.ListUsersOutput, error) {
	s.calls++
	users := make([]*iam.User, 0, len(s.users))
	for _, name := range s.users {
		users = append(users, &iam.User{UserName: aws.String(name)})
	}
	return &iam.ListUsersOutput{Users: users, IsTruncated: aws.Bool(false)}, nil
}

func (s *listStub) ListPolicyVersions(_ string, _ *iam.ListPolicyVersionsInput) (*iam.ListPolicyVersionsOutput, error) {
	s.calls++
	versions := make([]*iam.PolicyVersion, 0, len(s.versions))
	for _, id := range s.versions {
		versions = append(versions, &iam.PolicyVersion{VersionId: aws.String(id)})
	}
	return &iam.ListPolicyVersionsOutput{Versions: versions, IsTruncated: aws.Bool(false)}, nil
}

func (s *listStub) ListEntitiesForPolicy(_ string, _ *iam.ListEntitiesForPolicyInput) (*iam.ListEntitiesForPolicyOutput, error) {
	return s.entities(), nil
}

func userNames(users []*iam.User) []string {
	names := make([]string, 0, len(users))
	for _, u := range users {
		names = append(names, aws.StringValue(u.UserName))
	}
	return names
}

func listUsers(t *testing.T, svc *listStub, marker *string, maxItems int64) *iam.ListUsersOutput {
	t.Helper()
	out, err := iamawsapi.ListUsers(testAccountID, &iam.ListUsersInput{Marker: marker, MaxItems: aws.Int64(maxItems)}, svc)
	require.NoError(t, err)
	return out
}

func TestListUsers_MaxItemsTruncatesAndMarkerResumes(t *testing.T) {
	svc := &listStub{users: []string{"carol", "alice", "bob"}}

	first := listUsers(t, svc, nil, 2)
	assert.Equal(t, []string{"alice", "bob"}, userNames(first.Users))
	assert.True(t, aws.BoolValue(first.IsTruncated))
	require.NotNil(t, first.Marker)

	second := listUsers(t, svc, first.Marker, 2)
	assert.Equal(t, []string{"carol"}, userNames(second.Users))
	assert.False(t, aws.BoolValue(second.IsTruncated))
	assert.Nil(t, second.Marker)
}

func TestListUsers_DefaultPageIs100(t *testing.T) {
	svc := &listStub{}
	for i := range 101 {
		svc.users = append(svc.users, fmt.Sprintf("user%03d", i))
	}

	out, err := iamawsapi.ListUsers(testAccountID, &iam.ListUsersInput{}, svc)
	require.NoError(t, err)
	assert.Len(t, out.Users, 100)
	assert.True(t, aws.BoolValue(out.IsTruncated))
	require.NotNil(t, out.Marker)
}

func TestListUsers_ExactFitIsNotTruncated(t *testing.T) {
	svc := &listStub{users: []string{"a", "b"}}

	out := listUsers(t, svc, nil, 2)
	assert.Len(t, out.Users, 2)
	assert.False(t, aws.BoolValue(out.IsTruncated))
	assert.Nil(t, out.Marker)
}

func TestListUsers_EmptyAccountIsOneUntruncatedPage(t *testing.T) {
	out := listUsers(t, &listStub{}, nil, 2)
	assert.Empty(t, out.Users)
	assert.False(t, aws.BoolValue(out.IsTruncated))
	assert.Nil(t, out.Marker)
}

// The marker names the next user to return, so the next page neither repeats nor
// skips a user when the list changes around the boundary between calls.
func TestListUsers_MarkerSurvivesChangesBetweenPages(t *testing.T) {
	svc := &listStub{users: []string{"a", "b", "c", "d"}}
	first := listUsers(t, svc, nil, 2)
	require.Equal(t, []string{"a", "b"}, userNames(first.Users))

	svc.users = []string{"d", "c", "aa", "a"}
	second := listUsers(t, svc, first.Marker, 2)
	assert.Equal(t, []string{"c", "d"}, userNames(second.Users))
	assert.False(t, aws.BoolValue(second.IsTruncated))
}

// Deleting the user the marker resumes at, between pages, skips no other user.
func TestListUsers_DeletionBetweenPagesSkipsNothing(t *testing.T) {
	svc := &listStub{users: []string{"a", "b", "c", "d", "e"}}
	first := listUsers(t, svc, nil, 2)
	require.Equal(t, []string{"a", "b"}, userNames(first.Users))

	svc.users = []string{"a", "d", "e"}
	second := listUsers(t, svc, first.Marker, 2)
	assert.Equal(t, []string{"d", "e"}, userNames(second.Users))
	assert.Nil(t, second.Marker)
}

func TestListPolicyVersions_DeletionBetweenPagesSkipsNothing(t *testing.T) {
	svc := &listStub{versions: []string{"v1", "v2", "v3", "v4"}}
	input := &iam.ListPolicyVersionsInput{PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess"), MaxItems: aws.Int64(2)}
	first, err := iamawsapi.ListPolicyVersions(testAccountID, input, svc)
	require.NoError(t, err)
	require.Len(t, first.Versions, 2)

	svc.versions = []string{"v1", "v3", "v4"}
	input.Marker = first.Marker
	second, err := iamawsapi.ListPolicyVersions(testAccountID, input, svc)
	require.NoError(t, err)
	require.Len(t, second.Versions, 1)
	assert.Equal(t, "v1", aws.StringValue(second.Versions[0].VersionId))
}

// A marker of the earlier format, the bare base64 of the last key returned, is
// refused with the error AWS gives a marker it did not issue.
func TestList_RefusesEarlierMarkerFormat(t *testing.T) {
	svc := &listStub{users: []string{"a", "b", "c"}, versions: []string{"v1", "v2", "v3"}}
	_, err := iamawsapi.ListUsers(testAccountID, &iam.ListUsersInput{Marker: aws.String(base64.RawURLEncoding.EncodeToString([]byte("a")))}, svc)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
	assert.Zero(t, svc.calls)

	_, err = iamawsapi.ListPolicyVersions(testAccountID, &iam.ListPolicyVersionsInput{PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess"), Marker: aws.String(base64.RawURLEncoding.EncodeToString([]byte("v3")))}, svc)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
}

func TestListUsers_RefusesAMarkerFromAnotherOperation(t *testing.T) {
	svc := &listStub{users: []string{"a", "b", "c"}}
	_, err := iamawsapi.ListUsers(testAccountID, &iam.ListUsersInput{Marker: aws.String(paging.EncodeToken("ListRoles", "b"))}, svc)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
	assert.Zero(t, svc.calls)
}

func TestListUsers_RejectsBadPagingBeforeListing(t *testing.T) {
	tests := []struct {
		name  string
		input *iam.ListUsersInput
	}{
		{"MaxItems zero", &iam.ListUsersInput{MaxItems: aws.Int64(0)}},
		{"MaxItems above 1000", &iam.ListUsersInput{MaxItems: aws.Int64(1001)}},
		{"empty Marker", &iam.ListUsersInput{Marker: aws.String("")}},
		{"undecodable Marker", &iam.ListUsersInput{Marker: aws.String("not a marker!")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &listStub{users: []string{"a"}}
			_, err := iamawsapi.ListUsers(testAccountID, tc.input, svc)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
			assert.Zero(t, svc.calls)
		})
	}
}

// listAliasesStub counts calls so a rejected page proves the service never ran.
type listAliasesStub struct {
	iamdomain.IAMService

	calls int
}

func (s *listAliasesStub) ListAccountAliases(_ string, _ *iam.ListAccountAliasesInput) (*iam.ListAccountAliasesOutput, error) {
	s.calls++
	return &iam.ListAccountAliasesOutput{AccountAliases: []*string{}}, nil
}

func TestListAccountAliases_RejectsBadPagingBeforeListing(t *testing.T) {
	tests := []struct {
		name  string
		input *iam.ListAccountAliasesInput
	}{
		{"MaxItems zero", &iam.ListAccountAliasesInput{MaxItems: aws.Int64(0)}},
		{"MaxItems above 1000", &iam.ListAccountAliasesInput{MaxItems: aws.Int64(1001)}},
		{"undecodable Marker", &iam.ListAccountAliasesInput{Marker: aws.String("not a marker!")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &listAliasesStub{}
			_, err := iamawsapi.ListAccountAliases(testAccountID, tc.input, svc)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
			assert.Zero(t, svc.calls)
		})
	}
}

func TestListUsers_MaxItemsBoundsAccepted(t *testing.T) {
	svc := &listStub{users: []string{"a", "b"}}
	assert.Len(t, listUsers(t, svc, nil, 1).Users, 1)
	assert.Len(t, listUsers(t, svc, nil, 1000).Users, 2)
}

func TestListPolicyVersions_PagesNewestFirst(t *testing.T) {
	svc := &listStub{versions: []string{"v2", "v10", "v9"}}
	ids := func(out *iam.ListPolicyVersionsOutput) []string {
		var got []string
		for _, v := range out.Versions {
			got = append(got, aws.StringValue(v.VersionId))
		}
		return got
	}

	first, err := iamawsapi.ListPolicyVersions(testAccountID, &iam.ListPolicyVersionsInput{PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess"), MaxItems: aws.Int64(2)}, svc)
	require.NoError(t, err)
	assert.Equal(t, []string{"v10", "v9"}, ids(first))
	assert.True(t, aws.BoolValue(first.IsTruncated))

	second, err := iamawsapi.ListPolicyVersions(testAccountID, &iam.ListPolicyVersionsInput{PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess"), MaxItems: aws.Int64(2), Marker: first.Marker}, svc)
	require.NoError(t, err)
	assert.Equal(t, []string{"v2"}, ids(second))
	assert.False(t, aws.BoolValue(second.IsTruncated))
}

// Groups, roles and users share one MaxItems, so a page can end partway
// through one list and the next page picks up in it.
func TestListEntitiesForPolicy_PagesAcrossAllThreeLists(t *testing.T) {
	svc := &listStub{entities: func() *iam.ListEntitiesForPolicyOutput {
		return &iam.ListEntitiesForPolicyOutput{
			PolicyUsers:  []*iam.PolicyUser{{UserName: aws.String("u1")}},
			PolicyRoles:  []*iam.PolicyRole{{RoleName: aws.String("r2")}, {RoleName: aws.String("r1")}},
			PolicyGroups: []*iam.PolicyGroup{{GroupName: aws.String("g1")}},
		}
	}}
	input := &iam.ListEntitiesForPolicyInput{PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess"), MaxItems: aws.Int64(2)}

	first, err := iamawsapi.ListEntitiesForPolicy(testAccountID, input, svc)
	require.NoError(t, err)
	require.Len(t, first.PolicyGroups, 1)
	require.Len(t, first.PolicyRoles, 1)
	assert.Equal(t, "r1", aws.StringValue(first.PolicyRoles[0].RoleName))
	assert.Empty(t, first.PolicyUsers)
	assert.NotNil(t, first.PolicyUsers)
	assert.True(t, aws.BoolValue(first.IsTruncated))

	input.Marker = first.Marker
	second, err := iamawsapi.ListEntitiesForPolicy(testAccountID, input, svc)
	require.NoError(t, err)
	assert.Empty(t, second.PolicyGroups)
	require.Len(t, second.PolicyRoles, 1)
	assert.Equal(t, "r2", aws.StringValue(second.PolicyRoles[0].RoleName))
	require.Len(t, second.PolicyUsers, 1)
	assert.False(t, aws.BoolValue(second.IsTruncated))
	assert.Nil(t, second.Marker)
}

// Paging before the usage filter would return a truncated first page.
func TestListPolicies_PagesAfterUsageFilter(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:DescribeInstances","Resource":"*"}]}`
	for _, name := range []string{"A", "B", "C"} {
		_, err = svc.CreatePolicy(testAccountID, &iam.CreatePolicyInput{PolicyName: aws.String(name), PolicyDocument: aws.String(doc)})
		require.NoError(t, err)
	}

	input := &iam.ListPoliciesInput{PolicyUsageFilter: aws.String("PermissionsBoundary"), MaxItems: aws.Int64(1)}
	out, err := iamawsapi.ListPolicies(testAccountID, input, svc)
	require.NoError(t, err)
	assert.NotNil(t, out.Policies)
	assert.Empty(t, out.Policies)
	assert.False(t, aws.BoolValue(out.IsTruncated))
	assert.Nil(t, out.Marker)
}

// A Marker that decodes but names no version would match no position, so the
// page walk would end early with IsTruncated=false.
func TestListPolicyVersions_RejectsMarkerThatIsNotAVersion(t *testing.T) {
	for _, key := range []string{"foo", "v0", "1", "v01"} {
		t.Run(key, func(t *testing.T) {
			svc := &listStub{versions: []string{"v1", "v2"}}
			_, err := iamawsapi.ListPolicyVersions(testAccountID, &iam.ListPolicyVersionsInput{PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess"), Marker: aws.String(paging.EncodeToken("ListPolicyVersions", key))}, svc)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
			assert.Zero(t, svc.calls)
		})
	}
}

// pagedStub returns the same unsorted names from every paged list action.
type pagedStub struct {
	iamdomain.IAMService

	names []string
	calls int
}

func (s *pagedStub) strs() []*string {
	s.calls++
	out := make([]*string, 0, len(s.names))
	for _, n := range s.names {
		out = append(out, aws.String(n))
	}
	return out
}

func (s *pagedStub) users() []*iam.User {
	var out []*iam.User
	for _, n := range s.strs() {
		out = append(out, &iam.User{UserName: n})
	}
	return out
}

func (s *pagedStub) groups() []*iam.Group {
	var out []*iam.Group
	for _, n := range s.strs() {
		out = append(out, &iam.Group{GroupName: n})
	}
	return out
}

func (s *pagedStub) tags() []*iam.Tag {
	var out []*iam.Tag
	for _, n := range s.strs() {
		out = append(out, &iam.Tag{Key: n, Value: aws.String("v")})
	}
	return out
}

func (s *pagedStub) attached() []*iam.AttachedPolicy {
	var out []*iam.AttachedPolicy
	for _, n := range s.strs() {
		out = append(out, &iam.AttachedPolicy{PolicyName: n, PolicyArn: aws.String("arn:aws:iam::000000000000:policy/" + *n)})
	}
	return out
}

func (s *pagedStub) profiles() []*iam.InstanceProfile {
	var out []*iam.InstanceProfile
	for _, n := range s.strs() {
		out = append(out, &iam.InstanceProfile{InstanceProfileName: n})
	}
	return out
}

func (s *pagedStub) GetGroup(_ string, _ *iam.GetGroupInput) (*iam.GetGroupOutput, error) {
	return &iam.GetGroupOutput{Group: &iam.Group{GroupName: aws.String("g")}, Users: s.users()}, nil
}

func (s *pagedStub) ListGroups(_ string, _ *iam.ListGroupsInput) (*iam.ListGroupsOutput, error) {
	return &iam.ListGroupsOutput{Groups: s.groups()}, nil
}

func (s *pagedStub) ListGroupsForUser(_ string, _ *iam.ListGroupsForUserInput) (*iam.ListGroupsForUserOutput, error) {
	return &iam.ListGroupsForUserOutput{Groups: s.groups()}, nil
}

func (s *pagedStub) ListAttachedGroupPolicies(_ string, _ *iam.ListAttachedGroupPoliciesInput) (*iam.ListAttachedGroupPoliciesOutput, error) {
	return &iam.ListAttachedGroupPoliciesOutput{AttachedPolicies: s.attached()}, nil
}

func (s *pagedStub) ListGroupPolicies(_ string, _ *iam.ListGroupPoliciesInput) (*iam.ListGroupPoliciesOutput, error) {
	return &iam.ListGroupPoliciesOutput{PolicyNames: s.strs()}, nil
}

func (s *pagedStub) ListOpenIDConnectProviderTags(_ string, _ *iam.ListOpenIDConnectProviderTagsInput) (*iam.ListOpenIDConnectProviderTagsOutput, error) {
	return &iam.ListOpenIDConnectProviderTagsOutput{Tags: s.tags()}, nil
}

func (s *pagedStub) ListPolicies(_ string, _ *iam.ListPoliciesInput) (*iam.ListPoliciesOutput, error) {
	var out []*iam.Policy
	for _, p := range s.attached() {
		out = append(out, &iam.Policy{PolicyName: p.PolicyName, Arn: p.PolicyArn})
	}
	return &iam.ListPoliciesOutput{Policies: out}, nil
}

func (s *pagedStub) ListAttachedUserPolicies(_ string, _ *iam.ListAttachedUserPoliciesInput) (*iam.ListAttachedUserPoliciesOutput, error) {
	return &iam.ListAttachedUserPoliciesOutput{AttachedPolicies: s.attached()}, nil
}

func (s *pagedStub) ListPolicyTags(_ string, _ *iam.ListPolicyTagsInput) (*iam.ListPolicyTagsOutput, error) {
	return &iam.ListPolicyTagsOutput{Tags: s.tags()}, nil
}

func (s *pagedStub) ListAccessKeys(_ string, _ *iam.ListAccessKeysInput) (*iam.ListAccessKeysOutput, error) {
	var out []*iam.AccessKeyMetadata
	for _, n := range s.strs() {
		out = append(out, &iam.AccessKeyMetadata{AccessKeyId: n})
	}
	return &iam.ListAccessKeysOutput{AccessKeyMetadata: out}, nil
}

func (s *pagedStub) ListInstanceProfiles(_ string, _ *iam.ListInstanceProfilesInput) (*iam.ListInstanceProfilesOutput, error) {
	return &iam.ListInstanceProfilesOutput{InstanceProfiles: s.profiles()}, nil
}

func (s *pagedStub) ListInstanceProfilesForRole(_ string, _ *iam.ListInstanceProfilesForRoleInput) (*iam.ListInstanceProfilesForRoleOutput, error) {
	return &iam.ListInstanceProfilesForRoleOutput{InstanceProfiles: s.profiles()}, nil
}

func (s *pagedStub) ListInstanceProfileTags(_ string, _ *iam.ListInstanceProfileTagsInput) (*iam.ListInstanceProfileTagsOutput, error) {
	return &iam.ListInstanceProfileTagsOutput{Tags: s.tags()}, nil
}

func (s *pagedStub) ListRoles(_ string, _ *iam.ListRolesInput) (*iam.ListRolesOutput, error) {
	var out []*iam.Role
	for _, n := range s.strs() {
		out = append(out, &iam.Role{RoleName: n})
	}
	return &iam.ListRolesOutput{Roles: out}, nil
}

func (s *pagedStub) ListAttachedRolePolicies(_ string, _ *iam.ListAttachedRolePoliciesInput) (*iam.ListAttachedRolePoliciesOutput, error) {
	return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: s.attached()}, nil
}

func (s *pagedStub) ListRolePolicies(_ string, _ *iam.ListRolePoliciesInput) (*iam.ListRolePoliciesOutput, error) {
	return &iam.ListRolePoliciesOutput{PolicyNames: s.strs()}, nil
}

func (s *pagedStub) ListRoleTags(_ string, _ *iam.ListRoleTagsInput) (*iam.ListRoleTagsOutput, error) {
	return &iam.ListRoleTagsOutput{Tags: s.tags()}, nil
}

func (s *pagedStub) ListUserPolicies(_ string, _ *iam.ListUserPoliciesInput) (*iam.ListUserPoliciesOutput, error) {
	return &iam.ListUserPoliciesOutput{PolicyNames: s.strs()}, nil
}

func (s *pagedStub) ListUserTags(_ string, _ *iam.ListUserTagsInput) (*iam.ListUserTagsOutput, error) {
	return &iam.ListUserTagsOutput{Tags: s.tags()}, nil
}

// page is one response reduced to what a page walk reads.
type page struct {
	keys      []string
	marker    *string
	truncated bool
}

func pageOf[T any](items []T, key func(T) string, marker *string, truncated *bool) page {
	p := page{marker: marker, truncated: aws.BoolValue(truncated)}
	for _, it := range items {
		p.keys = append(p.keys, key(it))
	}
	return p
}

func pageOrErr[O any](out *O, err error, toPage func(*O) page) (page, error) {
	if err != nil {
		return page{}, err
	}
	return toPage(out), nil
}

var (
	userName    = func(u *iam.User) string { return aws.StringValue(u.UserName) }
	groupName   = func(g *iam.Group) string { return aws.StringValue(g.GroupName) }
	tagName     = func(t *iam.Tag) string { return aws.StringValue(t.Key) }
	policyName  = func(p *iam.AttachedPolicy) string { return aws.StringValue(p.PolicyName) }
	profileName = func(p *iam.InstanceProfile) string { return aws.StringValue(p.InstanceProfileName) }
	str         = aws.StringValue
)

// pagedActions calls each paged action with Marker and MaxItems and the
// parameters it requires.
var pagedActions = []struct {
	name string
	call func(svc iamdomain.IAMService, m *string, n *int64) (page, error)
}{
	{"GetGroup", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.GetGroup(testAccountID, &iam.GetGroupInput{GroupName: aws.String("g"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.GetGroupOutput) page { return pageOf(o.Users, userName, o.Marker, o.IsTruncated) })
	}},
	{"ListGroups", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListGroups(testAccountID, &iam.ListGroupsInput{Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListGroupsOutput) page { return pageOf(o.Groups, groupName, o.Marker, o.IsTruncated) })
	}},
	{"ListGroupsForUser", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListGroupsForUser(testAccountID, &iam.ListGroupsForUserInput{UserName: aws.String("u"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListGroupsForUserOutput) page { return pageOf(o.Groups, groupName, o.Marker, o.IsTruncated) })
	}},
	{"ListAttachedGroupPolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListAttachedGroupPolicies(testAccountID, &iam.ListAttachedGroupPoliciesInput{GroupName: aws.String("g"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListAttachedGroupPoliciesOutput) page {
			return pageOf(o.AttachedPolicies, policyName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListGroupPolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListGroupPolicies(testAccountID, &iam.ListGroupPoliciesInput{GroupName: aws.String("g"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListGroupPoliciesOutput) page { return pageOf(o.PolicyNames, str, o.Marker, o.IsTruncated) })
	}},
	{"ListOpenIDConnectProviderTags", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListOpenIDConnectProviderTags(testAccountID, &iam.ListOpenIDConnectProviderTagsInput{OpenIDConnectProviderArn: aws.String("arn:aws:iam::000000000000:oidc-provider/example.com"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListOpenIDConnectProviderTagsOutput) page {
			return pageOf(o.Tags, tagName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListPolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListPolicies(testAccountID, &iam.ListPoliciesInput{Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListPoliciesOutput) page {
			return pageOf(o.Policies, func(p *iam.Policy) string { return aws.StringValue(p.PolicyName) }, o.Marker, o.IsTruncated)
		})
	}},
	{"ListAttachedUserPolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListAttachedUserPolicies(testAccountID, &iam.ListAttachedUserPoliciesInput{UserName: aws.String("u"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListAttachedUserPoliciesOutput) page {
			return pageOf(o.AttachedPolicies, policyName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListPolicyTags", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListPolicyTags(testAccountID, &iam.ListPolicyTagsInput{PolicyArn: aws.String("arn:aws:iam::000000000000:policy/p"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListPolicyTagsOutput) page { return pageOf(o.Tags, tagName, o.Marker, o.IsTruncated) })
	}},
	{"ListAccessKeys", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListAccessKeys(testAccountID, &iam.ListAccessKeysInput{UserName: aws.String("u"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListAccessKeysOutput) page {
			return pageOf(o.AccessKeyMetadata, func(k *iam.AccessKeyMetadata) string { return aws.StringValue(k.AccessKeyId) }, o.Marker, o.IsTruncated)
		})
	}},
	{"ListInstanceProfiles", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListInstanceProfiles(testAccountID, &iam.ListInstanceProfilesInput{Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListInstanceProfilesOutput) page {
			return pageOf(o.InstanceProfiles, profileName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListInstanceProfilesForRole", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListInstanceProfilesForRole(testAccountID, &iam.ListInstanceProfilesForRoleInput{RoleName: aws.String("r"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListInstanceProfilesForRoleOutput) page {
			return pageOf(o.InstanceProfiles, profileName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListInstanceProfileTags", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListInstanceProfileTags(testAccountID, &iam.ListInstanceProfileTagsInput{InstanceProfileName: aws.String("ip"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListInstanceProfileTagsOutput) page {
			return pageOf(o.Tags, tagName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListRoles", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListRoles(testAccountID, &iam.ListRolesInput{Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListRolesOutput) page {
			return pageOf(o.Roles, func(r *iam.Role) string { return aws.StringValue(r.RoleName) }, o.Marker, o.IsTruncated)
		})
	}},
	{"ListAttachedRolePolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListAttachedRolePolicies(testAccountID, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String("r"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListAttachedRolePoliciesOutput) page {
			return pageOf(o.AttachedPolicies, policyName, o.Marker, o.IsTruncated)
		})
	}},
	{"ListRolePolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListRolePolicies(testAccountID, &iam.ListRolePoliciesInput{RoleName: aws.String("r"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListRolePoliciesOutput) page { return pageOf(o.PolicyNames, str, o.Marker, o.IsTruncated) })
	}},
	{"ListRoleTags", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListRoleTags(testAccountID, &iam.ListRoleTagsInput{RoleName: aws.String("r"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListRoleTagsOutput) page { return pageOf(o.Tags, tagName, o.Marker, o.IsTruncated) })
	}},
	{"ListUserPolicies", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListUserPolicies(testAccountID, &iam.ListUserPoliciesInput{UserName: aws.String("u"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListUserPoliciesOutput) page { return pageOf(o.PolicyNames, str, o.Marker, o.IsTruncated) })
	}},
	{"ListUserTags", func(svc iamdomain.IAMService, m *string, n *int64) (page, error) {
		out, err := iamawsapi.ListUserTags(testAccountID, &iam.ListUserTagsInput{UserName: aws.String("u"), Marker: m, MaxItems: n}, svc)
		return pageOrErr(out, err, func(o *iam.ListUserTagsOutput) page { return pageOf(o.Tags, tagName, o.Marker, o.IsTruncated) })
	}},
}

// With MaxItems=1 every page holds one item, IsTruncated is set exactly when a
// Marker comes back, and following the Marker sees each item once in order.
func TestPagedActions_WalkOneItemPerPage(t *testing.T) {
	for _, tc := range pagedActions {
		t.Run(tc.name, func(t *testing.T) {
			svc := &pagedStub{names: []string{"c", "a", "b"}}
			var seen []string
			var marker *string
			for range 4 {
				p, err := tc.call(svc, marker, aws.Int64(1))
				require.NoError(t, err)
				require.Len(t, p.keys, 1)
				assert.Equal(t, p.marker != nil, p.truncated, "IsTruncated must match Marker")
				seen = append(seen, p.keys...)
				if marker = p.marker; marker == nil {
					break
				}
			}
			assert.Equal(t, []string{"a", "b", "c"}, seen)
		})
	}
}

// An account with nothing to list answers one empty, untruncated page.
func TestPagedActions_EmptyListIsOneUntruncatedPage(t *testing.T) {
	for _, tc := range pagedActions {
		t.Run(tc.name, func(t *testing.T) {
			p, err := tc.call(&pagedStub{}, nil, nil)
			require.NoError(t, err)
			assert.Empty(t, p.keys)
			assert.Nil(t, p.marker)
			assert.False(t, p.truncated)
		})
	}
}

func TestPagedActions_RejectBadMarkerBeforeListing(t *testing.T) {
	for _, tc := range pagedActions {
		t.Run(tc.name, func(t *testing.T) {
			svc := &pagedStub{names: []string{"a"}}
			_, err := tc.call(svc, aws.String("not a marker!"), nil)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationError), "got %v", err)
			assert.Zero(t, svc.calls)
		})
	}
}
