package elbv2

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"encoding/xml"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/internal/testkit"
	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	acmdomain "github.com/mulgadc/spinifex/spinifex/domains/acm"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsxml "github.com/mulgadc/spinifex/spinifex/foundation/aws/xml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const certTestArn = "arn:aws:acm:ap-southeast-2:123456789012:certificate/cccc-3333"

func httpsListener() *ListenerRecord {
	return &ListenerRecord{
		ListenerArn:     "arn:aws:elasticloadbalancing:us-east-1:123:listener/app/my-alb/lb-abc123/lst-https",
		ListenerID:      "lst-https",
		Protocol:        ProtocolHTTPS,
		Port:            443,
		Certificates:    []ListenerCertificate{{CertificateArn: certTestArn, IsDefault: true}},
		SslPolicy:       DefaultSslPolicy,
		DefaultActions:  []ListenerAction{{Type: ActionTypeFixedResponse, FixedResponse: &FixedResponseAction{StatusCode: "200"}}},
		LoadBalancerArn: "arn:lb",
	}
}

func TestGenerateHAProxyConfigWithCerts_HTTPSRendersSslCrt(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-abc123", Name: "my-alb"}
	listeners := []*ListenerRecord{httpsListener()}
	certPEM := "CERTPEM\nKEYPEM\n"

	config, certFiles, err := GenerateHAProxyConfigWithCerts(
		lb, listeners, nil, nil, "0.0.0.0",
		map[string]string{certTestArn: certPEM},
	)
	require.NoError(t, err)

	wantPath := filepath.Join(lbagent.CertDir, "lb-abc123-lst-https.pem")
	assert.Contains(t, config, "bind *:443 ssl crt "+wantPath)
	require.Len(t, certFiles, 1)
	assert.Equal(t, certPEM, certFiles[wantPath])
}

func TestGenerateHAProxyConfigWithCerts_HTTPHasNoSslCrt(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-abc123", Name: "my-alb"}
	listeners := []*ListenerRecord{{
		ListenerArn:    "arn:aws:elasticloadbalancing:us-east-1:123:listener/app/my-alb/lb-abc123/lst-http",
		ListenerID:     "lst-http",
		Protocol:       ProtocolHTTP,
		Port:           80,
		DefaultActions: []ListenerAction{{Type: ActionTypeFixedResponse, FixedResponse: &FixedResponseAction{StatusCode: "200"}}},
	}}

	config, certFiles, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)
	assert.Contains(t, config, "bind *:80")
	assert.NotContains(t, config, "ssl crt")
	assert.Empty(t, certFiles)
}

// A secure listener whose cert ARN is unresolved renders without ssl crt — the
// gap surfaces at HAProxy bind time rather than silently serving cleartext.
func TestGenerateHAProxyConfigWithCerts_MissingCertRendersPlain(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-abc123", Name: "my-alb"}
	config, certFiles, err := GenerateHAProxyConfigWithCerts(
		lb, []*ListenerRecord{httpsListener()}, nil, nil, "0.0.0.0", nil,
	)
	require.NoError(t, err)
	assert.NotContains(t, config, "ssl crt")
	assert.Empty(t, certFiles)
}

func TestConfigCertHash_ChangesOnRotation(t *testing.T) {
	t.Parallel()
	const cfg = "frontend ft\n    bind *:443 ssl crt /etc/haproxy/certs/x.pem\n"
	path := "/etc/haproxy/certs/x.pem"

	base := configCertHash(cfg, map[string]string{path: "PEM-A"})
	rotated := configCertHash(cfg, map[string]string{path: "PEM-B"})
	same := configCertHash(cfg, map[string]string{path: "PEM-A"})

	assert.NotEqual(t, base, rotated, "rotating cert content must change the hash")
	assert.Equal(t, base, same, "identical inputs hash identically")

	// Config-only change also moves the hash.
	assert.NotEqual(t, base, configCertHash(cfg+"\n", map[string]string{path: "PEM-A"}))
}

func putTestCert(t *testing.T, svc *ELBv2ServiceImpl, arn, account, leaf, chain, key string) {
	t.Helper()
	require.NoError(t, svc.acmStore.PutCert(t.Context(), &acmdomain.CertRecord{
		CertificateArn:   arn,
		AccountID:        account,
		Certificate:      leaf,
		CertificateChain: chain,
		PrivateKey:       key,
		DomainName:       "example.com",
	}))
}

func TestResolveCertPEM_ConcatOrderAndOwnership(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	require.NotNil(t, svc.acmStore)
	putTestCert(t, svc, certTestArn, testAccountID, "LEAF", "CHAIN", "KEY")

	pem, err := svc.resolveCertPEM(t.Context(), certTestArn, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "LEAF\nCHAIN\nKEY\n", pem)

	// Wrong account → treated as not found.
	_, err = svc.resolveCertPEM(t.Context(), certTestArn, "999999999999")
	require.Error(t, err)

	// Unknown ARN → not found.
	_, err = svc.resolveCertPEM(t.Context(), "arn:aws:acm:ap-southeast-2:123456789012:certificate/missing", testAccountID)
	require.Error(t, err)
}

