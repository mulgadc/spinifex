package selinux

import (
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// Object is a file that can carry a guest's pair. The daemon owns an Owned
// object and closes it when no guest holds its pair. Another service owns the
// rest, so they only keep their pair from being given out.
type Object struct {
	Path  string
	Owned bool
}

// Allocator gives each guest a pair that no live process, reservation or
// object holds. A pair is free only when no object carries it: before it
// chooses, it closes every owned object whose pair nothing holds.
type Allocator struct {
	labeler  Labeler
	lockPath string
	procRoot string
	objects  func() ([]Object, error)
	intn     func(int) int
	// scanCheck, when set, gets the pids each process scan saw.
	scanCheck func(seen map[int]bool) error

	// mu serialises allocation and the scans behind it. heldMu guards only
	// held, so a lookup never waits for a scan.
	mu     sync.Mutex
	heldMu sync.Mutex
	held   map[string]Pair
}

// NewAllocator returns an allocator. lockPath is the node-wide lock file, and
// objects lists the files that can carry a pair, and fails when it cannot list
// them all.
func NewAllocator(l Labeler, lockPath, procRoot string, objects func() ([]Object, error)) *Allocator {
	return &Allocator{labeler: l, lockPath: lockPath, procRoot: procRoot, objects: objects,
		intn: rand.IntN, held: make(map[string]Pair)}
}

// Active reports whether guests on this host get pairs at all.
func (a *Allocator) Active() bool { return a != nil && a.labeler.Active() }

// ProcRoot is the /proc mount the allocator reads live pairs from.
func (a *Allocator) ProcRoot() string { return a.procRoot }

// Labeler returns the labeler the allocator uses.
func (a *Allocator) Labeler() Labeler { return a.labeler }

// Allocate gives owner a new pair, in place of any pair it held. Where sVirt
// is inactive it returns the zero pair.
func (a *Allocator) Allocate(owner string) (Pair, error) {
	var p Pair
	err := a.locked(func() error {
		a.setHeld(owner, nil)
		inUse, err := a.inUse()
		if err != nil {
			return err
		}
		carried, err := a.sweep(inUse)
		if err != nil {
			return err
		}
		for q := range carried {
			inUse[q] = true
		}
		p, err = a.pick(inUse)
		if err != nil {
			return err
		}
		a.setHeld(owner, &p)
		return nil
	})
	return p, err
}

// Adopt records that owner holds p, read from its live process after a
// daemon restart. It fails when another owner holds p.
func (a *Allocator) Adopt(owner string, p Pair) error {
	return a.locked(func() error {
		a.heldMu.Lock()
		defer a.heldMu.Unlock()
		for o, q := range a.held {
			if q == p && o != owner {
				return fmt.Errorf("pair %s is held by %s", p.Level(), o)
			}
		}
		a.held[owner] = p
		return nil
	})
}

// Held returns the pair owner holds.
func (a *Allocator) Held(owner string) (Pair, bool) {
	if !a.Active() {
		return Pair{}, false
	}
	a.heldMu.Lock()
	defer a.heldMu.Unlock()
	p, ok := a.held[owner]
	return p, ok
}

// Release gives up owner's pair, then closes every owned object whose pair
// nothing holds, so a pair is free only after its files are closed.
func (a *Allocator) Release(owner string) error {
	return a.locked(func() error {
		a.setHeld(owner, nil)
		return a.sweepLocked()
	})
}

// Sweep closes every owned object whose pair nothing holds. The daemon runs it
// at startup, before the first allocation.
func (a *Allocator) Sweep() error {
	return a.locked(a.sweepLocked)
}

func (a *Allocator) sweepLocked() error {
	inUse, err := a.inUse()
	if err != nil {
		return err
	}
	_, err = a.sweep(inUse)
	return err
}

// setHeld records that owner holds p, or holds nothing when p is nil.
func (a *Allocator) setHeld(owner string, p *Pair) {
	a.heldMu.Lock()
	defer a.heldMu.Unlock()
	if p == nil {
		delete(a.held, owner)
		return
	}
	a.held[owner] = *p
}

// SetScanCheck makes each process scan pass the pids it saw to fn. An error
// from fn fails the scan, so no pair counts as free. Call it before first use.
func (a *Allocator) SetScanCheck(fn func(seen map[int]bool) error) {
	a.scanCheck = fn
}

// locked runs fn under the process mutex and an exclusive flock, so two
// daemons that share the lock file never give out the same pair. Where sVirt
// is inactive it runs nothing, so every call is a no-op.
func (a *Allocator) locked(fn func() error) error {
	if !a.Active() {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	f, err := os.OpenFile(a.lockPath, os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("open SELinux pair lock: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("lock SELinux pairs: %w", err)
	}
	return fn()
}

// inUse is every pair a live process or a reservation holds.
func (a *Allocator) inUse() (map[Pair]bool, error) {
	live, seen, err := livePairs(a.procRoot)
	if err != nil {
		return nil, err
	}
	if a.scanCheck != nil {
		if err := a.scanCheck(seen); err != nil {
			return nil, fmt.Errorf("the process scan is incomplete: %w", err)
		}
	}
	a.heldMu.Lock()
	for _, p := range a.held {
		live[p] = true
	}
	a.heldMu.Unlock()
	return live, nil
}

// sweep closes each owned object whose pair is not in inUse and returns the
// pairs that objects still carry: those it could not close, and those another
// service owns. A label it cannot read makes the inventory incomplete.
func (a *Allocator) sweep(inUse map[Pair]bool) (map[Pair]bool, error) {
	carried := make(map[Pair]bool)
	if a.objects == nil {
		return carried, nil
	}
	objects, err := a.objects()
	if err != nil {
		return nil, fmt.Errorf("list the files that can carry a pair: %w", err)
	}
	for _, o := range objects {
		label, err := a.labeler.FileLabel(o.Path)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENODATA) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the SELinux label of %s: %w", o.Path, err)
		}
		_, p, ok := ParseLabel(label)
		if !ok || inUse[p] {
			continue
		}
		if !o.Owned {
			carried[p] = true
			continue
		}
		closed, err := Closed(label)
		if err == nil {
			err = a.labeler.SetFileLabel(o.Path, closed)
		}
		if err != nil {
			slog.Warn("selinux: cannot close a file that carries a free pair; the pair stays in use",
				"path", o.Path, "level", p.Level(), "err", err)
			carried[p] = true
		}
	}
	return carried, nil
}

// pick chooses a random pair not in used. A near-full node falls back to a scan.
func (a *Allocator) pick(used map[Pair]bool) (Pair, error) {
	for range 64 {
		x, y := uint16(a.intn(maxCategory+1)), uint16(a.intn(maxCategory+1)) //nolint:gosec // intn returns at most maxCategory
		p := Pair{Lo: min(x, y), Hi: max(x, y)}
		if p.valid() && !used[p] {
			return p, nil
		}
	}
	for lo := range uint16(maxCategory) {
		for hi := lo + 1; hi <= maxCategory; hi++ {
			if p := (Pair{Lo: lo, Hi: hi}); !used[p] {
				return p, nil
			}
		}
	}
	return Pair{}, ErrNoFreePair
}

// LivePairs reads the pair of every process under procRoot. A process that
// exits during the scan is skipped; one it cannot read fails the scan.
func LivePairs(procRoot string) (map[Pair]bool, error) {
	pairs, _, err := livePairs(procRoot)
	return pairs, err
}

// livePairs is LivePairs, and also returns the pid of each process it read.
func livePairs(procRoot string) (map[Pair]bool, map[int]bool, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("scan processes for SELinux pairs: %w", err)
	}
	pairs := make(map[Pair]bool)
	seen := make(map[int]bool)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "attr", "current"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read the SELinux label of process %s: %w", e.Name(), err)
		}
		seen[pid] = true
		if _, p, ok := ParseLabel(string(data)); ok {
			pairs[p] = true
		}
	}
	return pairs, seen, nil
}
