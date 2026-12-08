package cluster

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	oidcPubAccount = "000000000001"
	oidcPubCluster = "demo"
)

func serveOIDC(t *testing.T, p *OIDCPublisher, jwks bool) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if jwks {
		p.ServeJWKS(rec, req, oidcPubAccount, oidcPubCluster)
	} else {
		p.ServeDiscoveryDocument(rec, req, oidcPubAccount, oidcPubCluster)
	}
	return rec
}

func TestOIDCPublisher_UnwiredAnswers500(t *testing.T) {
	for _, p := range []*OIDCPublisher{nil, NewOIDCPublisher(nil)} {
		assert.Equal(t, http.StatusInternalServerError, serveOIDC(t, p, false).Code)
		assert.Equal(t, http.StatusInternalServerError, serveOIDC(t, p, true).Code)
	}
}

func TestOIDCPublisher_NoAccountBucketAnswers404(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	p := NewOIDCPublisher(testutil.NewJetStream(t, nc))

	assert.Equal(t, http.StatusNotFound, serveOIDC(t, p, false).Code)
	assert.Equal(t, http.StatusNotFound, serveOIDC(t, p, true).Code)
}

// A stored JWKS is written back as it is, even when it is not valid JSON.
func TestOIDCPublisher_ServesStoredJWKSVerbatim(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)
	kv, err := GetOrCreateAccountBucket(t.Context(), js, oidcPubAccount)
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), OIDCJWKSKey(oidcPubCluster), []byte("not json"))
	require.NoError(t, err)

	rec := serveOIDC(t, NewOIDCPublisher(js), true)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "not json", rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "public, max-age=300", rec.Header().Get("Cache-Control"))
}

// readFailingJS opens real buckets but fails every key read on them.
type readFailingJS struct{ jetstream.JetStream }

type readFailingKV struct{ jetstream.KeyValue }

func (j readFailingJS) KeyValue(ctx context.Context, bucket string) (jetstream.KeyValue, error) {
	kv, err := j.JetStream.KeyValue(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return readFailingKV{kv}, nil
}

func (readFailingKV) Get(context.Context, string) (jetstream.KeyValueEntry, error) {
	return nil, errors.New("kv read failed")
}

// Only an absent key answers 404. A failed read answers 500, so a client
// does not cache a missing issuer during a backend outage.
func TestOIDCPublisher_AbsentKeyVsFailedRead(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)
	_, err := GetOrCreateAccountBucket(t.Context(), js, oidcPubAccount)
	require.NoError(t, err)

	absent := NewOIDCPublisher(js)
	assert.Equal(t, http.StatusNotFound, serveOIDC(t, absent, false).Code)
	assert.Equal(t, http.StatusNotFound, serveOIDC(t, absent, true).Code)

	failing := NewOIDCPublisher(readFailingJS{js})
	assert.Equal(t, http.StatusInternalServerError, serveOIDC(t, failing, false).Code)
	assert.Equal(t, http.StatusInternalServerError, serveOIDC(t, failing, true).Code)
}