// TestResolveCertPEM_CrossesACMServiceKeyBoundary writes a certificate through
// a Store constructed the way the ACM service constructs its own — NewStore
// wired with the shared deployment master key — then resolves it through
// ELBv2's independently-constructed Store via resolveCertPEM. Every other
// cert test in this file goes through putTestCert, which writes and reads
// via svc.acmStore itself, so it never crosses from one Store instance to
// another; this test exercises the real daemon topology, where
// ACMServiceImpl and ELBv2ServiceImpl each open their own Store over the
// same JetStream bucket and must agree on the same key.
func TestResolveCertPEM_CrossesACMServiceKeyBoundary(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)

	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)

	svc, err := NewELBv2ServiceImplWithNATS(nil, nc, masterKey)
	require.NoError(t, err)

	// ACM-service-style writer: its own Store over the same bucket, wired with
	// the same deployment key rather than svc's own acmStore.
	acmStore, err := acmdomain.NewStore(t.Context(), nc, masterKey)
	require.NoError(t, err)

	// A realistic EC private key PEM, not a placeholder — a non-PEM value
	// would take the legacy-plaintext guard's rejection path instead of the
	// real decrypt path this test exercises.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))

	arn := "arn:aws:acm:ap-southeast-2:123456789012:certificate/cross-boundary"
	require.NoError(t, acmStore.PutCert(t.Context(), &acmdomain.CertRecord{
		CertificateArn: arn,
		AccountID:      testAccountID,
		Certificate:    "LEAF",
		PrivateKey:     keyPEM,
	}))

	got, err := svc.resolveCertPEM(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "LEAF\n"+strings.TrimRight(keyPEM, "\n")+"\n", got)
}

func TestValidateListenerCerts_RejectsUnknownAndWrongAccount(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	putTestCert(t, svc, certTestArn, testAccountID, "LEAF", "", "KEY")

	// Known, owned cert → accepted.
	require.NoError(t, svc.validateListenerCerts(t.Context(),
		[]ListenerCertificate{{CertificateArn: certTestArn}}, testAccountID))

	// Unknown ARN → CertificateNotFound, rejected at the API boundary.
	err := svc.validateListenerCerts(t.Context(),
		[]ListenerCertificate{{CertificateArn: "arn:aws:acm:ap-southeast-2:123456789012:certificate/missing"}}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorELBv2CertificateNotFound)

	// Cert owned by another account → not found.
	err = svc.validateListenerCerts(t.Context(),
		[]ListenerCertificate{{CertificateArn: certTestArn}}, "999999999999")
	require.EqualError(t, err, awserrors.ErrorELBv2CertificateNotFound)

	// No ACM store (degraded) → validation skipped, never blocks.
	svc.acmStore = nil
	require.NoError(t, svc.validateListenerCerts(t.Context(),
		[]ListenerCertificate{{CertificateArn: certTestArn}}, testAccountID))
}

func TestResolveCertPEM_NoChain(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	putTestCert(t, svc, certTestArn, testAccountID, "LEAF", "", "KEY")

	pem, err := svc.resolveCertPEM(t.Context(), certTestArn, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "LEAF\nKEY\n", pem)
}

