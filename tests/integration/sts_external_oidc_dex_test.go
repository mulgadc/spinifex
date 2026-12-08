//go:build integration

package integration

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// TestSTSExternalOIDC_DexBrowserProof registers a live Dex issuer and
// exchanges an ID token from a browser authorization code + PKCE login.
// The Dex proof script starts Dex, gets the token and sets the environment.
func TestSTSExternalOIDC_DexBrowserProof(t *testing.T) {
	dir := os.Getenv("SPINIFEX_DEX_PROOF_DIR")
	if dir == "" {
		t.Skip("run by external-oidc-proof.mjs in gateway mode")
	}
	issuer := os.Getenv("SPINIFEX_DEX_PROOF_ISSUER")
	addr := os.Getenv("SPINIFEX_DEX_PROOF_ADDR")
	clientID := os.Getenv("SPINIFEX_DEX_PROOF_CLIENT")
	require.NotEmpty(t, addr)
	require.NotEmpty(t, clientID)
	issuerURL, err := url.Parse(issuer)
	require.NoError(t, err)
	require.Equal(t, "https", issuerURL.Scheme)
	require.Empty(t, issuerURL.Port(), "issuer has the normal AWS shape")

	raw, err := os.ReadFile(filepath.Join(dir, "token"))
	require.NoError(t, err)
	token := strings.TrimSpace(string(raw))
	interPEM, err := os.ReadFile(filepath.Join(dir, "intermediate.crt"))
	require.NoError(t, err)
	block, _ := pem.Decode(interPEM)
	require.NotNil(t, block, "intermediate PEM")
	inter, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)

	// Only the trust policy needs the subject; the gateway verifies the token.
	claims := jwt.MapClaims{}
	_, _, err = jwt.NewParser().ParseUnverified(token, claims)
	require.NoError(t, err)
	subject, _ := claims["sub"].(string)
	require.NotEmpty(t, subject)

	gw := StartGateway(t)
	gw.UseExternalOIDC(fixtureNetwork(issuerURL.Hostname(), addr, nil), 0)
	tenant := createTenantAccount(t, gw, "dex-proof")
	accountID := tenantAccountID(t, tenant)

	provider, err := tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
		Url:            aws.String(issuer),
		ClientIDList:   aws.StringSlice([]string{clientID}),
		ThumbprintList: aws.StringSlice([]string{oidcdiscovery.Thumbprint(inter)}),
	})
	require.NoError(t, err, "Dex provider registration")
	providerARN := aws.StringValue(provider.OpenIDConnectProviderArn)

	roleARN := exchangeAndRead(t, gw, tenant, accountID, "dex-proof-reader", providerARN, issuer, clientID, subject, token)
	t.Logf("proof: exchange and DescribeRegions allowed as arn:aws:sts::%s:assumed-role/dex-proof-reader/oidc-proof", accountID)

	t.Run("RolePolicyDeniesOtherAction", func(t *testing.T) {
		out, err := anonymousSTS(t, gw).AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          aws.String(roleARN),
			RoleSessionName:  aws.String("oidc-proof-deny"),
			WebIdentityToken: aws.String(token),
		})
		require.NoError(t, err)
		creds := out.Credentials
		session := gw.ClientsWithSessionCreds(t, aws.StringValue(creds.AccessKeyId),
			aws.StringValue(creds.SecretAccessKey), aws.StringValue(creds.SessionToken))
		_, err = session.EC2.DescribeInstances(&ec2.DescribeInstancesInput{})
		requireAWSErrorCode(t, err, "UnauthorizedOperation")
		t.Log("proof: ec2:DescribeInstances denied with UnauthorizedOperation")
	})

	t.Run("TrustDeniesOtherSubject", func(t *testing.T) {
		hostPath := strings.TrimPrefix(issuer, "https://")
		trust, err := json.Marshal(map[string]any{
			"Version": "2012-10-17",
			"Statement": []map[string]any{{
				"Effect":    "Allow",
				"Principal": map[string]string{"Federated": providerARN},
				"Action":    "sts:AssumeRoleWithWebIdentity",
				"Condition": map[string]any{"StringEquals": map[string]string{
					hostPath + ":aud": clientID,
					hostPath + ":sub": "outsider-subject",
				}},
			}},
		})
		require.NoError(t, err)
		role, err := tenant.IAM.CreateRole(&iam.CreateRoleInput{
			RoleName:                 aws.String("dex-proof-outsider"),
			AssumeRolePolicyDocument: aws.String(string(trust)),
		})
		require.NoError(t, err)
		out, err := anonymousSTS(t, gw).AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          role.Role.Arn,
			RoleSessionName:  aws.String("oidc-proof-outsider"),
			WebIdentityToken: aws.String(token),
		})
		requireAWSErrorCode(t, err, awserrors.ErrorAccessDenied)
		require.Nil(t, out.Credentials)
		t.Logf("proof: role %s refused the token with AccessDenied", aws.StringValue(role.Role.Arn))
	})
}
