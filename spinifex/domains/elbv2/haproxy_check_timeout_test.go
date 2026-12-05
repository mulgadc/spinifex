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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHAProxySilentTargetLeavesRotationAtTheCheckTimeout runs haproxy on the
// rendered ALB config with two answering targets, then makes one accept and
// never answer, as a target on an isolated host does, while a client probes.
func TestHAProxySilentTargetLeavesRotationAtTheCheckTimeout(t *testing.T) {
	if _, err := exec.LookPath("haproxy"); err != nil {
		t.Skip("haproxy is not installed")
	}
	tmp, err := os.MkdirTemp("", "hc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "spinifex-haproxy"), 0o700))

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(healthy.Close)
	var silenced atomic.Bool
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if silenced.Load() {
			<-release
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(release) })

	const interval, timeout, fall = 4, 1, 3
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
			{Id: "i-silent", Port: int64(silent.Listener.Addr().(*net.TCPAddr).Port), PrivateIP: "127.0.0.1", HealthState: TargetHealthHealthy},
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
	}, 30*time.Second, 50*time.Millisecond, "the target never became fully healthy")

	silenced.Store(true)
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

	assert.Less(t, ms, timeout*1000+500, "a failed check must end at the target group's timeout, not at the interval")
	// HAProxy starts each check inter after the last one ended, so fall failed
	// checks end at most fall x (interval + timeout) after the silence.
	bound := time.Duration(fall*(interval+timeout))*time.Second + 2*time.Second
	assert.Less(t, last, bound, "clients reached the silent target for too long")
	assert.Less(t, last, downAt+time.Second, "a client request reached the silent target after it left rotation")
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
