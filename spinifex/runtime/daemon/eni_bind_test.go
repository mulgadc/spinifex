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
	d.bindENIListeners(t.Context(), "eni-0new")
	select {
	case eniID := <-asked:
		require.Equal(t, "eni-0new", eniID, "the request names the attached ENI")
	default:
		t.Fatal("attach returned before this node's vpcd was asked to bind")
	}
}
