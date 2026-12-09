package viperblock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Read cache sizing. A volume's cap is 25% of its size, between 1 GiB and
// 16 GiB, within 20% of the cache filesystem shared by every volume.
const (
	readCacheRootName     = "viperblock-read-cache"
	readCacheMarker       = ".read-cache"
	readCacheUsage        = ".usage"
	readCacheTrash        = ".trash-"
	readCacheSharePct     = 20
	readCacheVolumePct    = 25
	readCacheMinMB        = 1024
	readCacheMaxMB        = 16 * 1024
	readCacheFloorMB      = 256
	readCacheMaxVolumes   = 256
	readCacheAccountEvery = time.Minute
	readCacheSweepEvery   = time.Hour
	readCacheIdleAge      = 6 * time.Hour
)

var (
	readCacheSubdir   = regexp.MustCompile(`^[0-9a-f]{2}$`)
	readCacheUnitName = regexp.MustCompile(`^[0-9a-f]+-[0-9]+(\.tmp)?$`)
)

// readCacheAccounts is the background view of what the cache root holds and
// which nbdkit processes run with a cache, so a mount never scans either.
type readCacheAccounts struct {
	usageMB      map[string]int64 // usage mark of each cache directory
	usageMBTotal int64            // sum of usageMB, so a mount need not add it up
	liveMB       map[string]int64 // cap of each running nbdkit with a cache
	taken        time.Time        // when the pass began
}

// detachedCache is the cap of a volume that left MountedVolumes, charged until
// an accounts pass that began after the detach has seen its files.
type detachedCache struct {
	mb int64
	at time.Time
}

// noteReadCacheDetach carries a detached volume's cap until the accounts
// have seen what it left on disk.
func (cfg *Config) noteReadCacheDetach(volume string, capMB int64) {
	cfg.readCacheMu.Lock()
	defer cfg.readCacheMu.Unlock()
	cfg.noteReadCacheDetachLocked(volume, capMB)
}

// noteReadCacheDetachLocked is noteReadCacheDetach for a caller that holds
// readCacheMu across the removal from MountedVolumes.
func (cfg *Config) noteReadCacheDetachLocked(volume string, capMB int64) {
	if capMB <= 0 {
		return
	}
	if cfg.readCacheDetached == nil {
		cfg.readCacheDetached = map[string]detachedCache{}
	}
	cfg.readCacheDetached[volume] = detachedCache{mb: capMB, at: time.Now()}
}

// readCacheRoot is the directory that holds one cache directory per volume.
// It is always a readCacheRootName child, a name no volume ID can have.
func (cfg *Config) readCacheRoot() string {
	base := cfg.ReadCacheDir
	if base == "" {
		base = cfg.WALBaseDir
	}
	if base == "" {
		base = cfg.BaseDir
	}
	return filepath.Join(base, readCacheRootName)
}

// checkReadCacheRoot refuses a root that is a symbolic link, that is or
// contains base_dir or wal_base_dir, or whose parent is inside one of them
// without being it: there it could be a volume's state directory.
func (cfg *Config) checkReadCacheRoot(root string) error {
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("read cache root %s is not a plain directory", root)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	parent := filepath.Dir(resolved)
	var bases []string
	for _, base := range []string{cfg.BaseDir, cfg.WALBaseDir} {
		if base == "" {
			continue
		}
		b, err := filepath.EvalSymlinks(base)
		if err != nil {
			b = filepath.Clean(base)
		}
		if within(b, resolved) {
			return fmt.Errorf("read cache root %s is or contains %s", resolved, b)
		}
		bases = append(bases, b)
	}
	if slices.Contains(bases, parent) {
		return nil
	}
	for _, b := range bases {
		if within(parent, b) {
			return fmt.Errorf("read cache directory %s is inside %s", parent, b)
		}
	}
	return nil
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || !strings.HasPrefix(rel, ".."))
}

