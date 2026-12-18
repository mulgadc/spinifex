// Package worker is the side of a migration worker that runs in its systemd
// unit: it takes one OpenTofu command from the daemon, runs it with no
// network and no credential of its own, and reports its output and exit.
package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	mw "github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
)

const (
	// MirrorDir is the provider mirror. OpenTofu installs providers only from it.
	MirrorDir = "/usr/local/share/spinifex/opentofu/providers"
	// ProxyAddr is the loopback CONNECT proxy inside the worker's network namespace.
	ProxyAddr = "127.0.0.1:3128"
	// CredentialCommand is the credential_process of the worker's AWS profile.
	CredentialCommand = "/usr/local/bin/spx migration worker credentials" //nolint:gosec // a command path, not a credential
	// Profile is the AWS profile that the provider uses.
	Profile = "spinifex-migration"
	// StopWait is how long OpenTofu has after SIGTERM, inside the unit's stop timeout.
	StopWait = 15 * time.Second
)

// TofuPaths are the only places the worker runs OpenTofu from.
var TofuPaths = []string{"/usr/local/bin/tofu", "/usr/bin/tofu"}

// Options are the paths of one worker. Tests change them.
type Options struct {
	// MountDir is the run's directory from the daemon. Empty means mw.MountDir.
	MountDir string
	// StateDir is the instance's private state directory. Empty means $STATE_DIRECTORY.
	StateDir string
	// ProxyAddr is where the CONNECT proxy listens. Empty means ProxyAddr.
	ProxyAddr string
	// TofuPaths are searched in order. Nil means TofuPaths.
	TofuPaths []string
	// Runner returns the runner of the tofu binary. Nil means run.ExecRunner.
	Runner func(tofu string) run.Runner
}

func (o *Options) defaults() error {
	if o.MountDir == "" {
		o.MountDir = mw.MountDir
	}
	if o.StateDir == "" {
		// systemd sets one path per StateDirectory= entry.
		o.StateDir, _, _ = strings.Cut(os.Getenv("STATE_DIRECTORY"), ":")
	}
	if o.StateDir == "" {
		return errors.New("the worker has no state directory: run it only from its systemd unit")
	}
	if o.ProxyAddr == "" {
		o.ProxyAddr = ProxyAddr
	}
	if o.TofuPaths == nil {
		o.TofuPaths = TofuPaths
	}
	if o.Runner == nil {
		o.Runner = func(tofu string) run.Runner { return &run.ExecRunner{Path: tofu, StopWait: StopWait} }
	}
	return nil
}

// FindTofu returns the first regular file in paths, or "". It never reads
// the environment, so the daemon's settings cannot pick the binary.
func FindTofu(paths []string) string {
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// CLIConfig is the OpenTofu CLI configuration: providers come only from the
// mirror, with no direct registry source.
func CLIConfig() string {
	return fmt.Sprintf(`disable_checkpoint = true

provider_installation {
  filesystem_mirror {
    path    = %q
    include = ["*/*/*"]
  }
}
`, MirrorDir)
}

// AWSConfig is the shared config file with the one profile the provider uses.
func AWSConfig(region string) string {
	return fmt.Sprintf("[profile %s]\ncredential_process = %s\nregion = %s\n", Profile, CredentialCommand, region)
}

// Env is the whole environment of OpenTofu. It holds no credential.
func Env(stateDir, mountDir, region, proxy string) []string {
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + stateDir,
		"AWS_CONFIG_FILE=" + filepath.Join(stateDir, "aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE=/dev/null",
		"AWS_PROFILE=" + Profile,
		"AWS_REGION=" + region,
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_CA_BUNDLE=" + filepath.Join(mountDir, mw.CAFile),
		"HTTPS_PROXY=http://" + proxy,
		"TF_CLI_CONFIG_FILE=" + filepath.Join(stateDir, "tofurc"),
		"TF_IN_AUTOMATION=1",
		"TF_INPUT=0",
		"CHECKPOINT_DISABLE=1",
	}
}

// ctl is the worker's control connection. Sends are serialised.
type ctl struct {
	mu sync.Mutex
	c  net.Conn
	sc *bufio.Scanner
}

func (c *ctl) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.c.Write(append(b, '\n'))
	return err
}

// Run takes the command from the daemon, runs OpenTofu and reports its exit.
// It returns an error only when it could not report one.
func Run(ctx context.Context, runID string, o Options) error {
	if !mw.ValidRunID(runID) {
		return errors.New("invalid run ID")
	}
	if err := o.defaults(); err != nil {
		return err
	}
	conn, err := net.Dial("unix", filepath.Join(o.MountDir, mw.CtlSocket))
	if err != nil {
		return fmt.Errorf("the daemon has no such run: %w", err)
	}
	defer func() { _ = conn.Close() }()
	c := &ctl{c: conn, sc: bufio.NewScanner(conn)}
	c.sc.Buffer(make([]byte, 64<<10), 1<<20)
	if err := c.send(mw.Hello{Version: mw.Version, RunID: runID}); err != nil {
		return err
	}
	if !c.sc.Scan() {
		return fmt.Errorf("the daemon sent no command: %w", errors.Join(io.ErrUnexpectedEOF, c.sc.Err()))
	}
	var req mw.Request
	if err := json.Unmarshal(c.sc.Bytes(), &req); err != nil || req.Version != mw.Version {
		return errors.New("the daemon sent a bad command")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The daemon closes the connection when it stops the run.
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		cancel()
	}()
	runErr := run1(ctx, c, req, o)
	code, msg := 0, ""
	if runErr != nil {
		code, msg = 1, runErr.Error()
	}
	return c.send(mw.Event{Exit: &code, Error: msg})
}

func run1(ctx context.Context, c *ctl, req mw.Request, o Options) error {
	if !run.ValidWorkerArgs(req.Args) {
		return fmt.Errorf("the worker does not run the OpenTofu command %q", strings.Join(req.Args, " "))
	}
	tofu := FindTofu(o.TofuPaths)
	if tofu == "" {
		return run.ErrNoTofu
	}
	project := filepath.Join(o.StateDir, "project")
	if err := copyProject(filepath.Join(o.MountDir, mw.ProjectDir), project); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(o.StateDir, "aws-config"), []byte(AWSConfig(req.Region)), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(o.StateDir, "tofurc"), []byte(CLIConfig()), 0o600); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", o.ProxyAddr)
	if err != nil {
		return fmt.Errorf("start the egress proxy: %w", err)
	}
	defer func() { _ = ln.Close() }()
	go func() { _ = ServeProxy(ln, filepath.Join(o.MountDir, mw.NetSocket)) }()
	line := func(l string) { _ = c.send(mw.Event{Line: l}) }
	return o.Runner(tofu).Run(ctx, project, Env(o.StateDir, o.MountDir, req.Region, ln.Addr().String()), line, req.Args...)
}

// copyProject copies the daemon's project into the state directory. Files
// already there, such as the provider cache and the plan, stay.
func copyProject(src, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	from, err := os.OpenRoot(src)
	if err != nil {
		return fmt.Errorf("copy the project: %w", err)
	}
	defer func() { _ = from.Close() }()
	to, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("copy the project: %w", err)
	}
	defer func() { _ = to.Close() }()
	err = fs.WalkDir(from.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return to.MkdirAll(p, 0o700)
		case !d.Type().IsRegular():
			return fmt.Errorf("project file %s is not a regular file", p)
		}
		b, err := from.ReadFile(p)
		if err != nil {
			return err
		}
		return to.WriteFile(p, b, 0o600)
	})
	if err != nil {
		return fmt.Errorf("copy the project: %w", err)
	}
	return nil
}
