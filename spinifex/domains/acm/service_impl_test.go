package acm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/private/protocol/json/jsonutil"
	"github.com/aws/aws-sdk-go/service/acm"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAccountID = "000000000001"

func setupACMService(t *testing.T) *ACMServiceImpl {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := NewACMServiceImplWithNATS(t.Context(), nil, nc, masterKey)
	require.NoError(t, err)
	return svc
}

// genCert returns a self-signed leaf certificate + private key as PEM for the
// given common name.
func genCert(t *testing.T, cn string, dnsNames ...string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestImportCertificate_MintsArnAndParsesLeaf(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	certPEM, keyPEM := genCert(t, "example.com", "example.com", "www.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: certPEM,
		PrivateKey:  keyPEM,
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.CertificateArn)
	assert.Contains(t, aws.StringValue(out.CertificateArn), "arn:aws:acm:")
	assert.Contains(t, aws.StringValue(out.CertificateArn), ":"+testAccountID+":certificate/")

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{
		CertificateArn: out.CertificateArn,
	}, testAccountID)
	require.NoError(t, err)
	d := desc.Certificate
	assert.Equal(t, "example.com", aws.StringValue(d.DomainName))
	assert.Equal(t, certStatusIssued, aws.StringValue(d.Status))
	assert.Equal(t, certTypeImported, aws.StringValue(d.Type))
	assert.Equal(t, "EC-prime256v1", aws.StringValue(d.KeyAlgorithm))
	assert.ElementsMatch(t, []string{"example.com", "www.example.com"}, aws.StringValueSlice(d.SubjectAlternativeNames))
	require.NotNil(t, d.NotAfter)
}

func TestImportCertificate_MismatchedKeyRejected(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	certPEM, _ := genCert(t, "a.example.com")
	_, otherKey := genCert(t, "b.example.com")

	_, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: certPEM,
		PrivateKey:  otherKey,
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameter)
}

func TestImportCertificate_GarbagePEMRejected(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	_, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: []byte("not a pem"),
		PrivateKey:  []byte("nope"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameter)
}

func TestListCertificates_ScopedToAccount(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "one.example.com")
	c2, k2 := genCert(t, "two.example.com")

	_, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	_, err = svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c2, PrivateKey: k2}, "000000000002")
	require.NoError(t, err)

	list, err := svc.ListCertificates(context.Background(), allKeyTypes(), testAccountID)
	require.NoError(t, err)
	require.Len(t, list.CertificateSummaryList, 1)
	assert.Equal(t, "one.example.com", aws.StringValue(list.CertificateSummaryList[0].DomainName))
}

func TestDescribeCertificate_CrossAccountHidden(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "secret.example.com")
	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{
		CertificateArn: out.CertificateArn,
	}, "000000000002")
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorResourceNotFound)
}

func TestDeleteCertificate(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "del.example.com")
	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DeleteCertificate(context.Background(), &acm.DeleteCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)

	// Gone now.
	_, err = svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorResourceNotFound)

	// Deleting again → ResourceNotFound.
	_, err = svc.DeleteCertificate(context.Background(), &acm.DeleteCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorResourceNotFound)
}

func TestImportCertificate_ReimportPreservesInUseBy(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "inuse.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	certArn := aws.StringValue(out.CertificateArn)

	require.NoError(t, svc.store.AddInUseBy(context.Background(), certArn, "arn:lb/one"))

	// Re-import different material under the same ARN.
	c2, k2 := genCert(t, "inuse-rotated.example.com")
	_, err = svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate:    c2,
		PrivateKey:     k2,
		CertificateArn: aws.String(certArn),
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: aws.String(certArn)}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "inuse-rotated.example.com", aws.StringValue(desc.Certificate.DomainName), "material must be replaced")
	assert.Equal(t, []string{"arn:lb/one"}, aws.StringValueSlice(desc.Certificate.InUseBy), "InUseBy must survive re-import")
}

