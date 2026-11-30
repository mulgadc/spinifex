package datacopy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeNBD serves one fixed-newstyle export from memory over a unix socket.
func fakeNBD(t *testing.T, disk []byte, flags uint16) string {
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
