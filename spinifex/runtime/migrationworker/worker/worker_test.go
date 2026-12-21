package worker_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	mw "github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testRunID = "0123456789abcdef"

var initArgs = []string{"init", "-input=false", "-no-color", "-json"}

// mountDir is a short directory for the sockets, with the project the daemon wrote.
func mountDir(t *testing.T) string {
	d, err := os.MkdirTemp("", "mww") //nolint:usetesting // t.TempDir can exceed the socket path limit
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	p := filepath.Join(d, mw.ProjectDir)
	require.NoError(t, os.MkdirAll(filepath.Join(p, "modules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(p, "main.tf"), []byte("terraform {}"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(p, "modules", "vpc.tf"), []byte("# vpc"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(d, mw.CAFile), []byte("ca"), 0o644))
	return d
}

// fakeDaemon serves the control socket: it checks the hello, sends req and
// collects the events until the exit.
type fakeDaemon struct {
	mu     sync.Mutex
	hello  mw.Hello
	events []mw.Event
	done   chan struct{}
}

func serveCtl(t *testing.T, dir string, req mw.Request, closeAfterRequest bool) *fakeDaemon {
	ln, err := net.Listen("unix", filepath.Join(dir, mw.CtlSocket))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	d := &fakeDaemon{done: make(chan struct{})}
	go func() {
		defer close(d.done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		sc := bufio.NewScanner(c)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		if !sc.Scan() {
			return
		}
		d.mu.Lock()
		_ = json.Unmarshal(sc.Bytes(), &d.hello)
		d.mu.Unlock()
		b, _ := json.Marshal(req)
		_, _ = c.Write(append(b, '\n'))
		if closeAfterRequest {
			return
		}
		for sc.Scan() {
			var ev mw.Event
			_ = json.Unmarshal(sc.Bytes(), &ev)
			d.mu.Lock()
			d.events = append(d.events, ev)
			d.mu.Unlock()
			if ev.Exit != nil {
				return
			}
		}
	}()
	return d
}

func (d *fakeDaemon) result() (mw.Hello, []mw.Event) {
	<-d.done
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hello, d.events
}

// fakeTofu records how the worker ran OpenTofu. It writes files into the
// project as OpenTofu would.
type fakeTofu struct {
	path, dir string
	env, args []string
	ctxErr    error
	err       error
	block     bool
	started   chan struct{}
	ran       bool
	write     map[string][]byte
}

func (f *fakeTofu) Run(ctx context.Context, dir string, env []string, line func(string), args ...string) error {
	f.ran, f.dir, f.env, f.args = true, dir, env, args
	for name, body := range f.write {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			return err
		}
	}
	line(`{"@message":"OpenTofu has been initialized"}`)
	if f.started != nil {
		close(f.started)
	}
	if f.block {
		<-ctx.Done()
		f.ctxErr = ctx.Err()
	}
	return f.err
}

func tofuBinary(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "tofu")
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755))
	return p
}

func options(t *testing.T, dir string, f *fakeTofu) (worker.Options, string) {
	state := t.TempDir()
	tofu := tofuBinary(t)
	return worker.Options{MountDir: dir, StateDir: state, ProxyAddr: "127.0.0.1:0", TofuPaths: []string{tofu},
		Runner: func(p string) run.Runner { f.path = p; return f }}, tofu
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		m[k] = v
	}
	return m
}

