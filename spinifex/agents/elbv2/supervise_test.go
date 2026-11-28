package elbv2

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// engineFixture fakes the engine process, the start function and the clock.
type engineFixture struct {
	agent   *Agent
	now     time.Time
	alive   bool
	starts  int
	startOK bool
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	f := &engineFixture{now: time.Date(2026, 11, 28, 9, 49, 28, 0, time.UTC), alive: true, startOK: true}
	a := newTestAgent(t, "http://unused")
	a.engine = EngineHAProxy
	a.localConfigHash = "h1"
	a.nowFn = func() time.Time { return f.now }
	a.engineAliveFn = func(string) bool { return f.alive }
	a.reloadFn = func(_, _ string) error {
		f.starts++
		if !f.startOK {
			return errors.New("haproxy: cannot bind socket")
		}
		f.alive = true
		return nil
	}
	f.agent = a
	return f
}

func (f *engineFixture) advance(d time.Duration) { f.now = f.now.Add(d) }

// supervise runs the supervision step as a new tick does.
func (f *engineFixture) supervise() {
	f.agent.attemptedThisTick = false
	f.agent.superviseEngine()
}

func TestSuperviseEngine_RestartsHAProxyAfterItExits(t *testing.T) {
	f := newEngineFixture(t)

	f.supervise()
	if f.starts != 0 {
		t.Fatalf("a running engine was started %d times", f.starts)
	}

	f.alive = false // the guest kernel killed it
	f.supervise()
	if f.starts != 1 {
		t.Fatalf("starts = %d after the engine exited, want 1", f.starts)
	}
	if f.agent.engineDown || f.agent.engineState() != "true" {
		t.Fatalf("engine reported down after a successful restart: %q", f.agent.engineState())
	}
}

func TestSuperviseEngine_NoEngineBeforeFirstConfig(t *testing.T) {
	f := newEngineFixture(t)
	f.agent.engine = ""
	f.alive = false
	f.supervise()
	if f.starts != 0 || f.agent.engineState() != "" {
		t.Fatalf("starts = %d, state %q; an agent with no applied config must not start an engine", f.starts, f.agent.engineState())
	}
}

func TestSuperviseEngine_FailedStartsBackOffAndNeverStop(t *testing.T) {
	f := newEngineFixture(t)
	f.alive = false
	f.startOK = false

	// Attempt times in seconds from the first detection, at each 5 s tick.
	var attempts []int
	for sec := 0; sec <= 300; sec += 5 {
		before := f.starts
		f.supervise()
		if f.starts > before {
			attempts = append(attempts, sec)
		}
		if f.agent.engineState() != "false" {
			t.Fatalf("at %ds the engine is down but reports %q", sec, f.agent.engineState())
		}
		f.advance(5 * time.Second)
	}
	want := []int{0, 5, 10, 20, 40, 80, 140, 200, 260}
	if fmt.Sprint(attempts) != fmt.Sprint(want) {
		t.Fatalf("attempts at %v s, want %v s", attempts, want)
	}

	f.startOK = true
	f.advance(55 * time.Second) // 360 s: the next attempt is due at 320 s
	f.supervise()
	if f.agent.engineDown {
		t.Fatal("engine still down after a start that succeeded")
	}
}

func TestSuperviseEngine_DelayResetsOnlyAfterStableRun(t *testing.T) {
	f := newEngineFixture(t)

	// A crash loop: each restart succeeds and the engine dies again at once.
	for range 4 {
		f.alive = false
		f.supervise()
		f.advance(time.Minute)
	}
	if f.agent.restartDelay != 40*time.Second {
		t.Fatalf("restartDelay = %v in a crash loop, want 40s", f.agent.restartDelay)
	}

	f.supervise() // alive, but only 1 minute since the restart
	if f.agent.restartDelay == 0 {
		t.Fatal("delay reset before the engine stayed up for engineStableAfter")
	}
	f.advance(engineStableAfter)
	f.supervise()
	if f.agent.restartDelay != 0 || f.agent.restartAttempts != 0 {
		t.Fatalf("delay %v attempts %d after a stable run, want 0 and 0", f.agent.restartDelay, f.agent.restartAttempts)
	}

	f.alive = false
	before := f.starts
	f.supervise()
	if f.starts != before+1 {
		t.Fatal("the first restart after a stable run must be immediate")
	}
}

func TestSuperviseEngine_NginxUsesItsOwnPaths(t *testing.T) {
	f := newEngineFixture(t)
	f.agent.engine = EngineNginx
	var gotPID string
	f.agent.engineAliveFn = func(pidPath string) bool { gotPID = pidPath; return f.alive }
	nginxStarts := 0
	f.agent.reloadNginxFn = func(_, _ string) error { nginxStarts++; f.alive = true; return nil }

	f.alive = false
	f.supervise()
	if gotPID != NginxPIDPath || nginxStarts != 1 || f.starts != 0 {
		t.Fatalf("pid %q, nginx starts %d, haproxy starts %d", gotPID, nginxStarts, f.starts)
	}
}