// readCacheCapMB is the cap a volume of sizeBytes asks for.
func readCacheCapMB(sizeBytes uint64) int64 {
	mb := int64(sizeBytes>>20) * readCacheVolumePct / 100
	return min(max(mb, readCacheMinMB), readCacheMaxMB)
}

func statfsTotal(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Blocks * uint64(st.Bsize), nil //nolint:gosec // block size is positive
}

// reserveReadCache decides a mounting volume's read cache and holds its cap
// in the budget until releaseReadCache. It works from the accounts the
// background loop keeps and does no scan. An empty directory means no cache.
func (cfg *Config) reserveReadCache(ctx context.Context, volumeName string, sizeBytes uint64, readOnly bool) (string, int64) {
	if !cfg.ReadCache || cfg.masterKey == nil || readOnly || isAuxVolume(volumeName) {
		return "", 0
	}
	root := cfg.readCacheRoot()
	if err := cfg.checkReadCacheRoot(root); err != nil {
		slog.InfoContext(ctx, "read cache: root not ready, mounting without it", "err", err)
		return "", 0
	}
	statfs := cfg.readCacheStatfs
	if statfs == nil {
		statfs = statfsTotal
	}
	total, err := statfs(root)
	if err != nil {
		slog.WarnContext(ctx, "read cache: statfs failed, mounting without it", "root", root, "err", err)
		return "", 0
	}

	cfg.readCacheMu.Lock()
	defer cfg.readCacheMu.Unlock()
	if cfg.readCacheAcct == nil {
		slog.InfoContext(ctx, "read cache: accounts not ready, mounting without it", "volume", volumeName)
		return "", 0
	}
	if cfg.readCacheSweeping[volumeName] {
		slog.InfoContext(ctx, "read cache: cache is being removed, mounting without it", "volume", volumeName)
		return "", 0
	}
	used, cached := cfg.readCacheChargedMB(volumeName)
	budget := int64(total>>20)*readCacheSharePct/100 - used
	mb := min(readCacheCapMB(sizeBytes), budget)
	if mb < readCacheFloorMB || cached >= readCacheMaxVolumes {
		slog.InfoContext(ctx, "read cache: no budget left, mounting without it", "volume", volumeName, "budget_mb", budget, "volumes", cached)
		return "", 0
	}
	if cfg.readCacheReserved == nil {
		cfg.readCacheReserved = map[string]int64{}
	}
	cfg.readCacheReserved[volumeName] = mb
	return filepath.Join(root, volumeName), mb
}

// releaseReadCache drops a mount's reservation; a mounted volume is counted
// through MountedVolumes from then on.
func (cfg *Config) releaseReadCache(volumeName string) {
	cfg.readCacheMu.Lock()
	delete(cfg.readCacheReserved, volumeName)
	cfg.readCacheMu.Unlock()
}

// readCacheChargedMB charges every volume but exclude the larger of the bytes
// its cache directory holds and the cap it runs with, so kept files count
// until they are gone. It starts from the pass's usage total and walks only
// the volumes that have a cap. Caller holds readCacheMu.
func (cfg *Config) readCacheChargedMB(exclude string) (usedMB int64, cached int) {
	capOf := map[string]int64{}
	for name, mb := range cfg.readCacheAcct.liveMB {
		capOf[name] = max(capOf[name], mb)
	}
	cfg.mu.Lock()
	for _, mv := range cfg.MountedVolumes {
		if mv.ReadCacheMB > 0 {
			capOf[mv.Name] = max(capOf[mv.Name], mv.ReadCacheMB)
		}
	}
	cfg.mu.Unlock()
	for name, mb := range cfg.readCacheReserved {
		capOf[name] = max(capOf[name], mb)
	}
	for name, d := range cfg.readCacheDetached {
		capOf[name] = max(capOf[name], d.mb)
	}
	usage := cfg.readCacheAcct.usageMB
	usedMB = cfg.readCacheAcct.usageMBTotal - usage[exclude]
	for name, mb := range capOf {
		if name == exclude || mb <= 0 {
			continue
		}
		cached++
		usedMB += max(0, mb-usage[name])
	}
	return usedMB, cached
}

