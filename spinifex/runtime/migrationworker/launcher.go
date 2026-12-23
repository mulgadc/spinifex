package migrationworker

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
)

// ErrCredentialRefused means the run refused a credential request because its
// claim, its account or its role refused. The run then stops.
var ErrCredentialRefused = errors.New("the migration run refused a credential request")

// renewBefore is how long before a session ends the worker is told to ask again.
const renewBefore = 5 * time.Minute

const (
	handshakeTimeout = 30 * time.Second
	ioTimeout        = 10 * time.Second
	maxMessage       = 4 << 20
)

// Launcher runs one OpenTofu command at a time per run in a worker unit.
type Launcher struct {
	// Root holds the per-run directories. Empty means HostRoot.
	Root string
	Host Host
	// Dial opens a relayed connection. Nil uses a net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Now is the clock of the session cache. Nil means time.Now.
	Now func() time.Time
	// Shorter bounds for tests. Zero means the package constant.
	HandshakeTimeout, EmptyWait, RevokeTimeout, RevokeRetry time.Duration
}

// Job is one OpenTofu command of a run.
type Job struct {
	RunID  string
	Args   []string
	Region string
	// Files is the OpenTofu project, by path relative to the project.
	Files map[string][]byte
	CAPEM []byte
	// Endpoints are the host:port values the relay may dial.
	Endpoints []string
	// Issue mints a new session of the run's role. Its key is revoked at stop.
	Issue func(ctx context.Context) (aws.Credentials, error)
	// Live checks that the run still holds its claim and its account is not sealed.
	Live func(ctx context.Context) error
	// Revoke deletes the sessions of the given keys; a key already gone counts as revoked.
	Revoke func(ctx context.Context, accessKeyIDs []string) error
	// Line gets each output line of OpenTofu.
	Line func(line string)
	// PlanDigest is the sha256 of the plan file that an apply must run.
	PlanDigest string
	// State is a checkpoint state that init installs before it runs.
	State []byte
}

func (j *Job) validate() error {
	switch {
	case !ValidRunID(j.RunID):
		return errors.New("invalid run ID")
	case !ValidArgs(j.Args):
		return fmt.Errorf("the worker does not run the OpenTofu command %q", strings.Join(j.Args, " "))
	case j.Issue == nil || j.Live == nil || j.Revoke == nil:
		return errors.New("a worker job needs Issue, Live and Revoke")
	case len(j.State) > 0 && j.Args[0] != "init":
		return errors.New("only init installs a state")
	case len(j.State) > run.MaxStateBytes:
		return fmt.Errorf("the state has %d bytes, more than %d", len(j.State), run.MaxStateBytes)
	case len(j.Files) > MaxProjectFiles:
		return fmt.Errorf("the project has %d files, more than %d", len(j.Files), MaxProjectFiles)
	}
	total := 0
	for name, body := range j.Files {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("project file %q is outside the project", name)
		}
		if filepath.Base(name) == StateFile {
			return fmt.Errorf("project file %q is a state; only init installs a state", name)
		}
		total += len(body)
	}
	if total > MaxProjectBytes {
		return fmt.Errorf("the project has %d bytes, more than %d", total, MaxProjectBytes)
	}
	return nil
}

func (l *Launcher) root() string {
	if l.Root != "" {
		return l.Root
	}
	return HostRoot
}

func orDefault(v, d time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return d
}

// Run runs the job's command in its worker unit and stops the unit. It returns
// nil only when OpenTofu exited 0, the unit's cgroup is empty and every session
// of the run is revoked. A failed revoke returns run.ErrRevokeFailed. The
// result has a stop receipt only when the stop was proven.
func (l *Launcher) Run(ctx context.Context, job Job) (run.WorkerResult, error) {
	if err := job.validate(); err != nil {
		return run.WorkerResult{}, err
	}
	dir := filepath.Join(l.root(), job.RunID)
	if err := l.prepare(dir, job); err != nil {
		_ = os.RemoveAll(dir)
		return run.WorkerResult{}, err
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r := &runState{l: l, job: job, dir: dir, base: ctx, ctx: runCtx, cancel: cancel,
		conns: map[net.Conn]struct{}{}, done: make(chan struct{})}
	if err := r.listen(); err != nil {
		r.closeListeners()
		_ = os.RemoveAll(dir)
		return run.WorkerResult{}, err
	}

	var runErr error
	startCtx, startCancel := context.WithTimeout(runCtx, handshakeTimeout+HelperSlack)
	err := l.Host.Start(startCtx, job.RunID)
	startCancel()
	if err != nil {
		runErr = fmt.Errorf("start the migration worker: %w", err)
	} else if u, err := l.Host.Unit(runCtx, job.RunID); err != nil {
		runErr = fmt.Errorf("read the migration worker unit: %w", err)
	} else {
		r.setUnit(u)
		r.serve()
		runErr = r.wait()
	}
	keys, stopErr := r.stop()
	return r.result(keys, stopErr), errors.Join(runErr, stopErr)
}

// result is what the run returned. The receipt counts and digests the
// revoked keys but never holds them.
func (r *runState) result(keys []string, stopErr error) run.WorkerResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := run.WorkerResult{Exit: r.exit, State: r.state, Lock: r.lock, PlanDigest: r.planDigest}
	if stopErr != nil {
		return res
	}
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	res.Stop = &run.QuiescentReceipt{RunID: r.job.RunID, ConnsJoined: true, UnitStopped: true, CgroupEmpty: true,
		Revoked: len(keys), KeysDigest: hex.EncodeToString(sum[:]), StoppedAt: r.now().UnixMilli()}
	return res
}