func TestResolveListenerCerts_DedupAndResolve(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	putTestCert(t, svc, certTestArn, testAccountID, "LEAF", "", "KEY")

	// Two listeners share the same cert ARN — resolved once.
	got, err := svc.resolveListenerCerts(t.Context(), []*ListenerRecord{httpsListener(), httpsListener()}, testAccountID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "LEAF\nKEY\n", got[certTestArn])

	// HTTP-only listeners → nil map, no error.
	got, err = svc.resolveListenerCerts(t.Context(), []*ListenerRecord{{Protocol: ProtocolHTTP}}, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestGetLBConfig_DeliversCertFiles(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	rec := &LoadBalancerRecord{
		LoadBalancerID: "lb-deliver1",
		AccountID:      testAccountID,
		ConfigText:     "frontend ft\n    bind *:443 ssl crt /etc/haproxy/certs/lb-deliver1-lst.pem\n",
		ConfigHash:     "hash123",
		CertFiles:      map[string]string{"/etc/haproxy/certs/lb-deliver1-lst.pem": "LEAF\nKEY\n"},
	}
	require.NoError(t, svc.store.PutLoadBalancer(t.Context(), rec))

	out, err := svc.GetLBConfig(context.Background(), &GetLBConfigInput{LBID: aws.String("lb-deliver1")}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.CertFiles, 1)
	assert.Equal(t, "/etc/haproxy/certs/lb-deliver1-lst.pem", *out.CertFiles[0].Path)
	assert.Equal(t, "LEAF\nKEY\n", *out.CertFiles[0].PEM)

	// The gateway marshals this output to XML; confirm the member shape the
	// lb-agent parses (GetLBConfigResult>CertFiles>member>{Path,PEM}).
	payload := awsxml.QueryResponsePayload("GetLBConfig", "", *out)
	xmlBytes, err := awsxml.Marshal(payload)
	require.NoError(t, err)
	var parsed struct {
		Members []struct {
			Path string `xml:"Path"`
			PEM  string `xml:"PEM"`
		} `xml:"GetLBConfigResult>CertFiles>member"`
	}
	require.NoError(t, xml.Unmarshal(xmlBytes, &parsed))
	require.Len(t, parsed.Members, 1)
	assert.Equal(t, "/etc/haproxy/certs/lb-deliver1-lst.pem", parsed.Members[0].Path)
	assert.Equal(t, "LEAF\nKEY\n", parsed.Members[0].PEM)
}

func TestCertFilesToSDK_SortedAndNilSafe(t *testing.T) {
	t.Parallel()
	assert.Nil(t, certFilesToSDK(nil))

	out := certFilesToSDK(map[string]string{"/b.pem": "B", "/a.pem": "A"})
	require.Len(t, out, 2)
	assert.Equal(t, "/a.pem", *out[0].Path)
	assert.Equal(t, "A", *out[0].PEM)
	assert.Equal(t, "/b.pem", *out[1].Path)
}

// putPendingCert stores the record RequestCertificate writes before issuance:
// no leaf, chain or private key.
func putPendingCert(t *testing.T, svc *ELBv2ServiceImpl, arn string) {
	t.Helper()
	require.NoError(t, svc.acmStore.PutCert(t.Context(), &acmdomain.CertRecord{
		CertificateArn: arn,
		AccountID:      testAccountID,
		DomainName:     "*.example.net",
		Status:         "PENDING_VALIDATION",
	}))
}

func TestResolveCertPEM_PendingCertHasNoMaterial(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	putPendingCert(t, svc, certTestArn)

	pem, err := svc.resolveCertPEM(t.Context(), certTestArn, testAccountID)
	require.ErrorIs(t, err, errCertNoMaterial)
	assert.Empty(t, pem)

	err = svc.validateListenerCerts(t.Context(),
		[]ListenerCertificate{{CertificateArn: certTestArn}}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorELBv2CertificateNotFound)
}

// A listener whose certificate lost its material must not stage an empty PEM,
// because HAProxy then refuses the whole config and the HTTP frontend dies too.
func TestUpdateStoredConfig_PendingCertKeepsHTTPListener(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb := activeLB(t, svc, "lb-pending1", "pending-lb1")
	_, err := svc.CreateListener(t.Context(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lb.LoadBalancerArn),
		Protocol:        aws.String(ProtocolHTTP),
		Port:            aws.Int64(80),
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.NoError(t, err)
	_, err = svc.CreateListener(t.Context(), httpsListenerInput(lb.LoadBalancerArn, testCertArn, 443), testAccountID)
	require.NoError(t, err)

	putPendingCert(t, svc, testCertArn)
	cur, err := svc.store.GetLoadBalancer(t.Context(), lb.LoadBalancerID)
	require.NoError(t, err)
	require.NoError(t, svc.updateStoredConfig(t.Context(), cur))

	after, err := svc.store.GetLoadBalancer(t.Context(), lb.LoadBalancerID)
	require.NoError(t, err)
	assert.Contains(t, after.ConfigText, "bind *:80")
	assert.NotContains(t, after.ConfigText, ":443")
	assert.Empty(t, after.CertFiles)
}

// TestValidateListenerCerts_FailedReadIsServerInternal checks that only an
// absent certificate answers CertificateNotFound. A certificate whose key
// cannot be decrypted is a failed read and answers ServerInternal.
func TestValidateListenerCerts_FailedReadIsServerInternal(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)

	readerKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	writerKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := NewELBv2ServiceImplWithNATS(nil, nc, readerKey)
	require.NoError(t, err)
	writer, err := acmdomain.NewStore(t.Context(), nc, writerKey)
	require.NoError(t, err)
	require.NoError(t, writer.PutCert(t.Context(), &acmdomain.CertRecord{
		CertificateArn: certTestArn,
		AccountID:      testAccountID,
		Certificate:    "LEAF",
		PrivateKey:     "KEY",
	}))

	for _, missing := range []string{"missing", "bad*id"} {
		err = svc.validateListenerCerts(t.Context(),
			[]ListenerCertificate{{CertificateArn: "arn:aws:acm:ap-southeast-2:123456789012:certificate/" + missing}}, testAccountID)
		require.EqualError(t, err, awserrors.ErrorELBv2CertificateNotFound, missing)
	}

	err = svc.validateListenerCerts(t.Context(),
		[]ListenerCertificate{{CertificateArn: certTestArn}}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorServerInternal)
}
