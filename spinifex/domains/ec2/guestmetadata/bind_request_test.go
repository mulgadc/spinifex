package guestmetadata

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// bindTestService serves bind requests for node-a with a DNS bind that fails
// failures times before it succeeds. A node-wide tap scan fails the test.
func bindTestService(t *testing.T, failures int32) (*nats.Conn, *sync.Map) {
	t.Helper()
	_, nc := testutil.StartTestNATS(t)
	table := map[string]*eniFacts{"eni-aaa11111": {eniID: "eni-aaa11111", instanceID: "i-aaaa1111"}}
	var addrs, pairs sync.Map
	var left atomic.Int32
	left.Store(failures)
	flaky := func(ctx context.Context, endpoint string) (net.PacketConn, net.Listener, error) {
		if left.Add(-1) >= 0 {
			return nil, nil, errors.New("bind refused")
		}
		return loopbackDNSListen(&pairs)(ctx, endpoint)
	}
	tapResp := newTapResponderManager(http.NewServeMux(), staticResolve(table), loopbackTapListen(&addrs))
	tapResp.enableDNS(flaky, newDNSForwarder(nil))
	t.Cleanup(tapResp.shutdown)

	s := &IMDSServiceImpl{nc: nc, tapResp: tapResp, listTaps: func(context.Context) (map[string]string, error) {
		t.Error("a bind request must not scan every tap on the node")
		return nil, nil
	}}
	s.ServeBindRequests("node-a", func(eniID string) string { return "ime-" + eniID[4:] })
	s.serveBindRequests(t.Context())
	require.NoError(t, nc.Flush())
	return nc, &pairs
}

// A first DNS bind failure is retried inside the request, and the reply comes
// only when the ENI's DNS listeners are bound.
func TestBindRequest_RetriesUntilDNSBound(t *testing.T) {
	t.Parallel()
	nc, pairs := bindTestService(t, 1)

	reply, err := nc.Request(BindSubject("node-a"), []byte("eni-aaa11111"), 5*time.Second)
	require.NoError(t, err)
	require.Empty(t, string(reply.Data), "bind must succeed after the retry")
	_, bound := pairs.Load("ime-aaa11111")
	require.True(t, bound, "reply sent before the DNS listeners were bound")
}

// A DNS bind that keeps failing is reported to the daemon, not acked.
func TestBindRequest_ReportsUnboundDNS(t *testing.T) {
	t.Parallel()
	nc, _ := bindTestService(t, bindAttempts)

	reply, err := nc.Request(BindSubject("node-a"), []byte("eni-aaa11111"), 5*time.Second)
	require.NoError(t, err)
	require.Contains(t, string(reply.Data), "DNS listeners of ime-aaa11111 not bound")
}

// A request for another node's subject must not reach this node's vpcd.
func TestBindRequest_OtherNodeNotAnswered(t *testing.T) {
	t.Parallel()
	nc, _ := bindTestService(t, 0)

	_, err := nc.Request(BindSubject("node-b"), []byte("eni-aaa11111"), 200*time.Millisecond)
	require.Error(t, err, "node-b has no responder")
}

// A pass that listed taps before a bind started the ENI's responder must not
// stop it, and a later pass that still lacks the tap does.
func TestReconcile_KeepsResponderStartedAfterTapList(t *testing.T) {
	t.Parallel()
	table := map[string]*eniFacts{"eni-aaa11111": {eniID: "eni-aaa11111", instanceID: "i-aaaa1111"}}
	var addrs sync.Map
	m := newTapResponderManager(http.NewServeMux(), staticResolve(table), loopbackTapListen(&addrs))
	t.Cleanup(m.shutdown)

	listedAt := time.Now()
	require.NoError(t, m.start(t.Context(), "eni-aaa11111", "ime-aaa11111"))
	m.reconcileListedAt(t.Context(), map[string]string{}, listedAt)
	assertActive(t, m, "eni-aaa11111")

	m.reconcile(t.Context(), map[string]string{})
	assertNotActive(t, m, "eni-aaa11111")
}
