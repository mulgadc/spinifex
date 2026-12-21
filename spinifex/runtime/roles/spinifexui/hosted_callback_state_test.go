package spinifexui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two starts in one browser leave the cookie on the second transaction. A
// late callback for the first must not consume or clear the second.
func TestHostedCallback_StaleStateKeepsTheCurrentTransaction(t *testing.T) {
	brokers := map[string]func(t *testing.T) *hostedBroker{
		"memory": func(t *testing.T) *hostedBroker { b, _, _ := testBroker(t); return b },
		"kv": func(t *testing.T) *hostedBroker {
			cfg := kvTestConfig()
			return startKVStore(t, 1, cfg).node(*cfg).b
		},
	}
	for name, newBroker := range brokers {
		t.Run(name, func(t *testing.T) {
			b := newBroker(t)
			ctx := context.Background()
			expiry := time.Now().Add(hostedTxnWindow)
			require.NoError(t, b.state.putTxn(ctx, "txn-1", &hostedTxn{state: "state-1", nonce: "n1", verifier: "v1", expiry: expiry}))
			require.NoError(t, b.state.putTxn(ctx, "txn-2", &hostedTxn{state: "state-2", nonce: "n2", verifier: "v2", expiry: expiry}))

			r := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/oidc/callback?state=state-1&code=c", nil)
			r.AddCookie(&http.Cookie{Name: hostedTxnCookie, Value: "txn-2"})
			w := httptest.NewRecorder()
			b.callback(w, r)
			assert.Equal(t, http.StatusForbidden, w.Code)
			for _, c := range w.Result().Cookies() {
				assert.NotEqual(t, hostedTxnCookie, c.Name, "the current transaction cookie is kept")
			}

			txn, outcome, err := b.state.takeTxn(ctx, "txn-2", "state-2")
			require.NoError(t, err)
			assert.Equal(t, txnTaken, outcome, "the current transaction is still usable")
			require.NotNil(t, txn)
			assert.Equal(t, "v2", txn.verifier)

			_, outcome, err = b.state.takeTxn(ctx, "txn-2", "state-2")
			require.NoError(t, err)
			assert.Equal(t, txnNone, outcome, "a matching consume uses the transaction once")
		})
	}
}
