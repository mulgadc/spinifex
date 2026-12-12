package vm

import (
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp/qmptest"
	"github.com/stretchr/testify/require"
)

// pausedGuestMonitor answers like a guest paused on a backend I/O error whose
// cont is stuck behind the failing disk until hold is closed.
func pausedGuestMonitor(t *testing.T, hold <-chan struct{}) *qmptest.Monitor {
	t.Helper()
	return qmptest.Start(t, func(c qmptest.Command) qmptest.Reply {
		switch c.Execute {
		case "cont":
			return qmptest.Reply{Return: map[string]any{}, Hold: hold}
		case "query-status":
			return qmptest.Reply{Return: map[string]any{"status": "io-error", "running": false}}
		case "query-pci":
			return qmptest.Reply{Return: []any{map[string]any{"bus": 0, "devices": []any{}}}}
		}
		return qmptest.Reply{Return: map[string]any{}}
	})
}

func handshakeClient(t *testing.T, path string) *qmp.QMPClient {
	t.Helper()
	client, err := qmp.NewQMPClient(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{Execute: "qmp_capabilities"}, "i-drift", time.Second)
	require.NoError(t, err)
	return client
}

// The 2026-12-11 sequence: cont times out on a paused guest, the client
// redials, and QEMU then answers the old cont on the new connection. Every
// later command must still decode its own reply.
func TestSendQMPCommand_LateReplyAfterReconnectDoesNotShiftReplies(t *testing.T) {
	hold := make(chan struct{})
	m := pausedGuestMonitor(t, hold)
	client := handshakeClient(t, m.Path)
	instance := &VM{ID: "i-drift", QMPClient: client}

	_, err := sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{Execute: "cont"}, instance.ID, 100*time.Millisecond)
	require.Error(t, err, "cont must time out while the disk holds it")
	require.True(t, client.Dead)

	// The stuck cont ends once the client has redialled, as it did on prod.
	go func() {
		m.WaitConnections(2)
		close(hold)
	}()

	status, err := queryQMPStatus(t.Context(), instance, 2*time.Second)
	require.NoError(t, err, "query-status must not read the reply of an earlier command")
	require.Equal(t, "io-error", status.Status)

	devs, err := NewQMPDeviceController(client, instance.ID).QueryPCI()
	require.NoError(t, err, "query-pci must not read the reply of an earlier command")
	require.Empty(t, devs)

	status, err = queryQMPStatus(t.Context(), instance, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "io-error", status.Status)
}
