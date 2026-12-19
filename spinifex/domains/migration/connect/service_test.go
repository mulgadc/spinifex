package connect_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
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
	t.Parallel()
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

func TestLoadCAReadsButNeverCreates(t *testing.T) {
	t.Parallel()
	kv := testBucket(t)
	key := testMasterKey(t)
	_, err := connect.LoadCA(t.Context(), kv, key)
	require.ErrorIs(t, err, connect.ErrNoCA)
	_, err = kv.Get(t.Context(), "ca")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "LoadCA must not store a CA")

	made, err := connect.LoadOrCreateCA(t.Context(), kv, key, time.Now())
	require.NoError(t, err)
	got, err := connect.LoadCA(t.Context(), kv, key)
	require.NoError(t, err)
	assert.Equal(t, made.Cert.Raw, got.Cert.Raw)
	assert.True(t, made.Key().Equal(got.Key()))

	_, err = connect.LoadCA(t.Context(), kv, testMasterKey(t))
	require.Error(t, err, "another master key must not open the CA")
}

// fakeSessions fails the roles named in fail and carries the role ARN in the
// session token, so fakeIdentity can answer for the role that was assumed.
type fakeSessions struct {
	mu   sync.Mutex
	fail map[string]error
	reqs []issuer.SessionRequest
	cert *issuer.ClientCertificate
}

func (f *fakeSessions) CreateSession(_ context.Context, cert *issuer.ClientCertificate, req issuer.SessionRequest) (issuer.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	f.cert = cert
	if err := f.fail[connect.RoleName(req.RoleARN)]; err != nil {
		return issuer.Session{}, err
	}
	return issuer.Session{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "s", SessionToken: req.RoleARN, Expiration: time.Now().Add(15 * time.Minute)}, nil
}

func (f *fakeSessions) roles() []string {
	out := make([]string, 0, len(f.reqs))
	for _, r := range f.reqs {
		out = append(out, connect.RoleName(r.RoleARN))
	}
	return out
}

// fakeIdentity reports the assumed role of the session in account.
type fakeIdentity struct {
	account string
	fail    map[string]error
	calls   atomic.Int32
}

func (f *fakeIdentity) GetCallerIdentity(ctx context.Context, _ string, s issuer.Session, guard func(context.Context) error) (connect.CallerIdentity, error) {
	if guard != nil {
		if err := guard(ctx); err != nil {
			return connect.CallerIdentity{}, err
		}
	}
	f.calls.Add(1)
	role := connect.RoleName(s.SessionToken)
	if err := f.fail[role]; err != nil {
		return connect.CallerIdentity{}, err
	}
	return connect.CallerIdentity{Account: f.account, ARN: "arn:aws:sts::" + f.account + ":assumed-role/" + role + "/CN=spx"}, nil
}

func newTestService(t *testing.T) (*connect.Service, *fakeSessions, *fakeIdentity) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	ca, err := connect.LoadOrCreateCA(t.Context(), kv, testMasterKey(t), time.Now())
	require.NoError(t, err)
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	require.NoError(t, err)
	sessions := &fakeSessions{}
	ident := &fakeIdentity{}
	gate := &accounttermination.Gate{NC: nc, JS: js, KV: kv, Bucket: connect.Bucket, Node: "gw-1", Instance: "inst-1",
		Role: migrationv1.RoleGateway}
	return &connect.Service{Store: &connect.KVStore{KV: kv}, CA: ca, Issuer: iss, Sessions: sessions, Identity: ident,
		Admissions: gate, Seals: gate}, sessions, ident
}

func codeStruct(account, connectionID string) connect.Code {
	return connect.Code{
		Region:           testRegion,
		TrustAnchorARN:   "arn:aws:rolesanywhere:" + testRegion + ":" + account + ":trust-anchor/ta1",
		ProfileARN:       "arn:aws:rolesanywhere:" + testRegion + ":" + account + ":profile/p1",
		DiscoveryRoleARN: "arn:aws:iam::" + account + ":role/" + connect.DiscoveryRolePrefix + connectionID,
		DataRoleARN:      "arn:aws:iam::" + account + ":role/" + connect.DataRolePrefix + connectionID,
	}
}

func codeFor(account, connectionID string) string {
	return connect.EncodeCode(codeStruct(account, connectionID))
}

