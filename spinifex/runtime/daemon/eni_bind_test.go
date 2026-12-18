package daemon

import (
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/guestmetadata"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// The attach asks the vpcd of its own node, and returns only after the reply.
func TestBindENIListeners_AsksThisNodesVPCD(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	asked := make(chan string, 1)
	sub, err := nc.Subscribe(guestmetadata.BindSubject("node-a"), func(m *nats.Msg) {
		asked <- string(m.Data)
		_ = m.Respond(nil)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, nc.Flush())

	d := &Daemon{node: "node-a", natsConn: nc}
	require.NoError(t, d.bindENIListeners(t.Context(), "acct-1", "eni-0new"))
	select {
	case body := <-asked:
		require.JSONEq(t, `{"accountId":"acct-1","eniId":"eni-0new"}`, body, "the request names the attached ENI by its key")
	default:
		t.Fatal("attach returned before this node's vpcd was asked to bind")
	}
}

// An error reply from vpcd fails the bind, so the attach does not dispatch a task.
func TestBindENIListeners_ErrorReplyFails(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	sub, err := nc.Subscribe(guestmetadata.BindSubject("node-a"), func(m *nats.Msg) {
		_ = m.Respond([]byte("DNS listeners of ime-0new not bound"))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, nc.Flush())

	d := &Daemon{node: "node-a", natsConn: nc}
	require.ErrorContains(t, d.bindENIListeners(t.Context(), "acct-1", "eni-0new"), "not bound")
}
