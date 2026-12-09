// Package natsgate runs an in-process NATS cluster whose first server a test
// can make stop answering while it keeps its connections open.
package natsgate

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/require"
)

// MutedCluster is three in-process JetStream servers in one cluster. Clients
// reach the first server only through a gate. Mute holds every byte at the
// gate and keeps each connection open, as a server that stops answering does.
type MutedCluster struct {
	Servers []*server.Server
	gate    *gate
}

// StartMutedCluster starts the cluster and waits until each server has a route
// to each other server. The first server advertises the gate as its address.
func StartMutedCluster(t *testing.T) *MutedCluster {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := &gate{ln: ln}
	g.cond = sync.NewCond(&g.mu)

	// The first server needs a route of its own to run JetStream clustered;
	// the others route to it.
	seed := []*url.URL{{Scheme: "nats", Host: "127.0.0.1:1"}}
	c := &MutedCluster{gate: g}
	for i := range 3 {
		opts := &server.Options{
			ServerName: fmt.Sprintf("muted-%d", i), Host: "127.0.0.1", Port: server.RANDOM_PORT,
			JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
			Cluster: server.ClusterOpts{Name: "muted", Host: "127.0.0.1", Port: server.RANDOM_PORT},
			Routes:  seed,
		}
		if i == 0 {
			opts.ClientAdvertise = ln.Addr().String()
		}
		ns, err := server.NewServer(opts)
		require.NoError(t, err)
		ns.Start()
		require.True(t, ns.ReadyForConnections(10*time.Second))
		t.Cleanup(ns.Shutdown)
		if i == 0 {
			seed = []*url.URL{{Scheme: "nats", Host: ns.ClusterAddr().String()}}
			g.target = ns.Addr().String()
		}
		c.Servers = append(c.Servers, ns)
	}
	go g.serve()
	t.Cleanup(g.close)
	require.Eventually(t, func() bool {
		for _, ns := range c.Servers {
			if ns.NumRoutes() < len(c.Servers)-1 {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "the servers did not route to each other")
	// Callers create buckets at once, so the JetStream meta leader comes first.
	require.Eventually(t, func() bool {
		for _, ns := range c.Servers {
			if ns.JetStreamIsLeader() {
				return true
			}
		}
		return false
	}, 30*time.Second, 20*time.Millisecond, "no JetStream meta leader was elected")
	return c
}

// GateURL is the client URL of the first server, through the gate.
func (c *MutedCluster) GateURL() string { return "nats://" + c.gate.ln.Addr().String() }

// Mute holds every byte at the gate from now on, both ways, and keeps each
// connection open. A connection made after it gets no answer either.
func (c *MutedCluster) Mute() {
	c.gate.mu.Lock()
	c.gate.muted = true
	c.gate.mu.Unlock()
}

// gate forwards each connection it accepts to target until it is muted.
type gate struct {
	ln     net.Listener
	target string

	mu     sync.Mutex
	cond   *sync.Cond
	muted  bool
	closed bool
	conns  []net.Conn
}

func (g *gate) serve() {
	for {
		client, err := g.ln.Accept()
		if err != nil {
			return
		}
		srv, err := net.Dial("tcp", g.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		if !g.track(client, srv) {
			return
		}
		go g.copy(srv, client)
		go g.copy(client, srv)
	}
}

func (g *gate) track(conns ...net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		for _, c := range conns {
			_ = c.Close()
		}
		return false
	}
	g.conns = append(g.conns, conns...)
	return true
}

// copy moves bytes from src to dst. While the gate is muted it holds what it
// has read, so neither side sees an error or a close.
func (g *gate) copy(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			g.mu.Lock()
			for g.muted && !g.closed {
				g.cond.Wait()
			}
			closed := g.closed
			g.mu.Unlock()
			if closed {
				return
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				err = werr
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = src.Close()
			}
			_ = dst.Close()
			return
		}
	}
}

func (g *gate) close() {
	g.mu.Lock()
	g.closed = true
	conns := g.conns
	g.conns = nil
	g.cond.Broadcast()
	g.mu.Unlock()
	_ = g.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}