// engineGateway is a fake gateway that records the EngineRunning and
// InstanceID of each heartbeat and serves one config.
type engineGateway struct {
	*httptest.Server

	mu    sync.Mutex
	beats []string
	hash  string
	text  string
}

func newEngineGateway(t *testing.T, hash, text string) *engineGateway {
	t.Helper()
	g := &engineGateway{hash: hash, text: text}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		g.mu.Lock()
		defer g.mu.Unlock()
		switch r.FormValue("Action") {
		case "LBAgentHeartbeat":
			g.beats = append(g.beats, r.FormValue("EngineRunning")+"|"+r.FormValue("InstanceID"))
			fmt.Fprintf(w, `<LBAgentHeartbeatResponse><LBAgentHeartbeatResult><Status>active</Status><ConfigHash>%s</ConfigHash></LBAgentHeartbeatResult></LBAgentHeartbeatResponse>`, g.hash)
		case "GetLBConfig":
			fmt.Fprintf(w, `<GetLBConfigResponse><GetLBConfigResult><ConfigText>%s</ConfigText><ConfigHash>%s</ConfigHash></GetLBConfigResult></GetLBConfigResponse>`, g.text, g.hash)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *engineGateway) serve(hash, text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hash, g.text = hash, text
}

func (g *engineGateway) heartbeats() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.beats...)
}

func TestTick_HeartbeatReportsEngineState(t *testing.T) {
	gw := newEngineGateway(t, "h1", "")
	f := newEngineFixture(t)
	f.agent.gatewayURL = gw.URL

	f.agent.engine = ""
	f.agent.tick() // no config applied yet: no engine state
	f.agent.engine = EngineHAProxy

	f.alive = false
	f.startOK = false
	f.agent.tick() // reports down; the restart after the heartbeat fails
	f.startOK = true
	f.advance(5 * time.Second)
	f.agent.tick() // reports down; the restart after the heartbeat succeeds
	f.advance(5 * time.Second)
	f.agent.tick()

	want := []string{"|", "false|i-test", "false|i-test", "true|i-test"}
	if got := gw.heartbeats(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("heartbeats sent EngineRunning|InstanceID %v, want %v", got, want)
	}
}

func TestTick_SupervisesWhenTheGatewayIsDown(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer gw.Close()
	f := newEngineFixture(t)
	f.agent.gatewayURL = gw.URL
	f.alive = false
	f.agent.tick()
	if f.starts != 1 {
		t.Fatalf("starts = %d with the gateway down, want 1", f.starts)
	}
}

func TestApply_RejectedConfigThenEngineDeathRestartsTheLastApplied(t *testing.T) {
	good := "frontend fe\n  bind :80\n"
	gw := newEngineGateway(t, "h1", good)
	f := newEngineFixture(t)
	f.agent.engine = ""
	f.agent.localConfigHash = ""
	f.agent.gatewayURL = gw.URL
	var started []string
	f.agent.reloadFn = func(configPath, _ string) error {
		b, err := os.ReadFile(configPath)
		if err != nil {
			return err
		}
		started = append(started, string(b))
		if strings.Contains(string(b), "bad") {
			return errors.New("haproxy: config error")
		}
		f.alive = true
		return nil
	}

	f.agent.tick() // applies the good config
	gw.serve("h2", "bad config\n")
	f.advance(5 * time.Second)
	f.agent.tick() // the engine refuses the update and keeps serving the good one
	if b, _ := os.ReadFile(f.agent.configPath); string(b) != "frontend fe\n  bind :80\n" {
		t.Fatalf("config on disk after a refused update = %q, want the last applied", b)
	}

	gw.serve("h1", good) // the gateway no longer offers the bad config
	f.alive = false      // the guest kernel kills the engine
	f.advance(5 * time.Second)
	f.agent.tick()
	if f.agent.engineDown {
		t.Fatalf("engine still down; start attempts saw %q", started)
	}
	if last := started[len(started)-1]; strings.Contains(last, "bad") {
		t.Fatalf("restart used the refused config %q", last)
	}
}

func TestApply_WaitsForTheRestartBackoffWhileTheEngineIsDown(t *testing.T) {
	gw := newEngineGateway(t, "h1", "")
	f := newEngineFixture(t)
	f.agent.gatewayURL = gw.URL
	f.startOK = false
	f.alive = false

	// Each tick has a new config, so an apply is due whenever the backoff allows.
	var attempts []int
	for sec, n := 0, 0; sec <= 60; sec, n = sec+5, n+1 {
		gw.serve(fmt.Sprintf("h%d", n+2), "frontend fe\n")
		before := f.starts
		f.agent.tick()
		if f.starts > before+1 {
			t.Fatalf("at %ds a config apply and a restart both started the engine", sec)
		}
		if f.starts > before {
			attempts = append(attempts, sec)
		}
		f.advance(5 * time.Second)
	}
	want := []int{0, 5, 10, 20, 40}
	if fmt.Sprint(attempts) != fmt.Sprint(want) {
		t.Fatalf("start attempts at %v s, want %v s", attempts, want)
	}
}