func TestImportCertificate_ReimportInvokesFanoutHook(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "hook.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	certArn := aws.StringValue(out.CertificateArn)
	require.NoError(t, svc.store.AddInUseBy(context.Background(), certArn, "arn:lb/one"))

	var calledWith string
	svc.CertMaterialUpdated = func(ctx context.Context, arn string) error {
		calledWith = arn
		return nil
	}

	c2, k2 := genCert(t, "hook-rotated.example.com")
	_, err = svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate:    c2,
		PrivateKey:     k2,
		CertificateArn: aws.String(certArn),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, certArn, calledWith, "re-import to an in-use ARN must invoke the fan-out hook")
}

func TestImportCertificate_ReimportZeroInUseBy_HookNotCalled(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "unused.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	certArn := aws.StringValue(out.CertificateArn)

	called := false
	svc.CertMaterialUpdated = func(ctx context.Context, arn string) error {
		called = true
		return nil
	}

	// Re-import with zero load balancers referencing the ARN — a no-op fan-out.
	c2, k2 := genCert(t, "unused-rotated.example.com")
	_, err = svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate:    c2,
		PrivateKey:     k2,
		CertificateArn: aws.String(certArn),
	}, testAccountID)
	require.NoError(t, err)
	assert.False(t, called, "a certificate referenced by zero load balancers must not trigger a fan-out")
}

func TestImportCertificate_FreshImportDoesNotInvokeHook(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	called := false
	svc.CertMaterialUpdated = func(ctx context.Context, arn string) error {
		called = true
		return nil
	}

	c1, k1 := genCert(t, "fresh.example.com")
	_, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	assert.False(t, called, "a brand-new ARN cannot yet be in use by anything")
}

func TestImportCertificate_ReimportUnknownArnRejected(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "re.example.com")
	_, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate:    c1,
		PrivateKey:     k1,
		CertificateArn: aws.String("arn:aws:acm:ap-southeast-2:000000000001:certificate/does-not-exist"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorResourceNotFound)
}

// TestImportCertificate_PrivateKeyEncryptedAtRest is the core regression for
// mulga-ubkoz: the raw bytes ImportCertificate lands in JetStream KV must not
// contain the plaintext PEM key, and reading it back through the Store must
// still recover the original plaintext.
func TestImportCertificate_PrivateKeyEncryptedAtRest(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	certPEM, keyPEM := genCert(t, "atrest.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: certPEM,
		PrivateKey:  keyPEM,
	}, testAccountID)
	require.NoError(t, err)

	entry, err := rawKV(t, svc.store).Get(context.Background(), certKey(aws.StringValue(out.CertificateArn)))
	require.NoError(t, err)

	var raw CertRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &raw))
	assert.NotEqual(t, string(keyPEM), raw.PrivateKey, "private key must not be stored as plaintext PEM")
	assert.NotContains(t, string(entry.Value()), "PRIVATE KEY", "raw KV bytes must not contain a PEM private key marker")

	got, err := svc.store.GetCert(context.Background(), aws.StringValue(out.CertificateArn))
	require.NoError(t, err)
	assert.Equal(t, string(keyPEM), got.PrivateKey, "GetCert must decrypt back to the original plaintext")
}

// TestDescribeCertificate_DoesNotLeakPrivateKey asserts the public
// CertificateDetail response can never carry key material, however the
// record is stored. Precedent: TestSensitiveDataNotLogged_MasterKey in
// domains/iam/service_impl_test.go.
func TestDescribeCertificate_DoesNotLeakPrivateKey(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	certPEM, keyPEM := genCert(t, "noleak.example.com")
	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: certPEM,
		PrivateKey:  keyPEM,
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{
		CertificateArn: out.CertificateArn,
	}, testAccountID)
	require.NoError(t, err)

	b, err := json.Marshal(desc)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "PRIVATE KEY", "DescribeCertificate response must never carry key material")
}

// TestSensitiveDataNotLogged_ACMPrivateKey asserts ImportCertificate and
// DescribeCertificate never place the raw private key PEM in log output.
// Precedent: TestSensitiveDataNotLogged_MasterKey in
// domains/iam/service_impl_test.go.
// fakeCertAuthority is a minimal CertAuthority for testing RequestCertificate's
// PRIVATE_CA path without the real tenant CA implementation (domains/acm/privateca.go
// lives on a separate branch).
type fakeCertAuthority struct {
	permitted map[string]bool
	issueErr  error
}

