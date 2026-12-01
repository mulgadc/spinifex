package viperblock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Read cache sizing. A volume's cap is 25% of its size, between 1 GiB and
// 16 GiB, within 20% of the cache filesystem shared by every volume.
const (
	readCacheRootName   = "viperblock-read-cache"
	readCacheMarker     = ".read-cache"
	readCacheUsage      = ".usage"
	readCacheTrash      = ".trash-"
	readCacheSharePct   = 20
	readCacheVolumePct  = 25
	readCacheMinMB      = 1024
	readCacheMaxMB      = 16 * 1024
	readCacheFloorMB    = 256
	readCacheMaxVolumes = 256
	readCacheSweepEvery = time.Hour
	readCacheIdleAge    = 6 * time.Hour
)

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

// checkReadCacheRoot refuses a root that is a symbolic link, or whose parent
// is inside base_dir or wal_base_dir without being one of them: there it
// could be a volume's state directory.
func (cfg *Config) checkReadCacheRoot(root string) error {
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("read cache root %s is not a plain directory", root)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		return err
	}
	var bases []string
	for _, base := range []string{cfg.BaseDir, cfg.WALBaseDir} {
		if base == "" {
			continue
		}
		b, err := filepath.EvalSymlinks(base)
		if err != nil {
			b = filepath.Clean(base)
		}
		if parent == b {
			return nil
		}
		bases = append(bases, b)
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
	mb := int64(sizeBytes>>20) * readCacheVolumePct / 100 //nolint:gosec // volume sizes are far below 2^63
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
// in the budget until releaseReadCache. An empty directory means no cache.
func (cfg *Config) reserveReadCache(ctx context.Context, volumeName string, sizeBytes uint64, readOnly bool) (string, int64) {
	if !cfg.ReadCache || cfg.masterKey == nil || readOnly || isAuxVolume(volumeName) {
		return "", 0
	}
	root := cfg.readCacheRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		slog.WarnContext(ctx, "read cache: cannot make root, mounting without it", "root", root, "err", err)
		return "", 0
	}
	if err := cfg.checkReadCacheRoot(root); err != nil {
		slog.WarnContext(ctx, "read cache: unsafe root, mounting without it", "err", err)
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
	used, cached := cfg.readCacheCommittedMB(root, volumeName)
	budget := int64(total>>20)*readCacheSharePct/100 - used //nolint:gosec // filesystem sizes are far below 2^63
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

// readCacheCommittedMB sums the caps of mounted and reserved volumes and the
// usage marks of kept caches. It lists only the root and reads only each
// cache's usage file, so its cost does not grow with a cache's size.
// Caller holds readCacheMu.
func (cfg *Config) readCacheCommittedMB(root, exclude string) (usedMB int64, cached int) {
	live := map[string]bool{exclude: true}
	cfg.mu.Lock()
	for _, mv := range cfg.MountedVolumes {
		if mv.ReadCacheMB > 0 && mv.Name != exclude {
			usedMB += mv.ReadCacheMB
			cached++
		}
		live[mv.Name] = true
	}
	cfg.mu.Unlock()
	for name, mb := range cfg.readCacheReserved {
		if name != exclude {
			usedMB += mb
			cached++
		}
		live[name] = true
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return usedMB, cached
	}
	defer r.Close()
	entries, err := os.ReadDir(root)
	if err != nil {
		return usedMB, cached
	}
	for _, e := range entries {
		if !e.IsDir() || live[e.Name()] {
			continue
		}
		b, err := r.ReadFile(filepath.Join(e.Name(), readCacheUsage))
		if err != nil {
			continue
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		usedMB += (max(n, 0) + 1<<20 - 1) >> 20
	}
	return usedMB, cached
}

// startReadCacheSweeper removes kept caches of volumes not mounted here: all
// of them at start, then hourly those idle for readCacheIdleAge. It runs in
// its own goroutine, so no reply waits for it.
func (cfg *Config) startReadCacheSweeper(ctx context.Context) {
	if !cfg.ReadCache {
		return
	}
	go func() {
		cfg.sweepReadCache(ctx, 0)
		t := time.NewTicker(readCacheSweepEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cfg.sweepReadCache(ctx, readCacheIdleAge)
			}
		}
	}()
}

// sweepReadCache removes each direct child of the cache root that is a real
// directory holding the cache marker, whose volume is neither mounted nor
// mounting, and whose usage file is older than minAge. It works inside an
// os.Root and never follows a symbolic link out of the root.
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
	removed := 0
	var trash []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if strings.HasPrefix(name, readCacheTrash) {
			trash = append(trash, name)
			continue
		}
		if m, err := r.Lstat(filepath.Join(name, readCacheMarker)); err != nil || !m.Mode().IsRegular() {
			continue
		}
		if minAge > 0 {
			u, err := r.Lstat(filepath.Join(name, readCacheUsage))
			if err != nil || time.Since(u.ModTime()) < minAge {
				continue
			}
		}
		// Renamed under the lock, so a mount cannot start on it; removed after.
		cfg.readCacheMu.Lock()
		_, reserved := cfg.readCacheReserved[name]
		_, mounted := findMountedVolume(cfg, name)
		if !reserved && !mounted {
			t := fmt.Sprintf("%s%s-%d", readCacheTrash, name, time.Now().UnixNano())
			if err := r.Rename(name, t); err == nil {
				trash = append(trash, t)
			}
		}
		cfg.readCacheMu.Unlock()
	}
	for _, t := range trash {
		if err := r.RemoveAll(t); err != nil {
			slog.WarnContext(ctx, "read cache: sweep could not remove a cache", "dir", t, "err", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.InfoContext(ctx, "read cache: removed caches of volumes not mounted here", "count", removed)
	}
	return removed
}
