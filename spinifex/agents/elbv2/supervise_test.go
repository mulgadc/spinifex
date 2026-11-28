package elbv2

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	a.reloadFn = func(_, _ string, _ bool) error {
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
	f.agent.reloadNginxFn = func(_, _ string, _ bool) error { nginxStarts++; f.alive = true; return nil }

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

	mu       sync.Mutex
	beats    []string
	hash     string
	text     string
	certs    string // GetLBConfig CertFiles members
	onBeat   func()
	onConfig func()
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
			if g.onBeat != nil {
				g.onBeat()
			}
			g.beats = append(g.beats, r.FormValue("EngineRunning")+"|"+r.FormValue("InstanceID"))
			fmt.Fprintf(w, `<LBAgentHeartbeatResponse><LBAgentHeartbeatResult><Status>active</Status><ConfigHash>%s</ConfigHash></LBAgentHeartbeatResult></LBAgentHeartbeatResponse>`, g.hash)
		case "GetLBConfig":
			if g.onConfig != nil {
				g.onConfig()
			}
			fmt.Fprintf(w, `<GetLBConfigResponse><GetLBConfigResult><ConfigText>%s</ConfigText><ConfigHash>%s</ConfigHash><CertFiles>%s</CertFiles></GetLBConfigResult></GetLBConfigResponse>`, g.text, g.hash, g.certs)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *engineGateway) serve(hash, text, certs string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hash, g.text, g.certs = hash, text, certs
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
	f.agent.tick() // the restart fails, so the heartbeat reports down
	f.startOK = true
	f.advance(5 * time.Second)
	f.agent.tick() // the restart succeeds before the heartbeat
	f.advance(5 * time.Second)
	f.agent.tick()

	want := []string{"|", "false|i-test", "true|i-test", "true|i-test"}
	if got := gw.heartbeats(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("heartbeats sent EngineRunning|InstanceID %v, want %v", got, want)
	}
}

