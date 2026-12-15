// Package datacopy moves data from AWS into Spinifex: EBS snapshot blocks into
// a Spinifex volume through its NBD export, and S3 objects into Predastore.
package datacopy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	nbdMagic      = 0x4e42444d41474943 // "NBDMAGIC"
	nbdOptMagic   = 0x49484156454F5054 // "IHAVEOPT"
	nbdRepMagic   = 0x0003e889045565a9
	nbdReqMagic   = 0x25609513
	nbdReplyMagic = 0x67446698

	nbdFlagFixedNewstyle = 1 << 0
	nbdFlagNoZeroes      = 1 << 1

	nbdOptGo   = 7
	nbdRepAck  = 1
	nbdRepInfo = 3
	nbdRepErr  = 1 << 31

	nbdInfoExport = 0

	nbdCmdRead  = 0
	nbdCmdWrite = 1
	nbdCmdDisc  = 2
	nbdCmdFlush = 3

	nbdFlagReadOnly  = 1 << 1
	nbdFlagSendFlush = 1 << 2
)

// nbdCommandLimit bounds one command, so a stalled server cannot hold a stop.
const nbdCommandLimit = 2 * time.Minute

// NBD is a client for one NBD export. Requests are sent one at a time.
type NBD struct {
	mu     sync.Mutex
	conn   net.Conn
	size   uint64
	flags  uint16
	cookie uint64
	gate   func() error
	limit  time.Duration
	broken bool
	// onWait is a test hook. It runs when a command has to wait for the command lock.
	onWait func()
}

// SetGate sets a check that runs under the command lock, right before each
// command goes to the socket. A command whose gate fails is not sent.
func (c *NBD) SetGate(gate func() error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gate = gate
}

// DialNBD connects to an export named by an nbd:// or nbd+unix:// URI and
// negotiates it with NBD_OPT_GO.
func DialNBD(ctx context.Context, uri string) (*NBD, error) {
	network, addr, export, err := parseNBDURI(uri)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("nbd dial: %w", err)
	}
	dl := time.Now().Add(nbdCommandLimit)
	if cdl, ok := ctx.Deadline(); ok && cdl.Before(dl) {
		dl = cdl
	}
	_ = conn.SetDeadline(dl)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	c := &NBD{conn: conn, limit: nbdCommandLimit}
	err = c.handshake(export)
	if !stop() {
		// The context ended during the negotiation and closed the socket.
		_ = conn.Close()
		return nil, fmt.Errorf("nbd negotiation: %w", context.Cause(ctx))
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

func parseNBDURI(uri string) (network, addr, export string, err error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", "", fmt.Errorf("nbd uri: %w", err)
	}
	export = strings.TrimPrefix(u.Path, "/")
	switch u.Scheme {
	case "nbd+unix":
		sock := u.Query().Get("socket")
		if sock == "" {
			return "", "", "", fmt.Errorf("nbd uri %q has no socket", uri)
		}
		return "unix", sock, export, nil
	case "nbd":
		host := u.Host
		if u.Port() == "" {
			host = net.JoinHostPort(u.Hostname(), "10809")
		}
		return "tcp", host, export, nil
	default:
		return "", "", "", fmt.Errorf("nbd uri %q: scheme %q is not served", uri, u.Scheme)
	}
}

func (c *NBD) handshake(export string) error {
	var hello struct {
		Magic    uint64
		OptMagic uint64
		Flags    uint16
	}
	if err := binary.Read(c.conn, binary.BigEndian, &hello); err != nil {
		return fmt.Errorf("nbd handshake: %w", err)
	}
	if hello.Magic != nbdMagic || hello.OptMagic != nbdOptMagic {
		return errors.New("nbd handshake: server is not fixed newstyle")
	}
	if hello.Flags&nbdFlagFixedNewstyle == 0 {
		return errors.New("nbd handshake: server lacks fixed newstyle")
	}
	clientFlags := uint32(nbdFlagFixedNewstyle)
	if hello.Flags&nbdFlagNoZeroes != 0 {
		clientFlags |= nbdFlagNoZeroes
	}
	buf := binary.BigEndian.AppendUint32(nil, clientFlags)
	data := binary.BigEndian.AppendUint32(nil, uint32(len(export))) //nolint:gosec // export names are short
	data = append(data, export...)
	data = binary.BigEndian.AppendUint16(data, 0)
	buf = binary.BigEndian.AppendUint64(buf, nbdOptMagic)
	buf = binary.BigEndian.AppendUint32(buf, nbdOptGo)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(data))) //nolint:gosec // bounded above
	buf = append(buf, data...)
	if _, err := c.conn.Write(buf); err != nil {
		return fmt.Errorf("nbd option: %w", err)
	}
	var readOnly bool
	for {
		var rep struct {
			Magic  uint64
			Option uint32
			Type   uint32
			Length uint32
		}
		if err := binary.Read(c.conn, binary.BigEndian, &rep); err != nil {
			return fmt.Errorf("nbd option reply: %w", err)
		}
		if rep.Magic != nbdRepMagic {
			return errors.New("nbd option reply: bad magic")
		}
		if rep.Length > 1<<20 {
			return errors.New("nbd option reply: too long")
		}
		payload := make([]byte, rep.Length)
		if _, err := io.ReadFull(c.conn, payload); err != nil {
			return fmt.Errorf("nbd option reply: %w", err)
		}
		switch {
		case rep.Type&nbdRepErr != 0:
			return fmt.Errorf("nbd export %q refused: error %d %s", export, rep.Type&^nbdRepErr, string(payload))
		case rep.Type == nbdRepInfo && len(payload) >= 12 && binary.BigEndian.Uint16(payload) == nbdInfoExport:
			c.size = binary.BigEndian.Uint64(payload[2:])
			c.flags = binary.BigEndian.Uint16(payload[10:])
			readOnly = c.flags&nbdFlagReadOnly != 0
		case rep.Type == nbdRepAck:
			if readOnly {
				return fmt.Errorf("nbd export %q is read only", export)
			}
			if c.size == 0 {
				return fmt.Errorf("nbd export %q reported no size", export)
			}
			return nil
		}
	}
}

