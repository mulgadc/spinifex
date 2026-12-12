// Package qmptest is a fake QEMU QMP monitor for tests.
//
// It keeps the monitor behaviour that a client has to survive, measured
// against QEMU 10.0: one client at a time, commands run one after the other,
// and a reply is written to the client that is connected when the command
// ends. A reply to a command from a closed connection therefore reaches the
// next client, ahead of that client's own replies. A command that carries an
// "id" gets the same "id" back.
package qmptest

import (
	"encoding/json"
	"net"
	"path/filepath"
	"sync"
	"testing"
)

const greeting = `{"QMP":{"version":{"qemu":{"major":10,"minor":0,"micro":0}},"capabilities":["oob"]}}`

// Command is one command as the monitor read it.
type Command struct {
	Execute   string          `json:"execute"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	ID        json.RawMessage `json:"id,omitempty"`
}

// Reply is the monitor's answer to one command. Return is marshalled into
// "return" unless Error is set. A non-nil Hold keeps the dispatcher busy
// until it is closed, as a blocked QEMU main loop does.
type Reply struct {
	Return any
	Error  *Error
	Hold   <-chan struct{}
}

// Error is a QMP error reply.
type Error struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

// Handler answers one command when the monitor starts it. qmp_capabilities
// is answered by the monitor and never reaches the handler.
type Handler func(Command) Reply

type queued struct {
	conn net.Conn
	cmd  Command
}

// Monitor is a running fake monitor. Create it with Start.
type Monitor struct {
	Path string

	handler Handler
	ln      net.Listener
	queue   chan queued
	stop    chan struct{}
	wg      sync.WaitGroup

	mu       sync.Mutex
	current  net.Conn
	accepted int
	connCond *sync.Cond
	commands []Command
	closed   map[net.Conn]bool
}

// Start listens on a socket in t.TempDir and stops the monitor at cleanup.
func Start(t testing.TB, h Handler) *Monitor {
	t.Helper()
	path := filepath.Join(t.TempDir(), "qmp.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("qmptest: listen: %v", err)
	}
	m := &Monitor{
		Path:    path,
		handler: h,
		ln:      ln,
		queue:   make(chan queued, 64),
		stop:    make(chan struct{}),
		closed:  make(map[net.Conn]bool),
	}
	m.connCond = sync.NewCond(&m.mu)
	m.wg.Add(2)
	go m.acceptLoop()
	go m.dispatch()
	t.Cleanup(m.Stop)
	return m
}

// Stop closes the listener and the current client and waits for every
// goroutine. It is safe to call more than once.
func (m *Monitor) Stop() {
	select {
	case <-m.stop:
		return
	default:
	}
	close(m.stop)
	_ = m.ln.Close()
	m.mu.Lock()
	if m.current != nil {
		_ = m.current.Close()
	}
	m.connCond.Broadcast()
	m.mu.Unlock()
	m.wg.Wait()
}

// WaitConnections blocks until the monitor has accepted n clients in total.
func (m *Monitor) WaitConnections(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.accepted < n {
		select {
		case <-m.stop:
			return
		default:
		}
		m.connCond.Wait()
	}
}

// WaitCommands blocks until the monitor has read n commands in total.
func (m *Monitor) WaitCommands(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.commands) < n {
		select {
		case <-m.stop:
			return
		default:
		}
		m.connCond.Wait()
	}
}

// Commands returns every command the monitor read, in order.
func (m *Monitor) Commands() []Command {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Command(nil), m.commands...)
}

// Disconnects returns how many clients the monitor has seen close.
func (m *Monitor) Disconnects() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.closed)
}

// Emit writes an asynchronous event to the current client.
func (m *Monitor) Emit(event string) {
	m.write(map[string]any{"event": event, "timestamp": map[string]int{"seconds": 0, "microseconds": 0}})
}

func (m *Monitor) acceptLoop() {
	defer m.wg.Done()
	for {
		conn, err := m.ln.Accept()
		if err != nil {
			return
		}
		m.mu.Lock()
		// A single-client monitor: a new client replaces the old one. The
		// greeting goes out before any reply can reach the new client.
		if m.current != nil {
			_ = m.current.Close()
		}
		_, _ = conn.Write([]byte(greeting + "\r\n"))
		m.current = conn
		m.accepted++
		m.connCond.Broadcast()
		m.mu.Unlock()
		m.wg.Add(1)
		go m.readLoop(conn)
	}
}

func (m *Monitor) readLoop(conn net.Conn) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		m.closed[conn] = true
		if m.current == conn {
			m.current = nil
		}
		m.mu.Unlock()
		_ = conn.Close()
	}()
	dec := json.NewDecoder(conn)
	for {
		var cmd Command
		if err := dec.Decode(&cmd); err != nil {
			return
		}
		m.mu.Lock()
		m.commands = append(m.commands, cmd)
		m.connCond.Broadcast()
		m.mu.Unlock()
		select {
		case m.queue <- queued{conn: conn, cmd: cmd}:
		case <-m.stop:
			return
		}
	}
}

func (m *Monitor) dispatch() {
	defer m.wg.Done()
	for {
		var q queued
		select {
		case q = <-m.queue:
		case <-m.stop:
			return
		}
		// QEMU drops the queued commands of a closed client, but a command
		// that is already running still answers.
		m.mu.Lock()
		dropped := m.closed[q.conn]
		m.mu.Unlock()
		if dropped {
			continue
		}
		reply := Reply{Return: map[string]any{}}
		if q.cmd.Execute != "qmp_capabilities" && m.handler != nil {
			reply = m.handler(q.cmd)
		}
		if reply.Hold != nil {
			select {
			case <-reply.Hold:
			case <-m.stop:
				return
			}
		}
		out := map[string]any{}
		if reply.Error != nil {
			out["error"] = reply.Error
		} else {
			out["return"] = reply.Return
		}
		if len(q.cmd.ID) > 0 {
			out["id"] = q.cmd.ID
		}
		m.write(out)
	}
}

// write sends one message to whichever client is connected now.
func (m *Monitor) write(msg map[string]any) {
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	m.mu.Lock()
	conn := m.current
	m.mu.Unlock()
	if conn != nil {
		_, _ = conn.Write(append(b, '\r', '\n'))
	}
}
