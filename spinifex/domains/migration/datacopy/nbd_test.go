package datacopy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeNBD serves one fixed-newstyle export from memory over a unix socket.
func fakeNBD(t *testing.T, disk []byte, flags uint16, onRead ...func()) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "nbd.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		be := binary.BigEndian
		hello := be.AppendUint64(nil, nbdMagic)
		hello = be.AppendUint64(hello, nbdOptMagic)
		hello = be.AppendUint16(hello, nbdFlagFixedNewstyle|nbdFlagNoZeroes)
		_, _ = conn.Write(hello)
		var hdr [4 + 8 + 4 + 4]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		opt := make([]byte, be.Uint32(hdr[16:]))
		_, _ = io.ReadFull(conn, opt)
		info := be.AppendUint16(nil, nbdInfoExport)
		info = be.AppendUint64(info, uint64(len(disk)))
		info = be.AppendUint16(info, flags)
		rep := func(typ uint32, payload []byte) {
			b := be.AppendUint64(nil, nbdRepMagic)
			b = be.AppendUint32(b, nbdOptGo)
			b = be.AppendUint32(b, typ)
			b = be.AppendUint32(b, uint32(len(payload)))
			_, _ = conn.Write(append(b, payload...))
		}
		rep(nbdRepInfo, info)
		rep(nbdRepAck, nil)
		for {
			var req [28]byte
			if _, err := io.ReadFull(conn, req[:]); err != nil {
				return
			}
			typ, cookie, off, n := be.Uint16(req[6:]), be.Uint64(req[8:]), be.Uint64(req[16:]), be.Uint32(req[24:])
			reply := be.AppendUint32(nil, nbdReplyMagic)
			reply = be.AppendUint32(reply, 0)
			reply = be.AppendUint64(reply, cookie)
			switch typ {
			case nbdCmdWrite:
				_, _ = io.ReadFull(conn, disk[off:off+uint64(n)])
				_, _ = conn.Write(reply)
			case nbdCmdRead:
				for _, f := range onRead {
					f()
				}
				_, _ = conn.Write(append(reply, disk[off:off+uint64(n)]...))
			case nbdCmdFlush:
				_, _ = conn.Write(reply)
			case nbdCmdDisc:
				return
			}
		}
	}()
	return "nbd+unix:///?socket=" + sock
}

func TestNBDWriteReadFlush(t *testing.T) {
	disk := make([]byte, 1<<20)
	c, err := DialNBD(context.Background(), fakeNBD(t, disk, nbdFlagSendFlush))
	require.NoError(t, err)
	assert.Equal(t, uint64(1<<20), c.Size())
	_, err = c.WriteAt([]byte("hello"), 4096)
	require.NoError(t, err)
	got := make([]byte, 5)
	_, err = c.ReadAt(got, 4096)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
	require.NoError(t, c.Flush())
	_, err = c.WriteAt([]byte("x"), 1<<20)
	assert.ErrorContains(t, err, "outside")
	require.NoError(t, c.Close())
}

func TestNBDRefusesReadOnly(t *testing.T) {
	_, err := DialNBD(context.Background(), fakeNBD(t, make([]byte, 4096), nbdFlagReadOnly))
	assert.ErrorContains(t, err, "read only")
}

func TestParseNBDURI(t *testing.T) {
	n, a, e, err := parseNBDURI("nbd+unix:///vol?socket=/run/x.sock")
	require.NoError(t, err)
	assert.Equal(t, []string{"unix", "/run/x.sock", "vol"}, []string{n, a, e})
	n, a, _, err = parseNBDURI("nbd://10.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, []string{"tcp", "10.0.0.1:10809"}, []string{n, a})
	_, _, _, err = parseNBDURI("http://x")
	assert.Error(t, err)
}

func TestNBDGateRefusesAWriteQueuedBehindARead(t *testing.T) {
	disk := make([]byte, 1<<20)
	inRead, releaseRead := make(chan struct{}), make(chan struct{})
	c, err := DialNBD(context.Background(), fakeNBD(t, disk, 0, func() { close(inRead); <-releaseRead }))
	require.NoError(t, err)
	var stopped atomic.Bool
	c.SetGate(func() error {
		if stopped.Load() {
			return errors.New("stopped")
		}
		return nil
	})

	waiting := make(chan struct{})
	c.onWait = func() { close(waiting) }
	readDone := make(chan error, 1)
	go func() { _, err := c.ReadAt(make([]byte, 4), 0); readDone <- err }()
	<-inRead
	writeDone := make(chan error, 1)
	go func() { _, err := c.WriteAt([]byte("late"), 8); writeDone <- err }()
	<-waiting
	stopped.Store(true)
	close(releaseRead)

	require.NoError(t, <-readDone)
	require.ErrorContains(t, <-writeDone, "stopped")
	assert.Equal(t, make([]byte, 4), disk[8:12], "the queued write never reached the export")
}

func TestNBDStalledCommandEndsAtItsLimit(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	c, err := DialNBD(context.Background(), fakeNBD(t, make([]byte, 4096), 0, func() { <-release }))
	require.NoError(t, err)
	c.limit = 50 * time.Millisecond

	_, err = c.ReadAt(make([]byte, 4), 0)

	var ne net.Error
	require.ErrorAs(t, err, &ne)
	assert.True(t, ne.Timeout())
}

func TestDialNBDEndsWhenThePeerStallsAndTheContextIsCancelled(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "stall.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := DialNBD(ctx, "nbd+unix:///?socket="+sock); done <- err }()

	peer := <-accepted
	t.Cleanup(func() { _ = peer.Close() })
	cancel()

	require.ErrorIs(t, <-done, context.Canceled)
}

func TestNBDRefusesEveryCommandAfterAnIOError(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	disk := make([]byte, 4096)
	c, err := DialNBD(context.Background(), fakeNBD(t, disk, 0, func() { <-release }))
	require.NoError(t, err)
	c.limit = 50 * time.Millisecond

	_, err = c.ReadAt(make([]byte, 4), 0)
	require.Error(t, err)

	_, err = c.WriteAt([]byte("late"), 8)
	require.ErrorIs(t, err, errNBDBroken)
	assert.ErrorIs(t, c.request(nbdCmdDisc, 0, 0, nil, nil), errNBDBroken, "no disconnect goes onto a stream that is out of step")
	assert.Equal(t, make([]byte, 4), disk[8:12])
}
