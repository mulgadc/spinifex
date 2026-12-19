package run

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

type staticCertIssuer struct{}

func (staticCertIssuer) Issue(string, string) (*issuer.ClientCertificate, error) {
	return &issuer.ClientCertificate{Certificate: &x509.Certificate{NotAfter: time.Now().Add(24 * time.Hour)}}, nil
}

type hourSessions struct{}

func (hourSessions) CreateSession(context.Context, *issuer.ClientCertificate, issuer.SessionRequest) (issuer.Session, error) {
	return issuer.Session{AccessKeyID: "AKIA", SecretAccessKey: "secret", SessionToken: "token",
		Expiration: time.Now().Add(time.Hour)}, nil
}

// switchableState is the connection record: deleted turns it inactive.
type switchableState struct{ deleted atomic.Bool }

func (s *switchableState) CheckActive(context.Context, string, string) error {
	if s.deleted.Load() {
		return issuer.ErrConnectionNotActive
	}
	return nil
}

// Verifies: Q-434. A deleted connection stops the next AWS call.
func TestDiscoveryStopsOnceConnectionIsDeleted(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<DescribeRegionsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">` +
			`<requestId>r</requestId><regionInfo/></DescribeRegionsResponse>`))
	}))
	defer srv.Close()

	state := &switchableState{}
	sessions := issuer.NewCache(staticCertIssuer{}, hourSessions{}, state, nil)
	rec := connect.Record{AccountID: testAccount, ConnectionID: "conn-1", Region: "ap-southeast-2",
		DiscoveryRoleARN: "arn:aws:iam::1:role/discovery"}
	client := ec2.NewFromConfig(awsConfigOf(Config{AWSHTTP: srv.Client()}, sessions, rec, rec.DiscoveryRoleARN, ""),
		func(o *ec2.Options) { o.BaseEndpoint = aws.String(srv.URL) })

	_, err := client.DescribeRegions(context.Background(), &ec2.DescribeRegionsInput{})
	require.NoError(t, err)

	state.deleted.Store(true)
	_, err = client.DescribeRegions(context.Background(), &ec2.DescribeRegionsInput{})
	require.ErrorIs(t, err, issuer.ErrConnectionNotActive)
	assert.Equal(t, int32(1), calls.Load(), "the second call must not reach AWS")
}