func (f *fakeCertAuthority) Authorized(domain string) bool { return f.permitted[domain] }

func (f *fakeCertAuthority) IssueLeaf(domain string, sans []string) (certPEM, chainPEM, keyPEM string, err error) {
	if f.issueErr != nil {
		return "", "", "", f.issueErr
	}
	c, k, err := genLeafPEM(domain, append([]string{domain}, sans...))
	if err != nil {
		return "", "", "", err
	}
	return c, "-----BEGIN CERTIFICATE-----\nfake-chain\n-----END CERTIFICATE-----\n", k, nil
}

// genLeafPEM generates a self-signed leaf certificate + private key as PEM,
// independent of *testing.T so it can be called from fakeCertAuthority.IssueLeaf.
func genLeafPEM(cn string, dnsNames []string) (certPEM, keyPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}
	certBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return string(certBytes), string(keyBytes), nil
}

func TestRequestCertificate_ProviderAPI_PendingValidationNoResourceRecord(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.dnsProviderConfigured = true

	out, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("api.example.com"),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.CertificateArn)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
	d := desc.Certificate
	assert.Equal(t, acm.CertificateStatusPendingValidation, aws.StringValue(d.Status))
	assert.Equal(t, acm.CertificateTypeAmazonIssued, aws.StringValue(d.Type))
	require.Len(t, d.DomainValidationOptions, 1)
	assert.Equal(t, "api.example.com", aws.StringValue(d.DomainValidationOptions[0].DomainName))
	assert.Nil(t, d.DomainValidationOptions[0].ResourceRecord, "PROVIDER_API: Spinifex owns the record write, nothing for the caller to publish")
	// The AWS provider reads this back to decide whether the configured
	// aws_acm_certificate.validation_method still matches; omitting it makes
	// every plan see drift and replace the certificate.
	assert.Equal(t, acm.ValidationMethodDns, aws.StringValue(d.DomainValidationOptions[0].ValidationMethod))
	assert.Equal(t, acm.RenewalEligibilityEligible, aws.StringValue(d.RenewalEligibility))
}

func TestRequestCertificate_ManualTXT_EmitsTXTResourceRecordAndIneligible(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.NorthstarHostsZone = func(_ context.Context, account, _ string) bool { return account == testAccountID }

	out, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("manual.example.com"),
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
	d := desc.Certificate
	assert.Equal(t, acm.CertificateStatusPendingValidation, aws.StringValue(d.Status))
	require.Len(t, d.DomainValidationOptions, 1)
	rr := d.DomainValidationOptions[0].ResourceRecord
	require.NotNil(t, rr, "MANUAL_TXT: the operator must publish the challenge record by hand")
	assert.Equal(t, "TXT", aws.StringValue(rr.Type))
	assert.Equal(t, "_acme-challenge.manual.example.com.", aws.StringValue(rr.Name))
	assert.Equal(t, acm.ValidationMethodDns, aws.StringValue(d.DomainValidationOptions[0].ValidationMethod))
	assert.Equal(t, acm.RenewalEligibilityIneligible, aws.StringValue(d.RenewalEligibility),
		"MANUAL_TXT's challenge token rotates per order, so unattended renewal is impossible")
}

// TestRequestCertificate_PrivateCA_WinsOverNorthstarHostedZone is the
// demo-critical regression: a homelab where northstar hosts the requested
// zone AND the operator has a tenant CA constrained to it must issue
// PRIVATE_CA (automatic, offline, renewable), not MANUAL_TXT (which can never
// complete against an internal zone a public CA cannot resolve).
func TestRequestCertificate_PrivateCA_WinsOverNorthstarHostedZone(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.TenantCA = &fakeCertAuthority{permitted: map[string]bool{"home.example.com": true}}
	svc.NorthstarHostsZone = func(_ context.Context, _, domain string) bool { return domain == "home.example.com" }

	out, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("home.example.com"),
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
	d := desc.Certificate
	assert.Equal(t, acm.CertificateStatusIssued, aws.StringValue(d.Status), "PRIVATE_CA issues synchronously, unlike MANUAL_TXT")
	assert.Equal(t, acm.CertificateTypePrivate, aws.StringValue(d.Type))
	assert.Equal(t, acm.RenewalEligibilityEligible, aws.StringValue(d.RenewalEligibility),
		"PRIVATE_CA is renewable; MANUAL_TXT, which this must not select, would not be")
}

