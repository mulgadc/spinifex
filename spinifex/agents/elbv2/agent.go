// Package elbv2 implements the LB config agent that runs inside load balancer VMs.
// It polls the AWS gateway for config updates and reports health via heartbeats.
// All communication uses SigV4-signed HTTP requests to the gateway.
package elbv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	"github.com/mulgadc/spinifex/internal/gwsign"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
)

const (
	// Default paths for HAProxy config and PID file.
	DefaultConfigPath = "/etc/haproxy/haproxy.cfg"
	DefaultPIDPath    = "/run/haproxy.pid"

	// CertDir holds TLS PEM files for HTTPS listeners (0600). Delivered paths
	// are constrained to this dir to prevent traversal writes.
	CertDir = "/etc/haproxy/certs"

	// Nginx paths for the NLB (L4) data plane. ALBs use the HAProxy paths above.
	NginxConfigPath = "/etc/nginx/nginx.conf"
	NginxPIDPath    = "/run/nginx.pid"
	NginxCertDir    = "/etc/nginx/certs"

	// pollInterval is how often the agent sends a heartbeat.
	pollInterval = 5 * time.Second

	// registrationGrace bounds how long startup heartbeat failures are logged
	// below ERROR. A freshly launched LB races its own record's replication to
	// the gateway node that fields the first heartbeat, so early failures
	// (LoadBalancerNotFound, IMDS credentials not yet warm) are expected and
	// self-heal within a few ticks. Past this window with no success — the
	// fingerprint of a genuinely network-blackholed agent — failures escalate
	// to ERROR so the serial-console telemetry still surfaces them.
	registrationGrace = 60 * time.Second

	// engineRestartBase and engineRestartMax bound the delay between attempts
	// to start an exited data-plane engine. engineStableAfter is how long it
	// must stay up after a restart before the delay goes back to zero.
	engineRestartBase = pollInterval
	engineRestartMax  = 60 * time.Second
	engineStableAfter = 2 * time.Minute
)

// Data-plane engine names (duplicated from domains/elbv2 to avoid an import cycle).
const (
	EngineHAProxy = "haproxy"
	EngineNginx   = "nginx"
	EngineGWLB    = "gwlb"
)

// Agent manages HAProxy configuration inside an LB VM by polling the gateway.
type Agent struct {
	lbID       string
	gatewayURL string
	region     string // SigV4 signing region
	configPath string
	pidPath    string
	certDir    string // dir for TLS cert PEM files; defaults to CertDir (overridable in tests)
	socketPath string // HAProxy stats socket

	signer *gwsign.Signer
	client *http.Client

	localConfigHash string
	engine          string         // data-plane engine of the last applied config
	healthTargets   []HealthTarget // active probe targets (nginx/NLB only)
	stopCh          chan struct{}

	// startedAt anchors the registration grace window; firstHeartbeatOK
	// records whether any heartbeat has ever succeeded. Both are touched only
	// from the single poll goroutine (Start -> tick), so they need no lock.
	startedAt        time.Time
	firstHeartbeatOK bool

	// For testing: override the reload functions (HAProxy / nginx).
	reloadFn      reloadFunc
	reloadNginxFn reloadFunc
	reloadGWLBFn  reloadFunc
	// gwlbConfigPath and gwlbPIDPath are the forwarder's files (overridable in tests).
	gwlbConfigPath string
	gwlbPIDPath    string
	// For testing: override the stats query function.
	statsFn func(socketPath string) ([]ServerStatus, error)
	// For testing: override the active health prober (nginx/NLB).
	probeFn func(targets []HealthTarget) []ServerStatus

	// Engine supervision, touched only from the poll goroutine. nowFn and
	// engineAliveFn are overridable in tests.
	nowFn           func() time.Time
	engineAliveFn   func(pidPath string) bool
	appliedConfig   string // config text of the last successful apply
	engineDown      bool
	restartAttempts int
	restartDelay    time.Duration
	nextRestart     time.Time
	lastRestart     time.Time

	// Data-path probe: netcfg and sysfs locations, the ARP exchange, the
	// instance ID lookup and per-NIC miss counters (overridable in tests).
	netcfgPath   string
	sysNetDir    string
	probeWait    time.Duration
	arpProbeFn   arpProbeFn
	trunkProbeFn trunkProbeFn
	instanceIDFn func() (string, error)
	instanceID   string
	idSkip       int
	probeMu      sync.Mutex
	probeStates  map[string]*nicProbeState
}