// Size is the export size in bytes.
func (c *NBD) Size() uint64 { return c.size }

// errNBDBroken says that an earlier command left the connection out of step.
var errNBDBroken = errors.New("nbd connection is broken by an earlier error")

// nbdStatusError is an error code from the server. The connection stays in step after it.
type nbdStatusError struct{ msg string }

func (e *nbdStatusError) Error() string { return e.msg }

func (c *NBD) request(cmd uint16, off uint64, length uint32, data []byte, out []byte) error {
	if !c.mu.TryLock() {
		if c.onWait != nil {
			c.onWait()
		}
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	if c.broken {
		return errNBDBroken
	}
	if c.gate != nil && cmd != nbdCmdDisc {
		if err := c.gate(); err != nil {
			return err
		}
	}
	if c.limit > 0 {
		_ = c.conn.SetDeadline(time.Now().Add(c.limit))
		defer func() { _ = c.conn.SetDeadline(time.Time{}) }()
	}
	err := c.exchange(cmd, off, length, data, out)
	var st *nbdStatusError
	if err != nil && !errors.As(err, &st) {
		// The stream may hold a part of a command. Nothing else may use it.
		c.broken = true
		_ = c.conn.Close()
	}
	return err
}

func (c *NBD) exchange(cmd uint16, off uint64, length uint32, data []byte, out []byte) error {
	c.cookie++
	hdr := make([]byte, 0, 28+len(data))
	hdr = binary.BigEndian.AppendUint32(hdr, nbdReqMagic)
	hdr = binary.BigEndian.AppendUint16(hdr, 0)
	hdr = binary.BigEndian.AppendUint16(hdr, cmd)
	hdr = binary.BigEndian.AppendUint64(hdr, c.cookie)
	hdr = binary.BigEndian.AppendUint64(hdr, off)
	hdr = binary.BigEndian.AppendUint32(hdr, length)
	hdr = append(hdr, data...)
	if _, err := c.conn.Write(hdr); err != nil {
		return fmt.Errorf("nbd send: %w", err)
	}
	if cmd == nbdCmdDisc {
		return nil
	}
	var rep [16]byte
	if _, err := io.ReadFull(c.conn, rep[:]); err != nil {
		return fmt.Errorf("nbd reply: %w", err)
	}
	if binary.BigEndian.Uint32(rep[:4]) != nbdReplyMagic {
		return errors.New("nbd reply: bad magic (structured replies are not negotiated)")
	}
	if binary.BigEndian.Uint64(rep[8:]) != c.cookie {
		return errors.New("nbd reply: cookie mismatch")
	}
	if e := binary.BigEndian.Uint32(rep[4:8]); e != 0 {
		return &nbdStatusError{fmt.Sprintf("nbd command %d at %d: error %d", cmd, off, e)}
	}
	if out != nil {
		if _, err := io.ReadFull(c.conn, out); err != nil {
			return fmt.Errorf("nbd read data: %w", err)
		}
	}
	return nil
}

func (c *NBD) check(off int64, n int) error {
	if off < 0 || uint64(off)+uint64(n) > c.size { //nolint:gosec // off checked non-negative
		return fmt.Errorf("nbd: range %d+%d is outside the %d-byte export", off, n, c.size)
	}
	return nil
}

// WriteAt writes p at off.
func (c *NBD) WriteAt(p []byte, off int64) (int, error) {
	if err := c.check(off, len(p)); err != nil {
		return 0, err
	}
	if err := c.request(nbdCmdWrite, uint64(off), uint32(len(p)), p, nil); err != nil { //nolint:gosec // checked
		return 0, err
	}
	return len(p), nil
}

// ReadAt reads len(p) bytes at off.
func (c *NBD) ReadAt(p []byte, off int64) (int, error) {
	if err := c.check(off, len(p)); err != nil {
		return 0, err
	}
	if err := c.request(nbdCmdRead, uint64(off), uint32(len(p)), nil, p); err != nil { //nolint:gosec // checked
		return 0, err
	}
	return len(p), nil
}

// Flush asks the server to make every write durable, when it offers flush.
func (c *NBD) Flush() error {
	if c.flags&nbdFlagSendFlush == 0 {
		return nil
	}
	return c.request(nbdCmdFlush, 0, 0, nil, nil)
}

// Close disconnects.
func (c *NBD) Close() error {
	_ = c.request(nbdCmdDisc, 0, 0, nil, nil)
	return c.conn.Close()
}