func TestServiceCreate(t *testing.T) {
	t.Parallel()
	svc, _, _ := newTestService(t)
	ctx := t.Context()

	r, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "tok-1")
	require.NoError(t, err)
	assert.Equal(t, connect.StatusPending, r.Status)
	assert.Equal(t, "CN=spx-"+r.ConnectionID+", OU="+testSpinifexAccount+", O=spinifex-migration-"+svc.CA.ClusterID, r.CertificateSubject)

	again, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "tok-1")
	require.NoError(t, err)
	assert.Equal(t, r.ConnectionID, again.ConnectionID, "a repeated client token returns the first connection")

	other, err := svc.Create(ctx, "444455556666", "aws-account", "tok-1")
	require.NoError(t, err)
	assert.NotEqual(t, r.ConnectionID, other.ConnectionID, "a token is scoped to its account")

	list, next, err := svc.Page(ctx, testSpinifexAccount, "", 100)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.Empty(t, next)

	_, err = svc.Parameters(ctx, "444455556666", r.ConnectionID)
	require.ErrorIs(t, err, connect.ErrNotFound, "another account cannot read the parameters")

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

	t.Run("a code without the data-copy role is refused before AWS is called", func(t *testing.T) {
		c := codeStruct(testAWSAccount, id)
		c.DataRoleARN = ""
		_, err := svc.Verify(ctx, testSpinifexAccount, id, connect.EncodeCode(c))
		require.ErrorIs(t, err, connect.ErrRefused)
		assert.Contains(t, err.Error(), "update the stack")
		assert.Empty(t, sessions.reqs)
	})

	t.Run("a data-copy role of another connection is refused", func(t *testing.T) {
		c := codeStruct(testAWSAccount, id)
		c.DataRoleARN = "arn:aws:iam::" + testAWSAccount + ":role/" + connect.DataRolePrefix + "conn-ffffffffffff"
		_, err := svc.Verify(ctx, testSpinifexAccount, id, connect.EncodeCode(c))
		require.ErrorIs(t, err, connect.ErrRefused)
		assert.Empty(t, sessions.reqs)
	})

	ident.account = testAWSAccount
	refusal := &issuer.APIError{StatusCode: http.StatusForbidden, Code: "AccessDeniedException", Message: "Unable to assume role for arn"}
	for _, role := range []string{connect.DiscoveryRolePrefix + id, connect.DataRolePrefix + id} {
		t.Run("AWS refusal of "+role+" is shown", func(t *testing.T) {
			sessions.fail = map[string]error{role: refusal}
			defer func() { sessions.fail = nil }()
			_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
			awsErr, ok := errors.AsType[*connect.AWSError](err)
			require.True(t, ok, "got %v", err)
			assert.Equal(t, http.StatusForbidden, awsErr.StatusCode)
			assert.Contains(t, awsErr.Error(), "Unable to assume role")
			got, _ := svc.Get(ctx, testSpinifexAccount, id)
			assert.Equal(t, connect.StatusPending, got.Status)
		})
	}

	t.Run("a failed data-role identity check is shown", func(t *testing.T) {
		ident.fail = map[string]error{connect.DataRolePrefix + id: &connect.AWSError{Step: "STS GetCallerIdentity", Code: "ExpiredToken", Message: "token expired"}}
		defer func() { ident.fail = nil }()
		_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		awsErr, ok := errors.AsType[*connect.AWSError](err)
		require.True(t, ok, "got %v", err)
		assert.Contains(t, awsErr.Error(), "data-copy role")
		got, _ := svc.Get(ctx, testSpinifexAccount, id)
		assert.Equal(t, connect.StatusPending, got.Status)
	})

	t.Run("identity of another account refused", func(t *testing.T) {
		ident.account = otherAWSAccount
		defer func() { ident.account = testAWSAccount }()
		_, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		require.ErrorIs(t, err, connect.ErrRefused)
	})

	t.Run("success checks both roles and binds them", func(t *testing.T) {
		sessions.reqs = nil
		got, err := svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		require.NoError(t, err)
		assert.Equal(t, connect.StatusActive, got.Status)
		assert.Equal(t, testAWSAccount, got.AwsAccountID)
		assert.Equal(t, testRegion, got.Region)
		assert.Equal(t, "arn:aws:iam::"+testAWSAccount+":role/"+connect.DataRolePrefix+id, got.DataRoleARN)
		assert.Equal(t, "arn:aws:sts::"+testAWSAccount+":assumed-role/"+connect.DiscoveryRolePrefix+id, got.CallerARN)
		assert.Equal(t, []string{connect.DiscoveryRolePrefix + id, connect.DataRolePrefix + id}, sessions.roles())
		assert.Equal(t, "spx-"+id, sessions.cert.Certificate.Subject.CommonName)
		assert.Equal(t, []string{testSpinifexAccount}, sessions.cert.Certificate.Subject.OrganizationalUnit)
	})

	t.Run("a code for another account cannot replace the binding", func(t *testing.T) {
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
		_, err = svc.Verify(ctx, testSpinifexAccount, id, codeFor(testAWSAccount, id))
		require.ErrorIs(t, err, connect.ErrRefused)
	})

	t.Run("unknown connection", func(t *testing.T) {
		_, err := svc.Verify(ctx, testSpinifexAccount, "conn-000000000000", codeFor(testAWSAccount, "conn-000000000000"))
		require.ErrorIs(t, err, connect.ErrNotFound)
	})
}
