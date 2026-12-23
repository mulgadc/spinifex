package worker

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const proxyTimeout = 30 * time.Second

// ServeProxy answers HTTP CONNECT on ln and forwards each tunnel over one
// connection to the daemon's net socket, which decides the target.
func ServeProxy(ln net.Listener, netSock string) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go tunnel(c, netSock)
	}
}

func tunnel(c net.Conn, netSock string) {
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(proxyTimeout))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	target := req.Host
	if strings.ContainsAny(target, "\r\n") {
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return
	}
	up, err := net.DialTimeout("unix", netSock, proxyTimeout)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer func() { _ = up.Close() }()
	_ = up.SetReadDeadline(time.Now().Add(proxyTimeout))
	ubr := bufio.NewReader(up)
	if _, err := io.WriteString(up, target+"\n"); err != nil {
		return
	}
	reply, err := ubr.ReadString('\n')
	if err != nil || reply != "OK\n" {
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	_ = up.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, br)
		if uc, ok := up.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(c, ubr)
	_ = c.Close()
	<-done
}
