package migrationworker_test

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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	mw "github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRunID  = "0123456789abcdef"
	testCgroup = "/spinifex.slice/spinifex-system.slice/spinifex-migration-worker@0123456789abcdef.service"
)

var testArgs = []string{"plan", "-input=false", "-no-color", "-json", "-out=tfplan"}

// fakeHost runs the worker as a goroutine of the test process, so the peer
// check sees this process. The cgroup files live in a temporary directory.
type fakeHost struct {
	mw.SystemHost

	t      *testing.T
	unit   mw.Unit
	worker func(dir string)
	// keepPopulated leaves a process in the cgroup after the stop.
	keepPopulated bool
	// procs is the cgroup.procs of each start. Empty means this process.
	procs string
	dir   string

	mu      sync.Mutex
	events  []string
	started int
	running sync.WaitGroup
}

// done waits for the worker goroutine, so a test reads what it recorded.
func (h *fakeHost) done() { h.running.Wait() }

var _ mw.Host = (*fakeHost)(nil)

func newFakeHost(t *testing.T, root string) *fakeHost {
	cg := t.TempDir()
	h := &fakeHost{SystemHost: mw.SystemHost{CgroupRoot: cg}, t: t, dir: filepath.Join(root, testRunID),
		unit: mw.Unit{UID: os.Getuid(), MainPID: os.Getpid(), ControlGroup: testCgroup, ActiveState: "active"}}
	return h
}

func (h *fakeHost) writeCgroup(procs, events string) {
	d := filepath.Join(h.CgroupRoot, testCgroup)
	require.NoError(h.t, os.MkdirAll(d, 0o755))
	require.NoError(h.t, os.WriteFile(filepath.Join(d, "cgroup.procs"), []byte(procs), 0o644))
	require.NoError(h.t, os.WriteFile(filepath.Join(d, "cgroup.events"), []byte(events), 0o644))
}

func (h *fakeHost) record(ev string) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
}

func (h *fakeHost) log() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

func (h *fakeHost) Start(_ context.Context, id string) error {
	h.record("start " + id)
	procs := h.procs
	if procs == "" {
		procs = strconv.Itoa(os.Getpid()) + "\n"
	}
	h.writeCgroup(procs, "populated 1\n")
	h.mu.Lock()
	h.started++
	h.mu.Unlock()
	if h.worker != nil {
		h.running.Go(func() { h.worker(h.dir) })
	}
	return nil
}

func (h *fakeHost) Stop(_ context.Context, id string) error {
	h.record("stop " + id)
	if !h.keepPopulated {
		h.writeCgroup("", "populated 0\n")
	}
	return nil
}

func (h *fakeHost) Unit(context.Context, string) (mw.Unit, error) { return h.unit, nil }

func (h *fakeHost) Running(context.Context) ([]string, error) { return nil, nil }

func (h *fakeHost) Populated(cg string) (bool, error) {
	p, err := h.SystemHost.Populated(cg)
	h.record("populated " + strconv.FormatBool(p))
	return p, err
}

// shortRoot is a run root whose socket paths fit in sun_path.
func shortRoot(t *testing.T) string {
	d, err := os.MkdirTemp("", "mw") //nolint:usetesting // t.TempDir can exceed the socket path limit
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return filepath.Join(d, "r")
}

// issuer hands out numbered sessions and records the keys it revoked.
type issuer struct {
	mu       sync.Mutex
	now      time.Time
	issued   []string
	revoked  [][]string
	revokeFn func(n int) error
	live     error
}

func (i *issuer) Issue(context.Context) (aws.Credentials, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	key := "ASIATESTSESSION" + strconv.Itoa(len(i.issued))
	i.issued = append(i.issued, key)
	return aws.Credentials{AccessKeyID: key, SecretAccessKey: "secret-" + key, SessionToken: "token-" + key,
		CanExpire: true, Expires: i.now.Add(15 * time.Minute)}, nil
}

func (i *issuer) Live(context.Context) error { return i.live }

func (i *issuer) Revoke(_ context.Context, keys []string) error {
	i.mu.Lock()
	i.revoked = append(i.revoked, keys)
	n := len(i.revoked)
	fn := i.revokeFn
	i.mu.Unlock()
	if fn != nil {
		return fn(n)
	}
	return nil
}

func (i *issuer) issuedKeys() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.issued...)
}

func (i *issuer) revokes() [][]string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([][]string(nil), i.revoked...)
}

