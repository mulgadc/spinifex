//go:build linux

package elbv2

import (
	"bufio"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHAProxySilentTargetCheckTimeout runs haproxy on the
// rendered ALB config with two answering targets, then makes the kernel drop
// SYNs to one, as for a target on an isolated host, while a client probes.
func TestHAProxySilentTargetCheckTimeout(t *testing.T) {
	if _, err := exec.LookPath("haproxy"); err != nil {
		t.Skip("haproxy is not installed")
	}
	tmp := t.TempDir()
	if len(filepath.Join(tmp, "spinifex-haproxy", "lb-hc.sock")) >= 108 {
		t.Skip("TMPDIR is too long for the haproxy stats socket path")
	}
	t.Setenv("TMPDIR", tmp)
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "spinifex-haproxy"), 0o700))

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(healthy.Close)
	silent := newDroppingTarget(t)

	const interval, timeout, fall = 8, 2, 2
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/hc-tg/tg-hc"
	tg := &TargetGroupRecord{
		TargetGroupArn: tgArn,
		Name:           "hc-tg",
		Protocol:       ProtocolHTTP,
		HealthCheck: HealthCheckConfig{
			Path: "/health", Matcher: "200",
			IntervalSeconds: interval, TimeoutSeconds: timeout,
			HealthyThreshold: 2, UnhealthyThreshold: fall,
		},
		Targets: []Target{
			{Id: "i-healthy", Port: int64(healthy.Listener.Addr().(*net.TCPAddr).Port), PrivateIP: "127.0.0.1", HealthState: TargetHealthHealthy},
			{Id: "i-silent", Port: int64(silent.port()), PrivateIP: "127.0.0.1", HealthState: TargetHealthHealthy},
		},
	}
	silentName := targetServerName(tg, tg.Targets[1])

	frontPort := freeTCPPort(t)
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-hc"}
	listeners := []*ListenerRecord{{
		ListenerArn: "arn:lst-hc", Protocol: ProtocolHTTP, Port: int64(frontPort),
		DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}},
	}}
	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, map[string]*TargetGroupRecord{tgArn: tg}, nil, "127.0.0.1", nil)
	require.NoError(t, err)
	cfgPath := filepath.Join(tmp, "haproxy.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(config), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "haproxy", "-db", "-f", cfgPath)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	sock := filepath.Join(tmp, "spinifex-haproxy", "lb-hc.sock")

	// A server starts with just enough health to be up; wait until it has the
	// full count, so that leaving rotation takes fall failed checks.
	require.Eventually(t, func() bool {
		row := haproxyServerStat(sock, silentName)
		return row != nil && row["status"] == "UP" && row["check_health"] == strconv.Itoa(2+fall-1)
	}, 40*time.Second, 50*time.Millisecond, "the target never became fully healthy")

	silent.drop(t)
	start := time.Now()

	// A client sends a request every 250 ms through the frontend and records
	// when each request was sent and whether it got a 200.
	var mu sync.Mutex
	var failedAt, okAt []time.Duration
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 2 * time.Second}
	stopProbe := make(chan struct{})
	probeDone := make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopProbe); <-probeDone; wg.Wait() })
	t.Cleanup(stop)
	go func() {
		defer close(probeDone)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopProbe:
				return
			case <-tick.C:
			}
			wg.Go(func() {
				sent := time.Since(start)
				resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", frontPort))
				if err == nil {
					_ = resp.Body.Close()
				}
				mu.Lock()
				defer mu.Unlock()
				if err != nil || resp.StatusCode != http.StatusOK {
					failedAt = append(failedAt, sent)
				} else {
					okAt = append(okAt, sent)
				}
			})
		}
	}()

	var row map[string]string
	require.Eventually(t, func() bool {
		row = haproxyServerStat(sock, silentName)
		return row != nil && row["status"] == "DOWN"
	}, 60*time.Second, 50*time.Millisecond, "the silent target never left rotation")
	downAt := time.Since(start)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, at := range okAt {
			if at > downAt {
				n++
			}
		}
		return n >= 8
	}, 30*time.Second, 50*time.Millisecond, "clients got no answers after the silent target left rotation")
	stop()

	ms, err := strconv.Atoi(row["check_duration"])
	require.NoError(t, err, "check_duration %q", row["check_duration"])
	require.NotEmpty(t, failedAt, "no client request reached the silent target")
	last := slices.Max(failedAt)
	t.Logf("silent target: check_status %s, check_duration %d ms, down %s after it went silent, last failed client request sent at %s",
		row["check_status"], ms, downAt.Round(time.Millisecond), last.Round(time.Millisecond))

	connect := min(haproxyConnectTimeout, interval)
	assert.Equal(t, "L4TOUT", row["check_status"], "the check must time out on connect")
	assert.Less(t, ms, connect*1000+500, "a check must end at the connect timeout, not at the interval")
	// HAProxy starts each check inter after the last one ended, so fall failed
	// checks end at most fall x (interval + connect) after the silence.
	bound := time.Duration(fall*(interval+connect))*time.Second + 2*time.Second
	assert.Less(t, last, bound, "clients reached the silent target for too long")
	assert.Less(t, last, downAt, "a client request reached the silent target after it left rotation")
}