func TestRequestCertificate_PrivateCA_IssuesSynchronously(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.TenantCA = &fakeCertAuthority{permitted: map[string]bool{"private.example.com": true}}

	out, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("private.example.com"),
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
	d := desc.Certificate
	assert.Equal(t, acm.CertificateStatusIssued, aws.StringValue(d.Status))
	assert.Equal(t, acm.CertificateTypePrivate, aws.StringValue(d.Type))
	assert.NotEmpty(t, aws.StringValue(d.Serial), "the leaf from the injected CA must be parsed and stored")
	require.Len(t, d.DomainValidationOptions, 1)
	assert.Nil(t, d.DomainValidationOptions[0].ResourceRecord, "PRIVATE_CA: no validation, nothing to publish")
	assert.Nil(t, d.DomainValidationOptions[0].ValidationMethod,
		"PRIVATE_CA validates nothing, and real ACM omits the method on a private certificate")
	assert.Equal(t, acm.DomainStatusSuccess, aws.StringValue(d.DomainValidationOptions[0].ValidationStatus))
	assert.Equal(t, acm.RenewalEligibilityEligible, aws.StringValue(d.RenewalEligibility))
}

// TestRequestCertificate_PrivateCA_RealTenantCA_IssuesAndChains exercises the
// PRIVATE_CA path against a real *TenantCA (domains/acm/privateca.go), not
// fakeCertAuthority above — this is what daemon wiring actually plugs in, and
// the daemon-wiring slice adds no coverage for the seam between
// RequestCertificate and the real implementation without a test like this one.
func TestRequestCertificate_PrivateCA_RealTenantCA_IssuesAndChains(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	dir := t.TempDir()
	ca, err := LoadOrCreateTenantCA(
		filepath.Join(dir, "tenant-ca.pem"),
		filepath.Join(dir, "tenant-ca.key"),
		[]string{"real.example.com"},
	)
	require.NoError(t, err)
	svc.TenantCA = ca

	out, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("leaf.real.example.com"),
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
	d := desc.Certificate
	assert.Equal(t, acm.CertificateStatusIssued, aws.StringValue(d.Status))
	assert.Equal(t, acm.CertificateTypePrivate, aws.StringValue(d.Type))

	rec, err := svc.store.GetCert(context.Background(), aws.StringValue(out.CertificateArn))
	require.NoError(t, err)
	leafBlock, _ := pem.Decode([]byte(rec.Certificate))
	require.NotNil(t, leafBlock)
	leaf, err := x509.ParseCertificate(leafBlock.Bytes)
	require.NoError(t, err)

	roots := x509.NewCertPool()
	roots.AddCert(ca.root)
	_, err = leaf.Verify(x509.VerifyOptions{
		DNSName:   "leaf.real.example.com",
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	require.NoError(t, err, "the leaf issued through RequestCertificate must chain to the real tenant CA")
}

func TestRequestCertificate_PrivateCA_DomainOutsidePermittedRejected(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.TenantCA = &fakeCertAuthority{permitted: map[string]bool{"allowed.example.com": true}}

	_, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("evil.example.com"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameter)
}

func TestRequestCertificate_PrivateCA_SANOutsidePermittedRejected(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.TenantCA = &fakeCertAuthority{permitted: map[string]bool{"allowed.example.com": true}}

	_, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName:              aws.String("allowed.example.com"),
		SubjectAlternativeNames: aws.StringSlice([]string{"other.example.com"}),
	}, testAccountID)
	require.Error(t, err, "a SAN outside permitted domains must be rejected, not just the primary domain name")
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameter)
}

func TestRequestCertificate_PrivateCA_NoTenantCAWired_FailsLoudly(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	// TenantCA deliberately left nil: PRIVATE_CA is derived (no dns provider, no
	// northstar zone) but nothing can drive it.
	_, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("x.example.com"),
	}, testAccountID)
	require.Error(t, err, "must fail loudly rather than silently skip issuance")
}

