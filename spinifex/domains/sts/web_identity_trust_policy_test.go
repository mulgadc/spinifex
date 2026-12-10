package sts

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testIRSAIssuer  = "https://oidc.eks.au-mel-1.amazonaws.com/id/ABCDEF0123456789"
	testIRSAFedARN  = "arn:aws:iam::000000000001:oidc-provider/oidc.eks.au-mel-1.amazonaws.com/id/ABCDEF0123456789"
	testIRSASubject = "system:serviceaccount:kube-system:aws-node"
)

func irsaIdentity() webIdentityContext {
	return webIdentityContext{
		federatedPrincipalARN: testIRSAFedARN,
		issuer:                testIRSAIssuer,
		subject:               testIRSASubject,
		audience:              []string{irsaExpectedAudience},
	}
}

// irsaPolicy builds an Allow trust policy with one Condition block.
func irsaPolicy(condition string) string {
	return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":%s}]}`,
		testIRSAFedARN, condition)
}

func TestEvalWebIdentity_ConditionKeys(t *testing.T) {
	t.Parallel()
	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	legacy := testIRSAIssuer

	tests := []struct {
		name      string
		condition string
		grant     bool
	}{
		{
			name:      "AWS-form sub+aud grants",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q,%q:%q}}`, awsKey+":sub", testIRSASubject, awsKey+":aud", irsaExpectedAudience),
			grant:     true,
		},
		{
			name:      "AWS-form mismatched sub denies",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q,%q:%q}}`, awsKey+":sub", "system:serviceaccount:default:other", awsKey+":aud", irsaExpectedAudience),
		},
		{
			name:      "AWS-form mismatched aud denies",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q,%q:%q}}`, awsKey+":sub", testIRSASubject, awsKey+":aud", "other.example.com"),
		},
		{
			name:      "AWS-form aud array grants when any entry matches",
			condition: fmt.Sprintf(`{"StringEquals":{%q:[%q,%q]}}`, awsKey+":aud", "other.example.com", irsaExpectedAudience),
			grant:     true,
		},
		{
			name:      "legacy https:// form still grants",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q,%q:%q}}`, legacy+":sub", testIRSASubject, legacy+":aud", irsaExpectedAudience),
			grant:     true,
		},
		{
			name:      "StringLike sub wildcard grants",
			condition: fmt.Sprintf(`{"StringLike":{%q:%q}}`, awsKey+":sub", "system:serviceaccount:kube-system:*"),
			grant:     true,
		},
		{
			name:      "StringLike sub single-char wildcard grants",
			condition: fmt.Sprintf(`{"StringLike":{%q:%q}}`, awsKey+":sub", "system:serviceaccount:kube-system:aws-nod?"),
			grant:     true,
		},
		{
			name:      "StringLike sub non-matching pattern denies",
			condition: fmt.Sprintf(`{"StringLike":{%q:%q}}`, awsKey+":sub", "system:serviceaccount:default:*"),
		},
		{
			name:      "StringLike is case-sensitive",
			condition: fmt.Sprintf(`{"StringLike":{%q:%q}}`, awsKey+":sub", "SYSTEM:serviceaccount:kube-system:*"),
		},
		{
			name:      "StringLike on legacy-form key grants",
			condition: fmt.Sprintf(`{"StringLike":{%q:%q}}`, legacy+":sub", "system:serviceaccount:kube-system:*"),
			grant:     true,
		},
		{
			name: "StringEquals aud + StringLike sub grants when both hold",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q},"StringLike":{%q:%q}}`,
				awsKey+":aud", irsaExpectedAudience, awsKey+":sub", "system:serviceaccount:kube-system:*"),
			grant: true,
		},
		{
			name: "StringEquals aud + StringLike sub denies when aud fails",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q},"StringLike":{%q:%q}}`,
				awsKey+":aud", "other.example.com", awsKey+":sub", "system:serviceaccount:kube-system:*"),
		},
		{
			name: "StringEquals aud + StringLike sub denies when sub fails",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q},"StringLike":{%q:%q}}`,
				awsKey+":aud", irsaExpectedAudience, awsKey+":sub", "system:serviceaccount:default:*"),
		},
		{
			name:      "unknown key denies",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q}}`, awsKey+":email", "a@example.com"),
		},
		{
			name:      "key for a different issuer denies",
			condition: fmt.Sprintf(`{"StringEquals":{%q:%q}}`, "oidc.eks.au-mel-1.amazonaws.com/id/OTHER:sub", testIRSASubject),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := evalTrustPolicyForWebIdentity(irsaPolicy(tt.condition), irsaIdentity())
			if tt.grant {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, awserrors.ErrorAccessDenied, err.Error())
		})
	}
}

