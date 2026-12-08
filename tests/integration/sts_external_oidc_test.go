//go:build integration

package integration

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // IAM OIDC thumbprints are SHA-1 by AWS definition.
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	awscreds "github.com/aws/aws-sdk-go/aws/credentials"
	awssession "github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/golang-jwt/jwt/v5"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
)

const (
	// Audience and subject match the disposable Dex client used for the live proof.
	externalOIDCAudience = "spinifex-external-oidc-proof"
	externalOIDCSubject  = "proof-user-subject"
	externalOIDCHost     = "idp.external-oidc.test"
	externalOIDCKeyID    = "external-oidc-fixture"
	eksControlAudience   = "sts.amazonaws.com"
)

// TestSTSExternalOIDC_ProviderExchangeAndRead drives one external and one
// cluster-local web identity through real IAM registration, STS exchange,
// GetCallerIdentity and a role-permitted DescribeRegions read.
func TestSTSExternalOIDC_ProviderExchangeAndRead(t *testing.T) {
	gw := StartGateway(t)
	tenant := createTenantAccount(t, gw, "oidc-tenant")
	accountID := tenantAccountID(t, tenant)

	t.Run("ExternalProvider", func(t *testing.T) {
		idp := startExternalOIDCFixture(t)
		token := signWebIdentity(t, jwt.SigningMethodRS256, idp.key, idp.issuer, externalOIDCAudience, externalOIDCSubject)

		provider, err := tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:            aws.String(idp.issuer),
			ClientIDList:   aws.StringSlice([]string{externalOIDCAudience}),
			ThumbprintList: aws.StringSlice([]string{idp.thumbprint}),
		})
		require.NoError(t, err, "external provider registration")

		exchangeAndRead(t, gw, tenant, accountID, "external-oidc-reader", aws.StringValue(provider.OpenIDConnectProviderArn),
			idp.issuer, externalOIDCAudience, externalOIDCSubject, token)
	})

	t.Run("EKSControl", func(t *testing.T) {
		const cluster = "oidc-control"
		issuer, err := ekscluster.ClusterOIDCIssuer("https://gw.external-oidc.test", testRegion, accountID, cluster)
		require.NoError(t, err)

		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		seedClusterJWKS(t, gw, accountID, cluster, &key.PublicKey)
		token := signWebIdentity(t, jwt.SigningMethodES256, key, issuer, eksControlAudience, "system:serviceaccount:default:reader")

		provider, err := tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:            aws.String(issuer),
			ClientIDList:   aws.StringSlice([]string{eksControlAudience}),
			ThumbprintList: aws.StringSlice([]string{strings.Repeat("0", 40)}),
		})
		require.NoError(t, err, "cluster-local provider registration")

		exchangeAndRead(t, gw, tenant, accountID, "eks-oidc-reader", aws.StringValue(provider.OpenIDConnectProviderArn),
			issuer, eksControlAudience, "system:serviceaccount:default:reader", token)
	})
}

// exchangeAndRead creates a role trusted only for the exact audience and
// subject, exchanges the token anonymously and proves the session's identity
// and its single permitted read.
func exchangeAndRead(t *testing.T, gw *Gateway, tenant *PrincipalClients, accountID, roleName, providerARN, issuer, audience, subject, token string) {
	t.Helper()
	hostPath := strings.TrimPrefix(issuer, "https://")
	trust, err := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Effect":    "Allow",
			"Principal": map[string]string{"Federated": providerARN},
			"Action":    "sts:AssumeRoleWithWebIdentity",
			"Condition": map[string]any{"StringEquals": map[string]string{
				hostPath + ":aud": audience,
				hostPath + ":sub": subject,
			}},
		}},
	})
	require.NoError(t, err)

	role, err := tenant.IAM.CreateRole(&iam.CreateRoleInput{
		RoleName:                 aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(string(trust)),
	})
	require.NoError(t, err)
	policy, err := tenant.IAM.CreatePolicy(&iam.CreatePolicyInput{
		PolicyName:     aws.String(roleName + "-describe-regions"),
		PolicyDocument: aws.String(assumedRoleDescribeRegionsPolicy),
	})
	require.NoError(t, err)
	_, err = tenant.IAM.AttachRolePolicy(&iam.AttachRolePolicyInput{
		RoleName:  role.Role.RoleName,
		PolicyArn: policy.Policy.Arn,
	})
	require.NoError(t, err)

	out, err := anonymousSTS(t, gw).AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          role.Role.Arn,
		RoleSessionName:  aws.String("oidc-proof"),
		WebIdentityToken: aws.String(token),
	})
	require.NoError(t, err, "web identity exchange")
	require.Equal(t, subject, aws.StringValue(out.SubjectFromWebIdentityToken))
	require.Equal(t, audience, aws.StringValue(out.Audience))

	creds := out.Credentials
	session := gw.ClientsWithSessionCreds(t, aws.StringValue(creds.AccessKeyId),
		aws.StringValue(creds.SecretAccessKey), aws.StringValue(creds.SessionToken))

	who, err := session.STS.GetCallerIdentity(&sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	require.Equal(t, accountID, aws.StringValue(who.Account))
	require.Equal(t, fmt.Sprintf("arn:aws:sts::%s:assumed-role/%s/oidc-proof", accountID, roleName), aws.StringValue(who.Arn))

	_, err = session.EC2.DescribeRegions(nil)
	require.NoError(t, err, "role-permitted read")
}

