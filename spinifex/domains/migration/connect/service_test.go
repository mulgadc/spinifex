package connect_test

import (
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

func testMasterKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return k
}

func testBucket(t *testing.T) jetstream.KeyValue {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	return kv
}

func newTestCA(t *testing.T) *connect.CA {
	t.Helper()
	ca, err := connect.LoadOrCreateCA(t.Context(), testBucket(t), testMasterKey(t), time.Now())
	require.NoError(t, err)
	return ca
}

func TestLoadOrCreateCA(t *testing.T) {
	kv := testBucket(t)
	key := testMasterKey(t)
	first, err := connect.LoadOrCreateCA(t.Context(), kv, key, time.Now())
	require.NoError(t, err)
	assert.True(t, first.Cert.IsCA)
	assert.NoError(t, (issuer.Subject{ClusterID: first.ClusterID, AccountID: testSpinifexAccount, ConnectionID: "x"}).Validate())

	again, err := connect.LoadOrCreateCA(t.Context(), kv, key, time.Now())
	require.NoError(t, err)
	assert.Equal(t, first.Cert.Raw, again.Cert.Raw)
	assert.Equal(t, first.ClusterID, again.ClusterID)
	assert.True(t, first.Key().Equal(again.Key()))

	entry, err := kv.Get(t.Context(), "ca")
	require.NoError(t, err)
	assert.False(t, bytes.Contains(entry.Value(), []byte("PRIVATE KEY")), "the stored key must be sealed")

	_, err = connect.LoadOrCreateCA(t.Context(), kv, testMasterKey(t), time.Now())
	require.Error(t, err, "another master key must not open the CA")
}

type fakeSessions struct {
	mu   sync.Mutex
	err  error
	reqs []issuer.SessionRequest
	cert *issuer.ClientCertificate
}

func (f *fakeSessions) CreateSession(_ context.Context, cert *issuer.ClientCertificate, req issuer.SessionRequest) (issuer.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	f.cert = cert
	if f.err != nil {
		return issuer.Session{}, f.err
	}
	return issuer.Session{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "s", SessionToken: "t", Expiration: time.Now().Add(15 * time.Minute)}, nil
}

type fakeIdentity struct {
	ident connect.CallerIdentity
	err   error
}

func (f *fakeIdentity) GetCallerIdentity(context.Context, string, issuer.Session) (connect.CallerIdentity, error) {
	return f.ident, f.err
}

func assumed(account, connectionID string) connect.CallerIdentity {
	return connect.CallerIdentity{Account: account, ARN: "arn:aws:sts::" + account + ":assumed-role/" + connect.DiscoveryRolePrefix + connectionID + "/CN=spx-" + connectionID}
}

func newTestService(t *testing.T) (*connect.Service, *fakeSessions, *fakeIdentity) {
	t.Helper()
	kv := testBucket(t)
	ca, err := connect.LoadOrCreateCA(t.Context(), kv, testMasterKey(t), time.Now())
	require.NoError(t, err)
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	require.NoError(t, err)
	sessions := &fakeSessions{}
	ident := &fakeIdentity{}
	return &connect.Service{Store: &connect.KVStore{KV: kv}, CA: ca, Issuer: iss, Sessions: sessions, Identity: ident}, sessions, ident
}

func codeFor(account, connectionID string) string {
	return connect.EncodeCode(connect.Code{
		Region:           testRegion,
		TrustAnchorARN:   "arn:aws:rolesanywhere:" + testRegion + ":" + account + ":trust-anchor/ta1",
		ProfileARN:       "arn:aws:rolesanywhere:" + testRegion + ":" + account + ":profile/p1",
		DiscoveryRoleARN: "arn:aws:iam::" + account + ":role/" + connect.DiscoveryRolePrefix + connectionID,
	})
}

