package incus

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// outputLimit bounds what one incus call may hold in memory per stream.
const outputLimit = 4 << 20

// runnerWaitDelay is a var only so tests can shorten the wait for pipe holders.
var runnerWaitDelay = 2 * time.Second

// Runner runs one incus CLI call. A call that ends because ctx ended must
// return an error that wraps ctx.Err().
type Runner interface {
	Run(ctx context.Context, args ...string) (stdout, stderr []byte, err error)
}

// execRunner runs the incus binary with stdin on /dev/null, in its own process
// group, and kills the group when ctx ends.
type execRunner struct {
	binary string
	socket string
}

var _ Runner = execRunner{}

func (r execRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	cmd := exec.Command(r.binary, args...)
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = runnerWaitDelay
	if r.socket != "" {
		cmd.Env = append(os.Environ(), "INCUS_SOCKET="+r.socket)
	}
	var stdout, stderr limitedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if errors.Is(err, exec.ErrWaitDelay) {
			killGroup(cmd)
		}
		return stdout.Bytes(), stderr.Bytes(), err
	case <-ctx.Done():
		killGroup(cmd)
		<-done
		return stdout.Bytes(), stderr.Bytes(), ctx.Err()
	}
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = cmd.Process.Kill()
	}
}

// limitedBuffer keeps the first outputLimit bytes and drops the rest.
type limitedBuffer struct {
	bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if remaining := outputLimit - b.Len(); remaining > 0 {
		_, _ = b.Buffer.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}