// An explicit Deny with a StringLike condition on the AWS-form key must still win over an Allow.
func TestEvalWebIdentity_ExplicitDenyAWSFormStringLike(t *testing.T) {
	t.Parallel()

	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity"},
		{"Effect":"Deny","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringLike":{%q:%q}}}
	]}`, testIRSAFedARN, testIRSAFedARN, awsKey+":sub", "system:serviceaccount:kube-system:*")

	err := evalTrustPolicyForWebIdentity(policy, irsaIdentity())
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorAccessDenied, err.Error())
}

// The stock Terraform IRSA trust policy keys on the issuer without its scheme.
func TestAssumeRoleWithWebIdentity_AWSFormConditionKeys(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	f := newWebIdentityFixture(t, svc, testCallerAccountID)
	prefix := strings.TrimPrefix(f.issuer, "https://")

	policyFor := func(sub string) string {
		return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{%q:%q,%q:%q}}}]}`,
			f.federatedARN, prefix+":sub", sub, prefix+":aud", irsaExpectedAudience)
	}
	assume := func(roleArn *string) error {
		_, err := svc.AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          roleArn,
			RoleSessionName:  aws.String("sess"),
			WebIdentityToken: aws.String(f.signToken(f.defaultClaims())),
		})
		return err
	}

	granted := createRoleForFixture(t, svc, testCallerAccountID, "irsa-aws-form-ok", policyFor("system:serviceaccount:default:my-sa"))
	require.NoError(t, assume(granted.Arn))

	denied := createRoleForFixture(t, svc, testCallerAccountID, "irsa-aws-form-bad", policyFor("system:serviceaccount:default:other-sa"))
	err := assume(denied.Arn)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorAccessDenied, err.Error())
}

// A provider registered with a trailing-slash issuer keeps matching Principal.Federated.
func TestAssumeRoleWithWebIdentity_TrailingSlashIssuerProviderStillGrants(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	f := newWebIdentityFixture(t, svc, testCallerAccountID)
	f.issuer += "/"
	hostPath := strings.TrimPrefix(f.issuer, "https://")
	f.federatedARN = iamdomain.OIDCProviderARN(testCallerAccountID, hostPath)

	iamKV, err := kvstore.GetOrCreateBucket(t.Context(), svc.js,
		iamdomain.IAMAccountBucketName(testCallerAccountID), iamdomain.KVBucketIAMAccountVersion)
	require.NoError(t, err)
	_, err = iamKV.Put(t.Context(), iamdomain.OIDCProviderKey(f.issuer), []byte(`{"registered":true}`))
	require.NoError(t, err)

	role := createRoleForFixture(t, svc, testCallerAccountID, "irsa-trailing-slash",
		webIdentityTrustPolicyNoCondition(f.federatedARN))
	out, err := svc.AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          role.Arn,
		RoleSessionName:  aws.String("sess"),
		WebIdentityToken: aws.String(f.signToken(f.defaultClaims())),
	})
	require.NoError(t, err)
	assert.Equal(t, hostPath, aws.StringValue(out.Provider))
}