// startReadCacheLoop keeps the accounts and removes kept caches of volumes not
// in use here: all of them at start, then hourly those idle for
// readCacheIdleAge. With the cache off it removes them once, at start.
func (cfg *Config) startReadCacheLoop(ctx context.Context) {
	if !cfg.ReadCache {
		go cfg.sweepReadCache(ctx, 0)
		return
	}
	go func() {
		cfg.sweepReadCache(ctx, 0)
		cfg.refreshReadCacheAccounts(ctx)
		account := time.NewTicker(readCacheAccountEvery)
		sweep := time.NewTicker(readCacheSweepEvery)
		defer account.Stop()
		defer sweep.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-account.C:
				cfg.refreshReadCacheAccounts(ctx)
			case <-sweep.C:
				cfg.sweepReadCache(ctx, readCacheIdleAge)
				cfg.refreshReadCacheAccounts(ctx)
			}
		}
	}()
}

// liveReadCaches returns every volume a running nbdkit serves, adopted by this
// daemon or not, with the read cache cap it started with (0 for none). ok is
// false when the scan could not see every process.
func (cfg *Config) liveReadCaches() (map[string]int64, bool) {
	live := map[string]int64{}
	found, ok := scanNbdkitProcsChecked(cfg.procScanRoot())
	for _, disc := range found {
		live[disc.Volume] = max(live[disc.Volume], disc.ReadCacheMB)
	}
	return live, ok
}

// refreshReadCacheAccounts reads each cache directory's usage mark and the
// running nbdkit processes, then publishes both for reserveReadCache.
func (cfg *Config) refreshReadCacheAccounts(ctx context.Context) {
	taken := time.Now()
	live, ok := cfg.liveReadCaches()
	if !ok {
		// An incomplete view could miss a live export: admit no new cache.
		slog.WarnContext(ctx, "read cache: process scan incomplete, no new caches until it is complete")
		cfg.readCacheMu.Lock()
		cfg.readCacheAcct = nil
		cfg.readCacheMu.Unlock()
		return
	}
	acct := &readCacheAccounts{usageMB: map[string]int64{}, liveMB: live, taken: taken}
	root := cfg.readCacheRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		slog.WarnContext(ctx, "read cache: cannot make root", "root", root, "err", err)
		return
	}
	if err := cfg.checkReadCacheRoot(root); err != nil {
		slog.WarnContext(ctx, "read cache: unsafe root, cache off", "err", err)
		return
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return
	}
	defer r.Close()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	dirs := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dirs[e.Name()] = true
		b, err := r.ReadFile(filepath.Join(e.Name(), readCacheUsage))
		if err != nil {
			// Bytes that cannot be counted, in a cache no running export
			// charges, leave the budget unknown: admit no new cache.
			if _, isLive := live[e.Name()]; !isLive {
				slog.WarnContext(ctx, "read cache: a cache directory has no readable usage mark, no new caches until it is removed", "dir", e.Name())
				cfg.readCacheMu.Lock()
				cfg.readCacheAcct = nil
				cfg.readCacheMu.Unlock()
				return
			}
			continue
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		mb := (max(n, 0) + 1<<20 - 1) >> 20
		acct.usageMB[e.Name()] = mb
		acct.usageMBTotal += mb
	}
	cfg.readCacheMu.Lock()
	cfg.readCacheAcct = acct
	// A detached cap is released only once this pass, begun after the detach,
	// has charged the kept files or seen that there are none.
	for name, d := range cfg.readCacheDetached {
		_, charged := acct.usageMB[name]
		if d.at.Before(taken) && (charged || !dirs[name]) {
			delete(cfg.readCacheDetached, name)
		}
	}
	cfg.readCacheMu.Unlock()
}