func newJob(iss *issuer) mw.Job {
	return mw.Job{RunID: testRunID, Args: testArgs, Region: "ap-southeast-2",
		Files: map[string][]byte{"main.tf": []byte("terraform {}\n"), "modules/net/vpc.tf": []byte("# vpc\n")},
		CAPEM: []byte("-----CA-----\n"), Issue: iss.Issue, Live: iss.Live, Revoke: iss.Revoke}
}

func newLauncher(root string, h mw.Host, iss *issuer) *mw.Launcher {
	return &mw.Launcher{Root: root, Host: h, Now: func() time.Time {
		iss.mu.Lock()
		defer iss.mu.Unlock()
		return iss.now
	}, HandshakeTimeout: time.Minute, EmptyWait: time.Millisecond, RevokeTimeout: 5 * time.Second,
		RevokeRetry: time.Nanosecond}
}

// ctlConn is the worker's side of the control socket.
type ctlConn struct {
	c  net.Conn
	sc *bufio.Scanner
}

func dialCtl(dir string) (*ctlConn, error) {
	c, err := net.Dial("unix", filepath.Join(dir, mw.CtlSocket))
	if err != nil {
		return nil, err
	}
	return &ctlConn{c: c, sc: bufio.NewScanner(c)}, nil
}

func (c *ctlConn) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = c.c.Write(append(b, '\n'))
	return err
}

// hello sends the worker's hello and returns the daemon's request.
func (c *ctlConn) hello(id string) (mw.Request, error) {
	if err := c.send(mw.Hello{Version: mw.CtlVersion, RunID: id}); err != nil {
		return mw.Request{}, err
	}
	if !c.sc.Scan() {
		return mw.Request{}, errors.Join(io.EOF, c.sc.Err())
	}
	var req mw.Request
	return req, json.Unmarshal(c.sc.Bytes(), &req)
}

func (c *ctlConn) exit(code int, msg string) error {
	return c.send(mw.Event{Exit: &code, Error: msg})
}

func askCredentials(dir string) (mw.CredentialReply, error) {
	c, err := net.Dial("unix", filepath.Join(dir, mw.CredSocket))
	if err != nil {
		return mw.CredentialReply{}, err
	}
	defer func() { _ = c.Close() }()
	if err := json.NewEncoder(c).Encode(mw.CredentialRequest{Version: mw.Version}); err != nil {
		return mw.CredentialReply{}, err
	}
	var r mw.CredentialReply
	return r, json.NewDecoder(c).Decode(&r)
}

// relay asks the net socket for target and returns its first reply line.
func relay(dir, target string) (net.Conn, string, error) {
	c, err := net.Dial("unix", filepath.Join(dir, mw.NetSocket))
	if err != nil {
		return nil, "", err
	}
	if _, err := io.WriteString(c, target+"\n"); err != nil {
		_ = c.Close()
		return nil, "", err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return c, line, err
}

func echoServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func mode(t *testing.T, p string) os.FileMode {
	st, err := os.Stat(p)
	if !assert.NoError(t, err) {
		return 0
	}
	return st.Mode().Perm()
}

// A run hands the worker its command, a session through the credential socket
// and a relay to an endpoint of the run, then stops the unit and revokes.
func TestRunServesTheWorkerAndRevokesItsSession(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{now: time.Unix(1_800_000_000, 0)}
	endpoint, other := echoServer(t), echoServer(t)
	job := newJob(iss)
	job.Endpoints = []string{endpoint}
	var lines []string
	job.Line = func(l string) { lines = append(lines, l) }

	h.worker = func(dir string) {
		assert.Equal(t, os.FileMode(0o711), mode(t, dir))
		assert.Equal(t, os.FileMode(0o700), mode(t, root))
		for _, s := range []string{mw.CtlSocket, mw.CredSocket, mw.NetSocket} {
			assert.Equal(t, os.FileMode(0o666), mode(t, filepath.Join(dir, s)), s)
		}
		assert.Equal(t, os.FileMode(0o644), mode(t, filepath.Join(dir, mw.ProjectDir, "modules/net/vpc.tf")))
		assert.Equal(t, os.FileMode(0o755), mode(t, filepath.Join(dir, mw.ProjectDir, "modules")))
		body, err := os.ReadFile(filepath.Join(dir, mw.CAFile))
		assert.NoError(t, err)
		assert.Equal(t, "-----CA-----\n", string(body))

		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = ctl.c.Close() }()
		req, err := ctl.hello(testRunID)
		assert.NoError(t, err)
		assert.Equal(t, testArgs, req.Args)
		assert.Equal(t, "ap-southeast-2", req.Region)

		cred, err := askCredentials(dir)
		assert.NoError(t, err)
		assert.Empty(t, cred.Error)
		assert.Equal(t, "ASIATESTSESSION0", cred.AccessKeyID)
		assert.Equal(t, "token-ASIATESTSESSION0", cred.SessionToken)
		assert.Equal(t, iss.now.Add(10*time.Minute).UTC().Format(time.RFC3339), cred.Expiration,
			"the worker asks again five minutes before the session ends")

		c, line, err := relay(dir, endpoint)
		if assert.NoError(t, err) && assert.Equal(t, "OK\n", line) {
			_, _ = io.WriteString(c, "ping")
			buf := make([]byte, 4)
			_, err = io.ReadFull(c, buf)
			assert.NoError(t, err)
			assert.Equal(t, "ping", string(buf))
			_ = c.Close()
		}
		for _, target := range []string{other, "169.254.169.254:80", "localhost" + endpoint[len("127.0.0.1"):]} {
			c, line, err := relay(dir, target)
			assert.NoError(t, err)
			assert.Equal(t, "ERR the target is not an endpoint of this run\n", line, "the relay refuses %s", target)
			if c != nil {
				_ = c.Close()
			}
		}

		assert.NoError(t, ctl.send(mw.Event{Line: `{"@message":"Plan: 1 to add"}`}))
		assert.NoError(t, ctl.exit(0, ""))
	}

	_, err := newLauncher(root, h, iss).Run(t.Context(), job)
	h.done()

	require.NoError(t, err)
	assert.Equal(t, []string{`{"@message":"Plan: 1 to add"}`}, lines)
	assert.Equal(t, [][]string{{"ASIATESTSESSION0"}}, iss.revokes(), "the stop revokes the key issued to the run")
	assert.NoDirExists(t, filepath.Join(root, testRunID))
	assert.Equal(t, []string{"start " + testRunID, "stop " + testRunID, "populated false"}, h.log())
}

