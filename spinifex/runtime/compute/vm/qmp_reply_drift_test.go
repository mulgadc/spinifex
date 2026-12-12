package vm

import (
	"bufio"
	"encoding/json"
	"maps"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/stretchr/testify/require"
)

// pausedGuestMonitor answers like a guest paused on a backend I/O error whose
// cont is stuck behind the failing disk until hold is closed. contFails makes
// that cont end in an error. Once recovered is set, query-status reports the
// guest running. The returned channel closes when the monitor starts the cont.
func pausedGuestMonitor(t *testing.T, hold <-chan struct{}, recovered *atomic.Bool, contFails bool) (*fakeQMPMonitor, <-chan struct{}) {
	t.Helper()
	contStarted := make(chan struct{})
	var once sync.Once
	m := startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		switch c.Execute {
		case "cont":
			once.Do(func() { close(contStarted) })
			if contFails {
				return fakeQMPReply{Error: &fakeQMPError{Class: "GenericError", Desc: "stale cont"}, Hold: hold}
			}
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
	return m, contStarted
}

// waitClosed fails the test if ch does not close within 5 s.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen within 5 s", what)
	}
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
	m, contStarted := pausedGuestMonitor(t, hold, &recovered, false)
	client := handshakeClient(t, m.Path)

	mgr := NewManager()
	instance := &VM{ID: "i-drift", Status: StateRunning, QMPClient: client}
	mgr.Insert(instance)

	_, err := sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{Execute: "cont"}, instance.ID, 100*time.Millisecond)
	require.Error(t, err, "cont must time out while the disk holds it")
	require.True(t, client.Dead)
	// Only a running command answers after its client closes; a queued one is dropped.
	waitClosed(t, contStarted, "the cont start")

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

// A late error to the timed-out command reaches the reconnect handshake first.
// The handshake must skip it, not fail on it.
func TestReconnectQMP_LateErrorToAnEarlierCommandIsSkipped(t *testing.T) {
	hold := make(chan struct{})
	m, contStarted := pausedGuestMonitor(t, hold, nil, true)
	client := handshakeClient(t, m.Path)
	instance := &VM{ID: "i-late-error", QMPClient: client}

	_, err := sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{Execute: "cont"}, instance.ID, 100*time.Millisecond)
	require.Error(t, err)
	require.True(t, client.Dead)
	waitClosed(t, contStarted, "the cont start")

	go func() {
		m.WaitCommands(3)
		close(hold)
	}()

	status, err := queryQMPStatus(t.Context(), instance, 2*time.Second)
	require.NoError(t, err, "the reconnect must not fail on the late cont error")
	require.Equal(t, "io-error", status.Status)
	require.False(t, client.Dead)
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

// A new daemon process numbers its commands from 1 again. A late error to the
// previous process's command must not match the new handshake, even when the
// number is the same.
func TestSendQMPCommand_LateReplyFromThePreviousDaemonProcessIsSkipped(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{})
	m := startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		switch c.Execute {
		case "blockdev-add":
			close(started)
			return fakeQMPReply{Error: &fakeQMPError{Class: "GenericError", Desc: "stale attach"}, Hold: hold}
		case "query-status":
			return fakeQMPReply{Return: map[string]any{"status": "running", "running": true}}
		}
		return fakeQMPReply{Return: map[string]any{}}
	})

	prevPrefix, prevSeq := qmpCommandPrefix, qmpCommandSeq.Load()
	t.Cleanup(func() {
		qmpCommandPrefix = prevPrefix
		qmpCommandSeq.Store(prevSeq)
	})

	// The previous process: its blockdev-add is still running when it exits.
	qmpCommandPrefix = newQMPCommandPrefix()
	qmpCommandSeq.Store(0)
	old, err := net.Dial("unix", m.Path)
	require.NoError(t, err)
	r := bufio.NewReader(old)
	_, err = r.ReadBytes('\n') // greeting
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(old).Encode(qmp.QMPCommand{Execute: "qmp_capabilities", ID: nextQMPCommandID()}))
	_, err = r.ReadBytes('\n')
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(old).Encode(qmp.QMPCommand{Execute: "blockdev-add", ID: nextQMPCommandID()}))
	<-started
	require.NoError(t, old.Close())
	require.Eventually(t, func() bool { return m.Disconnects() == 1 }, 5*time.Second, 5*time.Millisecond)

	// The new process starts counting again; its handshake reuses number 2.
	qmpCommandPrefix = newQMPCommandPrefix()
	qmpCommandSeq.Store(1)
	go func() {
		m.WaitCommands(3)
		close(hold)
	}()

	client := handshakeClient(t, m.Path)
	status, err := queryQMPStatus(t.Context(), &VM{ID: "i-restart", QMPClient: client}, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "running", status.Status)
}

// A reply to another command that is already in the stream, with no
// reconnect between, is skipped.
func TestSendQMPCommand_ReplyWithAnotherIDIsSkipped(t *testing.T) {
	m, _ := pausedGuestMonitor(t, nil, nil, false)
	client := handshakeClient(t, m.Path)
	require.NoError(t, client.Encoder.Encode(qmp.QMPCommand{Execute: "query-pci", ID: "someone-else"}))

	status, err := queryQMPStatus(t.Context(), &VM{ID: "i-other", QMPClient: client}, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "io-error", status.Status)
}

// An event between a command and its reply is skipped, and an error reply
// that carries the command's id is returned as that command's error.
func TestSendQMPCommand_EventsAndMatchingErrors(t *testing.T) {
	hold := make(chan struct{})
	m := startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		switch c.Execute {
		case "query-status":
			return fakeQMPReply{Return: map[string]any{"status": "running", "running": true}, Hold: hold}
		case "device_add":
			return fakeQMPReply{Error: &fakeQMPError{Class: "GenericError", Desc: "Duplicate ID"}}
		}
		return fakeQMPReply{Return: map[string]any{}}
	})
	client := handshakeClient(t, m.Path)

	go func() {
		m.WaitCommands(2)
		m.Emit("RESUME")
		close(hold)
	}()
	status, err := queryQMPStatus(t.Context(), &VM{ID: "i-events", QMPClient: client}, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "running", status.Status)

	_, err = sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{Execute: "device_add"}, "i-events", 2*time.Second)
	require.ErrorContains(t, err, "Duplicate ID")
	require.False(t, client.Dead, "an error reply is a complete reply")
}

// withQMPReplyID returns a copy of a reply carrying the command's id, as QEMU
// echoes it. Events and greetings pass through unchanged.
func withQMPReplyID(reply map[string]any, id string) map[string]any {
	_, isReturn := reply["return"]
	_, isError := reply["error"]
	if id == "" || (!isReturn && !isError) {
		return reply
	}
	out := maps.Clone(reply)
	out["id"] = id
	return out
}

// qmpEmptyReply is the {"return":{}} line a fake monitor writes for a command
// that carried id.
func qmpEmptyReply(id any) []byte {
	reply := map[string]any{"return": map[string]any{}}
	if id != nil {
		reply["id"] = id
	}
	b, _ := json.Marshal(reply)
	return append(b, '\n')
}