// prepare makes the run directory with the project and the CA. The worker
// reads it through a read-only bind; other host users cannot reach the parent.
func (l *Launcher) prepare(dir string, job Job) error {
	if err := os.MkdirAll(l.root(), 0o700); err != nil {
		return fmt.Errorf("worker directory: %w", err)
	}
	if err := os.Chmod(l.root(), 0o700); err != nil { //nolint:gosec // a directory: 0700 keeps other host users out
		return fmt.Errorf("worker directory: %w", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear the run directory: %w", err)
	}
	if err := os.Mkdir(dir, 0o711); err != nil { //nolint:gosec // the worker's dynamic UID must traverse the run directory
		return fmt.Errorf("run directory: %w", err)
	}
	if err := os.Chmod(dir, 0o711); err != nil { //nolint:gosec // the worker's dynamic UID must traverse the run directory
		return fmt.Errorf("run directory: %w", err)
	}
	write := func(rel string, body []byte) error {
		p := filepath.Join(dir, rel)
		if err := mkdirAll(dir, filepath.Dir(rel)); err != nil {
			return err
		}
		if err := os.WriteFile(p, body, 0o644); err != nil { //nolint:gosec // the worker's dynamic UID reads the project and the CA
			return err
		}
		return os.Chmod(p, 0o644) //nolint:gosec // the worker's dynamic UID reads the project and the CA
	}
	if err := mkdirAll(dir, ProjectDir); err != nil {
		return fmt.Errorf("project directory: %w", err)
	}
	for name, body := range job.Files {
		if err := write(filepath.Join(ProjectDir, name), body); err != nil {
			return fmt.Errorf("write project file %s: %w", name, err)
		}
	}
	if err := write(CAFile, job.CAPEM); err != nil {
		return fmt.Errorf("write the cluster CA: %w", err)
	}
	if len(job.State) > 0 {
		if err := write(StateIn, job.State); err != nil {
			return fmt.Errorf("write the state: %w", err)
		}
	}
	return nil
}

// mkdirAll makes rel under dir with mode 0755 at each level, whatever the umask.
func mkdirAll(dir, rel string) error {
	p := dir
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) { //nolint:gosec // the worker's dynamic UID reads the project
			return err
		}
		if err := os.Chmod(p, 0o755); err != nil { //nolint:gosec // the worker's dynamic UID reads the project
			return err
		}
	}
	return nil
}

// Clean removes the private state of a stopped run. An older helper refuses
// the verb, so the state and its marker stay.
func (l *Launcher) Clean(ctx context.Context, runID string) error {
	ctx, cancel := context.WithTimeout(ctx, UnitStopTimeout+HelperSlack)
	defer cancel()
	return l.Host.Clean(ctx, runID)
}

// Cleanup stops the worker units and removes the run directories that a
// daemon which ended without stopping them left behind. Their sessions are
// revoked by the run's recovery, by label.
func (l *Launcher) Cleanup(ctx context.Context) error {
	ids, err := l.Host.Running(ctx)
	if err != nil {
		return fmt.Errorf("list migration worker units: %w", err)
	}
	var errs []error
	for _, id := range ids {
		sctx, cancel := context.WithTimeout(ctx, UnitStopTimeout+HelperSlack)
		if err := l.Host.Stop(sctx, id); err != nil {
			errs = append(errs, fmt.Errorf("stop migration worker %s: %w", id, err))
		}
		cancel()
	}
	entries, err := os.ReadDir(l.root())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(append(errs, err)...)
	}
	for _, e := range entries {
		if ValidRunID(e.Name()) {
			errs = append(errs, os.RemoveAll(filepath.Join(l.root(), e.Name())))
		}
	}
	return errors.Join(errs...)
}