// A worker that reports a failed command fails the run with its error.
func TestRunReturnsTheWorkerError(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{}
	h.worker = func(dir string) {
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		_, err = ctl.hello(testRunID)
		assert.NoError(t, err)
		assert.NoError(t, ctl.exit(1, "tofu plan: exit status 1: Error: provider refused"))
	}

	_, err := newLauncher(root, h, iss).Run(t.Context(), newJob(iss))
	h.done()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider refused")
	assert.Empty(t, iss.revokes(), "no session was issued, so there is nothing to revoke")
}

// Only a live process of the run's own unit is served: its UID, a member of
// its cgroup and, on the control socket, its main process.
func TestRunRefusesAPeerOutsideTheUnit(t *testing.T) {
	for name, tc := range map[string]struct {
		unit     func(*mw.Unit)
		procs    string
		credOK   bool
		helloOK  bool
		issueRan bool
	}{
		"another UID":  {unit: func(u *mw.Unit) { u.UID++ }},
		"an unset UID": {unit: func(u *mw.Unit) { u.UID = -1 }},
		"a process of the unit that is not its main process": {
			unit: func(u *mw.Unit) { u.MainPID++ }, credOK: true, issueRan: true},
		"a process outside the cgroup": {procs: "1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := shortRoot(t)
			h := newFakeHost(t, root)
			if tc.unit != nil {
				tc.unit(&h.unit)
			}
			h.procs = tc.procs
			iss := &issuer{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var credErr string
			var helloErr error
			h.worker = func(dir string) {
				defer cancel()
				cred, err := askCredentials(dir)
				assert.NoError(t, err)
				credErr = cred.Error
				ctl, err := dialCtl(dir)
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = ctl.c.Close() }()
				_, helloErr = ctl.hello(testRunID)
			}

			_, err := newLauncher(root, h, iss).Run(ctx, newJob(iss))
			h.done()

			require.Error(t, err)
			assert.Equal(t, tc.credOK, credErr == "", "credential reply error %q", credErr)
			assert.Equal(t, tc.helloOK, helloErr == nil, "control hello error %v", helloErr)
			assert.Equal(t, tc.issueRan, len(iss.issuedKeys()) > 0)
		})
	}
}