func TestTick_RestartComesBeforeProbesAndTheGateway(t *testing.T) {
	gw := newEngineGateway(t, "h1", "")
	f := newEngineFixture(t)
	f.agent.gatewayURL = gw.URL
	f.agent.engine = EngineNginx
	nginxStarts := 0
	f.agent.reloadNginxFn = func(_, _ string, _ bool) error { nginxStarts++; f.alive = true; return nil }
	startsAtProbe, startsAtBeat := -1, -1
	f.agent.probeFn = func([]HealthTarget) []ServerStatus { startsAtProbe = nginxStarts; return nil }
	gw.onBeat = func() { startsAtBeat = nginxStarts }

	f.alive = false
	f.agent.tick()
	if startsAtProbe != 1 || startsAtBeat != 1 {
		t.Fatalf("starts seen by the target probe %d and the heartbeat %d, want 1 and 1", startsAtProbe, startsAtBeat)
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

// configRecorder is a start function that records the config and cert it
// started with and refuses any config that contains "bad".
type configRecorder struct {
	f        *engineFixture
	certPath string
	started  []string
	mayStart []bool
}

func (c *configRecorder) start(configPath, _ string, mayStart bool) error {
	c.mayStart = append(c.mayStart, mayStart)
	if !mayStart && !c.f.alive {
		return errEngineNotRunning
	}
	b, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	cert, _ := os.ReadFile(c.certPath)
	c.started = append(c.started, string(b)+"+"+string(cert))
	if strings.Contains(string(b), "bad") {
		return errors.New("haproxy: config error")
	}
	c.f.alive = true
	return nil
}

func certMember(path, pem string) string {
	return "<member><Path>" + path + "</Path><PEM>" + pem + "</PEM></member>"
}

// The gateway keeps offering the refused config while the engine dies.
func TestApply_RejectedConfigThenEngineDeathRestartsTheLastApplied(t *testing.T) {
	f := newEngineFixture(t)
	f.agent.engine = ""
	f.agent.localConfigHash = ""
	f.agent.certDir = t.TempDir()
	certPath := filepath.Join(f.agent.certDir, "lb-test-lst.pem")
	good, goodCert := "frontend fe good\n", "GOOD-CERT"
	gw := newEngineGateway(t, "h1", good)
	gw.serve("h1", good, certMember(certPath, goodCert))
	f.agent.gatewayURL = gw.URL
	rec := &configRecorder{f: f, certPath: certPath}
	f.agent.reloadFn = rec.start

	f.agent.tick() // applies the good config and cert
	gw.serve("h2", "bad config\n", certMember(certPath, "NEW-CERT"))
	f.advance(5 * time.Second)
	f.agent.tick() // the engine refuses the update and keeps serving the good one
	if b, _ := os.ReadFile(f.agent.configPath); string(b) != good {
		t.Fatalf("config on disk after a refused update = %q, want the last applied", b)
	}
	if b, _ := os.ReadFile(certPath); string(b) != goodCert {
		t.Fatalf("cert on disk after a refused update = %q, want the last applied", b)
	}

	f.alive = false // the guest kernel kills the engine
	for range 3 {
		f.advance(5 * time.Second)
		f.agent.tick()
		if f.agent.engineDown {
			t.Fatalf("engine still down; start attempts saw %q", rec.started)
		}
	}
	restart := rec.started[2]
	if restart != good+"+"+goodCert {
		t.Fatalf("restart started with %q, want the last applied config and cert", restart)
	}
}

func TestApply_NoConfigApplyWhileTheEngineIsDown(t *testing.T) {
	gw := newEngineGateway(t, "h1", "")
	f := newEngineFixture(t)
	f.agent.gatewayURL = gw.URL
	f.startOK = false
	f.alive = false

	// Each tick offers a new config; only restarts on the backoff start the engine.
	var attempts []int
	for sec, n := 0, 0; sec <= 60; sec, n = sec+5, n+1 {
		gw.serve(fmt.Sprintf("h%d", n+2), "frontend fe\n", "")
		before := f.starts
		f.agent.tick()
		if f.starts > before+1 {
			t.Fatalf("at %ds the engine was started more than once", sec)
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
	if f.agent.localConfigHash != "h1" {
		t.Fatalf("localConfigHash = %q, a config was applied while the engine was down", f.agent.localConfigHash)
	}
}

func TestApply_EngineExitDuringTheTickIsNotStartedWithTheNewConfig(t *testing.T) {
	for _, stage := range []string{"heartbeat", "config fetch"} {
		t.Run(stage, func(t *testing.T) {
			f := newEngineFixture(t)
			f.agent.engine = ""
			f.agent.localConfigHash = ""
			gw := newEngineGateway(t, "h1", "frontend fe good\n")
			f.agent.gatewayURL = gw.URL
			rec := &configRecorder{f: f, certPath: filepath.Join(t.TempDir(), "none.pem")}
			f.agent.reloadFn = rec.start
			f.agent.tick() // applies h1

			gw.serve("h2", "frontend fe next\n", "")
			die := func() { f.alive = false }
			if stage == "heartbeat" {
				gw.onBeat = die
			} else {
				gw.onConfig = die
			}
			f.advance(5 * time.Second)
			f.agent.tick()
			if len(rec.started) != 1 || f.agent.localConfigHash != "h1" {
				t.Fatalf("starts %q, hash %q: the new config started an engine that exited mid-tick", rec.started, f.agent.localConfigHash)
			}

			gw.onBeat, gw.onConfig = nil, nil
			f.advance(5 * time.Second)
			f.agent.tick() // restarts from h1, then applies h2 to the running engine
			if rec.started[1] != "frontend fe good\n+" {
				t.Fatalf("restart started with %q, want the last applied config", rec.started[1])
			}
		})
	}
}

func TestApply_FailedConfigWritePutsBackTheCerts(t *testing.T) {
	f := newEngineFixture(t)
	f.agent.engine = ""
	f.agent.localConfigHash = ""
	f.agent.certDir = t.TempDir()
	certPath := filepath.Join(f.agent.certDir, "lb-test-lst.pem")
	gw := newEngineGateway(t, "h1", "")
	gw.serve("h1", "frontend fe good\n", certMember(certPath, "GOOD-CERT"))
	f.agent.gatewayURL = gw.URL
	rec := &configRecorder{f: f, certPath: certPath}
	f.agent.reloadFn = rec.start
	f.agent.tick()

	gw.serve("h2", "frontend fe next\n", certMember(certPath, "NEW-CERT"))
	if err := os.Mkdir(f.agent.configPath+".tmp", 0o700); err != nil { // the config write now fails
		t.Fatal(err)
	}
	f.advance(5 * time.Second)
	f.agent.tick()
	if b, _ := os.ReadFile(certPath); string(b) != "GOOD-CERT" {
		t.Fatalf("cert after a failed config write = %q, want the last applied", b)
	}
}

// After the first apply, a config update only reloads: if the engine died after
// the tick's check, the reload must not start it on the new files.
func TestApply_ConfigUpdateOnlyReloads(t *testing.T) {
	f := newEngineFixture(t)
	f.agent.engine = ""
	f.agent.localConfigHash = ""
	gw := newEngineGateway(t, "h1", "frontend fe good\n")
	f.agent.gatewayURL = gw.URL
	rec := &configRecorder{f: f, certPath: filepath.Join(t.TempDir(), "none.pem")}
	f.agent.reloadFn = rec.start
	f.agent.tick()

	gw.serve("h2", "frontend fe next\n", "")
	f.advance(5 * time.Second)
	f.agent.tick()
	if len(rec.mayStart) != 2 || !rec.mayStart[0] || rec.mayStart[1] {
		t.Fatalf("mayStart per apply = %v, want [true false]", rec.mayStart)
	}
}

func TestReloadHAProxy_NeverStartsWhenOnlyAReloadIsAllowed(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "haproxy.pid") // no engine: no PID file
	if err := reloadHAProxy("/nonexistent.cfg", pid, false); !errors.Is(err, errEngineNotRunning) {
		t.Fatalf("reload of a stopped engine = %v, want errEngineNotRunning", err)
	}
	if err := reloadNginx("/nonexistent.conf", pid, false); !errors.Is(err, errEngineNotRunning) {
		t.Fatalf("nginx reload of a stopped engine = %v, want errEngineNotRunning", err)
	}
}

// A certificate that exists but cannot be read stops the apply before any file
// is written, so a rollback can never remove it.
func TestApply_UnreadableCertAbortsBeforeWriting(t *testing.T) {
	f := newEngineFixture(t)
	f.agent.engine = ""
	f.agent.localConfigHash = ""
	f.agent.certDir = t.TempDir()
	good := filepath.Join(f.agent.certDir, "lb-test-a.pem")
	gw := newEngineGateway(t, "h1", "")
	gw.serve("h1", "frontend fe good\n", certMember(good, "GOOD-CERT"))
	f.agent.gatewayURL = gw.URL
	rec := &configRecorder{f: f, certPath: good}
	f.agent.reloadFn = rec.start
	f.agent.tick()

	unreadable := filepath.Join(f.agent.certDir, "lb-test-b.pem")
	if err := os.Mkdir(unreadable, 0o700); err != nil { // reading it fails, and not as missing
		t.Fatal(err)
	}
	gw.serve("h2", "frontend fe next\n", certMember(good, "NEW-CERT")+certMember(unreadable, "B"))
	f.advance(5 * time.Second)
	f.agent.tick()
	cfg, _ := os.ReadFile(f.agent.configPath)
	cert, _ := os.ReadFile(good)
	if string(cfg) != "frontend fe good\n" || string(cert) != "GOOD-CERT" || f.agent.localConfigHash != "h1" {
		t.Fatalf("config %q, cert %q, hash %q: an unreadable cert must stop the apply before it writes", cfg, cert, f.agent.localConfigHash)
	}
	if fi, err := os.Stat(unreadable); err != nil || !fi.IsDir() {
		t.Fatalf("the unreadable path was changed: %v", err)
	}
}
