package qmptest

import (
	"bufio"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func dial(t *testing.T, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	r := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := r.ReadBytes('\n')
	require.NoError(t, err)
	require.Contains(t, string(line), `"QMP"`)
	return c, r
}

func send(t *testing.T, c net.Conn, cmd string) {
	t.Helper()
	_, err := c.Write([]byte(cmd + "\n"))
	require.NoError(t, err)
}

func next(t *testing.T, r *bufio.Reader) map[string]any {
	t.Helper()
	line, err := r.ReadBytes('\n')
	require.NoError(t, err)
	var msg map[string]any
	require.NoError(t, json.Unmarshal(line, &msg))
	return msg
}

// The sequence QEMU 10.0 produced for a blockdev-add held in nbd open while
// its client closed: the next client gets the old reply, with its id, ahead
// of its own qmp_capabilities reply.
func TestMonitor_LateReplyReachesNextClient(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{})
	m := Start(t, func(c Command) Reply {
		if c.Execute == "blockdev-add" {
			close(started)
			return Reply{Return: map[string]any{}, Hold: hold}
		}
		return Reply{Return: map[string]any{"status": "running", "running": true}}
	})

	a, ar := dial(t, m.Path)
	send(t, a, `{"execute":"qmp_capabilities"}`)
	require.Equal(t, map[string]any{"return": map[string]any{}}, next(t, ar))
	send(t, a, `{"execute":"blockdev-add","id":"add-1"}`)
	<-started
	_ = a.Close()

	b, br := dial(t, m.Path)
	send(t, b, `{"execute":"qmp_capabilities","id":"caps-2"}`)
	close(hold)

	first := next(t, br)
	require.Equal(t, "add-1", first["id"], "the held reply must reach the new client first")
	second := next(t, br)
	require.Equal(t, "caps-2", second["id"])

	send(t, b, `{"execute":"query-status","id":"qs-3"}`)
	third := next(t, br)
	require.Equal(t, "qs-3", third["id"])
	require.Equal(t, map[string]any{"status": "running", "running": true}, third["return"])
}

// Commands still queued behind a held one are dropped when their client
// closes; only the running command answers.
func TestMonitor_DropsQueuedCommandsOfClosedClient(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{})
	m := Start(t, func(c Command) Reply {
		if c.Execute == "cont" {
			close(started)
			return Reply{Return: map[string]any{}, Hold: hold}
		}
		return Reply{Return: []any{}}
	})

	a, ar := dial(t, m.Path)
	send(t, a, `{"execute":"qmp_capabilities"}`)
	next(t, ar)
	send(t, a, `{"execute":"cont","id":"c-1"}`)
	send(t, a, `{"execute":"query-pci","id":"p-2"}`)
	require.Eventually(t, func() bool { return len(m.Commands()) == 3 }, 5*time.Second, 5*time.Millisecond)
	<-started
	_ = a.Close()

	require.Eventually(t, func() bool { return m.Disconnects() == 1 }, 5*time.Second, 5*time.Millisecond)

	b, br := dial(t, m.Path)
	close(hold)
	send(t, b, `{"execute":"qmp_capabilities","id":"caps"}`)

	require.Equal(t, "c-1", next(t, br)["id"])
	require.Equal(t, "caps", next(t, br)["id"], "the queued query-pci of the closed client must not answer")
}
