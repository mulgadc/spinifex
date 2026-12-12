package vm

import (
	"bufio"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func dialFakeQMP(t *testing.T, path string) (net.Conn, *bufio.Reader) {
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

func sendFakeQMP(t *testing.T, c net.Conn, cmd string) {
	t.Helper()
	_, err := c.Write([]byte(cmd + "\n"))
	require.NoError(t, err)
}

func nextFakeQMP(t *testing.T, r *bufio.Reader) map[string]any {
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
func TestFakeQMPMonitor_LateReplyReachesNextClient(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{})
	m := startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		if c.Execute == "blockdev-add" {
			close(started)
			return fakeQMPReply{Return: map[string]any{}, Hold: hold}
		}
		return fakeQMPReply{Return: map[string]any{"status": "running", "running": true}}
	})

	a, ar := dialFakeQMP(t, m.Path)
	sendFakeQMP(t, a, `{"execute":"qmp_capabilities"}`)
	require.Equal(t, map[string]any{"return": map[string]any{}}, nextFakeQMP(t, ar))
	sendFakeQMP(t, a, `{"execute":"blockdev-add","id":"add-1"}`)
	<-started
	_ = a.Close()

	b, br := dialFakeQMP(t, m.Path)
	sendFakeQMP(t, b, `{"execute":"qmp_capabilities","id":"caps-2"}`)
	close(hold)

	first := nextFakeQMP(t, br)
	require.Equal(t, "add-1", first["id"], "the held reply must reach the new client first")
	second := nextFakeQMP(t, br)
	require.Equal(t, "caps-2", second["id"])

	sendFakeQMP(t, b, `{"execute":"query-status","id":"qs-3"}`)
	third := nextFakeQMP(t, br)
	require.Equal(t, "qs-3", third["id"])
	require.Equal(t, map[string]any{"status": "running", "running": true}, third["return"])
}

// Commands still fakeQMPQueued behind a held one are dropped when their client
// closes; only the running command answers.
func TestFakeQMPMonitor_DropsQueuedCommandsOfClosedClient(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{})
	m := startFakeQMPMonitor(t, func(c fakeQMPCommand) fakeQMPReply {
		if c.Execute == "cont" {
			close(started)
			return fakeQMPReply{Return: map[string]any{}, Hold: hold}
		}
		return fakeQMPReply{Return: []any{}}
	})

	a, ar := dialFakeQMP(t, m.Path)
	sendFakeQMP(t, a, `{"execute":"qmp_capabilities"}`)
	nextFakeQMP(t, ar)
	sendFakeQMP(t, a, `{"execute":"cont","id":"c-1"}`)
	sendFakeQMP(t, a, `{"execute":"query-pci","id":"p-2"}`)
	require.Eventually(t, func() bool { return len(m.Commands()) == 3 }, 5*time.Second, 5*time.Millisecond)
	<-started
	_ = a.Close()

	require.Eventually(t, func() bool { return m.Disconnects() == 1 }, 5*time.Second, 5*time.Millisecond)

	b, br := dialFakeQMP(t, m.Path)
	close(hold)
	sendFakeQMP(t, b, `{"execute":"qmp_capabilities","id":"caps"}`)

	require.Equal(t, "c-1", nextFakeQMP(t, br)["id"])
	require.Equal(t, "caps", nextFakeQMP(t, br)["id"], "the fakeQMPQueued query-pci of the closed client must not answer")
}
