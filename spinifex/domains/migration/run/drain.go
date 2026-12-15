package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// errGatewayStop is the cause of an apply that a gateway stop cancelled.
var errGatewayStop = errors.New("the gateway is stopping")

// beginApply registers one apply and returns its context. ok is false once Drain has started.
func (s *Service) beginApply() (ctx context.Context, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return nil, false
	}
	if s.applyCtx == nil {
		s.applyCtx, s.applyCancel = context.WithCancelCause(s.background())
	}
	s.applies.Add(1)
	return s.applyCtx, true
}

// Drain stops the applies. Each OpenTofu run gets SIGTERM and writes its state. Drain returns when
// every apply has ended, or when ctx ends.
func (s *Service) Drain(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	if s.applyCancel != nil {
		s.applyCancel(errGatewayStop)
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.applies.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("applies did not end: %w", context.Cause(ctx))
	}
}

// enterDir marks dir as in use by a run of this process. It is false when a run already uses it.
func (s *Service) enterDir(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.dirs[dir]; busy {
		return false
	}
	if s.dirs == nil {
		s.dirs = map[string]struct{}{}
	}
	s.dirs[dir] = struct{}{}
	return true
}

func (s *Service) leaveDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dirs, dir)
}

const lockInfoFile = ".terraform.tfstate.lock.info"

// clearStaleLock removes the lock that a killed OpenTofu left. It refuses while any process
// of the node has dir as its working directory.
func clearStaleLock(dir string) error {
	lock := filepath.Join(dir, lockInfoFile)
	if _, err := os.Stat(lock); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if pid, alive := processInDir(dir); alive {
		return fmt.Errorf("a process (pid %d) still runs in the project directory and may hold the state lock; no resource is changed", pid)
	}
	if err := os.Remove(lock); err != nil {
		return fmt.Errorf("remove the stale state lock: %w", err)
	}
	return nil
}

// processInDir finds a process whose working directory is dir.
func processInDir(dir string) (int, bool) {
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		want = dir
	}
	ents, err := os.ReadDir("/proc")
	if err != nil {
		// Without /proc the node cannot show that no process is alive, so it assumes one is.
		return 0, true
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		if cwd, err := os.Readlink(filepath.Join("/proc", e.Name(), "cwd")); err == nil && cwd == want {
			return pid, true
		}
	}
	return 0, false
}