func TestRequestCertificate_PrivateCA_IssueLeafErrorNotStored(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.TenantCA = &fakeCertAuthority{
		permitted: map[string]bool{"broken.example.com": true},
		issueErr:  errors.New("ca offline"),
	}

	_, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("broken.example.com"),
	}, testAccountID)
	require.Error(t, err)

	list, err := svc.ListCertificates(context.Background(), &acm.ListCertificatesInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, list.CertificateSummaryList, "a failed private-CA issuance must not leave a dangling record")
}

func TestRequestCertificate_NoDomainName_Rejected(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	_, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameter)
}

func TestRequestCertificate_PrivateCA_DescribeDoesNotLeakPrivateKey(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	svc.TenantCA = &fakeCertAuthority{permitted: map[string]bool{"noleak-priv.example.com": true}}

	out, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("noleak-priv.example.com"),
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)

	b, err := json.Marshal(desc)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "PRIVATE KEY", "DescribeCertificate response must never carry key material")
}

func TestImportCertificate_RenewalEligibilityIneligible(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "imported-ineligible.example.com")
	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, acm.RenewalEligibilityIneligible, aws.StringValue(desc.Certificate.RenewalEligibility),
		"imported certificates are never auto-renewed")
}

func TestDeleteCertificate_RefusesWhenInUse(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "inuse-delete.example.com")
	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	certArn := aws.StringValue(out.CertificateArn)
	require.NoError(t, svc.store.AddInUseBy(context.Background(), certArn, "arn:lb/one"))

	_, err = svc.DeleteCertificate(context.Background(), &acm.DeleteCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.Error(t, err)
	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorACMResourceInUse, code)
	assert.Equal(t, "Certificate "+certArn+" in account "+testAccountID+" is in use.", message)

	// Refused, not partially applied: the certificate must still be there.
	_, err = svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)
}

func TestDeleteCertificate_SucceedsWhenNotInUse(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "notinuse-delete.example.com")
	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DeleteCertificate(context.Background(), &acm.DeleteCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{CertificateArn: out.CertificateArn}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorResourceNotFound)
}

// Not parallel: it swaps the process-wide slog default, which parallel tests
// would write to concurrently.
func TestSensitiveDataNotLogged_ACMPrivateKey(t *testing.T) {
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(slog.New(slog.DiscardHandler))
	})

	svc := setupACMService(t)
	certPEM, keyPEM := genCert(t, "quiet.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: certPEM,
		PrivateKey:  keyPEM,
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DescribeCertificate(context.Background(), &acm.DescribeCertificateInput{
		CertificateArn: out.CertificateArn,
	}, testAccountID)
	require.NoError(t, err)

	assert.NotContains(t, buf.String(), string(keyPEM), "raw private key PEM must not appear in log output")
}

// The gate resolves an ARN it cannot read to "*", so the handler must not act
// on one either: every spelling below names a real certificate under certKey's
// old last-slash rule while resolving account-wide at the gate.
func TestCertificateArnSpellingsTheGateCannotRead(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	certPEM, keyPEM := genCert(t, "fenced.example.com")

	out, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
		Certificate: certPEM,
		PrivateKey:  keyPEM,
	}, testAccountID)
	require.NoError(t, err)
	realArn := aws.StringValue(out.CertificateArn)
	id := realArn[strings.LastIndex(realArn, "/")+1:]

	spellings := []struct {
		certArn string
		want    string
	}{
		// Not a certificate ARN at all: the gate reads none of these.
		{id, awserrors.ErrorACMInvalidArn},
		{"arn:aws:acm:ap-southeast-2:" + testAccountID + ":cert/" + id, awserrors.ErrorACMInvalidArn},
		{"arn:aws:iam::" + testAccountID + ":certificate/" + id, awserrors.ErrorACMInvalidArn},

		// A well-formed ARN whose id is "other/<id>". The gate resolves that
		// literal, so the handler must miss rather than truncate back to <id>.
		{"arn:aws:acm:ap-southeast-2:" + testAccountID + ":certificate/other/" + id, awserrors.ErrorResourceNotFound},
	}

	for _, tt := range spellings {
		t.Run(tt.certArn, func(t *testing.T) {
			t.Parallel()
			_, err := svc.DescribeCertificate(context.Background(),
				&acm.DescribeCertificateInput{CertificateArn: aws.String(tt.certArn)}, testAccountID)
			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())

			_, err = svc.DeleteCertificate(context.Background(),
				&acm.DeleteCertificateInput{CertificateArn: aws.String(tt.certArn)}, testAccountID)
			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())

			_, err = svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{
				CertificateArn: aws.String(tt.certArn),
				Certificate:    certPEM,
				PrivateKey:     keyPEM,
			}, testAccountID)
			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
		})
	}

	// The certificate the fence names is still there.
	_, err = svc.DescribeCertificate(context.Background(),
		&acm.DescribeCertificateInput{CertificateArn: aws.String(realArn)}, testAccountID)
	require.NoError(t, err)
}