// New creates a new LB agent for the given load balancer.
func New(lbID, gatewayURL, accessKey, secretKey, region string) (*Agent, error) {
	if lbID == "" {
		return nil, fmt.Errorf("lbID is required")
	}
	if gatewayURL == "" {
		return nil, fmt.Errorf("gatewayURL is required")
	}
	if region == "" {
		return nil, fmt.Errorf("region is required")
	}

	// Static keys (when present in user-data) sign as-is; otherwise fall back to
	// the IMDS instance-role credentials served in-VM, which rotate.
	var signer *gwsign.Signer
	if accessKey != "" && secretKey != "" {
		signer = gwsign.NewStatic(accessKey, secretKey)
	} else {
		s, err := gwsign.NewIMDS(context.Background(), region)
		if err != nil {
			return nil, fmt.Errorf("init IMDS signer: %w", err)
		}
		signer = s
	}

	// Use system CA trust store (deployment CA provisioned via fw_cfg on the microvm).
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: tlsconfig.Curves,
			},
			MaxIdleConns:    2,
			IdleConnTimeout: 30 * time.Second,
		},
	}

	return &Agent{
		lbID:           lbID,
		gatewayURL:     strings.TrimRight(gatewayURL, "/"),
		region:         region,
		configPath:     DefaultConfigPath,
		pidPath:        DefaultPIDPath,
		certDir:        CertDir,
		socketPath:     fmt.Sprintf("/tmp/spinifex-haproxy/%s.sock", lbID),
		signer:         signer,
		client:         client,
		stopCh:         make(chan struct{}),
		startedAt:      time.Now(),
		reloadFn:       reloadHAProxy,
		reloadNginxFn:  reloadNginx,
		reloadGWLBFn:   reloadGWLB,
		gwlbConfigPath: GWLBConfigPath,
		gwlbPIDPath:    GWLBPIDPath,
		statsFn:        queryHAProxyStats,
		probeFn:        probeHealthTargets,
		nowFn:          time.Now,
		engineAliveFn:  func(pidPath string) bool { return readPID(pidPath) > 0 },
		netcfgPath:     netcfgPath,
		sysNetDir:      sysClassNet,
		probeWait:      probeWait,
		arpProbeFn:     arpProbe,
		trunkProbeFn:   trunkARPProbe,
		instanceIDFn:   fetchInstanceID,
		probeStates:    map[string]*nicProbeState{},
	}, nil
}

// Start runs the poll loop. It blocks until Stop is called.
func (a *Agent) Start() error {
	slog.Info("Agent started", "lbId", a.lbID, "gateway", a.gatewayURL, "region", a.region)

	// Run first tick immediately.
	a.tick()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-a.stopCh:
			slog.Info("Agent stopped", "lbId", a.lbID)
			return nil
		case <-ticker.C:
			a.tick()
		}
	}
}

// Stop signals the poll loop to exit.
func (a *Agent) Stop() {
	select {
	case <-a.stopCh:
	default:
		close(a.stopCh)
	}
}