func TestServiceCreate(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := t.Context()

	r, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "tok-1")
	require.NoError(t, err)
	assert.Equal(t, connect.StatusPending, r.Status)
	assert.Equal(t, "CN=spx-"+r.ConnectionID+", OU="+testSpinifexAccount+", O=spinifex-migration-"+svc.CA.ClusterID, r.CertificateSubject)

	again, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "tok-1")
	require.NoError(t, err)
	assert.Equal(t, r.ConnectionID, again.ConnectionID, "a repeated client token returns the first connection")

	other, err := svc.Create(ctx, "000000000002", "aws-account", "tok-1")
	require.NoError(t, err)
	assert.NotEqual(t, r.ConnectionID, other.ConnectionID, "a token is scoped to its account")

	list, err := svc.List(ctx, testSpinifexAccount)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	_, err = svc.Template(ctx, "000000000002", r.ConnectionID)
	require.ErrorIs(t, err, connect.ErrNotFound, "another account cannot read the template")

	_, err = svc.Create(ctx, testSpinifexAccount, "  ", "")
	require.ErrorIs(t, err, connect.ErrRefused)
}

func TestServiceVerify(t *testing.T) {
	svc, sessions, ident := newTestService(t)
	ctx := t.Context()
	r, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "")
	require.NoError(t, err)
	id := r.ConnectionID

	t.Run("bad prefix refused before AWS is called", func(t *testing.T) {
		_, err := svc.Verify(ctx, testSpinifexAccount, id, "nope."+codeFor(testAWSAccount, id))
		require.ErrorIs(t, err, connect.ErrInvalidCode)
		assert.Empty(t, sessions.reqs)
	})

	t.Run("code for another connection refused", func(t *testing.T) {
		_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, "conn-ffffffffffff"))
		require.ErrorIs(t, err, connect.ErrRefused)
		assert.Empty(t, sessions.reqs)
	})

	t.Run("AWS refusal is shown", func(t *testing.T) {
		sessions.err = &issuer.APIError{StatusCode: http.StatusForbidden, Code: "AccessDeniedException", Message: "Unable to assume role for arn"}
		defer func() { sessions.err = nil }()
		_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		awsErr, ok := errors.AsType[*connect.AWSError](err)
		require.True(t, ok, "got %v", err)
		assert.Equal(t, http.StatusForbidden, awsErr.StatusCode)
		assert.Contains(t, awsErr.Error(), "Unable to assume role")
		got, _ := svc.Get(ctx, testSpinifexAccount, id)
		assert.Equal(t, connect.StatusPending, got.Status)
	})

	t.Run("identity of another account refused", func(t *testing.T) {
		ident.ident = assumed(otherAWSAccount, id)
		_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		require.ErrorIs(t, err, connect.ErrRefused)
	})

	t.Run("success binds the account", func(t *testing.T) {
		ident.ident = assumed(testAWSAccount, id)
		got, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		require.NoError(t, err)
		assert.Equal(t, connect.StatusActive, got.Status)
		assert.Equal(t, testAWSAccount, got.AwsAccountID)
		assert.Equal(t, testRegion, got.Region)
		assert.Equal(t, "arn:aws:sts::"+testAWSAccount+":assumed-role/"+connect.DiscoveryRolePrefix+id, got.CallerARN)

		last := sessions.reqs[len(sessions.reqs)-1]
		assert.Equal(t, "arn:aws:iam::"+testAWSAccount+":role/"+connect.DiscoveryRolePrefix+id, last.RoleARN)
		assert.Equal(t, "spx-"+id, sessions.cert.Certificate.Subject.CommonName)
		assert.Equal(t, []string{testSpinifexAccount}, sessions.cert.Certificate.Subject.OrganizationalUnit)
	})

	t.Run("a code for another account cannot replace the binding", func(t *testing.T) {
		ident.ident = assumed(otherAWSAccount, id)
		n := len(sessions.reqs)
		_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(otherAWSAccount, id))
		require.ErrorIs(t, err, connect.ErrRefused)
		assert.Len(t, sessions.reqs, n, "a bound connection refuses before AWS is called")
		got, _ := svc.Get(ctx, testSpinifexAccount, id)
		assert.Equal(t, testAWSAccount, got.AwsAccountID)
	})

	t.Run("deleted connection refused", func(t *testing.T) {
		_, err := svc.Delete(ctx, testSpinifexAccount, id)
		require.NoError(t, err)
		ident.ident = assumed(testAWSAccount, id)
		_, err = svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		require.ErrorIs(t, err, connect.ErrRefused)
	})

	t.Run("unknown connection", func(t *testing.T) {
		_, err := svc.Verify(ctx, testSpinifexAccount, "conn-000000000000", codeFor(testAWSAccount, "conn-000000000000"))
		require.ErrorIs(t, err, connect.ErrNotFound)
	})
}
