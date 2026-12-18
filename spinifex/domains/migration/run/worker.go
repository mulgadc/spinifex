package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

// Limits on the project that a run hands to a worker.
const (
	WorkerMaxFiles = 1024
	WorkerMaxBytes = 64 << 20
)

// workerCommands are the only OpenTofu commands a worker runs, with their fixed flags.
var workerCommands = [][]string{
	{"init", "-input=false", "-no-color", "-json"},
	{"plan", "-input=false", "-no-color", "-json", "-out=tfplan"},
	{"apply", "-input=false", "-no-color", "-json", "tfplan"},
}

// ValidWorkerArgs reports whether args is one of the commands a worker runs.
func ValidWorkerArgs(args []string) bool {
	for _, c := range workerCommands {
		if slices.Equal(c, args) {
			return true
		}
	}
	return false
}

// WorkerJob is one OpenTofu command for an isolated worker.
type WorkerJob struct {
	Args   []string
	Region string
	// Files is the project, by slash-separated path relative to the project.
	Files map[string][]byte
	Line  func(string)
}

// Worker runs one OpenTofu command in an isolated worker with the run's
// role session. It returns ErrWorkersRemain or ErrRevokeFailed when the
// worker's stop is not proven.
type Worker interface {
	RunWorker(ctx context.Context, job WorkerJob) error
}

// WorkerRunner is the Runner that runs OpenTofu in a worker. The worker gets
// its credentials from the daemon, never from the environment.
type WorkerRunner struct {
	Worker Worker
	Region string
}

var _ Runner = (*WorkerRunner)(nil)

// workerSecretEnv are the variables that would hand the worker a credential.
var workerSecretEnv = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"}

// Run sends the project in dir and the command to the worker. The worker
// builds its own environment, so env only proves that no credential is passed.
func (w *WorkerRunner) Run(ctx context.Context, dir string, env []string, line func(string), args ...string) error {
	if !ValidWorkerArgs(args) {
		return fmt.Errorf("the worker does not run the OpenTofu command %q", strings.Join(args, " "))
	}
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); slices.Contains(workerSecretEnv, k) {
			return fmt.Errorf("the worker gets no credential through the environment, but %s is set", k)
		}
	}
	files, err := readWorkerProject(dir)
	if err != nil {
		return err
	}
	return w.Worker.RunWorker(ctx, WorkerJob{Args: args, Region: w.Region, Files: files, Line: line})
}

// readWorkerProject reads the regular files under dir, without the provider
// cache. A link or another special file is refused.
func readWorkerProject(dir string) (map[string][]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("read the project for the worker: %w", err)
	}
	defer func() { _ = root.Close() }()
	files := map[string][]byte{}
	total := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".terraform" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("project file %s is not a regular file", p)
		}
		if len(files) >= WorkerMaxFiles {
			return fmt.Errorf("the project has more than %d files", WorkerMaxFiles)
		}
		b, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		if total += len(b); total > WorkerMaxBytes {
			return fmt.Errorf("the project has more than %d bytes", WorkerMaxBytes)
		}
		files[p] = b
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the project for the worker: %w", err)
	}
	return files, nil
}

// WorkerEndpoints returns the host:port of each endpoint, which are the only
// addresses the worker's relay may dial.
func WorkerEndpoints(e generate.Endpoints) ([]string, error) {
	var out []string
	for _, raw := range []string{e.EC2, e.ELBv2, e.IAM, e.STS, e.S3} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return nil, errors.New("a migration endpoint is not an https URL")
		}
		port := u.Port()
		if port == "" {
			port = "443"
		}
		hp := net.JoinHostPort(u.Hostname(), port)
		if !slices.Contains(out, hp) {
			out = append(out, hp)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no migration endpoint is configured")
	}
	return out, nil
}