// The worker runs the daemon's command in its own state directory with an
// environment that holds no credential, whatever its own environment has.
func TestRunRunsTheCommandWithoutACredential(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIASENTINEL")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "sentinel")
	t.Setenv("SPINIFEX_MIGRATION_TOFU", "/bin/true")
	dir := mountDir(t)
	d := serveCtl(t, dir, mw.Request{Version: mw.CtlVersion, Args: initArgs, Region: "ap-southeast-2"}, false)
	f := &fakeTofu{}
	o, tofu := options(t, dir, f)
	keep := filepath.Join(o.StateDir, "project", ".terraform", "providers", "aws")
	require.NoError(t, os.MkdirAll(filepath.Dir(keep), 0o700))
	require.NoError(t, os.WriteFile(keep, []byte("provider"), 0o600))

	require.NoError(t, worker.Run(t.Context(), testRunID, o))

	hello, events := d.result()
	assert.Equal(t, mw.Hello{Version: mw.CtlVersion, RunID: testRunID}, hello)
	require.Len(t, events, 3)
	assert.Equal(t, `{"@message":"OpenTofu has been initialized"}`, events[0].Line)
	assert.Equal(t, &mw.StateEnd{SHA256: hexSum(nil)}, events[1].StateEnd, "a project with no state returns none")
	require.NotNil(t, events[2].Exit)
	assert.Equal(t, 0, *events[2].Exit)

	assert.Equal(t, tofu, f.path, "the binary comes from the fixed list, not the environment")
	assert.Equal(t, initArgs, f.args)
	assert.Equal(t, filepath.Join(o.StateDir, "project"), f.dir)
	env := envMap(f.env)
	for k := range env {
		assert.NotContains(t, []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"}, k)
	}
	assert.NotContains(t, strings.Join(f.env, "\n"), "sentinel")
	assert.Equal(t, "spinifex-migration", env["AWS_PROFILE"])
	assert.Equal(t, "/dev/null", env["AWS_SHARED_CREDENTIALS_FILE"])
	assert.Equal(t, "true", env["AWS_EC2_METADATA_DISABLED"])
	assert.Equal(t, filepath.Join(dir, mw.CAFile), env["AWS_CA_BUNDLE"])
	assert.Equal(t, "ap-southeast-2", env["AWS_REGION"])
	assert.True(t, strings.HasPrefix(env["HTTPS_PROXY"], "http://127.0.0.1:"))
	assert.NotEqual(t, "http://127.0.0.1:0", env["HTTPS_PROXY"], "the proxy is the listener the worker opened")

	cfg, err := os.ReadFile(env["AWS_CONFIG_FILE"])
	require.NoError(t, err)
	assert.Equal(t, "[profile spinifex-migration]\ncredential_process = /usr/local/bin/spx migration worker credentials\n"+
		"region = ap-southeast-2\n", string(cfg))
	rc, err := os.ReadFile(env["TF_CLI_CONFIG_FILE"])
	require.NoError(t, err)
	assert.Contains(t, string(rc), "filesystem_mirror {\n    path    = \""+worker.MirrorDir+"\"")
	assert.NotContains(t, string(rc), "direct", "no provider comes from the registry")
	assert.NotContains(t, string(rc), "network_mirror")

	b, err := os.ReadFile(filepath.Join(o.StateDir, "project", "modules", "vpc.tf"))
	require.NoError(t, err)
	assert.Equal(t, "# vpc", string(b))
	assert.FileExists(t, keep, "the provider cache stays between commands")
}

// A command the worker must not run, a missing binary or a failed run ends
// with a failed exit and the reason.
func TestRunReportsAFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		args    []string
		noTofu  bool
		link    bool
		err     error
		ran     bool
		message string
	}{
		"a destroy":        {args: []string{"destroy", "-auto-approve"}, message: "does not run"},
		"no tofu":          {args: initArgs, noTofu: true, message: "OpenTofu is not installed"},
		"a failed command": {args: initArgs, err: errors.New("tofu init: exit status 1: no provider"), ran: true, message: "no provider"},
		"a project link":   {args: initArgs, link: true, message: "not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := mountDir(t)
			if tc.link {
				require.NoError(t, os.Symlink("main.tf", filepath.Join(dir, mw.ProjectDir, "key.tf")))
			}
			d := serveCtl(t, dir, mw.Request{Version: mw.CtlVersion, Args: tc.args, Region: "r"}, false)
			f := &fakeTofu{err: tc.err}
			o, _ := options(t, dir, f)
			if tc.noTofu {
				o.TofuPaths = []string{filepath.Join(t.TempDir(), "absent")}
			}

			require.NoError(t, worker.Run(t.Context(), testRunID, o))

			_, events := d.result()
			require.NotEmpty(t, events)
			last := events[len(events)-1]
			require.NotNil(t, last.Exit)
			assert.Equal(t, 1, *last.Exit)
			assert.Contains(t, last.Error, tc.message)
			assert.Equal(t, tc.ran, f.ran)
		})
	}
}

