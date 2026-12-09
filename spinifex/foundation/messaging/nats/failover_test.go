package natsmsg_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/tests/natsgate"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gateConn is a connection to the muted cluster's first server, made as the
// daemon makes one, with every server of the cluster known.
func gateConn(t *testing.T, c *natsgate.MutedCluster) *nats.Conn {
	t.Helper()
	nc, err := natsmsg.ConnectNATS(c.GateURL(), "", "")
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	require.Eventually(t, func() bool { return len(nc.Servers()) == len(c.Servers) }, 10*time.Second, 20*time.Millisecond,
		"the client did not learn the other servers")
	return nc
}

// answerOn answers "svc" from a client of ns, so a request is answered by any
// server of the cluster that still routes.
func answerOn(t *testing.T, url string) {
	t.Helper()
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	_, err = nc.Subscribe("svc", func(m *nats.Msg) { _ = m.Respond([]byte("ok")) })
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
}

func TestNoAnswerFailover_ARequestWithNoAnswerMovesTheConnectionToAServerThatAnswers(t *testing.T) {
	c := natsgate.StartMutedCluster(t)
	answerOn(t, c.Servers[1].ClientURL())
	nc := gateConn(t, c)
	f := natsmsg.NewNoAnswerFailover(nc, time.Minute)

	c.Mute()
	_, err := nc.Request("svc", nil, 200*time.Millisecond)
	require.ErrorIs(t, err, nats.ErrTimeout, "the muted server answered")
	require.True(t, f.NoAnswer(err), "a request with no answer did not move the connection")

	require.Eventually(t, func() bool {
		_, err := nc.Request("svc", nil, 200*time.Millisecond)
		return err == nil
	}, 10*time.Second, 50*time.Millisecond, "no request was answered after the move")
	assert.NotEqual(t, c.GateURL(), nc.ConnectedUrl())
}

func TestNoAnswerFailover_OnlyARequestWithNoAnswerMovesTheConnection(t *testing.T) {
	c := natsgate.StartMutedCluster(t)
	nc := gateConn(t, c)

	for _, err := range []error{nil, errors.New("wrong last sequence"), context.Canceled, nats.ErrConnectionClosed} {
		assert.False(t, natsmsg.NewNoAnswerFailover(nc, time.Minute).NoAnswer(err), "%v moved the connection", err)
	}
	assert.Equal(t, c.GateURL(), nc.ConnectedUrl())

	// A server with no route to the stream's interest answers at once with no
	// responders, and a JetStream publish reports that as no stream response.
	for _, err := range []error{context.DeadlineExceeded, nats.ErrTimeout, nats.ErrNoResponders, jetstream.ErrNoStreamResponse, os.ErrDeadlineExceeded} {
		require.Eventually(t, nc.IsConnected, 10*time.Second, 20*time.Millisecond)
		assert.True(t, natsmsg.NewNoAnswerFailover(nc, time.Minute).NoAnswer(err), "%v did not move the connection", err)
	}
}

// TestNoAnswerFailover_AFullSendBufferDoesNotHoldTheConnection: the muted
// server reads nothing, so the client's writes fill the socket. A bounded
// write ends the connection, and it reaches another server that answers.
func TestNoAnswerFailover_AFullSendBufferDoesNotHoldTheConnection(t *testing.T) {
	c := natsgate.StartMutedCluster(t)
	answerOn(t, c.Servers[1].ClientURL())
	nc, err := natsmsg.ConnectNATS(c.GateURL(), "", "", natsmsg.WithWriteTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	require.Eventually(t, func() bool { return len(nc.Servers()) == len(c.Servers) }, 10*time.Second, 20*time.Millisecond)

	c.Mute()
	payload := make([]byte, 512<<10)
	start := time.Now()
	for nc.ConnectedUrl() == c.GateURL() && time.Since(start) < 30*time.Second {
		_ = nc.Publish("bulk", payload)
	}
	require.Eventually(t, func() bool {
		_, err := nc.Request("svc", nil, 200*time.Millisecond)
		return err == nil
	}, 10*time.Second, 50*time.Millisecond, "the connection stayed on the server that reads nothing")
	assert.Less(t, time.Since(start), 15*time.Second, "the full send buffer held the connection past the write bound")
}

func TestNoAnswerFailover_MovesAtMostOnceInItsBound(t *testing.T) {
	c := natsgate.StartMutedCluster(t)
	nc := gateConn(t, c)
	f := natsmsg.NewNoAnswerFailover(nc, time.Minute)

	require.True(t, f.NoAnswer(nats.ErrTimeout))
	require.Eventually(t, nc.IsConnected, 10*time.Second, 20*time.Millisecond, "the connection did not come back")
	moved := nc.ConnectedUrl()
	assert.False(t, f.NoAnswer(nats.ErrTimeout), "a second timeout inside the bound moved the connection again")
	assert.Equal(t, moved, nc.ConnectedUrl())
}

func TestNoAnswerFailover_StaysOnTheOnlyServerItKnows(t *testing.T) {
	ns, _ := testutil.StartTestNATS(t)
	nc, err := natsmsg.ConnectNATS(ns.ClientURL(), "", "")
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	assert.False(t, natsmsg.NewNoAnswerFailover(nc, time.Minute).NoAnswer(context.DeadlineExceeded),
		"a connection with no other server was dropped")
	assert.True(t, nc.IsConnected())
}

func TestNoAnswerFailover_NoneIsSetMovesNothing(t *testing.T) {
	var f *natsmsg.NoAnswerFailover
	assert.False(t, f.NoAnswer(context.DeadlineExceeded))
}

// TestNoAnswerFailover_ANoRespondersAnswerMovesTheConnectionToAListedPeer: the
// node's own server has no routes, so it advertises no other server and
// answers at once with no responders. The peer listed at connect is kept, and
// the move reaches it.
func TestNoAnswerFailover_ANoRespondersAnswerMovesTheConnectionToAListedPeer(t *testing.T) {
	cut, _ := testutil.StartTestNATS(t)
	c := natsgate.StartMutedCluster(t)
	answerOn(t, c.Servers[1].ClientURL())
	nc, err := natsmsg.ConnectNATS(cut.ClientURL(), "", "", natsmsg.WithPeers(c.Servers[1].ClientURL()))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	require.Equal(t, cut.ClientURL(), nc.ConnectedUrl(), "the node's own server is not tried first")
	require.NoError(t, nc.Flush())
	require.Len(t, nc.Servers(), 2, "the listed peer was dropped by a server that advertises none")
	f := natsmsg.NewNoAnswerFailover(nc, time.Minute)

	_, err = nc.Request("svc", nil, time.Second)
	require.ErrorIs(t, err, nats.ErrNoResponders, "the server with no route answered")
	require.True(t, f.NoAnswer(err), "a no-responders answer did not move the connection")
	require.Eventually(t, func() bool {
		_, err := nc.Request("svc", nil, 200*time.Millisecond)
		return err == nil
	}, 10*time.Second, 50*time.Millisecond, "no request was answered after the move")
	assert.Equal(t, c.Servers[1].ClientURL(), nc.ConnectedUrl())
}
