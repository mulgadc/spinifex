package discover

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verifies: ADR-0021:S8. An Allow that can match a Spinifex-only action is found.
func TestS8_AllowThatMatchesSpinifexOnlyActionsIsFound(t *testing.T) {
	for _, c := range []struct {
		doc  string
		want bool
	}{
		{`{"Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`, true},
		{`{"Statement":[{"Effect":"Allow","Action":["s3:GetObject","*:*"],"Resource":"*"}]}`, true},
		{`{"Statement":[{"Effect":"Allow","Action":"s*:Get*","Resource":"*"}]}`, true},
		{`{"Statement":[{"Effect":"Allow","Action":"Spinifex-Migration:Delete*","Resource":"*"}]}`, true},
		{`{"Statement":[{"Effect":"Allow","NotAction":"iam:*","Resource":"*"}]}`, true},
		{`{"Statement":[{"Effect":"Allow","Action":["s3:*","ec2:Describe*"],"Resource":"*"}]}`, false},
		{`{"Statement":[{"Effect":"Deny","Action":"*","Resource":"*"}]}`, false},
	} {
		doc, want := c.doc, c.want
		note, err := spinifexOnlyAllow(doc)
		require.NoError(t, err, doc)
		assert.Equal(t, want, note != "", "ADR-0021:S8: an Allow that matches a Spinifex-only action prefix is not-supported: %s", doc)
	}
	_, err := spinifexOnlyAllow("{")
	assert.Error(t, err)
}

type fakeIAM struct {
	inline     [][]string // pages of inline policy names
	docs       map[string]string
	refuseDoc  string
	refuseRole bool
}

func (f *fakeIAM) GetInstanceProfile(_ context.Context, in *iam.GetInstanceProfileInput, _ ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error) {
	return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{InstanceProfileName: in.InstanceProfileName,
		Path: aws.String("/"), Roles: []iamtypes.Role{{RoleName: aws.String("web")}}}}, nil
}

func (f *fakeIAM) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	if f.refuseRole {
		return nil, errors.New("AccessDenied")
	}
	return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: in.RoleName, Arn: aws.String("arn:aws:iam::111122223333:role/web"), Path: aws.String("/"),
		AssumeRolePolicyDocument: aws.String(`{"Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)}}, nil
}

func (f *fakeIAM) ListRolePolicies(_ context.Context, in *iam.ListRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error) {
	page := 0
	if in.Marker != nil {
		page = 1
	}
	out := &iam.ListRolePoliciesOutput{PolicyNames: f.inline[page]}
	if page+1 < len(f.inline) {
		out.IsTruncated, out.Marker = true, aws.String("next")
	}
	return out, nil
}

func (f *fakeIAM) GetRolePolicy(_ context.Context, in *iam.GetRolePolicyInput, _ ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error) {
	if aws.ToString(in.PolicyName) == f.refuseDoc {
		return nil, errors.New("AccessDenied")
	}
	return &iam.GetRolePolicyOutput{PolicyDocument: aws.String(f.docs[aws.ToString(in.PolicyName)])}, nil
}

func (f *fakeIAM) ListAttachedRolePolicies(context.Context, *iam.ListAttachedRolePoliciesInput, ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	return &iam.ListAttachedRolePoliciesOutput{}, nil
}

func (f *fakeIAM) GetPolicy(context.Context, *iam.GetPolicyInput, ...func(*iam.Options)) (*iam.GetPolicyOutput, error) {
	return nil, errors.New("not called")
}

func (f *fakeIAM) GetPolicyVersion(context.Context, *iam.GetPolicyVersionInput, ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error) {
	return nil, errors.New("not called")
}

const (
	allowS3 = `{"Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}`
	denyPut = `{"Statement":[{"Effect":"Deny","Action":"s3:PutObject","Resource":"*"}]}`
)

func discoverRole(t *testing.T, f *fakeIAM) *Map {
	t.Helper()
	e := &enumerator{c: Clients{IAM: f}, m: &Map{}}
	e.profile(t.Context(), "arn:aws:iam::111122223333:instance-profile/web")
	Assess(e.m, Destination{AccountID: "444455556666"})
	return e.m
}

// Verifies: ADR-0021:S7. The closure reads every page of a role's policies.
func TestS7_DenyOnASecondPolicyPageIsDiscovered(t *testing.T) {
	m := discoverRole(t, &fakeIAM{inline: [][]string{{"allow"}, {"deny"}}, docs: map[string]string{"allow": allowS3, "deny": denyPut}})

	deny := m.ByID()["arn:aws:iam::111122223333:role/web:deny"]
	require.NotNil(t, deny, "ADR-0021:S7: the closure reads every policy page; follow the Marker of ListRolePolicies")
	assert.Equal(t, StatusSupported, m.ByID()["arn:aws:iam::111122223333:role/web"].Status)
}

// Verifies: ADR-0021:S7. A failed policy read blocks the role.
func TestS7_RefusedPolicyReadBlocksTheRole(t *testing.T) {
	m := discoverRole(t, &fakeIAM{inline: [][]string{{"allow", "deny"}}, docs: map[string]string{"allow": allowS3, "deny": denyPut}, refuseDoc: "deny"})

	role := m.ByID()["arn:aws:iam::111122223333:role/web"]
	assert.Equal(t, StatusNotSupported, role.Status, "ADR-0021:S7: a failed closure read blocks the verdict")
	assert.Contains(t, role.Differences[0], "GetRolePolicy deny")
}

// Verifies: ADR-0021:S7. A failed role read blocks the instance profile.
func TestS7_RefusedRoleReadBlocksTheProfile(t *testing.T) {
	m := discoverRole(t, &fakeIAM{refuseRole: true})

	p := m.ByID()["arn:aws:iam::111122223333:instance-profile/web"]
	assert.Equal(t, StatusNotSupported, p.Status, "ADR-0021:S7: a failed closure read blocks the verdict")
	assert.Contains(t, p.Differences[0], "GetRole web")
}