// The stop closes the sockets, stops the unit and proves its cgroup empty
// before it revokes. A failed revoke is retried and then reported as such.
func TestStopRevokesOnlyAfterTheUnitIsEmpty(t *testing.T) {
	for name, tc := range map[string]struct {
		keepPopulated bool
		revoke        func(n int) error
		wantErr       []error
		wantRevokes   int
	}{
		"a clean stop":                     {wantRevokes: 1},
		"a revoke that works at the third": {revoke: func(n int) error { return failUntil(n, 3) }, wantRevokes: 3},
		"a revoke that never works": {revoke: func(int) error { return errors.New("kv down") },
			wantErr: []error{run.ErrRevokeFailed}},
		"a process left in the cgroup": {keepPopulated: true, wantErr: []error{run.ErrWorkersRemain}, wantRevokes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			root := shortRoot(t)
			h := newFakeHost(t, root)
			h.keepPopulated = tc.keepPopulated
			iss := &issuer{now: time.Unix(1_800_000_000, 0)}
			var dialMu sync.Mutex
			var dialAtRevoke []error
			iss.revokeFn = func(n int) error {
				h.record("revoke")
				_, err := net.Dial("unix", filepath.Join(root, testRunID, mw.CredSocket))
				dialMu.Lock()
				dialAtRevoke = append(dialAtRevoke, err)
				dialMu.Unlock()
				if tc.revoke != nil {
					return tc.revoke(n)
				}
				return nil
			}
			h.worker = func(dir string) {
				ctl, err := dialCtl(dir)
				if !assert.NoError(t, err) {
					return
				}
				_, err = ctl.hello(testRunID)
				assert.NoError(t, err)
				_, err = askCredentials(dir)
				assert.NoError(t, err)
				assert.NoError(t, ctl.exit(0, ""))
			}
			l := newLauncher(root, h, iss)
			if tc.wantRevokes == 0 {
				l.RevokeTimeout = 50 * time.Millisecond
			}

			res, err := l.Run(t.Context(), newJob(iss))
			h.done()

			for _, want := range tc.wantErr {
				require.ErrorIs(t, err, want)
			}
			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
			}
			if len(tc.wantErr) == 0 {
				require.NotNil(t, res.Stop, "a proven stop has a receipt")
				sum := sha256.Sum256([]byte("ASIATESTSESSION0"))
				assert.Equal(t, run.QuiescentReceipt{RunID: testRunID, ConnsJoined: true, UnitStopped: true,
					CgroupEmpty: true, Revoked: 1, KeysDigest: hex.EncodeToString(sum[:]), StoppedAt: 1_800_000_000_000}, *res.Stop)
			} else {
				assert.Nil(t, res.Stop, "a stop that is not proven has no receipt")
			}
			require.NotNil(t, res.Exit)
			assert.Equal(t, 0, *res.Exit)
			if err != nil {
				assert.NotContains(t, err.Error(), "ASIATESTSESSION0", "an error never names a key")
			}
			if tc.wantRevokes > 0 {
				assert.Len(t, iss.revokes(), tc.wantRevokes)
			} else {
				assert.NotEmpty(t, iss.revokes())
			}
			for _, keys := range iss.revokes() {
				assert.Equal(t, []string{"ASIATESTSESSION0"}, keys)
			}
			dialMu.Lock()
			defer dialMu.Unlock()
			for _, err := range dialAtRevoke {
				assert.Error(t, err, "the credential socket is closed before the revoke")
			}
			log := h.log()
			stop, revoke := indexOf(log, "stop "+testRunID), indexOf(log, "revoke")
			require.GreaterOrEqual(t, stop, 0)
			require.Greater(t, revoke, stop, "the unit stops before the revoke: %v", log)
			lastCheck := revoke - 1
			assert.Contains(t, log[lastCheck], "populated", "the cgroup check is the step before the revoke: %v", log)
		})
	}
}