// runState is one Run: its sockets, the unit's identity and the sessions issued.
type runState struct {
	l      *Launcher
	job    Job
	dir    string
	base   context.Context
	ctx    context.Context
	cancel context.CancelCauseFunc

	lns  []*net.UnixListener
	wg   sync.WaitGroup
	done chan struct{}
	once sync.Once

	credMu sync.Mutex
	cred   aws.Credentials

	mu        sync.Mutex
	unit      Unit
	known     bool
	stopping  bool
	handshook bool
	exit      *int
	exitErr   string
	keys      []string
	// The state, the lock file and the plan digest that the worker returned.
	state      []byte
	lock       []byte
	planDigest string
	conns      map[net.Conn]struct{}
}

func (r *runState) listen() error {
	for _, name := range []string{CtlSocket, CredSocket, NetSocket} {
		p := filepath.Join(r.dir, name)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: p, Net: "unix"})
		if err != nil {
			return fmt.Errorf("listen on %s: %w", name, err)
		}
		r.lns = append(r.lns, ln)
		// Any UID may connect; the peer check decides who is served.
		if err := os.Chmod(p, 0o666); err != nil { //nolint:gosec // the peer check, not the mode, decides who is served
			return fmt.Errorf("socket mode of %s: %w", name, err)
		}
	}
	return nil
}

func (r *runState) closeListeners() {
	for _, ln := range r.lns {
		_ = ln.Close()
	}
}

func (r *runState) setUnit(u Unit) {
	r.mu.Lock()
	r.unit, r.known = u, true
	r.mu.Unlock()
}

func (r *runState) serve() {
	handlers := []func(net.Conn){r.serveCtl, r.serveCred, r.serveNet}
	for i, ln := range r.lns {
		h := handlers[i]
		r.wg.Go(func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				if !r.track(c) {
					_ = c.Close()
					continue
				}
				r.wg.Go(func() {
					defer r.untrack(c)
					h(c)
				})
			}
		})
	}
}