// When the daemon closes the control connection, OpenTofu is stopped.
func TestRunStopsWhenTheDaemonGoes(t *testing.T) {
	dir := mountDir(t)
	serveCtl(t, dir, mw.Request{Version: mw.CtlVersion, Args: initArgs, Region: "r"}, true)
	f := &fakeTofu{block: true}
	o, _ := options(t, dir, f)

	_ = worker.Run(t.Context(), testRunID, o)

	assert.ErrorIs(t, f.ctxErr, context.Canceled)
}

// A worker stopped during an apply stops OpenTofu, then still reports the
// state, the lock and the exit while the daemon listens.
func TestRunReportsTheStateWhenItIsStopped(t *testing.T) {
	dir := mountDir(t)
	f := &fakeTofu{write: map[string][]byte{mw.PlanFile: []byte("plan-1")}}
	o, _ := options(t, dir, f)
	runOnce(t, dir, o, mw.Request{Version: mw.CtlVersion, Args: planArgs, Region: "r"})
	f.block, f.started, f.err = true, make(chan struct{}), errors.New("interrupted")
	f.write = map[string][]byte{mw.StateFile: []byte("{}"), mw.LockFile: []byte("lock")}
	d := serveCtl(t, dir, mw.Request{Version: mw.CtlVersion, Args: applyArgs, Region: "r", PlanDigest: hexSum([]byte("plan-1"))}, false)
	ctx, stop := context.WithCancel(t.Context())
	go func() {
		<-f.started
		stop()
	}()

	require.NoError(t, worker.Run(ctx, testRunID, o))

	assert.ErrorIs(t, f.ctxErr, context.Canceled)
	_, events := d.result()
	require.GreaterOrEqual(t, len(events), 2)
	end := events[len(events)-2].StateEnd
	require.NotNil(t, end, "the stopped run returns its state")
	assert.Equal(t, []byte("lock"), end.Lock)
	last := events[len(events)-1]
	require.NotNil(t, last.Exit)
	assert.Equal(t, 1, *last.Exit)
	assert.Contains(t, last.Error, "interrupted")
}

// A worker with no run in the daemon exits before it starts OpenTofu.
func TestRunWithNoDaemonRunStartsNothing(t *testing.T) {
	dir := mountDir(t)
	f := &fakeTofu{}
	o, _ := options(t, dir, f)

	require.Error(t, worker.Run(t.Context(), testRunID, o))
	require.Error(t, worker.Run(t.Context(), "../x", o))
	assert.False(t, f.ran)
}

func TestFindTofuUsesOnlyTheFixedList(t *testing.T) {
	t.Setenv("SPINIFEX_MIGRATION_TOFU", tofuBinary(t))
	t.Setenv("PATH", filepath.Dir(tofuBinary(t)))
	assert.Empty(t, worker.FindTofu([]string{filepath.Join(t.TempDir(), "absent"), t.TempDir()}))
	tofu := tofuBinary(t)
	assert.Equal(t, tofu, worker.FindTofu([]string{"/nonexistent/tofu", tofu}))
}

// credSocket answers one credential request with reply.
func credSocket(t *testing.T, dir string, reply mw.CredentialReply) {
	ln, err := net.Listen("unix", filepath.Join(dir, mw.CredSocket))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		var req mw.CredentialRequest
		if json.NewDecoder(c).Decode(&req) != nil || req.Version != mw.Version {
			return
		}
		_ = json.NewEncoder(c).Encode(reply)
	}()
}

