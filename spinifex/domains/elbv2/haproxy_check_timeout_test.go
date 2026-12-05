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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHAProxySilentTargetFailsWithinCheckTimeout runs haproxy on the rendered
// ALB config with one healthy target and one that accepts and never answers.
// Each failed check of the silent target must end at the group's timeout.
func TestHAProxySilentTargetFailsWithinCheckTimeout(t *testing.T) {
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
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()

	const interval, timeout = 4, 1
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/hc-tg/tg-hc"
	tg := &TargetGroupRecord{
		TargetGroupArn: tgArn,
		Name:           "hc-tg",
		Protocol:       ProtocolHTTP,
		HealthCheck: HealthCheckConfig{
			Path: "/health", Matcher: "200",
			IntervalSeconds: interval, TimeoutSeconds: timeout,
			HealthyThreshold: 2, UnhealthyThreshold: 2,
		},
		Targets: []Target{
			{Id: "i-healthy", Port: int64(healthy.Listener.Addr().(*net.TCPAddr).Port), PrivateIP: "127.0.0.1", HealthState: TargetHealthHealthy},
			{Id: "i-silent", Port: int64(silent.Addr().(*net.TCPAddr).Port), PrivateIP: "127.0.0.1", HealthState: TargetHealthHealthy},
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

	var row map[string]string
	require.Eventually(t, func() bool {
		row = haproxyServerStat(sock, silentName)
		return row != nil && row["status"] == "DOWN"
	}, 30*time.Second, 100*time.Millisecond, "the silent target never left rotation")

	ms, err := strconv.Atoi(row["check_duration"])
	require.NoError(t, err, "check_duration %q", row["check_duration"])
	t.Logf("silent target: check_status %s, check_duration %d ms", row["check_status"], ms)
	assert.Less(t, ms, timeout*1000+500, "a failed check must end at the target group's timeout, not at the interval")

	client := &http.Client{Timeout: 2 * time.Second}
	for range 6 {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", frontPort))
		require.NoError(t, err, "a client request reached the silent target")
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	}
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
