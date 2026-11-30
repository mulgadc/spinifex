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
