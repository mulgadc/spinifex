package issuer

import (
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testNow = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

// testCAKeys are made once per binary, because RSA key generation is slow.
// The second key is for tests that need a key matching no certificate.
var testCAKeys = sync.OnceValues(func() ([2]*rsa.PrivateKey, error) {
	var keys [2]*rsa.PrivateKey
	for i := range keys {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return keys, err
		}
		keys[i] = k
	}
	return keys, nil
})

func testCAKey(t *testing.T, i int) *rsa.PrivateKey {
	t.Helper()
	keys, err := testCAKeys()
	require.NoError(t, err)
	return keys[i]
}

func newTestCA(t *testing.T, notBefore, notAfter time.Time, isCA bool) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key := testCAKey(t, 0)
	return newTestCAWithKey(t, key, notBefore, notAfter, isCA), key
}

func newTestCAWithKey(t *testing.T, key *rsa.PrivateKey, notBefore, notAfter time.Time, isCA bool) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  isCA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func newTestIssuer(t *testing.T) (*Issuer, *x509.Certificate) {
	t.Helper()
	ca, key := newTestCA(t, testNow.Add(-24*time.Hour), testNow.Add(24*time.Hour), true)
	iss, err := New(ca, key, "c1", func() time.Time { return testNow })
	require.NoError(t, err)
	return iss, ca
}

func TestIssue_CertificateShape(t *testing.T) {
	t.Parallel()
	iss, ca := newTestIssuer(t)
	cc, err := iss.Issue("123456789012", "conn-1")
	require.NoError(t, err)
	c := cc.Certificate

	assert.Equal(t, "spx-conn-1", c.Subject.CommonName)
	assert.Equal(t, []string{"123456789012"}, c.Subject.OrganizationalUnit)
	assert.Equal(t, []string{"spinifex-migration-c1"}, c.Subject.Organization)
	assert.False(t, c.IsCA)
	assert.True(t, c.BasicConstraintsValid)
	assert.Equal(t, x509.KeyUsageDigitalSignature, c.KeyUsage)
	assert.Empty(t, c.ExtKeyUsage)
	assert.Equal(t, x509.SHA256WithRSA, c.SignatureAlgorithm)
	assert.Equal(t, elliptic.P256(), cc.key.Curve)
	assert.Equal(t, testNow.Add(CertLifetime), c.NotAfter)
	assert.True(t, c.NotBefore.Before(testNow))
	assert.Equal(t, 1, c.SerialNumber.Sign())

	pool := x509.NewCertPool()
	pool.AddCert(ca)
	_, err = c.Verify(x509.VerifyOptions{
		Roots: pool, CurrentTime: testNow, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	assert.NoError(t, err)
	assert.True(t, IsMigrationSubject(c.Subject))
}

func TestIssue_RefusesBadSubjectParts(t *testing.T) {
	t.Parallel()
	iss, _ := newTestIssuer(t)
	_, err := iss.Issue("123456789012", "a,OU=other")
	assert.Error(t, err)
	_, err = iss.Issue("not-an-account", "conn-1")
	assert.Error(t, err)
}

func TestIssue_ClusterIDComesFromIssuer(t *testing.T) {
	t.Parallel()
	ca, key := newTestCA(t, testNow.Add(-time.Hour), testNow.Add(time.Hour), true)
	a, err := New(ca, key, "cluster-a", func() time.Time { return testNow })
	require.NoError(t, err)
	b, err := New(ca, key, "cluster-b", func() time.Time { return testNow })
	require.NoError(t, err)
	ca1, err := a.Issue("123456789012", "c")
	require.NoError(t, err)
	cb, err := b.Issue("123456789012", "c")
	require.NoError(t, err)
	assert.NotEqual(t, ca1.Certificate.Subject.Organization, cb.Certificate.Subject.Organization)
}

func TestIssue_NotAfterCappedByCA(t *testing.T) {
	t.Parallel()
	ca, key := newTestCA(t, testNow.Add(-time.Hour), testNow.Add(20*time.Minute), true)
	iss, err := New(ca, key, "c1", func() time.Time { return testNow })
	require.NoError(t, err)
	cc, err := iss.Issue("123456789012", "c")
	require.NoError(t, err)
	assert.Equal(t, ca.NotAfter, cc.Certificate.NotAfter)
}

func TestIssue_RefusesExpiredCA(t *testing.T) {
	t.Parallel()
	ca, key := newTestCA(t, testNow.Add(-48*time.Hour), testNow.Add(-time.Hour), true)
	iss, err := New(ca, key, "c1", func() time.Time { return testNow })
	require.NoError(t, err)
	_, err = iss.Issue("123456789012", "c")
	assert.Error(t, err)
}

func TestNew_Rejects(t *testing.T) {
	t.Parallel()
	ca, key := newTestCA(t, testNow.Add(-time.Hour), testNow.Add(time.Hour), true)
	otherKey := testCAKey(t, 1)
	leaf := newTestCAWithKey(t, otherKey, testNow.Add(-time.Hour), testNow.Add(time.Hour), false)
	now := func() time.Time { return testNow }

	_, err := New(nil, key, "c1", now)
	assert.Error(t, err)
	_, err = New(ca, otherKey, "c1", now)
	assert.Error(t, err, "key must match the certificate")
	_, err = New(leaf, otherKey, "c1", now)
	assert.Error(t, err, "a non-CA certificate cannot issue")
	_, err = New(ca, key, "bad id", now)
	assert.Error(t, err)
}

func TestLoad_ReadsPlatformCAFiles(t *testing.T) {
	t.Parallel()
	ca, key := newTestCA(t, testNow.Add(-time.Hour), testNow.Add(time.Hour), true)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0o600))
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))

	iss, err := Load(certPath, keyPath, "c1", func() time.Time { return testNow })
	require.NoError(t, err)
	_, err = iss.Issue("123456789012", "c")
	assert.NoError(t, err)

	_, err = Load(filepath.Join(dir, "missing.pem"), keyPath, "c1", nil)
	assert.Error(t, err)
}

func TestClientCertificate_RedactsKey(t *testing.T) {
	t.Parallel()
	iss, _ := newTestIssuer(t)
	cc, err := iss.Issue("123456789012", "c")
	require.NoError(t, err)
	raw, err := cc.key.Bytes()
	require.NoError(t, err)
	secret := hex.EncodeToString(raw)
	for _, out := range []string{cc.String(), cc.GoString(), fmt.Sprintf("%+v", cc), fmt.Sprintf("%#v", cc)} {
		assert.NotContains(t, out, secret)
	}
	assert.Equal(t, "<nil>", (*ClientCertificate)(nil).LogValue().String())
}

func TestClientCertificate_RefusesJSON(t *testing.T) {
	t.Parallel()
	iss, _ := newTestIssuer(t)
	cc, err := iss.Issue("123456789012", "c")
	require.NoError(t, err)
	_, err = json.Marshal(cc)
	assert.Error(t, err)
	_, err = json.Marshal([]*ClientCertificate{cc})
	assert.Error(t, err)
}
