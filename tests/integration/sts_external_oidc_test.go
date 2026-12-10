//go:build integration

package integration

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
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
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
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
		gw.UseExternalOIDC(idp.network(nil), nil, 0)
		token := signWebIdentity(t, jwt.SigningMethodRS256, idp.key, idp.issuer, externalOIDCAudience, externalOIDCSubject)

		provider, err := tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:            aws.String(idp.issuer),
			ClientIDList:   aws.StringSlice([]string{externalOIDCAudience}),
			ThumbprintList: aws.StringSlice([]string{idp.thumbprint}),
		})
		require.NoError(t, err, "external provider registration")

		roleARN := exchangeAndRead(t, gw, tenant, accountID, "external-oidc-reader", aws.StringValue(provider.OpenIDConnectProviderArn),
			idp.issuer, externalOIDCAudience, externalOIDCSubject, token, idp.issuer)

		controls := map[string]struct {
			audience, subject, code string
		}{
			"unregistered audience": {"unregistered-client", externalOIDCSubject, awserrors.ErrorInvalidIdentityToken},
			"outsider subject":      {externalOIDCAudience, "outsider-subject", awserrors.ErrorAccessDenied},
		}
		for name, c := range controls {
			t.Run(name, func(t *testing.T) {
				out, err := anonymousSTS(t, gw).AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
					RoleArn:          aws.String(roleARN),
					RoleSessionName:  aws.String("oidc-control"),
					WebIdentityToken: aws.String(signWebIdentity(t, jwt.SigningMethodRS256, idp.key, idp.issuer, c.audience, c.subject)),
				})
				requireAWSErrorCode(t, err, c.code)
				require.Nil(t, out.Credentials)
			})
		}
	})

	t.Run("ExternalProviderDerivedThumbprint", func(t *testing.T) {
		idp := startExternalOIDCFixture(t)
		gw.UseExternalOIDC(idp.network(idp.root), nil, 0)

		// A second account, since the issuer is already registered in the first.
		other := createTenantAccount(t, gw, "oidc-derived")
		provider, err := other.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:          aws.String(idp.issuer),
			ClientIDList: aws.StringSlice([]string{externalOIDCAudience}),
		})
		require.NoError(t, err, "registration without a thumbprint list over a trusted root")
		got, err := other.IAM.GetOpenIDConnectProvider(&iam.GetOpenIDConnectProviderInput{
			OpenIDConnectProviderArn: provider.OpenIDConnectProviderArn,
		})
		require.NoError(t, err)
		require.Equal(t, []string{idp.thumbprint}, aws.StringValueSlice(got.ThumbprintList))
	})

	t.Run("EKSControl", func(t *testing.T) {
		const cluster = "oidc-control"
		issuer, err := ekscluster.ClusterOIDCIssuer("https://gw.external-oidc.test", testRegion, accountID, cluster)
		require.NoError(t, err)

		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		seedClusterOIDC(t, gw, accountID, cluster, issuer, &key.PublicKey)
		token := signWebIdentity(t, jwt.SigningMethodES256, key, issuer, eksControlAudience, "system:serviceaccount:default:reader")

		provider, err := tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:            aws.String(issuer),
			ClientIDList:   aws.StringSlice([]string{eksControlAudience}),
			ThumbprintList: aws.StringSlice([]string{strings.Repeat("0", 40)}),
		})
		require.NoError(t, err, "cluster-local provider registration")

		providerARN := aws.StringValue(provider.OpenIDConnectProviderArn)
		exchangeAndRead(t, gw, tenant, accountID, "eks-oidc-reader", providerARN,
			issuer, eksControlAudience, "system:serviceaccount:default:reader", token, strings.TrimPrefix(issuer, "https://"))

		// :oaud is not a condition key for a cluster issuer, so a trust
		// statement that needs it grants nothing to the same token.
		hostPath := strings.TrimPrefix(issuer, "https://")
		trust := `{"Version":"2012-10-17","Statement":[` +
			`{"Effect":"Allow","Principal":{"Federated":"` + providerARN + `"},"Action":"sts:AssumeRoleWithWebIdentity",` +
			`"Condition":{"StringEquals":{"` + hostPath + `:oaud":"` + eksControlAudience + `","` + hostPath + `:sub":"system:serviceaccount:default:reader"}}}]}`
		role, err := tenant.IAM.CreateRole(&iam.CreateRoleInput{RoleName: aws.String("eks-oaud-only"), AssumeRolePolicyDocument: aws.String(trust)})
		require.NoError(t, err)
		out, err := assumeWebIdentity(t, gw, aws.StringValue(role.Role.Arn), token)
		requireAWSErrorCode(t, err, awserrors.ErrorAccessDenied)
		require.Nil(t, out.Credentials)
	})
}

