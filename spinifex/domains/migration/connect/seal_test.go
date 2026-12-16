package connect_test

import (
	"context"
	"sync"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

func bucketOf(svc *connect.Service) jetstream.KeyValue { return svc.Store.(*connect.KVStore).KV }

func sealAccount(t *testing.T, svc *connect.Service, accountID string) {
	t.Helper()
	_, err := bucketOf(svc).Put(t.Context(), accounttermination.SealKey(accountID), []byte(`{"account_id":"`+accountID+`"}`))
	require.NoError(t, err)
}

func listKeys(t *testing.T, svc *connect.Service, filter string) []string {
	t.Helper()
	lister, err := bucketOf(svc).ListKeysFiltered(t.Context(), filter)
	require.NoError(t, err)
	var out []string
	for k := range lister.Keys() {
		out = append(out, k)
	}
	return out
}

// After the seal no connection action writes for the account; another
// account is not affected.
func TestASealedAccountGetsNoConnectionWrite(t *testing.T) {
	svc, sessions, ident := newTestService(t)
	ctx := t.Context()
	ident.account = testAWSAccount
	r, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "")
	require.NoError(t, err)
	sealAccount(t, svc, testSpinifexAccount)

	_, err = svc.Create(ctx, testSpinifexAccount, "aws-account", "tok-sealed")
	require.ErrorIs(t, err, accounttermination.ErrSealed)
	assert.Empty(t, listKeys(t, svc, "token.>"), "the client token is not bound")

	_, err = svc.Verify(ctx, testSpinifexAccount, r.ConnectionID, codeFor(testAWSAccount, r.ConnectionID))
	require.ErrorIs(t, err, accounttermination.ErrSealed)
	assert.Empty(t, sessions.reqs, "no AWS call")

	_, err = svc.Delete(ctx, testSpinifexAccount, r.ConnectionID)
	require.ErrorIs(t, err, accounttermination.ErrSealed)

	got, err := svc.Get(ctx, testSpinifexAccount, r.ConnectionID)
	require.NoError(t, err)
	assert.Equal(t, connect.StatusPending, got.Status)
	list, _, err := svc.Page(ctx, testSpinifexAccount, "", 100)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.Empty(t, listKeys(t, svc, accounttermination.AdmissionFilter(testSpinifexAccount)))

	_, err = svc.Create(ctx, "444455556666", "aws-account", "")
	require.NoError(t, err, "another account is not sealed")
}

// When the seal state cannot be read, nothing is admitted and an active
// connection is neither changed nor deleted.
func TestAnUnreadableSealLeavesTheConnection(t *testing.T) {
	svc, _, ident := newTestService(t)
	ctx := t.Context()
	ident.account = testAWSAccount
	r, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "")
	require.NoError(t, err)
	r, err = svc.Verify(ctx, testSpinifexAccount, r.ConnectionID, codeFor(testAWSAccount, r.ConnectionID))
	require.NoError(t, err)
	require.Equal(t, connect.StatusActive, r.Status)

	gate := *svc.Admissions.(*accounttermination.Gate)
	gate.Bucket = "no-such-bucket"
	svc.Admissions = &gate
	_, err = svc.Delete(ctx, testSpinifexAccount, r.ConnectionID)
	require.ErrorIs(t, err, accounttermination.ErrUnknown)
	_, err = svc.Create(ctx, testSpinifexAccount, "aws-account", "")
	require.ErrorIs(t, err, accounttermination.ErrUnknown)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	svc.Admissions = &gate
	_, err = svc.Delete(cancelled, testSpinifexAccount, r.ConnectionID)
	require.ErrorIs(t, err, accounttermination.ErrUnknown)

	svc.Admissions = nil
	_, err = svc.Delete(ctx, testSpinifexAccount, r.ConnectionID)
	require.ErrorIs(t, err, accounttermination.ErrUnknown, "no gate admits nothing")

	got, err := svc.Get(ctx, testSpinifexAccount, r.ConnectionID)
	require.NoError(t, err)
	assert.Equal(t, connect.StatusActive, got.Status)
	list, _, err := svc.Page(ctx, testSpinifexAccount, "", 100)
	require.NoError(t, err)
	assert.Len(t, list, 1)
}

// stallIdentity holds the first identity check until released.
type stallIdentity struct {
	*fakeIdentity
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *stallIdentity) GetCallerIdentity(ctx context.Context, region string, sess issuer.Session) (connect.CallerIdentity, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.fakeIdentity.GetCallerIdentity(ctx, region, sess)
}

// A verify admitted before the seal stays enumerable while it stalls across
// the seal, and its final write is the one it was admitted for.
func TestAVerifyStalledAcrossTheSealStaysAccounted(t *testing.T) {
	svc, _, ident := newTestService(t)
	ctx := t.Context()
	ident.account = testAWSAccount
	r, err := svc.Create(ctx, testSpinifexAccount, "aws-account", "")
	require.NoError(t, err)
	stall := &stallIdentity{fakeIdentity: ident, entered: make(chan struct{}), release: make(chan struct{})}
	svc.Identity = stall

	done := make(chan error, 1)
	go func() {
		_, err := svc.Verify(ctx, testSpinifexAccount, r.ConnectionID, codeFor(testAWSAccount, r.ConnectionID))
		done <- err
	}()
	<-stall.entered
	sealAccount(t, svc, testSpinifexAccount)
	held := listKeys(t, svc, accounttermination.AdmissionFilter(testSpinifexAccount))
	require.Len(t, held, 1)
	assert.Regexp(t, `\.verify-connection-[0-9a-f]{16}$`, held[0])
	_, err = svc.Create(ctx, testSpinifexAccount, "aws-account", "")
	require.ErrorIs(t, err, accounttermination.ErrSealed)

	close(stall.release)
	require.NoError(t, <-done)
	got, err := svc.Get(ctx, testSpinifexAccount, r.ConnectionID)
	require.NoError(t, err)
	assert.Equal(t, connect.StatusActive, got.Status)
	assert.Empty(t, listKeys(t, svc, accounttermination.AdmissionFilter(testSpinifexAccount)))
}