// A trust-policy denial logs the role, issuer, subject and failing condition key, never the token.
func TestAssumeRoleWithWebIdentity_DenyLogsReasonWithoutToken(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	svc, _ := newTestSetup(t)
	f := newWebIdentityFixture(t, svc, testCallerAccountID)
	prefix := strings.TrimPrefix(f.issuer, "https://")
	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringLike":{%q:%q}}}]}`,
		f.federatedARN, prefix+":sub", "system:serviceaccount:kube-system:*")
	role := createRoleForFixture(t, svc, testCallerAccountID, "irsa-deny-log", policy)

	token := f.signToken(f.defaultClaims())
	_, err := svc.AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          role.Arn,
		RoleSessionName:  aws.String("sess"),
		WebIdentityToken: aws.String(token),
	})
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorAccessDenied, err.Error())

	logged := buf.String()
	assert.Contains(t, logged, "trust policy denied")
	assert.Contains(t, logged, aws.StringValue(role.Arn))
	assert.Contains(t, logged, "system:serviceaccount:default:my-sa")
	assert.Contains(t, logged, "condition_operator=StringLike")
	assert.Contains(t, logged, "condition_key="+prefix+":sub")
	assert.Contains(t, logged, "condition value mismatch")
	assert.NotContains(t, logged, token)
}

func TestEvalWebIdentity_DenialReasons(t *testing.T) {
	t.Parallel()
	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	otherPrincipal := strings.Replace(irsaPolicy(`{"StringEquals":{}}`), testIRSAFedARN, "arn:aws:iam::000000000001:oidc-provider/other", 1)
	tests := []struct {
		name   string
		policy string
		reason string
	}{
		{"principal mismatch", otherPrincipal, denyReasonNoStatement},
		{"value mismatch", irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:"x"}}`, awsKey+":sub")), denyReasonCondMismatch},
		{"unknown key", irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:"x"}}`, awsKey+":email")), denyReasonCondUnsupport},
		{"explicit deny", fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity"}]}`, testIRSAFedARN), denyReasonExplicitDeny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := evalTrustPolicyForWebIdentity(tt.policy, irsaIdentity())
			var denial *trustPolicyDeniedError
			require.ErrorAs(t, err, &denial)
			assert.Equal(t, tt.reason, denial.reason)
			assert.Equal(t, awserrors.ErrorAccessDenied, err.Error())
		})
	}
}

// :oaud matches the verified aud claim even when :aud is mapped from azp,
// and an explicit Deny on :oaud wins over a matching Allow.
func TestEvalWebIdentity_OriginalAudience(t *testing.T) {
	t.Parallel()
	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	identity := irsaIdentity()
	identity.audience = []string{"client-azp"}
	identity.rawAudience = []string{"raw-aud"}
	identity.external = true

	require.NoError(t, evalTrustPolicyForWebIdentity(irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:"raw-aud"}}`, awsKey+":oaud")), identity))
	require.Error(t, evalTrustPolicyForWebIdentity(irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:"client-azp"}}`, awsKey+":oaud")), identity),
		":oaud does not match the mapped audience")

	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{%q:"client-azp"}}},
		{"Effect":"Deny","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringLike":{%q:"raw-*"}}}
	]}`, testIRSAFedARN, awsKey+":aud", testIRSAFedARN, awsKey+":oaud")
	err := evalTrustPolicyForWebIdentity(policy, identity)
	require.Error(t, err)
	var denied *trustPolicyDeniedError
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, denyReasonExplicitDeny, denied.reason)
}

// On the cluster path :oaud is an unsupported key, so an Allow that needs it
// grants nothing.
func TestEvalWebIdentity_OriginalAudienceClusterPath(t *testing.T) {
	t.Parallel()
	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	identity := irsaIdentity()
	identity.rawAudience = []string{"sts.amazonaws.com"}

	err := evalTrustPolicyForWebIdentity(irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:"sts.amazonaws.com"}}`, awsKey+":oaud")), identity)
	var denied *trustPolicyDeniedError
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, denyReasonCondUnsupport, denied.reason)
}