// droppingTarget serves HTTP until drop; then it stops accepting and cuts its
// accept queue to one entry, so the kernel drops new SYNs to it.
type droppingTarget struct {
	ln      *net.TCPListener
	srv     *http.Server
	dropped chan struct{}
	closed  chan struct{}
	held    []net.Conn
	mu      sync.Mutex
}

func newDroppingTarget(t *testing.T) *droppingTarget {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	d := &droppingTarget{ln: ln, dropped: make(chan struct{}), closed: make(chan struct{})}
	d.srv = &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }),
		ReadHeaderTimeout: 5 * time.Second,
	}
	d.srv.SetKeepAlivesEnabled(false)
	go func() { _ = d.srv.Serve(d) }()
	t.Cleanup(func() {
		_ = d.srv.Close()
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, c := range d.held {
			_ = c.Close()
		}
	})
	return d
}

func (d *droppingTarget) port() int { return d.ln.Addr().(*net.TCPAddr).Port }

// Accept hands connections to the server until drop, then holds the one in
// flight unanswered and accepts nothing more.
func (d *droppingTarget) Accept() (net.Conn, error) {
	select {
	case <-d.dropped:
		<-d.closed
		return nil, net.ErrClosed
	default:
	}
	c, err := d.ln.Accept()
	if err != nil {
		return nil, err
	}
	select {
	case <-d.dropped:
		d.mu.Lock()
		d.held = append(d.held, c)
		d.mu.Unlock()
		<-d.closed
		return nil, net.ErrClosed
	default:
		return c, nil
	}
}

func (d *droppingTarget) Close() error {
	select {
	case <-d.closed:
	default:
		close(d.closed)
	}
	return d.ln.Close()
}

func (d *droppingTarget) Addr() net.Addr { return d.ln.Addr() }

// drop stops answering and fills the accept queue, then checks that a new
// connect gets no answer.
func (d *droppingTarget) drop(t *testing.T) {
	t.Helper()
	close(d.dropped)
	raw, err := d.ln.SyscallConn()
	require.NoError(t, err)
	var lerr error
	require.NoError(t, raw.Control(func(fd uintptr) { lerr = syscall.Listen(int(fd), 0) }))
	require.NoError(t, lerr)
	for range 8 {
		c, err := net.DialTimeout("tcp", d.ln.Addr().String(), 300*time.Millisecond)
		if err != nil {
			return
		}
		d.mu.Lock()
		d.held = append(d.held, c)
		d.mu.Unlock()
	}
	t.Fatal("the kernel still completes connects to the dropped target")
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// haproxyServerStat returns the "show stat" row of one server, keyed by
// column name, or nil when the socket or the row is not there yet.
func haproxyServerStat(sock, server string) map[string]string {
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return nil
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, "show stat\n"); err != nil {
		return nil
	}
	r := csv.NewReader(bufio.NewReader(c))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil || len(recs) < 2 {
		return nil
	}
	header := recs[0]
	header[0] = strings.TrimPrefix(header[0], "# ")
	for _, rec := range recs[1:] {
		if len(rec) < 2 || rec[1] != server {
			continue
		}
		row := map[string]string{}
		for i, h := range header {
			if i < len(rec) {
				row[h] = rec[i]
			}
		}
		return row
	}
	return nil
}