// tick runs one heartbeat cycle: send health, check config hash, fetch if changed.
func (a *Agent) tick() {
	// A stopped agent must never heartbeat again, even if Start's select
	// races a pending ticker tick against a just-closed stopCh — the whole
	// point of stopping on a deleted LB is zero further noise.
	select {
	case <-a.stopCh:
		return
	default:
	}

	// Supervision runs after the heartbeat and any config apply on every path,
	// so a gateway outage never stops the engine from being restarted.
	// Before probes and the gateway call, so neither delays a due restart.
	a.superviseEngine()

	// nginx (NLB) has no per-server stats socket — the agent actively probes
	// the delivered health targets instead of reading HAProxy stats.
	var servers []ServerStatus
	if a.engine == EngineNginx || a.engine == EngineGWLB {
		servers = a.probeFn(a.healthTargets)
	} else {
		var statsErr error
		servers, statsErr = a.statsFn(a.socketPath)
		if statsErr != nil {
			slog.Warn("HAProxy stats unavailable", "err", statsErr)
		}
	}

	resp, err := a.sendHeartbeat(servers, a.dataPathEvidence())
	if err != nil {
		// Include the dial target so the serial console disambiguates a
		// transport failure (never reached AWSGW — "send request: dial ...")
		// from an HTTP-level rejection ("gateway returned NNN: ...").
		//
		// Before the first successful heartbeat, and only within the grace
		// window, a failure is an expected startup race (record not yet
		// replicated, credentials not yet warm) and logs at INFO. Past the
		// window, or once any heartbeat has succeeded, a failure is real and
		// logs at ERROR so the console telemetry still catches a blackhole.
		if !a.firstHeartbeatOK && time.Since(a.startedAt) < registrationGrace {
			slog.Info("Heartbeat pending during startup", "err", err,
				"gateway", a.gatewayURL, "elapsed_ms", otelsetup.Millis(time.Since(a.startedAt)))
			return
		}

		// LoadBalancerNotFound is a positive response from the gateway (the
		// store round-tripped and confirmed no record), not a connectivity
		// failure — distinct from a dial error, timeout, or 5xx, all of which
		// leave the LB's existence unknown and must keep retrying. Past the
		// startup grace window it can no longer be the record's own
		// replication race, so it means the LB was deleted: stop heartbeating
		// it rather than retrying forever.
		var gwErr *gatewayError
		if errors.As(err, &gwErr) && gwErr.code == awserrors.ErrorELBv2LoadBalancerNotFound {
			slog.Info("Load balancer no longer exists, stopping agent", "lbId", a.lbID, "gateway", a.gatewayURL)
			a.Stop()
			return
		}

		slog.Error("Heartbeat failed", "err", err, "gateway", a.gatewayURL, "region", a.region)
		return
	}
	a.firstHeartbeatOK = true

	slog.Debug("Heartbeat OK", "status", resp.Status, "configHash", resp.ConfigHash)

	if resp.ConfigHash != "" && resp.ConfigHash != a.localConfigHash {
		// A down engine is restarted from the last applied config first; a new
		// config is applied only to a running engine.
		if a.engineExited() {
			slog.Info("Config update waits for the engine to run", "remote", resp.ConfigHash)
			return
		}
		slog.Info("Config hash changed", "remote", resp.ConfigHash, "local", a.localConfigHash)
		if err := a.fetchAndApplyConfig(); err != nil {
			slog.Error("Config update failed", "err", err)
			return
		}
	}
}

// superviseEngine starts the data-plane engine again when its process has
// exited, for example after the guest kernel killed it for memory. Attempts
// never stop; the delay between them doubles from engineRestartBase to
// engineRestartMax and resets once the engine stays up for engineStableAfter.
func (a *Agent) superviseEngine() {
	if a.engine == "" {
		return
	}
	select {
	case <-a.stopCh:
		return
	default:
	}
	configPath, pidPath, _, start := a.enginePaths(a.engine)
	now := a.nowFn()
	if a.engineAliveFn(pidPath) {
		if a.engineDown {
			slog.Warn("Data-plane engine running again", "engine", a.engine, "attempts", a.restartAttempts)
			a.engineDown = false
		}
		if a.restartAttempts > 0 && now.Sub(a.lastRestart) >= engineStableAfter {
			a.restartDelay = 0
			a.restartAttempts = 0
			a.nextRestart = time.Time{}
		}
		return
	}
	a.engineExited()
	if now.Before(a.nextRestart) {
		return
	}

	a.noteRestartAttempt(now)
	slog.Warn("Restarting data-plane engine", "engine", a.engine, "attempt", a.restartAttempts)
	if err := start(configPath, pidPath, true); err != nil {
		slog.Error("Data-plane engine restart failed", "engine", a.engine, "attempt", a.restartAttempts, "err", err)
		return
	}
	if a.engineAliveFn(pidPath) {
		a.engineDown = false
		slog.Warn("Data-plane engine restarted", "engine", a.engine, "attempt", a.restartAttempts)
	}
}