// track records an open connection so a stop can close it. It refuses once
// the run is stopping.
func (r *runState) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping {
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

func (r *runState) untrack(c net.Conn) {
	_ = c.Close()
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

func (r *runState) finish() { r.once.Do(func() { close(r.done) }) }

// wait returns when OpenTofu reported its exit, the control connection
// ended, the run was cancelled or the worker never said hello.
func (r *runState) wait() error {
	hello := time.NewTimer(orDefault(r.l.HandshakeTimeout, handshakeTimeout))
	defer hello.Stop()
	for {
		select {
		case <-r.done:
			r.mu.Lock()
			exit, msg := r.exit, r.exitErr
			r.mu.Unlock()
			switch {
			case exit == nil:
				return errors.New("the migration worker ended without an exit report")
			case *exit != 0:
				return fmt.Errorf("worker exit status %d: %s", *exit, msg)
			}
			return nil
		case <-r.ctx.Done():
			return context.Cause(r.ctx)
		case <-hello.C:
			r.mu.Lock()
			ok := r.handshook
			r.mu.Unlock()
			if !ok {
				return errors.New("the migration worker did not connect to its control socket")
			}
		}
	}
}

// stop refuses new requests, stops the unit, proves its cgroup empty and then
// revokes every session issued to the run. It always revokes, even when a
// process remains, but only a nil result is a clean stop.
func (r *runState) stop() ([]string, error) {
	r.mu.Lock()
	r.stopping = true
	conns := make([]net.Conn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	r.closeListeners()
	for _, c := range conns {
		_ = c.Close()
	}
	r.cancel(errors.New("the migration worker is stopping"))
	// A credential request in flight records its key before the revoke reads them.
	r.wg.Wait()

	base := context.WithoutCancel(r.base)
	var errs []error
	stopCtx, cancel := context.WithTimeout(base, UnitStopTimeout+HelperSlack)
	if err := r.l.Host.Stop(stopCtx, r.job.RunID); err != nil {
		errs = append(errs, fmt.Errorf("stop the migration worker unit: %w", err))
	}
	cancel()
	if err := r.awaitEmpty(); err != nil {
		errs = append(errs, err)
	}
	r.mu.Lock()
	keys := slices.Clone(r.keys)
	r.mu.Unlock()
	if err := r.revoke(base, keys); err != nil {
		errs = append(errs, fmt.Errorf("%w: %w", run.ErrRevokeFailed, err))
	}
	if err := os.RemoveAll(r.dir); err != nil {
		slog.Warn("migration worker: remove the run directory", "runId", r.job.RunID, "err", err)
	}
	return keys, errors.Join(errs...)
}

func (r *runState) cgroup() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known && r.unit.ControlGroup != "" {
		return r.unit.ControlGroup
	}
	return "/spinifex.slice/spinifex-system.slice/" + UnitName(r.job.RunID)
}

// awaitEmpty polls the unit's cgroup until no process is left in it.
func (r *runState) awaitEmpty() error {
	cg := r.cgroup()
	wait := orDefault(r.l.EmptyWait, EmptyWait)
	deadline := time.Now().Add(wait)
	tick := min(100*time.Millisecond, wait)
	var last error
	for {
		populated, err := r.l.Host.Populated(cg)
		if err == nil && !populated {
			return nil
		}
		last = err
		if !time.Now().Before(deadline) {
			if last != nil {
				return fmt.Errorf("%w: control group %s: %w", run.ErrWorkersRemain, cg, last)
			}
			return fmt.Errorf("%w: control group %s", run.ErrWorkersRemain, cg)
		}
		t := time.NewTimer(tick)
		<-t.C
	}
}

// revoke deletes the run's sessions and tries again within RevokeTimeout. It
// returns at its bound even when the issuer does not.
func (r *runState) revoke(base context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(base, orDefault(r.l.RevokeTimeout, RevokeTimeout))
	defer cancel()
	retry := orDefault(r.l.RevokeRetry, 500*time.Millisecond)
	for {
		done := make(chan error, 1)
		go func() { done <- r.job.Revoke(ctx, keys) }()
		var err error
		select {
		case err = <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		t := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			t.Stop()
			return errors.Join(err, ctx.Err())
		case <-t.C:
		}
	}
}

// serveCtl hands the worker its command and reads its output and exit.
func (r *runState) serveCtl(c net.Conn) {
	if err := r.admit(c, true); err != nil {
		r.refused(CtlSocket, err)
		return
	}
	r.mu.Lock()
	again := r.handshook
	r.handshook = true
	r.mu.Unlock()
	if again {
		r.refused(CtlSocket, errors.New("a second control connection"))
		return
	}
	defer r.finish()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), maxMessage)
	_ = c.SetReadDeadline(time.Now().Add(ioTimeout))
	var hello Hello
	if !sc.Scan() || json.Unmarshal(sc.Bytes(), &hello) != nil || hello.Version != CtlVersion || hello.RunID != r.job.RunID {
		r.refused(CtlSocket, errors.New("a bad hello"))
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	req := Request{Version: CtlVersion, Args: r.job.Args, Region: r.job.Region, PlanDigest: r.job.PlanDigest}
	if len(r.job.State) > 0 {
		sum := sha256.Sum256(r.job.State)
		req.StateDigest = hex.EncodeToString(sum[:])
	}
	if err := writeJSON(c, req); err != nil {
		return
	}
	var st stateReader
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev.StateChunk != nil {
			st.chunk(ev.StateChunk)
			continue
		}
		if ev.StateEnd != nil {
			if state, lock, plan, err := st.end(ev.StateEnd); err != nil {
				slog.Warn("migration worker: state dropped", "runId", r.job.RunID, "err", err)
			} else {
				r.mu.Lock()
				r.state, r.lock, r.planDigest = state, lock, plan
				r.mu.Unlock()
			}
			continue
		}
		if ev.Exit != nil {
			code, msg := *ev.Exit, ev.Error
			if len(msg) > MaxErrorBytes {
				msg = msg[:MaxErrorBytes]
			}
			r.mu.Lock()
			r.exit, r.exitErr = &code, msg
			r.mu.Unlock()
			return
		}
		if r.job.Line != nil {
			r.job.Line(ev.Line)
		}
	}
}

// serveCred answers one credential_process request with the run's session.
func (r *runState) serveCred(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(ioTimeout))
	var req CredentialRequest
	if err := json.NewDecoder(io.LimitReader(c, 4096)).Decode(&req); err != nil || req.Version != Version {
		_ = writeJSON(c, CredentialReply{Version: Version, Error: "a bad credential request"})
		return
	}
	if err := r.admit(c, false); err != nil {
		r.refused(CredSocket, err)
		_ = writeJSON(c, CredentialReply{Version: Version, Error: "the credential request was refused"})
		return
	}
	cred, err := r.credentials()
	if err != nil {
		_ = writeJSON(c, CredentialReply{Version: Version, Error: "the migration run refused the credential request"})
		if r.ctx.Err() == nil {
			r.cancel(fmt.Errorf("%w: %w", ErrCredentialRefused, err))
		}
		return
	}
	reply := CredentialReply{Version: Version, AccessKeyID: cred.AccessKeyID, SecretAccessKey: cred.SecretAccessKey,
		SessionToken: cred.SessionToken}
	if cred.CanExpire {
		reply.Expiration = cred.Expires.Add(-renewBefore).UTC().Format(time.RFC3339)
	}
	_ = writeJSON(c, reply)
}