func failUntil(n, ok int) error {
	if n < ok {
		return errors.New("kv busy")
	}
	return nil
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

// A refused credential request cancels the run, and nothing is issued.
func TestARefusedCredentialRequestStopsTheRun(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{live: errors.New("the account is sealed")}
	var reply mw.CredentialReply
	h.worker = func(dir string) {
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		_, err = ctl.hello(testRunID)
		assert.NoError(t, err)
		reply, err = askCredentials(dir)
		assert.NoError(t, err)
	}

	_, err := newLauncher(root, h, iss).Run(t.Context(), newJob(iss))
	h.done()

	require.ErrorIs(t, err, mw.ErrCredentialRefused)
	assert.NotEmpty(t, reply.Error)
	assert.Empty(t, reply.AccessKeyID)
	assert.Empty(t, iss.issuedKeys())
	assert.NotContains(t, reply.Error, "sealed", "the worker does not learn why")
}

// The run reuses its session until five minutes before it ends, and revokes
// every session it issued.
func TestTheRunRenewsItsSessionAndRevokesEachOne(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{now: time.Unix(1_800_000_000, 0)}
	var keys []string
	h.worker = func(dir string) {
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		_, err = ctl.hello(testRunID)
		assert.NoError(t, err)
		for _, at := range []time.Duration{0, 9 * time.Minute, 10 * time.Minute} {
			iss.mu.Lock()
			iss.now = time.Unix(1_800_000_000, 0).Add(at)
			iss.mu.Unlock()
			r, err := askCredentials(dir)
			assert.NoError(t, err)
			keys = append(keys, r.AccessKeyID)
		}
		assert.NoError(t, ctl.exit(0, ""))
	}

	_, err := newLauncher(root, h, iss).Run(t.Context(), newJob(iss))
	require.NoError(t, err)
	h.done()

	assert.Equal(t, []string{"ASIATESTSESSION0", "ASIATESTSESSION0", "ASIATESTSESSION1"}, keys)
	assert.Equal(t, [][]string{{"ASIATESTSESSION0", "ASIATESTSESSION1"}}, iss.revokes())
}

// A job that the worker must not run never starts a unit.
func TestRunRefusesABadJob(t *testing.T) {
	for name, edit := range map[string]func(*mw.Job){
		"a destroy":            func(j *mw.Job) { j.Args = []string{"destroy", "-auto-approve"} },
		"an extra flag":        func(j *mw.Job) { j.Args = append(append([]string(nil), testArgs...), "-var=x=1") },
		"a run ID with a path": func(j *mw.Job) { j.RunID = "../0123456789abc" },
		"a file outside":       func(j *mw.Job) { j.Files = map[string][]byte{"../x.tf": nil} },
		"no revoke":            func(j *mw.Job) { j.Revoke = nil },
	} {
		t.Run(name, func(t *testing.T) {
			root := shortRoot(t)
			h := newFakeHost(t, root)
			iss := &issuer{}
			job := newJob(iss)
			edit(&job)

			_, err := newLauncher(root, h, iss).Run(t.Context(), job)
			require.Error(t, err)
			assert.Empty(t, h.log())
		})
	}
}

// A run directory left by an earlier daemon is cleared before the worker sees it.
func TestRunClearsAStaleRunDirectory(t *testing.T) {
	root := shortRoot(t)
	stale := filepath.Join(root, testRunID, "in", "project", "old.tf")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte("old"), 0o644))
	h := newFakeHost(t, root)
	iss := &issuer{}
	h.worker = func(dir string) {
		assert.NoFileExists(t, stale)
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		_, err = ctl.hello(testRunID)
		assert.NoError(t, err)
		assert.NoError(t, ctl.exit(0, ""))
	}

	_, err := newLauncher(root, h, iss).Run(t.Context(), newJob(iss))
	require.NoError(t, err)
}

