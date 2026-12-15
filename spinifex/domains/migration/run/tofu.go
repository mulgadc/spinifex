package run

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Runner runs one OpenTofu command in dir and passes each output line to line.
type Runner interface {
	Run(ctx context.Context, dir string, env []string, line func(string), args ...string) error
}

// ErrNoTofu means no OpenTofu binary is installed on this node.
var ErrNoTofu = errors.New("OpenTofu is not installed on this node: install the tofu binary in /usr/local/bin or /usr/bin")

// ExecRunner runs the tofu binary.
type ExecRunner struct {
	// Path is the binary. Empty means search the usual places.
	Path string
	// StopWait is how long a cancelled run has to stop after SIGTERM, before SIGKILL. Zero means tofuStopWait.
	StopWait time.Duration
}

// tofuStopWait lets OpenTofu finish the resource that it is making and write its state after an interrupt.
const tofuStopWait = 100 * time.Second

var _ Runner = (*ExecRunner)(nil)

// FindTofu returns the tofu binary path, or "" when none is installed.
func FindTofu() string {
	if p := os.Getenv("SPINIFEX_MIGRATION_TOFU"); p != "" {
		return p
	}
	if p, err := exec.LookPath("tofu"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/local/bin/tofu", "/usr/bin/tofu"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// Run runs tofu with args.
func (r *ExecRunner) Run(ctx context.Context, dir string, env []string, line func(string), args ...string) error {
	path := r.Path
	if path == "" {
		path = FindTofu()
	}
	if path == "" {
		return ErrNoTofu
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = cmp.Or(r.StopWait, tofuStopWait)
	cmd.Dir = dir
	cmd.Env = env
	// Writers, not pipes: Wait then bounds the copy by WaitDelay, so a
	// descendant that keeps the output open cannot stall the stop.
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	cmd.Stdout, cmd.Stderr = outW, errW
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start tofu: %w", err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var tail []string
	var scanErr error
	read := func(rd io.Reader, keep bool) {
		defer wg.Done()
		sc := bufio.NewScanner(rd)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			mu.Lock()
			line(sc.Text())
			if keep {
				tail = append(tail, sc.Text())
				if len(tail) > 20 {
					tail = tail[1:]
				}
			}
			mu.Unlock()
		}
		if err := sc.Err(); err != nil {
			// Drain the pipe, so the child does not block on a full pipe.
			_, _ = io.Copy(io.Discard, rd)
			mu.Lock()
			scanErr = errors.Join(scanErr, err)
			mu.Unlock()
		}
	}
	wg.Add(2)
	go read(outR, false)
	go read(errR, true)
	waitErr := cmd.Wait()
	_ = outW.Close()
	_ = errW.Close()
	wg.Wait()
	if waitErr != nil {
		return fmt.Errorf("tofu %s: %w: %s", args[0], waitErr, strings.Join(tail, " "))
	}
	if scanErr != nil {
		return fmt.Errorf("tofu %s: read output: %w", args[0], scanErr)
	}
	return nil
}

// event is the part of an OpenTofu machine-readable line the job reads.
type event struct {
	Level   string `json:"@level"`
	Message string `json:"@message"`
	Type    string `json:"type"`
	Change  *struct {
		Resource  eventResource `json:"resource"`
		Action    string        `json:"action"`
		Importing *struct {
			ID string `json:"id"`
		} `json:"importing"`
	} `json:"change"`
	Hook *struct {
		Resource eventResource `json:"resource"`
		Action   string        `json:"action"`
		IDKey    string        `json:"id_key"`
		IDValue  string        `json:"id_value"`
	} `json:"hook"`
	Changes *struct {
		Add       int    `json:"add"`
		Change    int    `json:"change"`
		Import    int    `json:"import"`
		Remove    *int   `json:"remove"`
		Operation string `json:"operation"`
	} `json:"changes"`
	Diagnostic *struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Detail   string `json:"detail"`
	} `json:"diagnostic"`
}

type eventResource struct {
	Addr         string `json:"addr"`
	ResourceType string `json:"resource_type"`
	ResourceName string `json:"resource_name"`
}

func parseEvent(s string) (event, bool) {
	var e event
	if !strings.HasPrefix(strings.TrimSpace(s), "{") {
		return e, false
	}
	if err := json.Unmarshal([]byte(s), &e); err != nil {
		return e, false
	}
	return e, true
}

// stateOf is what the console shows once a resource of the type exists.
func stateOf(tfType string) string {
	switch tfType {
	case "aws_instance":
		return "running"
	case "aws_ebs_volume":
		return "available"
	case "aws_volume_attachment":
		return "attached"
	case "aws_lb", "aws_nat_gateway":
		return "active"
	case "aws_s3_bucket":
		return "adopted"
	}
	return "created"
}