// exchangeAndRead creates a role trusted only for the exact audience and
// subject, exchanges the token anonymously and proves the session's identity
// and its single permitted read.
func exchangeAndRead(t *testing.T, gw *Gateway, tenant *PrincipalClients, accountID, roleName, providerARN, issuer, audience, subject, token, wantProvider string) string {
	t.Helper()
	roleARN := createWebIdentityRole(t, tenant, roleName, providerARN, issuer, audience, subject)
	out, err := anonymousSTS(t, gw).AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(roleARN),
		RoleSessionName:  aws.String("oidc-proof"),
		WebIdentityToken: aws.String(token),
	})
	require.NoError(t, err, "web identity exchange")
	require.Equal(t, subject, aws.StringValue(out.SubjectFromWebIdentityToken))
	require.Equal(t, audience, aws.StringValue(out.Audience))
	require.Equal(t, wantProvider, aws.StringValue(out.Provider))

	creds := out.Credentials
	session := gw.ClientsWithSessionCreds(t, aws.StringValue(creds.AccessKeyId),
		aws.StringValue(creds.SecretAccessKey), aws.StringValue(creds.SessionToken))

	who, err := session.STS.GetCallerIdentity(&sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	require.Equal(t, accountID, aws.StringValue(who.Account))
	require.Equal(t, fmt.Sprintf("arn:aws:sts::%s:assumed-role/%s/oidc-proof", accountID, roleName), aws.StringValue(who.Arn))

	_, err = session.EC2.DescribeRegions(nil)
	require.NoError(t, err, "role-permitted read")
	return roleARN
}

// createWebIdentityRole creates a role that trusts providerARN only for the
// exact audience and subject, with one permitted DescribeRegions read.
func createWebIdentityRole(t *testing.T, tenant *PrincipalClients, roleName, providerARN, issuer, audience, subject string) string {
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
	return aws.StringValue(role.Role.Arn)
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
	return signWebIdentityClaims(t, method, key, jwt.MapClaims{"iss": issuer, "aud": audience, "sub": subject})
}

// signWebIdentityClaims signs claims with a 10 minute lifetime and the fixture kid.
func signWebIdentityClaims(t *testing.T, method jwt.SigningMethod, key crypto.Signer, claims jwt.MapClaims) string {
	t.Helper()
	now := time.Now()
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(10 * time.Minute).Unix()
	tok := jwt.NewWithClaims(method, claims)
	tok.Header["kid"] = externalOIDCKeyID
	signed, err := tok.SignedString(key)
	require.NoError(t, err)
	return signed
}

// seedClusterOIDC stores the cluster record with its published issuer and
// the matching JWKS, as an ACTIVE EKS cluster would hold them.
func seedClusterOIDC(t *testing.T, gw *Gateway, accountID, cluster, issuer string, pub *ecdsa.PublicKey) {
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
	kv, err := ekscluster.GetOrCreateAccountBucket(ctx, js, accountID)
	require.NoError(t, err)
	require.NoError(t, ekscluster.PutClusterMeta(ctx, kv, &ekscluster.ClusterMeta{
		Name:       cluster,
		Arn:        fmt.Sprintf("arn:aws:eks:%s:%s:cluster/%s", testRegion, accountID, cluster),
		Status:     ekscluster.ClusterStatusActive,
		OIDCIssuer: issuer,
	}))
	_, err = kv.Put(ctx, ekscluster.OIDCJWKSKey(cluster), jwks)
	require.NoError(t, err)
}

// seedLocalClusterIssuer publishes issuer and a fresh key for a local cluster.
func seedLocalClusterIssuer(t *testing.T, gw *Gateway, accountID, cluster, issuer string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	seedClusterOIDC(t, gw, accountID, cluster, issuer, &key.PublicKey)
}

type externalOIDCFixture struct {
	issuer string
	// addr is the loopback listener; the issuer host does not resolve to it.
	addr string
	key  *rsa.PrivateKey
	root *x509.Certificate

	// thumbprint pins chain 0; thumbprints[i] pins chain i.
	thumbprint  string
	thumbprints [2]string
	chains      [2]tls.Certificate
	active      atomic.Int32

	// requests counts every HTTP request; keysDown answers the key set with 503.
	requests atomic.Int32
	keysDown atomic.Bool
	// While hold is set, discovery reports on held and waits for release.
	hold    atomic.Bool
	held    chan struct{}
	release chan struct{}
}

// serveChain selects the chain the fixture sends from the next handshake.
func (f *externalOIDCFixture) serveChain(i int) { f.active.Store(int32(i)) }