// The handler mints the ARN the gate builds, or every resource-scoped statement
// names an object that does not exist.
func TestMintedArnRoundTripsThroughTheGatesFormatter(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	minted := svc.mintCertificateArn(testAccountID)

	id, ok := arn.ParseACMCertificateID(minted)
	require.True(t, ok)
	assert.Equal(t, minted, arn.FormatACMCertificate(svc.region, testAccountID, id))
}

// An account with no certificates must still answer with the key present and
// empty: the SDK marshaller drops a nil slice, so a caller that ranges over the
// result without a nil check breaks on every account's first state.
func TestListCertificates_EmptyAccountReturnsEmptyList(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)

	list, err := svc.ListCertificates(context.Background(), &acm.ListCertificatesInput{}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, list.CertificateSummaryList, "CertificateSummaryList must be present, not nil")
	assert.Empty(t, list.CertificateSummaryList)

	body, err := jsonutil.BuildJSON(list)
	require.NoError(t, err)
	assert.Contains(t, string(body), "CertificateSummaryList", "the wire body must carry the key, not {}")
}

// The populated case must keep working: an empty slice that never fills is just
// a different way of losing the list.
func TestListCertificates_PopulatedAccountReturnsSummaries(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	c1, k1 := genCert(t, "filled-one.example.com")
	c2, k2 := genCert(t, "filled-two.example.com")

	_, err := svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c1, PrivateKey: k1}, testAccountID)
	require.NoError(t, err)
	_, err = svc.ImportCertificate(context.Background(), &acm.ImportCertificateInput{Certificate: c2, PrivateKey: k2}, testAccountID)
	require.NoError(t, err)

	list, err := svc.ListCertificates(context.Background(), allKeyTypes(), testAccountID)
	require.NoError(t, err)
	require.Len(t, list.CertificateSummaryList, 2)
	domains := []string{
		aws.StringValue(list.CertificateSummaryList[0].DomainName),
		aws.StringValue(list.CertificateSummaryList[1].DomainName),
	}
	assert.ElementsMatch(t, []string{"filled-one.example.com", "filled-two.example.com"}, domains)
}

// A missing tenant CA is a precondition the operator can fix, not a server
// fault. InternalErrorException is a retryable 500, so Terraform sat on
// "Still creating..." instead of failing; this asserts the 4xx and the reason.
func TestRequestCertificate_NoTenantCAIsAClientErrorNamingTheCause(t *testing.T) {
	t.Parallel()
	svc := setupACMService(t)
	require.Nil(t, svc.TenantCA, "this test only means anything with no tenant CA wired")

	_, err := svc.RequestCertificate(context.Background(), &acm.RequestCertificateInput{
		DomainName: aws.String("no-ca.example.com"),
	}, testAccountID)
	require.Error(t, err)

	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "the error must carry a registered AWS code")
	assert.Equal(t, awserrors.ErrorResourceNotFound, code)
	assert.NotEqual(t, awserrors.ErrorInternalError, code, "a retryable 500 hangs the provider's create")

	assert.Equal(t, 400, awserrors.LookupErrorMessage("acm", code).HTTPCode, "AWS answers a missing ACM resource with 400")
	assert.True(t, awserrors.IsTerminal(err), "the provider must fail fast, not retry with backoff")

	assert.Contains(t, message, "tenant CA", "the message must name the missing tenant CA")
	assert.Contains(t, message, "no-ca.example.com")
	assert.Contains(t, message, tenantCACreateCommandHint, "the message must name the command that fixes it")
}
