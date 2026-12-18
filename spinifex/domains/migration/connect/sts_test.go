package connect_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

func stsServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.Header.Get("Authorization"), "Credential=ASIAEXAMPLE/")
		assert.Equal(t, "session-token", r.Header.Get("X-Amz-Security-Token"))
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

var stsSession = issuer.Session{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "secret", SessionToken: "session-token", Expiration: time.Now().Add(time.Hour)}

func TestSTSReader(t *testing.T) {
	t.Parallel()
	t.Run("identity", func(t *testing.T) {
		t.Parallel()
		srv := stsServer(t, http.StatusOK, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>
<Arn>arn:aws:sts::111122223333:assumed-role/R/CN=spx-c</Arn><UserId>AROA:CN=spx-c</UserId><Account>111122223333</Account>
</GetCallerIdentityResult><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></GetCallerIdentityResponse>`)
		got, err := (&connect.STSReader{Endpoint: srv.URL}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession, nil)
		require.NoError(t, err)
		assert.Equal(t, connect.CallerIdentity{Account: "111122223333", ARN: "arn:aws:sts::111122223333:assumed-role/R/CN=spx-c"}, got)
	})

	t.Run("AWS error is kept", func(t *testing.T) {
		t.Parallel()
		srv := stsServer(t, http.StatusForbidden, `<ErrorResponse><Error><Type>Sender</Type><Code>ExpiredToken</Code><Message>The security token included in the request is expired</Message></Error><RequestId>r</RequestId></ErrorResponse>`)
		_, err := (&connect.STSReader{Endpoint: srv.URL}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession, nil)
		var awsErr *connect.AWSError
		require.ErrorAs(t, err, &awsErr)
		assert.Equal(t, http.StatusForbidden, awsErr.StatusCode)
		assert.Equal(t, "ExpiredToken", awsErr.Code)
		assert.Contains(t, awsErr.Error(), "expired")
		assert.NotContains(t, awsErr.Error(), "secret")
	})

	// The SDK retries a 503; the retry is checked again and stops unsent once
	// the account is sealed.
	t.Run("a retry is guarded", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		var checks atomic.Int32
		guard := func(context.Context) error {
			if checks.Add(1) > 1 {
				return accounttermination.ErrSealed
			}
			return nil
		}
		_, err := (&connect.STSReader{Endpoint: srv.URL}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession, guard)
		require.ErrorIs(t, err, accounttermination.ErrSealed)
		assert.Equal(t, int32(1), hits.Load(), "the retry is not sent")
		assert.Equal(t, int32(2), checks.Load())
	})

	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		srv := stsServer(t, http.StatusOK, "")
		srv.Close()
		_, err := (&connect.STSReader{Endpoint: srv.URL, HTTP: &http.Client{Timeout: time.Second}}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession, nil)
		require.ErrorIs(t, err, connect.ErrUnreachable)
	})
}