// The helper prints the session in the credential_process format.
func TestCredentialsPrintsTheProcessFormat(t *testing.T) {
	dir := mountDir(t)
	credSocket(t, dir, mw.CredentialReply{Version: 1, AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "s",
		SessionToken: "tok", Expiration: "2027-01-01T00:10:00Z"})
	var out bytes.Buffer

	require.NoError(t, worker.Credentials(&out, dir))

	var got map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, map[string]any{"Version": float64(1), "AccessKeyId": "ASIAEXAMPLE", "SecretAccessKey": "s",
		"SessionToken": "tok", "Expiration": "2027-01-01T00:10:00Z"}, got)
}

// A refusal or an incomplete reply prints no credential.
func TestCredentialsPrintsNothingOnARefusal(t *testing.T) {
	for name, reply := range map[string]mw.CredentialReply{
		"a refusal":            {Version: 1, Error: "refused"},
		"a refusal with a key": {Version: 1, AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "s", Error: "refused"},
		"no key":               {Version: 1, SecretAccessKey: "s"},
		"old version":          {Version: 2, AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "s"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := mountDir(t)
			credSocket(t, dir, reply)
			var out bytes.Buffer
			require.Error(t, worker.Credentials(&out, dir))
			assert.Empty(t, out.String())
		})
	}
	var out bytes.Buffer
	require.Error(t, worker.Credentials(&out, t.TempDir()), "no daemon socket")
}

// netSocket is a daemon relay that allows one target and echoes its bytes.
func netSocket(t *testing.T, dir, allowed string) func() []string {
	ln, err := net.Listen("unix", filepath.Join(dir, mw.NetSocket))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	asked := &[]string{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				target := strings.TrimSuffix(line, "\n")
				mu.Lock()
				*asked = append(*asked, target)
				mu.Unlock()
				if target != allowed {
					_, _ = io.WriteString(c, "ERR the target is not an endpoint of this run\n")
					return
				}
				_, _ = io.WriteString(c, "OK\n")
				_, _ = io.Copy(c, br)
			}()
		}
	}()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(*asked)
	}
}

func connect(t *testing.T, proxy, request string) (net.Conn, string) {
	c, err := net.Dial("tcp", proxy)
	require.NoError(t, err)
	_, err = io.WriteString(c, request)
	require.NoError(t, err)
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	require.NoError(t, err)
	for {
		l, err := br.ReadString('\n')
		if err != nil || l == "\r\n" {
			break
		}
	}
	return c, strings.TrimSpace(status)
}

// The proxy tunnels a CONNECT through the daemon's relay, which picks the
// targets; it answers no other method.
func TestProxyTunnelsThroughTheDaemonRelay(t *testing.T) {
	dir := mountDir(t)
	asked := netSocket(t, dir, "gw.cluster:9999")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = worker.ServeProxy(ln, filepath.Join(dir, mw.NetSocket)) }()

	c, status := connect(t, ln.Addr().String(), "CONNECT gw.cluster:9999 HTTP/1.1\r\nHost: gw.cluster:9999\r\n\r\n")
	assert.Equal(t, "HTTP/1.1 200 Connection established", status)
	_, err = io.WriteString(c, "ping")
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(c, buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf))
	_ = c.Close()

	c, status = connect(t, ln.Addr().String(), "CONNECT 169.254.169.254:80 HTTP/1.1\r\nHost: 169.254.169.254:80\r\n\r\n")
	assert.Equal(t, "HTTP/1.1 403 Forbidden", status)
	_ = c.Close()

	c, status = connect(t, ln.Addr().String(), "GET http://169.254.169.254/latest/meta-data/ HTTP/1.1\r\nHost: 169.254.169.254\r\n\r\n")
	assert.Equal(t, "HTTP/1.1 405 Method Not Allowed", status)
	_ = c.Close()

	assert.Equal(t, []string{"gw.cluster:9999", "169.254.169.254:80"}, asked(), "a GET never reaches the relay")
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var (
	planArgs  = []string{"plan", "-input=false", "-no-color", "-json", "-out=tfplan"}
	applyArgs = []string{"apply", "-input=false", "-no-color", "-json", "tfplan"}
)