// fixturePublicAddr stands in for a public resolution of the issuer host.
// The test dialer sends it to the loopback listener; it is never dialled.
var fixturePublicAddr = netip.MustParseAddr("8.8.8.8")

// network returns a resolver config that reaches the fixture by its issuer
// host only. roots nil keeps the platform roots, so trust needs the pin.
func (f *externalOIDCFixture) network(roots *x509.Certificate) oidcdiscovery.Config {
	return fixtureNetwork(externalOIDCHost, f.addr, roots)
}

// fixtureNetwork resolves only host, to a public label, and dials only that
// label on port 443, to addr. Egress and TLS checks still run in the resolver.
func fixtureNetwork(host, addr string, roots *x509.Certificate) oidcdiscovery.Config {
	cfg := oidcdiscovery.Config{
		LookupNetIP: func(_ context.Context, _, name string) ([]netip.Addr, error) {
			if name != host {
				return nil, fmt.Errorf("fixture resolver: unknown host %q", name)
			}
			return []netip.Addr{fixturePublicAddr}, nil
		},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != netip.AddrPortFrom(fixturePublicAddr, 443).String() {
				return nil, fmt.Errorf("fixture dialer: refused %q", address)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	if roots != nil {
		cfg.Roots = x509.NewCertPool()
		cfg.Roots.AddCert(roots)
	}
	return cfg
}

type fixtureCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// issueFixtureCert signs tmpl with parent, or self-signs when parent is nil.
func issueFixtureCert(t *testing.T, tmpl *x509.Certificate, parent *fixtureCA) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl.NotBefore = time.Now().Add(-time.Hour)
	tmpl.NotAfter = time.Now().Add(time.Hour)
	signerCert, signerKey := tmpl, key
	if parent != nil {
		signerCert, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signerCert, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

// startExternalOIDCFixture serves discovery and keys at issuer path /dex.
func startExternalOIDCFixture(t *testing.T) *externalOIDCFixture {
	t.Helper()
	return startExternalOIDCFixtureAt(t, "/dex")
}

// startExternalOIDCFixtureAt serves discovery and keys over TLS under path.
// Two root, intermediate and leaf chains share one root; the pin of each is
// the SHA-1 thumbprint of its intermediate, the top CA the server sends.
func startExternalOIDCFixtureAt(t *testing.T, path string) *externalOIDCFixture {
	t.Helper()
	caTmpl := func(serial int64, name string) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: name},
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
	}
	rootCert, rootKey := issueFixtureCert(t, caTmpl(1, "external OIDC fixture root CA"), nil)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	f := &externalOIDCFixture{
		issuer:  "https://" + externalOIDCHost + path,
		key:     signingKey,
		root:    rootCert,
		held:    make(chan struct{}, 16),
		release: make(chan struct{}),
	}
	for i := range f.chains {
		interCert, interKey := issueFixtureCert(t, caTmpl(int64(10+i), fmt.Sprintf("external OIDC fixture intermediate CA %d", i)),
			&fixtureCA{cert: rootCert, key: rootKey})
		leafCert, leafKey := issueFixtureCert(t, &x509.Certificate{
			SerialNumber: big.NewInt(int64(20 + i)),
			Subject:      pkix.Name{CommonName: externalOIDCHost},
			DNSNames:     []string{externalOIDCHost},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}, &fixtureCA{cert: interCert, key: interKey})
		intermediates := x509.NewCertPool()
		intermediates.AddCert(interCert)
		_, err := leafCert.Verify(x509.VerifyOptions{DNSName: externalOIDCHost, Roots: roots, Intermediates: intermediates})
		require.NoError(t, err, "fixture chain %d", i)
		f.chains[i] = tls.Certificate{Certificate: [][]byte{leafCert.Raw, interCert.Raw}, PrivateKey: leafKey}
		f.thumbprints[i] = oidcdiscovery.Thumbprint(interCert)
	}
	f.thumbprint = f.thumbprints[0]

	mux := http.NewServeMux()
	mux.HandleFunc(path+"/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		if f.hold.Load() {
			f.held <- struct{}{}
			<-f.release
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                f.issuer,
			"jwks_uri":                              f.issuer + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"subject_types_supported":               []string{"public"},
			"response_types_supported":              []string{"code"},
		})
	})
	mux.HandleFunc(path+"/keys", func(w http.ResponseWriter, _ *http.Request) {
		if f.keysDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": externalOIDCKeyID, "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(signingKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(signingKey.E)).Bytes()),
		}}})
	})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &f.chains[f.active.Load()], nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	f.addr = srv.Listener.Addr().String()
	return f
}
