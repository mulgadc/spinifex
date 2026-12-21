package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Names in the apply work directory of one migration on a daemon node.
const (
	daemonProjectDir = "project"
	daemonRunsDir    = "runs"
)

// DaemonWorkDirs are the apply work directories of one daemon node. Each
// migration has <Root>/<account>/<migration>/project for the generated
// project and runs/<run-id>, an empty marker for each worker run whose
// private state this node may still hold.
type DaemonWorkDirs struct {
	Root string
	// Seals proves an account deletion before this node removes its directories.
	Seals SealProver
	// Clean removes the private state of a worker run. It returns nil only
	// when that state is gone.
	Clean func(ctx context.Context, runID string) error

	once sync.Once
	svc  *Service
}

var _ WorkDirOwners = (*DaemonWorkDirs)(nil)

func (d *DaemonWorkDirs) service() *Service {
	d.once.Do(func() { d.svc = &Service{Seals: d.Seals, Config: Config{WorkDir: d.Root}} })
	return d.svc
}

// ProveWith gives the retire its seal proof when Seals is nil. A caller sets
// it before it serves the retire, and the directory lock stays the same.
func (d *DaemonWorkDirs) ProveWith(p SealProver) {
	s := d.service()
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Seals == nil {
		s.Seals = p
	}
}

func (d *DaemonWorkDirs) jobDir(accountID, id string) string {
	return filepath.Join(d.Root, accountID, id)
}

// enter marks the job directory as in use by a run of this process.
func (d *DaemonWorkDirs) enter(dir string) bool { return d.service().enterDir(dir) }

func (d *DaemonWorkDirs) leave(dir string) { d.service().leaveDir(dir) }

// writeMarker records that this node may hold the private state of runID.
// The file and its directory are synced before a worker can start.
func writeMarker(dir, runID string) error {
	runs := filepath.Join(dir, daemonRunsDir)
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return fmt.Errorf("run marker directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(runs, runID), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("run marker: %w", err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("run marker: %w", err)
	}
	return syncDir(runs)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// cleanRun removes the private state of runID, then its marker.
func (d *DaemonWorkDirs) cleanRun(ctx context.Context, dir, runID string) error {
	if d.Clean == nil {
		return errors.New("this node cannot clean a worker state")
	}
	if err := d.Clean(ctx, runID); err != nil {
		return fmt.Errorf("clean the worker state of run %s: %w", runID, err)
	}
	if err := os.Remove(filepath.Join(dir, daemonRunsDir, runID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the run marker: %w", err)
	}
	return nil
}

// tidy removes the empty runs, job and account directories.
func (d *DaemonWorkDirs) tidy(dir string) {
	for _, p := range []string{filepath.Join(dir, daemonRunsDir), dir, filepath.Dir(dir)} {
		if os.Remove(p) != nil {
			return
		}
	}
}

// WorkDirPresent reads whether this node holds the account's apply work
// directory. A node with no Root never applies, so it holds none. An entry
// that is not a project or a run marker is an error.
func (d *DaemonWorkDirs) WorkDirPresent(ctx context.Context, accountID string) (bool, error) {
	if d.Root == "" {
		return false, ctx.Err()
	}
	present, err := d.service().WorkDirPresent(ctx, accountID)
	if err != nil || !present {
		return present, err
	}
	acct, err := os.OpenRoot(filepath.Join(d.Root, accountID))
	if err != nil {
		return false, err
	}
	defer func() { _ = acct.Close() }()
	names, err := readNames(acct)
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if err := eachMig(ctx, acct, n, nil, func(_ context.Context, mig *os.Root, _ func() error) error {
			_, err := runMarkers(mig)
			return err
		}); err != nil {
			return false, fmt.Errorf("the work directory of %s: %s: %w", accountID, n, err)
		}
	}
	return true, nil
}

// runMarkers lists the run markers of a job directory and refuses any entry
// that is not the project or a marker.
func runMarkers(mig *os.Root) ([]string, error) {
	names, err := readNames(mig)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, n := range names {
		fi, err := mig.Lstat(n)
		switch {
		case err != nil:
			return nil, err
		case n == daemonProjectDir && fi.IsDir():
			continue
		case n != daemonRunsDir || !fi.IsDir():
			return nil, fmt.Errorf("an unknown entry %s", n)
		}
		runs, err := mig.OpenRoot(daemonRunsDir)
		if err != nil {
			return nil, err
		}
		got, err := readNames(runs)
		if err != nil {
			_ = runs.Close()
			return nil, err
		}
		for _, id := range got {
			fi, err := runs.Lstat(id)
			if err != nil || !fi.Mode().IsRegular() || !validRunID(id) {
				_ = runs.Close()
				return nil, fmt.Errorf("an unknown run marker %s", id)
			}
			ids = append(ids, id)
		}
		_ = runs.Close()
	}
	return ids, nil
}

// RetireWorkDir cleans the private state of each run of the account, then
// removes its apply work directory. A failed clean stops the retirement and
// keeps its marker. A node with no Root has nothing to retire.
func (d *DaemonWorkDirs) RetireWorkDir(ctx context.Context, accountID, operationID string, fence uint64) error {
	if d.Root == "" {
		return ctx.Err()
	}
	return d.service().retireWorkDir(ctx, accountID, operationID, fence,
		func(ctx context.Context, mig *os.Root, prove func() error) error {
			ids, err := runMarkers(mig)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := prove(); err != nil {
					return fmt.Errorf("authority lost before the clean of run %s: %w", id, err)
				}
				if d.Clean == nil {
					return errors.New("this node cannot clean a worker state")
				}
				if err := d.Clean(ctx, id); err != nil {
					return fmt.Errorf("clean the worker state of run %s: %w", id, err)
				}
				if err := mig.Remove(filepath.Join(daemonRunsDir, id)); err != nil {
					return fmt.Errorf("remove the run marker %s: %w", id, err)
				}
			}
			return nil
		})
}