// engineExited reports whether an engine was started and is not alive now, and
// marks it down, logging that once.
func (a *Agent) engineExited() bool {
	if a.engine == "" {
		return false
	}
	if a.engineDown {
		return true
	}
	_, pidPath, _, _ := a.enginePaths(a.engine)
	if a.engineAliveFn(pidPath) {
		return false
	}
	a.engineDown = true
	slog.Error("Data-plane engine is not running", "engine", a.engine, "pidPath", pidPath)
	return true
}

// noteRestartAttempt counts one start attempt and schedules the next one.
func (a *Agent) noteRestartAttempt(now time.Time) {
	a.restartAttempts++
	a.lastRestart = now
	a.nextRestart = now.Add(a.restartDelay)
	a.restartDelay = min(max(2*a.restartDelay, engineRestartBase), engineRestartMax)
}

// heartbeatResponse is the parsed XML response from LBAgentHeartbeat.
type heartbeatResponse struct {
	XMLName    xml.Name `xml:"LBAgentHeartbeatResponse"`
	Status     string   `xml:"LBAgentHeartbeatResult>Status"`
	ConfigHash string   `xml:"LBAgentHeartbeatResult>ConfigHash"`
}

// certFile is one delivered TLS certificate PEM parsed from the GetLBConfig
// response. Path is the absolute destination under CertDir.
type certFile struct {
	Path string `xml:"Path"`
	PEM  string `xml:"PEM"`
}

// configResponse is the parsed XML response from GetLBConfig.
type configResponse struct {
	XMLName       xml.Name       `xml:"GetLBConfigResponse"`
	ConfigText    string         `xml:"GetLBConfigResult>ConfigText"`
	ConfigHash    string         `xml:"GetLBConfigResult>ConfigHash"`
	Engine        string         `xml:"GetLBConfigResult>Engine"`
	CertFiles     []certFile     `xml:"GetLBConfigResult>CertFiles>member"`
	HealthTargets []HealthTarget `xml:"GetLBConfigResult>HealthTargets>member"`
}

// reloadFunc applies configPath to the engine. With mayStart false it only
// reloads a running engine and returns errEngineNotRunning instead of starting one.
type reloadFunc func(configPath, pidPath string, mayStart bool) error

var errEngineNotRunning = errors.New("engine is not running")

// enginePaths returns the data-plane file paths and reload function for the
// given engine, defaulting to HAProxy when the gateway omits Engine.
func (a *Agent) enginePaths(engine string) (configPath, pidPath, certDir string, reload reloadFunc) {
	switch engine {
	case EngineNginx:
		return NginxConfigPath, NginxPIDPath, NginxCertDir, a.reloadNginxFn
	case EngineGWLB:
		return a.gwlbConfigPath, a.gwlbPIDPath, gwlbCertDir, a.reloadGWLBFn
	}
	return a.configPath, a.pidPath, a.certDir, a.reloadFn
}

