package elbv2

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// engineHelperEnv makes the test binary act as a data-plane engine: it listens
// on the address in the variable, writes its PID file and serves until killed.
const engineHelperEnv = "SPX_LBAGENT_TEST_ENGINE_ADDR"

func TestMain(m *testing.M) {
	if addr := os.Getenv(engineHelperEnv); addr != "" {
		runEngineHelper(addr, os.Getenv("SPX_LBAGENT_TEST_ENGINE_PID"))
		return
	}
	os.Exit(m.Run())
}

func runEngineHelper(addr, pidPath string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Println("listen:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		fmt.Println("pid:", err)
		os.Exit(1)
	}
	fmt.Println("ready")
	for {
		c, err := ln.Accept()
		if err != nil {
			os.Exit(1)
		}
		c.Close()
	}
}

// realEngine starts helper processes as the agent's engine, the way haproxy -D
// starts and leaves a PID file. It reaps each one so a killed engine is gone.
type realEngine struct {
	t        *testing.T
	addr     string
	exited   chan struct{}
	cmd      *exec.Cmd
	failNext bool
}

func (e *realEngine) start(_, pidPath string, _ bool) error {
	if readPID(pidPath) > 0 {
		return nil // a live engine reloads in place
	}
	if e.failNext {
		e.failNext = false
		return fmt.Errorf("engine helper: cannot allocate memory")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), engineHelperEnv+"="+e.addr, "SPX_LBAGENT_TEST_ENGINE_PID="+pidPath)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "ready\n" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("engine helper did not start: %q: %w", line, err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	e.cmd, e.exited = cmd, exited
	e.t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	return nil
}

func (e *realEngine) serves() bool {
	c, err := net.DialTimeout("tcp", e.addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// TestEngineKilledIsRestartedAndServesAgain reproduces devprod-stress-2-6c: the
// guest kernel killed haproxy and the listener refused every connection after.
func TestEngineKilledIsRestartedAndServesAgain(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close()

	gw := newEngineGateway(t, "hash-1", "frontend fe\n  bind "+addr+"\n")
	agent := newTestAgent(t, gw.URL)
	agent.pidPath = filepath.Join(t.TempDir(), "haproxy.pid")
	now := time.Date(2026, 11, 28, 9, 49, 0, 0, time.UTC)
	agent.nowFn = func() time.Time { return now }
	engine := &realEngine{t: t, addr: addr}
	agent.reloadFn = engine.start

	agent.tick()
	if !engine.serves() {
		t.Fatal("the listener does not accept after the first config apply")
	}

	if err := engine.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-engine.exited
	if engine.serves() {
		t.Fatal("the listener still accepts after the engine was killed")
	}

	engine.failNext = true // the first restart fails, as under memory pressure
	now = now.Add(pollInterval)
	agent.tick()
	if engine.serves() {
		t.Fatal("the listener accepts although the restart failed")
	}

	now = now.Add(pollInterval)
	agent.tick() // restarts the engine before the heartbeat
	if !engine.serves() {
		t.Fatal("the listener refuses connections after the engine was killed: lb-agent did not restart it")
	}

	now = now.Add(pollInterval)
	agent.tick()
	want := []string{"|", "false|i-test", "true|i-test", "true|i-test"}
	if got := gw.heartbeats(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("heartbeats sent EngineRunning|InstanceID %v, want %v", got, want)
	}
}