// runOnce runs one command in the state directory of o and returns the
// worker's events.
func runOnce(t *testing.T, dir string, o worker.Options, req mw.Request) []mw.Event {
	t.Helper()
	d := serveCtl(t, dir, req, false)
	require.NoError(t, worker.Run(t.Context(), testRunID, o))
	_, events := d.result()
	_ = os.Remove(filepath.Join(dir, mw.CtlSocket))
	return events
}

// After each command the worker returns the state in bounded chunks with
// its end, and after a plan the plan digest. It runs an apply only on the
// plan file that the daemon names.
func TestTheWorkerReturnsTheStateAndRefusesAnotherPlan(t *testing.T) {
	dir := mountDir(t)
	state := bytes.Repeat([]byte("s"), 2*mw.MaxStateChunk+5)
	f := &fakeTofu{write: map[string][]byte{mw.StateFile: state, mw.LockFile: []byte("lock"), mw.PlanFile: []byte("plan-1")}}
	o, _ := options(t, dir, f)

	events := runOnce(t, dir, o, mw.Request{Version: mw.CtlVersion, Args: planArgs, Region: "r"})
	require.Len(t, events, 6)
	var got []byte
	for _, ev := range events[1:4] {
		assert.LessOrEqual(t, len(ev.StateChunk), mw.MaxStateChunk)
		got = append(got, ev.StateChunk...)
	}
	assert.Equal(t, state, got)
	assert.Equal(t, &mw.StateEnd{Size: int64(len(state)), SHA256: hexSum(state), Lock: []byte("lock"),
		PlanDigest: hexSum([]byte("plan-1"))}, events[4].StateEnd)
	assert.Equal(t, 0, *events[5].Exit)

	f.write = map[string][]byte{mw.StateFile: []byte("{}")}
	for name, tc := range map[string]struct {
		digest string
		change []byte
		ok     bool
	}{
		"the named plan":          {digest: hexSum([]byte("plan-1")), ok: true},
		"no digest":               {},
		"another digest":          {digest: hexSum([]byte("plan-2"))},
		"a plan changed on disk":  {digest: hexSum([]byte("plan-1")), change: []byte("plan-2")},
		"a plan removed from dir": {digest: hexSum([]byte("plan-1")), change: []byte{}},
	} {
		t.Run(name, func(t *testing.T) {
			planFile := filepath.Join(o.StateDir, "project", mw.PlanFile)
			require.NoError(t, os.WriteFile(planFile, []byte("plan-1"), 0o600))
			if tc.change != nil {
				require.NoError(t, os.WriteFile(planFile, tc.change, 0o600))
				if len(tc.change) == 0 {
					require.NoError(t, os.Remove(planFile))
				}
			}
			f.ran = false

			events := runOnce(t, dir, o, mw.Request{Version: mw.CtlVersion, Args: applyArgs, Region: "r", PlanDigest: tc.digest})

			last := events[len(events)-1]
			require.NotNil(t, last.Exit)
			assert.Equal(t, tc.ok, f.ran, "OpenTofu runs the apply only on the named plan")
			if tc.ok {
				assert.Equal(t, 0, *last.Exit)
				return
			}
			assert.Equal(t, 1, *last.Exit)
			end := events[len(events)-2].StateEnd
			require.NotNil(t, end, "a refused apply still returns the state it had")
			assert.Empty(t, end.PlanDigest)
		})
	}

	t.Run("a state over its bound", func(t *testing.T) {
		f.write = map[string][]byte{mw.StateFile: bytes.Repeat([]byte("s"), run.MaxStateBytes+1)}
		events := runOnce(t, dir, o, mw.Request{Version: mw.CtlVersion, Args: initArgs, Region: "r"})
		for _, ev := range events {
			assert.Nil(t, ev.StateEnd)
			assert.Nil(t, ev.StateChunk)
		}
		last := events[len(events)-1]
		assert.Equal(t, 1, *last.Exit)
		assert.Contains(t, last.Error, "return the state")
	})
}