// ownedReadCache reports whether a root child holds only what the plugin
// writes: the marker, the usage files and hash directories of unit files.
func ownedReadCache(r *os.Root, name string) bool {
	if m, err := r.Lstat(filepath.Join(name, readCacheMarker)); err != nil || !m.Mode().IsRegular() {
		return false
	}
	d, err := r.Open(name)
	if err != nil {
		return false
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return false
	}
	for _, e := range entries {
		n := e.Name()
		switch {
		case e.Type().IsRegular() && (n == readCacheMarker || n == readCacheUsage || n == readCacheUsage+".tmp"):
		case e.IsDir() && readCacheSubdir.MatchString(n):
			if !ownedUnitDir(r, filepath.Join(name, n)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func ownedUnitDir(r *os.Root, dir string) bool {
	d, err := r.Open(dir)
	if err != nil {
		return false
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !readCacheUnitName.MatchString(e.Name()) {
			return false
		}
	}
	return true
}

// idleSince is when a cache was last written: its usage file, or its marker
// when it has no usage file.
func idleSince(r *os.Root, name string) (time.Time, bool) {
	for _, f := range []string{readCacheUsage, readCacheMarker} {
		if fi, err := r.Lstat(filepath.Join(name, f)); err == nil {
			return fi.ModTime(), true
		}
	}
	return time.Time{}, false
}

// sweepReadCache removes each root child that the plugin owns, whose volume is
// not mounted, mounting or served by any running nbdkit, and that has been idle
// at least minAge. A child is renamed under the lock and removed after it.
func (cfg *Config) sweepReadCache(ctx context.Context, minAge time.Duration) int {
	root := cfg.readCacheRoot()
	if err := cfg.checkReadCacheRoot(root); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "read cache: unsafe root, not sweeping", "err", err)
		}
		return 0
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return 0
	}
	defer r.Close()
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	live, ok := cfg.liveReadCaches()
	if !ok {
		slog.WarnContext(ctx, "read cache: process scan incomplete, not sweeping")
		return 0
	}
	var trash []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !ownedReadCache(r, name) {
			continue
		}
		if strings.HasPrefix(name, readCacheTrash) {
			trash = append(trash, name)
			continue
		}
		if _, ok := live[name]; ok {
			continue
		}
		if minAge > 0 {
			since, ok := idleSince(r, name)
			if !ok || time.Since(since) < minAge {
				continue
			}
		}
		// A short claim keeps a mount off this cache while it is renamed; the
		// mount lock is not held across the rename.
		cfg.readCacheMu.Lock()
		_, reserved := cfg.readCacheReserved[name]
		_, mounted := findMountedVolume(cfg, name)
		claim := !reserved && !mounted
		if claim {
			if cfg.readCacheSweeping == nil {
				cfg.readCacheSweeping = map[string]bool{}
			}
			cfg.readCacheSweeping[name] = true
		}
		cfg.readCacheMu.Unlock()
		if !claim {
			continue
		}
		t := fmt.Sprintf("%s%s-%d", readCacheTrash, name, time.Now().UnixNano())
		if err := cfg.renameForSweep(r, name, t); err != nil {
			slog.WarnContext(ctx, "read cache: sweep could not rename a cache", "dir", name, "err", err)
		} else {
			trash = append(trash, t)
		}
		cfg.readCacheMu.Lock()
		delete(cfg.readCacheSweeping, name)
		cfg.readCacheMu.Unlock()
	}
	removed := 0
	for _, t := range trash {
		if err := r.RemoveAll(t); err != nil {
			slog.WarnContext(ctx, "read cache: sweep could not remove a cache", "dir", t, "err", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.InfoContext(ctx, "read cache: removed caches of volumes not in use here", "count", removed)
	}
	return removed
}

// renameForSweep renames a cache out of the way; tests can hold it.
func (cfg *Config) renameForSweep(r *os.Root, from, to string) error {
	if cfg.readCacheSweepHook != nil {
		cfg.readCacheSweepHook()
	}
	return r.Rename(from, to)
}