// sendHeartbeat sends a heartbeat with health report to the gateway.
func (a *Agent) sendHeartbeat(servers []ServerStatus, ev dataPathEvidence) (*heartbeatResponse, error) {
	params := url.Values{}
	params.Set("Action", "LBAgentHeartbeat")
	params.Set("Version", "2015-12-01")
	params.Set("LBID", a.lbID)

	for i, s := range servers {
		idx := strconv.Itoa(i + 1)
		params.Set("Servers.member."+idx+".Backend", s.Backend)
		params.Set("Servers.member."+idx+".Server", s.Server)
		params.Set("Servers.member."+idx+".Status", s.Status)
	}
	ev.addTo(params)

	body, err := a.signedPost(params)
	if err != nil {
		return nil, fmt.Errorf("heartbeat: %w", err)
	}

	var resp heartbeatResponse
	if err := xml.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse heartbeat response: %w", err)
	}
	return &resp, nil
}

// fetchAndApplyConfig fetches the current config from the gateway and applies it.
func (a *Agent) fetchAndApplyConfig() error {
	params := url.Values{}
	params.Set("Action", "GetLBConfig")
	params.Set("Version", "2015-12-01")
	params.Set("LBID", a.lbID)

	body, err := a.signedPost(params)
	if err != nil {
		return fmt.Errorf("get config: %w", err)
	}

	var resp configResponse
	if err := xml.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("parse config response: %w", err)
	}

	if resp.ConfigText == "" {
		return fmt.Errorf("empty config returned")
	}

	engine := resp.Engine
	if engine == "" {
		engine = EngineHAProxy
	}
	configPath, pidPath, certDir, reload := a.enginePaths(engine)

	// After the first apply, a reload goes only to a running engine: one that
	// exited while this config was fetched restarts from the last applied first.
	if engine == a.engine && a.appliedConfig != "" && a.engineExited() {
		return fmt.Errorf("%s is not running; it restarts from the last applied config first", engine)
	}

	// Cert files must land before the config that references them (via
	// `ssl crt` / `ssl_certificate`), otherwise the engine fails to
	// start/reload on a missing path.
	prevCerts, err := snapshotCertFiles(certDir, resp.CertFiles)
	if err != nil {
		return fmt.Errorf("read current cert files: %w", err)
	}
	if err := a.writeCertFiles(certDir, resp.CertFiles); err != nil {
		restoreCertFiles(prevCerts)
		return fmt.Errorf("write cert files: %w", err)
	}

	if err := WriteConfig(configPath, resp.ConfigText); err != nil {
		restoreCertFiles(prevCerts)
		return fmt.Errorf("write config: %w", err)
	}

	// Only the first apply of an engine may start it; an update reloads, so an
	// engine that died meanwhile is restarted from the last applied config.
	mayStart := engine != a.engine || a.appliedConfig == ""
	if err := reload(configPath, pidPath, mayStart); err != nil {
		// Put back the config the engine last accepted, so a later restart of
		// this engine does not start from the one it just refused.
		if engine == a.engine && a.appliedConfig != "" {
			restoreCertFiles(prevCerts)
			if werr := WriteConfig(configPath, a.appliedConfig); werr != nil {
				slog.Error("Failed to restore the last applied config", "engine", engine, "err", werr)
			}
		}
		return fmt.Errorf("reload %s: %w", engine, err)
	}

	// Only after a successful reload: until then the engine is still serving the
	// previous config, which references the files being removed. A delivered PEM
	// carries a private key, so undelivered ones left in place strand key
	// material on disk for every certificate ever detached from a listener.
	if err := a.pruneCertFiles(certDir, resp.CertFiles); err != nil {
		// Not fatal — the config is live and correct, and a failed prune leaves a
		// stale file rather than breaking traffic.
		slog.Error("Failed to prune stale TLS certs", "certDir", certDir, "err", err)
	}

	a.engine = engine
	a.appliedConfig = resp.ConfigText
	a.healthTargets = resp.HealthTargets
	a.localConfigHash = resp.ConfigHash
	slog.Info("Config applied", "engine", engine, "hash", resp.ConfigHash, "healthTargets", len(resp.HealthTargets))
	return nil
}

