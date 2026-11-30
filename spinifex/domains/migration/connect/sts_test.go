package connect_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	t.Run("identity", func(t *testing.T) {
		srv := stsServer(t, http.StatusOK, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>
<Arn>arn:aws:sts::111122223333:assumed-role/R/CN=spx-c</Arn><UserId>AROA:CN=spx-c</UserId><Account>111122223333</Account>
</GetCallerIdentityResult><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></GetCallerIdentityResponse>`)
		got, err := (&connect.STSReader{Endpoint: srv.URL}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession)
		require.NoError(t, err)
		assert.Equal(t, connect.CallerIdentity{Account: "111122223333", ARN: "arn:aws:sts::111122223333:assumed-role/R/CN=spx-c"}, got)
	})

	t.Run("AWS error is kept", func(t *testing.T) {
		srv := stsServer(t, http.StatusForbidden, `<ErrorResponse><Error><Type>Sender</Type><Code>ExpiredToken</Code><Message>The security token included in the request is expired</Message></Error><RequestId>r</RequestId></ErrorResponse>`)
		_, err := (&connect.STSReader{Endpoint: srv.URL}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession)
		var awsErr *connect.AWSError
		require.ErrorAs(t, err, &awsErr)
		assert.Equal(t, http.StatusForbidden, awsErr.StatusCode)
		assert.Equal(t, "ExpiredToken", awsErr.Code)
		assert.True(t, strings.Contains(awsErr.Error(), "expired"))
		assert.NotContains(t, awsErr.Error(), "secret")
	})

	t.Run("unreachable", func(t *testing.T) {
		srv := stsServer(t, http.StatusOK, "")
		srv.Close()
		_, err := (&connect.STSReader{Endpoint: srv.URL, HTTP: &http.Client{Timeout: time.Second}}).GetCallerIdentity(t.Context(), "ap-southeast-2", stsSession)
		require.ErrorIs(t, err, connect.ErrUnreachable)
	})
}