// A stored GitHub Actions statement with no limiting :sub grants nothing,
// even when its other conditions match.
func TestEvalWebIdentity_SharedIssuerNeedsSubject(t *testing.T) {
	t.Parallel()
	const host = iamdomain.GitHubActionsIssuerHost
	fedARN := "arn:aws:iam::000000000001:oidc-provider/" + host
	identity := webIdentityContext{
		federatedPrincipalARN: fedARN,
		issuer:                "https://" + host,
		subject:               "repo:attacker/any:ref:refs/heads/main",
		audience:              []string{"sts.amazonaws.com"},
		rawAudience:           []string{"sts.amazonaws.com"},
	}
	policyFor := func(cond string) string {
		return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":%s}]}`, fedARN, cond)
	}
	for name, cond := range map[string]string{
		"aud only":       fmt.Sprintf(`{"StringEquals":{%q:"sts.amazonaws.com"}}`, host+":aud"),
		"sub wildcard":   fmt.Sprintf(`{"StringLike":{%q:"*"}}`, host+":sub"),
		"sub wildcard ?": fmt.Sprintf(`{"StringLike":{%q:["repo:attacker/*","?*"]}}`, host+":sub"),
	} {
		err := evalTrustPolicyForWebIdentity(policyFor(cond), identity)
		var denied *trustPolicyDeniedError
		require.ErrorAs(t, err, &denied, name)
		assert.Equal(t, denyReasonSubjectOpen, denied.reason, name)
	}
	require.NoError(t, evalTrustPolicyForWebIdentity(policyFor(fmt.Sprintf(`{"StringLike":{%q:"repo:attacker/*"}}`, host+":sub")), identity))
}

// countingClusters counts every cluster read.
type countingClusters struct{ reads int }

func (c *countingClusters) LookupClusterOIDCIssuer(context.Context, string, string) (string, bool, error) {
	c.reads++
	return "", false, nil
}

func (c *countingClusters) LookupClusterJWKS(context.Context, string, string) ([]byte, bool, error) {
	c.reads++
	return nil, false, nil
}

// refusingResolver fails the test if an external fetch starts.
type refusingResolver struct{ t *testing.T }

func (r refusingResolver) Resolve(context.Context, string, []string) (*oidcdiscovery.Provider, error) {
	r.t.Error("an unregistered issuer started an external fetch")
	return nil, oidcdiscovery.ErrUnreachable
}

// An issuer that the role account has not registered is refused before any
// cluster read or fetch, and the log names only its host.
func TestAssumeRoleWithWebIdentity_UnregisteredIssuerLogsHostOnly(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	svc, _ := newTestSetup(t)
	f := newWebIdentityFixture(t, svc, testCallerAccountID)
	role := createRoleForFixture(t, svc, testCallerAccountID, "unregistered-issuer", fmt.Sprintf(
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity"}]}`, f.federatedARN))
	clusters := &countingClusters{}
	svc.SetExternalOIDC(iamdomain.LocalOIDC{Clusters: clusters}, refusingResolver{t: t}, 0)

	for _, iss := range []string{
		"https://user:pw-secret@idp.unregistered.test/t?X-Amz-Signature=sig-secret",
		fmt.Sprintf("https://gw.%s/oidc/eks/%s/%s/unregistered", testWebSuffix, testWebRegion, testCallerAccountID),
	} {
		claims := f.defaultClaims()
		claims["iss"] = iss
		_, err := svc.AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          role.Arn,
			RoleSessionName:  aws.String("sess"),
			WebIdentityToken: aws.String(f.signToken(claims)),
		})
		require.Error(t, err)
		assert.Equal(t, awserrors.ErrorInvalidIdentityToken, err.Error())
	}
	assert.Zero(t, clusters.reads, "no cluster state is read for an unregistered issuer")

	logged := buf.String()
	assert.Contains(t, logged, "issuer_host=idp.unregistered.test")
	assert.NotContains(t, logged, "secret")
	assert.NotContains(t, logged, "Signature")
}