// signedPost sends a SigV4-signed POST to the gateway and returns the response body.
func (a *Agent) signedPost(params url.Values) ([]byte, error) {
	body := params.Encode()
	req, err := http.NewRequest(http.MethodPost, a.gatewayURL, bytes.NewReader([]byte(body)))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	sum := sha256.Sum256([]byte(body))
	payloadHash := hex.EncodeToString(sum[:])
	if err := a.signer.Sign(req, payloadHash, "elasticloadbalancing", a.region); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &gatewayError{statusCode: resp.StatusCode, code: parseAWSErrorCode(respBody), body: string(respBody)}
	}

	return respBody, nil
}

// gatewayError wraps a non-200 gateway response, carrying the parsed AWS
// error code (if any) alongside the raw status/body so callers can
// distinguish a specific, unambiguous rejection (e.g. LoadBalancerNotFound)
// from a generic or ambiguous one.
type gatewayError struct {
	statusCode int
	code       string
	body       string
}

func (e *gatewayError) Error() string {
	return fmt.Sprintf("gateway returned %d: %s", e.statusCode, e.body)
}

// awsErrorEnvelope is the minimal shape of the query-protocol error response
// needed to recover the AWS error <Code> (e.g. "LoadBalancerNotFound").
type awsErrorEnvelope struct {
	XMLName xml.Name `xml:"ErrorResponse"`
	Code    string   `xml:"Error>Code"`
}

// parseAWSErrorCode extracts the AWS error <Code> from a gateway error body.
// Returns "" if the body does not parse as the expected envelope.
func parseAWSErrorCode(body []byte) string {
	var env awsErrorEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return ""
	}
	return env.Code
}

// writeCertFiles writes each delivered TLS PEM to its path (0600) under certDir.
// Paths that escape certDir are rejected to prevent traversal writes.
func (a *Agent) writeCertFiles(certDir string, certs []certFile) error {
	if len(certs) == 0 {
		return nil
	}
	if err := os.MkdirAll(certDir, 0o750); err != nil {
		return fmt.Errorf("create cert dir: %w", err)
	}
	for _, c := range certs {
		clean := filepath.Clean(c.Path)
		if clean != filepath.Join(certDir, filepath.Base(clean)) {
			return fmt.Errorf("cert path %q escapes %s", c.Path, certDir)
		}
		if c.PEM == "" {
			return fmt.Errorf("cert %q has empty PEM", c.Path)
		}
		if err := os.WriteFile(clean, []byte(c.PEM), 0o600); err != nil {
			return fmt.Errorf("write cert %q: %w", clean, err)
		}
		slog.Info("Wrote TLS cert", "path", clean, "bytes", len(c.PEM))
	}
	return nil
}

// snapshotCertFiles records the current content of each delivered cert path
// under certDir, nil for a path that does not exist yet. Any other read error
// fails, so a rollback never removes a certificate it could not read.
func snapshotCertFiles(certDir string, certs []certFile) (map[string][]byte, error) {
	prev := make(map[string][]byte, len(certs))
	for _, c := range certs {
		clean := filepath.Clean(c.Path)
		if clean != filepath.Join(certDir, filepath.Base(clean)) {
			continue // writeCertFiles refuses it before writing anything
		}
		b, err := os.ReadFile(clean)
		if errors.Is(err, fs.ErrNotExist) {
			prev[clean] = nil
			continue
		}
		if err != nil {
			return nil, err
		}
		prev[clean] = b
	}
	return prev, nil
}

// restoreCertFiles puts back what snapshotCertFiles recorded, so the config the
// engine last accepted keeps the certificates it was applied with.
func restoreCertFiles(prev map[string][]byte) {
	for path, b := range prev {
		var err error
		if b == nil {
			err = os.Remove(path)
			if os.IsNotExist(err) {
				err = nil
			}
		} else {
			err = os.WriteFile(path, b, 0o600)
		}
		if err != nil {
			slog.Error("Failed to restore TLS cert", "path", path, "err", err)
		}
	}
}