func (r *runState) now() time.Time {
	if r.l.Now != nil {
		return r.l.Now()
	}
	return time.Now()
}

// credentials checks the run, then returns the cached session or issues a
// new one when the cached one is due for renewal.
func (r *runState) credentials() (aws.Credentials, error) {
	if err := r.job.Live(r.ctx); err != nil {
		return aws.Credentials{}, err
	}
	r.credMu.Lock()
	defer r.credMu.Unlock()
	if r.cred.AccessKeyID != "" && r.now().Before(r.cred.Expires.Add(-renewBefore)) {
		return r.cred, nil
	}
	c, err := r.job.Issue(r.ctx)
	if err != nil {
		return aws.Credentials{}, err
	}
	if c.AccessKeyID == "" {
		return aws.Credentials{}, errors.New("the issuer returned no access key")
	}
	r.mu.Lock()
	r.keys = append(r.keys, c.AccessKeyID)
	r.mu.Unlock()
	r.cred = c
	return c, nil
}

// serveNet relays one connection to the endpoint the worker names, when it
// is one of the run's endpoints. TLS stays end to end.
func (r *runState) serveNet(c net.Conn) {
	if err := r.admit(c, false); err != nil {
		r.refused(NetSocket, err)
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(ioTimeout))
	br := bufio.NewReaderSize(c, 512)
	line, err := br.ReadSlice('\n')
	if err != nil {
		return
	}
	target := strings.TrimSpace(string(line))
	if !slices.Contains(r.job.Endpoints, target) {
		slog.Warn("migration worker: relay refused", "runId", r.job.RunID, "target", target)
		_, _ = io.WriteString(c, "ERR the target is not an endpoint of this run\n")
		return
	}
	dial := r.l.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	dctx, cancel := context.WithTimeout(r.ctx, ioTimeout)
	up, err := dial(dctx, "tcp", target)
	cancel()
	if err != nil {
		_, _ = io.WriteString(c, "ERR the endpoint did not answer\n")
		return
	}
	if !r.track(up) {
		_ = up.Close()
		return
	}
	defer r.untrack(up)
	_ = c.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(c, "OK\n"); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(up, br)
		_ = up.Close()
	}()
	_, _ = io.Copy(c, up)
}

// stateReader collects the state chunks of one command. Any bad chunk drops
// the whole state.
type stateReader struct {
	buf    []byte
	bad    error
	closed bool
}

func (s *stateReader) chunk(b []byte) {
	switch {
	case s.bad != nil:
	case s.closed:
		s.bad = errors.New("a state chunk after the state end")
	case len(b) > MaxStateChunk:
		s.bad = fmt.Errorf("a state chunk of %d bytes, more than %d", len(b), MaxStateChunk)
	case len(s.buf)+len(b) > run.MaxStateBytes:
		s.bad, s.buf = fmt.Errorf("a state of more than %d bytes", run.MaxStateBytes), nil
	default:
		s.buf = append(s.buf, b...)
	}
}

// end checks the chunks against their end and returns the state, the lock
// file and the plan digest. A state of zero bytes is no state.
func (s *stateReader) end(e *StateEnd) ([]byte, []byte, string, error) {
	if s.closed {
		return nil, nil, "", errors.New("a second state end")
	}
	s.closed = true
	sum := sha256.Sum256(s.buf)
	switch {
	case s.bad != nil:
		return nil, nil, "", s.bad
	case e.Size != int64(len(s.buf)):
		return nil, nil, "", fmt.Errorf("the state has %d bytes, but its end says %d", len(s.buf), e.Size)
	case e.SHA256 != hex.EncodeToString(sum[:]):
		return nil, nil, "", errors.New("the state digest does not match its end")
	case len(e.Lock) > run.MaxLockBytes:
		return nil, nil, "", fmt.Errorf("a lock file of more than %d bytes", run.MaxLockBytes)
	case e.PlanDigest != "" && !validHex64(e.PlanDigest):
		return nil, nil, "", errors.New("a bad plan digest")
	}
	state := s.buf
	if len(state) == 0 {
		state = nil
	}
	return state, e.Lock, e.PlanDigest, nil
}

func validHex64(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func (r *runState) refused(socket string, err error) {
	slog.Warn("migration worker: connection refused", "runId", r.job.RunID, "socket", socket, "err", err)
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