// The worker installs a state only at init, only into a new run, and only
// when its digest is the one that the daemon named. A daemon of another
// protocol version gets no command run.
func TestTheWorkerInstallsOnlyTheNamedState(t *testing.T) {
	state := []byte(`{"version":4,"serial":3}`)
	stateIn := func(t *testing.T, dir string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, mw.StateIn), state, 0o644))
	}
	t.Run("the named state", func(t *testing.T) {
		dir := mountDir(t)
		stateIn(t, dir)
		f := &fakeTofu{}
		o, _ := options(t, dir, f)
		events := runOnce(t, dir, o, mw.Request{Version: mw.CtlVersion, Args: initArgs, Region: "r", StateDigest: hexSum(state)})
		require.True(t, f.ran)
		got, err := os.ReadFile(filepath.Join(o.StateDir, "project", mw.StateFile))
		require.NoError(t, err)
		assert.Equal(t, state, got)
		st, err := os.Stat(filepath.Join(o.StateDir, "project", mw.StateFile))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
		assert.Equal(t, hexSum(state), events[len(events)-2].StateEnd.SHA256, "init returns the installed state")
		assert.Equal(t, 0, *events[len(events)-1].Exit)
	})
	for name, tc := range map[string]struct {
		req   mw.Request
		setup func(t *testing.T, dir, stateDir string)
		want  string
	}{
		"another digest": {req: mw.Request{Args: initArgs, StateDigest: hexSum([]byte("other"))}, want: "not the state"},
		"no state file":  {req: mw.Request{Args: initArgs, StateDigest: hexSum(state)}, setup: func(t *testing.T, dir, _ string) { require.NoError(t, os.Remove(filepath.Join(dir, mw.StateIn))) }, want: "not the state"},
		"an existing state": {req: mw.Request{Args: initArgs, StateDigest: hexSum(state)}, want: "already has a state",
			setup: func(t *testing.T, _, stateDir string) {
				require.NoError(t, os.MkdirAll(filepath.Join(stateDir, "project"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(stateDir, "project", mw.StateFile), []byte("{}"), 0o600))
			}},
		"a state with a plan": {req: mw.Request{Args: planArgs, StateDigest: hexSum(state)}, want: "only init"},
		"a project file named as the state": {req: mw.Request{Args: initArgs}, want: "is a state",
			setup: func(t *testing.T, dir, _ string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, mw.ProjectDir, mw.StateFile), state, 0o644))
			}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := mountDir(t)
			stateIn(t, dir)
			f := &fakeTofu{}
			o, _ := options(t, dir, f)
			if tc.setup != nil {
				tc.setup(t, dir, o.StateDir)
			}
			before, _ := os.ReadFile(filepath.Join(o.StateDir, "project", mw.StateFile))
			tc.req.Version, tc.req.Region = mw.CtlVersion, "r"
			events := runOnce(t, dir, o, tc.req)
			last := events[len(events)-1]
			assert.False(t, f.ran, "OpenTofu does not run")
			require.NotNil(t, last.Exit)
			assert.Equal(t, 1, *last.Exit)
			assert.Contains(t, last.Error, tc.want)
			after, _ := os.ReadFile(filepath.Join(o.StateDir, "project", mw.StateFile))
			assert.Equal(t, before, after, "the worker's state is not changed")
		})
	}
	t.Run("a daemon of version 2", func(t *testing.T) {
		dir := mountDir(t)
		stateIn(t, dir)
		f := &fakeTofu{}
		o, _ := options(t, dir, f)
		d := serveCtl(t, dir, mw.Request{Version: 2, Args: initArgs, Region: "r"}, false)
		require.Error(t, worker.Run(t.Context(), testRunID, o))
		assert.False(t, f.ran)
		_, events := d.result()
		assert.Empty(t, events)
	})
}