// pruneCertFiles removes .pem files under certDir that are not in the delivered
// set. An LB VM hosts exactly one load balancer, so every PEM there belongs to
// this agent and anything undelivered is stale. Scoped to .pem so it cannot
// touch an engine's own files, and to certDir's immediate entries so it cannot
// follow a path out.
func (a *Agent) pruneCertFiles(certDir string, certs []certFile) error {
	entries, err := os.ReadDir(certDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read cert dir: %w", err)
	}

	keep := make(map[string]bool, len(certs))
	for _, c := range certs {
		keep[filepath.Base(filepath.Clean(c.Path))] = true
	}

	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".pem" || keep[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(certDir, e.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale cert %q: %w", e.Name(), err)
		}
		slog.Info("Removed stale TLS cert", "path", filepath.Join(certDir, e.Name()))
	}
	return nil
}

// WriteConfig atomically writes an HAProxy config file.
// It writes to a temp file first, then renames for atomicity.
func WriteConfig(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename config: %w", err)
	}
	return nil
}

// reloadHAProxy starts or reloads the HAProxy process.
// If HAProxy is running (PID file exists and process alive), it does a
// graceful reload with -sf. Otherwise it starts a fresh instance.
func reloadHAProxy(configPath, pidPath string, mayStart bool) error {
	oldPID := readPID(pidPath)
	if oldPID == 0 && !mayStart {
		return errEngineNotRunning
	}
	// Ensure the stats socket directory exists (the config may reference
	// /tmp/spinifex-haproxy/ which doesn't exist on fresh Alpine VMs).
	_ = os.MkdirAll("/tmp/spinifex-haproxy", 0o750)

	var cmd *exec.Cmd
	if oldPID > 0 {
		// Graceful reload: new worker replaces old in-flight requests.
		cmd = exec.Command("haproxy", "-f", configPath, "-p", pidPath, "-D", "-sf", strconv.Itoa(oldPID))
	} else {
		cmd = exec.Command("haproxy", "-f", configPath, "-p", pidPath, "-D")
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("haproxy: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// reloadNginx validates then starts or reloads nginx for the NLB data plane.
// `nginx -t` fails closed before any reload (a bad config never replaces a good one).
func reloadNginx(configPath, pidPath string, mayStart bool) error {
	running := readPID(pidPath) > 0
	if !running && !mayStart {
		return errEngineNotRunning
	}
	// Pre-create runtime dirs; stripped Alpine microvms may not have them.
	for _, dir := range []string{filepath.Dir(pidPath), "/var/lib/nginx", "/var/lib/nginx/tmp", "/var/log/nginx"} {
		_ = os.MkdirAll(dir, 0o750)
	}

	test := exec.Command("nginx", "-t", "-c", configPath)
	if out, err := test.CombinedOutput(); err != nil {
		return fmt.Errorf("nginx -t: %s: %w", strings.TrimSpace(string(out)), err)
	}

	var cmd *exec.Cmd
	if running {
		cmd = exec.Command("nginx", "-s", "reload", "-c", configPath)
	} else {
		cmd = exec.Command("nginx", "-c", configPath)
	}

	// nginx daemonizes and inherits stderr, so CombinedOutput blocks forever.
	// Capture to a temp file; Wait returns once the foreground launcher exits.
	logFile, err := os.CreateTemp("", "nginx-reload-*.log")
	if err != nil {
		return fmt.Errorf("create nginx log: %w", err)
	}
	defer os.Remove(logFile.Name())
	defer logFile.Close()
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Run(); err != nil {
		out, _ := os.ReadFile(logFile.Name())
		return fmt.Errorf("nginx: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// readPID reads the HAProxy PID from the PID file. Returns 0 if unavailable.
func readPID(pidPath string) int {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	// Check if process is still alive
	proc, err := os.FindProcess(pid)
	if err != nil {
		return 0
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		return 0
	}
	return pid
}