// The run keeps the state that the worker returned only when its chunks are
// within their bounds and match their end. Any other state is dropped.
func TestTheLauncherKeepsOnlyAVerifiedState(t *testing.T) {
	state := bytes.Repeat([]byte("s"), mw.MaxStateChunk+10)
	sum := sha256.Sum256(state)
	digest := hex.EncodeToString(sum[:])
	plan := hex.EncodeToString(bytes.Repeat([]byte{0xab}, 32))
	good := func() ([][]byte, mw.StateEnd) {
		return [][]byte{state[:mw.MaxStateChunk], state[mw.MaxStateChunk:]},
			mw.StateEnd{Size: int64(len(state)), SHA256: digest, Lock: []byte("lock"), PlanDigest: plan}
	}
	for name, tc := range map[string]struct {
		mutate func(chunks [][]byte, end mw.StateEnd) ([][]byte, mw.StateEnd)
		keep   bool
	}{
		"a verified state": {mutate: func(c [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) { return c, e }, keep: true},
		"a chunk over its bound": {mutate: func(_ [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) {
			return [][]byte{state}, e
		}},
		"another digest": {mutate: func(c [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) {
			e.SHA256 = plan
			return c, e
		}},
		"another size": {mutate: func(c [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) {
			e.Size--
			return c, e
		}},
		"a missing chunk": {mutate: func(c [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) { return c[:1], e }},
		"a lock over its bound": {mutate: func(c [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) {
			e.Lock = bytes.Repeat([]byte("l"), run.MaxLockBytes+1)
			return c, e
		}},
		"a bad plan digest": {mutate: func(c [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) {
			e.PlanDigest = "ABC"
			return c, e
		}},
		"a state over its bound": {mutate: func(_ [][]byte, e mw.StateEnd) ([][]byte, mw.StateEnd) {
			chunk := bytes.Repeat([]byte("s"), mw.MaxStateChunk)
			var c [][]byte
			for range run.MaxStateBytes/mw.MaxStateChunk + 1 {
				c = append(c, chunk)
			}
			return c, e
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := shortRoot(t)
			h := newFakeHost(t, root)
			iss := &issuer{}
			job := newJob(iss)
			job.PlanDigest = plan
			chunks, end := tc.mutate(good())
			h.worker = func(dir string) {
				ctl, err := dialCtl(dir)
				if !assert.NoError(t, err) {
					return
				}
				req, err := ctl.hello(testRunID)
				assert.NoError(t, err)
				assert.Equal(t, plan, req.PlanDigest)
				assert.Equal(t, mw.CtlVersion, req.Version)
				for _, c := range chunks {
					assert.NoError(t, ctl.send(mw.Event{StateChunk: c}))
				}
				assert.NoError(t, ctl.send(mw.Event{StateEnd: &end}))
				assert.NoError(t, ctl.exit(0, ""))
			}

			res, err := newLauncher(root, h, iss).Run(t.Context(), job)
			h.done()

			require.NoError(t, err)
			require.NotNil(t, res.Stop)
			if !tc.keep {
				assert.Nil(t, res.State)
				assert.Nil(t, res.Lock)
				assert.Empty(t, res.PlanDigest)
				return
			}
			assert.Equal(t, state, res.State)
			assert.Equal(t, []byte("lock"), res.Lock)
			assert.Equal(t, plan, res.PlanDigest)
		})
	}
}

// A worker of the first control version is refused before it gets a command.
func TestTheLauncherRefusesAnOldWorker(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{}
	h.worker = func(dir string) {
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		assert.NoError(t, ctl.send(mw.Hello{Version: 1, RunID: testRunID}))
		assert.False(t, ctl.sc.Scan(), "no command for an old worker")
	}

	res, err := newLauncher(root, h, iss).Run(t.Context(), newJob(iss))
	h.done()

	require.Error(t, err)
	assert.Nil(t, res.Exit)
	assert.Nil(t, res.State)
}

// An init with a state puts the state beside the project and names its
// digest in the request. Only init takes a state, and no project file is a
// state.
func TestRunSendsTheStateOnlyIntoInit(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{}
	state := []byte(`{"version":4}`)
	job := newJob(iss)
	job.Args, job.State = []string{"init", "-input=false", "-no-color", "-json"}, state
	var req mw.Request
	h.worker = func(dir string) {
		body, err := os.ReadFile(filepath.Join(dir, mw.StateIn))
		assert.NoError(t, err)
		assert.Equal(t, state, body)
		assert.Equal(t, os.FileMode(0o644), mode(t, filepath.Join(dir, mw.StateIn)))
		assert.NoFileExists(t, filepath.Join(dir, mw.ProjectDir, mw.StateFile))
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = ctl.c.Close() }()
		req, err = ctl.hello(testRunID)
		assert.NoError(t, err)
		assert.NoError(t, ctl.exit(0, ""))
	}

	_, err := newLauncher(root, h, iss).Run(t.Context(), job)
	h.done()
	require.NoError(t, err)
	sum := sha256.Sum256(state)
	assert.Equal(t, hex.EncodeToString(sum[:]), req.StateDigest)

	for name, change := range map[string]func(j *mw.Job){
		"a state with a plan": func(j *mw.Job) { j.Args = testArgs },
		"a state over the bound": func(j *mw.Job) {
			j.Args = []string{"init", "-input=false", "-no-color", "-json"}
			j.State = make([]byte, run.MaxStateBytes+1)
		},
		"a project state":        func(j *mw.Job) { j.State, j.Files = nil, map[string][]byte{mw.StateFile: state} },
		"a project state in dir": func(j *mw.Job) { j.State, j.Files = nil, map[string][]byte{"m/" + mw.StateFile: state} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t, root)
			j := newJob(iss)
			j.State = state
			change(&j)
			_, err := newLauncher(root, h, iss).Run(t.Context(), j)
			require.Error(t, err)
			assert.Empty(t, h.log(), "no worker starts")
		})
	}
}
