package vm

import (
	"bufio"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/stretchr/testify/require"
)

// pausedGuestMonitor answers like a guest paused on a backend I/O error whose
// cont is stuck behind the failing disk until hold is closed. Once recovered
// is set, query-status reports the guest running.
func pausedGuestMonitor(t *testing.T, hold <-chan struct{}, recovered *atomic.Bool) *fakeQMPMonitor {
	t.Helper()
	return startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		switch c.Execute {
		case "cont":
			return fakeQMPReply{Return: map[string]any{}, Hold: hold}
		case "query-status":
			if recovered != nil && recovered.Load() {
				return fakeQMPReply{Return: map[string]any{"status": "running", "running": true}}
			}
			return fakeQMPReply{Return: map[string]any{"status": "io-error", "running": false}}
		case "query-pci":
			return fakeQMPReply{Return: []any{map[string]any{"bus": 0, "devices": []any{}}}}
		}
		return fakeQMPReply{Return: map[string]any{}}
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
// redials, and QEMU then answers the old cont on the new connection, ahead of
// the new handshake. Every later command must still decode its own reply, and
// the heartbeat must clear the impairment once the guest runs again.
func TestSendQMPCommand_LateReplyAfterReconnectDoesNotShiftReplies(t *testing.T) {
	hold := make(chan struct{})
	var recovered atomic.Bool
	m := pausedGuestMonitor(t, hold, &recovered)
	client := handshakeClient(t, m.Path)

	mgr := NewManager()
	instance := &VM{ID: "i-drift", Status: StateRunning, QMPClient: client}
	mgr.Insert(instance)

	_, err := sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{Execute: "cont"}, instance.ID, 100*time.Millisecond)
	require.Error(t, err, "cont must time out while the disk holds it")
	require.True(t, client.Dead)

	// The stuck cont ends once the monitor has read the new client's
	// handshake, so its reply goes out ahead of the handshake reply.
	go func() {
		m.WaitCommands(3)
		close(hold)
	}()

	status, err := queryQMPStatus(t.Context(), instance, 2*time.Second)
	require.NoError(t, err, "query-status must not read the reply of an earlier command")
	require.Equal(t, "io-error", status.Status)

	devs, err := NewQMPDeviceController(client, instance.ID).QueryPCI()
	require.NoError(t, err, "query-pci must not read the reply of an earlier command")
	require.Empty(t, devs)

	// The heartbeat failed while the stream was out of step on prod; once the
	// backend recovers, one good poll must clear what the guest reports.
	mgr.UpdateState(instance.ID, func(v *VM) {
		v.Health.QMPConsecutiveFailures = QMPMaxConsecutiveFailures
		v.Health.ImpairedSince = time.Now()
	})
	recovered.Store(true)
	require.True(t, mgr.qmpHeartbeatPoll(instance))
	require.Zero(t, instance.Health.QMPConsecutiveFailures)
	require.True(t, instance.Health.ImpairedSince.IsZero(), "a running guest must stop reporting impaired")
}

// A daemon from before this change sent cont with no id. If that cont ends
// while the new daemon runs its first handshake, the untagged reply must not
// be taken as the handshake's.
func TestSendQMPCommand_UntaggedReplyFromAnEarlierClientIsSkipped(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{})
	m := startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		switch c.Execute {
		case "cont":
			close(started)
			return fakeQMPReply{Return: map[string]any{}, Hold: hold}
		case "query-status":
			return fakeQMPReply{Return: map[string]any{"status": "io-error", "running": false}}
		}
		return fakeQMPReply{Return: map[string]any{}}
	})

	old, err := net.Dial("unix", m.Path)
	require.NoError(t, err)
	r := bufio.NewReader(old)
	_, err = r.ReadBytes('\n') // greeting
	require.NoError(t, err)
	_, err = old.Write([]byte(`{"execute":"qmp_capabilities"}` + "\n"))
	require.NoError(t, err)
	_, err = r.ReadBytes('\n')
	require.NoError(t, err)
	_, err = old.Write([]byte(`{"execute":"cont"}` + "\n"))
	require.NoError(t, err)
	<-started // a queued command of a closed client is dropped; a running one answers
	require.NoError(t, old.Close())
	require.Eventually(t, func() bool { return m.Disconnects() == 1 }, 5*time.Second, 5*time.Millisecond)

	go func() {
		m.WaitCommands(3)
		close(hold)
	}()

	client := handshakeClient(t, m.Path)
	instance := &VM{ID: "i-untagged", QMPClient: client}
	status, err := queryQMPStatus(t.Context(), instance, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "io-error", status.Status)
}