func tenantAccountID(t *testing.T, tenant *PrincipalClients) string {
	t.Helper()
	who, err := tenant.STS.GetCallerIdentity(&sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	return aws.StringValue(who.Account)
}

// anonymousSTS sends unsigned requests, as AWS SDKs do for AssumeRoleWithWebIdentity.
func anonymousSTS(t *testing.T, gw *Gateway) *sts.STS {
	t.Helper()
	sess, err := awssession.NewSession(&aws.Config{
		Region:      aws.String(testRegion),
		Endpoint:    aws.String(gw.Server.URL),
		Credentials: awscreds.AnonymousCredentials,
		DisableSSL:  aws.Bool(true),
		MaxRetries:  aws.Int(0),
	})
	require.NoError(t, err)
	return sts.New(sess)
}

func signWebIdentity(t *testing.T, method jwt.SigningMethod, key crypto.Signer, issuer, audience, subject string) string {
	t.Helper()
	now := time.Now()
	tok := jwt.NewWithClaims(method, jwt.MapClaims{
		"iss": issuer,
		"aud": audience,
		"sub": subject,
		"iat": now.Unix(),
		"exp": now.Add(10 * time.Minute).Unix(),
	})
	tok.Header["kid"] = externalOIDCKeyID
	signed, err := tok.SignedString(key)
	require.NoError(t, err)
	return signed
}

func seedClusterJWKS(t *testing.T, gw *Gateway, accountID, cluster string, pub *ecdsa.PublicKey) {
	t.Helper()
	pad := func(b []byte) string {
		out := make([]byte, 32)
		copy(out[32-len(b):], b)
		return base64.RawURLEncoding.EncodeToString(out)
	}
	jwks, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "EC", "kid": externalOIDCKeyID, "use": "sig", "alg": "ES256", "crv": "P-256",
		"x": pad(pub.X.Bytes()), "y": pad(pub.Y.Bytes()),
	}}})
	require.NoError(t, err)

	js, err := jetstream.New(gw.NATSConn)
	require.NoError(t, err)
	ctx := context.Background()
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: ekscluster.AccountBucketName(accountID)})
	require.NoError(t, err)
	_, err = kv.Put(ctx, ekscluster.OIDCJWKSKey(cluster), jwks)
	require.NoError(t, err)
}

type externalOIDCFixture struct {
	issuer     string
	thumbprint string
	key        *rsa.PrivateKey
}

// startExternalOIDCFixture serves discovery and keys over TLS from a fixture
// CA whose SHA-1 thumbprint is the registration pin.
func startExternalOIDCFixture(t *testing.T) *externalOIDCFixture {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "external OIDC fixture CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: externalOIDCHost},
		DNSNames:     []string{externalOIDCHost},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)

	signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	mux := http.NewServeMux()
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	issuer := "https://" + net.JoinHostPort(externalOIDCHost, port) + "/dex"

	mux.HandleFunc("/dex/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                issuer,
			"jwks_uri":                              issuer + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"subject_types_supported":               []string{"public"},
			"response_types_supported":              []string{"code"},
		})
	})
	mux.HandleFunc("/dex/keys", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": externalOIDCKeyID, "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(signingKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(signingKey.E)).Bytes()),
		}}})
	})

	sum := sha1.Sum(caDER) //nolint:gosec // IAM OIDC thumbprints are SHA-1 by AWS definition.
	return &externalOIDCFixture{issuer: issuer, thumbprint: hex.EncodeToString(sum[:]), key: signingKey}
}
