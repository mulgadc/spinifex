package viperblock

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rcGiB = uint64(1) << 30

// readCacheConfig is a node with the cache on, a key, an empty process table
// and a cache filesystem of totalGiB, with its accounts taken once.
func readCacheConfig(t *testing.T, totalGiB uint64) *Config {
	t.Helper()
	base := t.TempDir()
	cfg := &Config{
		BaseDir:         base,
		WALBaseDir:      filepath.Join(base, "wal"),
		ReadCache:       true,
		masterKey:       testMasterKey(t),
		procRoot:        t.TempDir(),
		readCacheStatfs: func(string) (uint64, error) { return totalGiB * rcGiB, nil },
	}
	cfg.refreshReadCacheAccounts(t.Context())
	return cfg
}

// keptCache makes a cache directory as a previous mount leaves it.
func keptCache(t *testing.T, root, volume string, usage int64, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(root, volume)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "ab"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, readCacheMarker), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, readCacheUsage), []byte(strconv.FormatInt(usage, 10)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ab", "6b23302d-262144"), []byte("x"), 0o600))
	old := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(filepath.Join(dir, readCacheUsage), old, old))
	require.NoError(t, os.Chtimes(filepath.Join(dir, readCacheMarker), old, old))
	return dir
}

func liveNbdkit(t *testing.T, cfg *Config, pid int, volume string, capMB int64) {
	t.Helper()
	writeProcFixture(t, cfg.procRoot, pid, nbdkitComm, []string{"nbdkit", "--unix", "/run/" + volume + ".sock",
		"/p/" + vbPluginSuffix, "volume=" + volume, "read_cache_mb=" + strconv.FormatInt(capMB, 10)})
}

func TestReadCacheCapMB(t *testing.T) {
	for _, c := range []struct {
		sizeGiB uint64
		want    int64
	}{{1, 1024}, {8, 2048}, {20, 5120}, {64, 16384}, {100, 16384}, {4096, 16384}} {
		assert.Equal(t, c.want, readCacheCapMB(c.sizeGiB*rcGiB), "%d GiB", c.sizeGiB)
	}
}

func TestReserveReadCacheOnlyForEncryptedWritableMainVolumes(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 1000)
	dir, mb := cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
	assert.Equal(t, filepath.Join(cfg.WALBaseDir, readCacheRootName, "vol-a"), dir)
	assert.Equal(t, int64(5120), mb)

	for name, mut := range map[string]func(*Config) (string, bool){
		"off":             func(c *Config) (string, bool) { c.ReadCache = false; return "vol-b", false },
		"cleartext":       func(c *Config) (string, bool) { c.masterKey = nil; return "vol-b", false },
		"read-only":       func(c *Config) (string, bool) { return "vol-b", true },
		"efi volume":      func(c *Config) (string, bool) { return "vol-b-efi", false },
		"no accounts yet": func(c *Config) (string, bool) { c.readCacheAcct = nil; return "vol-b", false },
	} {
		c := readCacheConfig(t, 1000)
		volume, ro := mut(c)
		dir, mb := c.reserveReadCache(ctx, volume, 20*rcGiB, ro)
		assert.Empty(t, dir, name)
		assert.Zero(t, mb, name)
	}
}

func TestReserveReadCacheStaysWithinTheBudget(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 100) // budget 20 GiB
	keptCache(t, cfg.readCacheRoot(), "vol-kept", 3<<30, time.Minute)
	cfg.refreshReadCacheAccounts(ctx)

	cfg.MountedVolumes = []MountedVolume{{Name: "vol-m", ReadCacheMB: 8192}}
	_, mb := cfg.reserveReadCache(ctx, "vol-a", 100*rcGiB, false)
	assert.Equal(t, int64(20480-8192-3072), mb, "the cap is cut to what is left")

	_, mb = cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Zero(t, mb, "no budget left")

	cfg.releaseReadCache("vol-a")
	_, mb = cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Positive(t, mb, "a failed mount gives its reservation back")
}

// TestReserveReadCacheChargesKeptBytesOfMountedVolumes covers a read-only
// mount with kept files and a writable mount whose cap is smaller than the
// files it kept: both are charged their files until those are gone.
func TestReserveReadCacheChargesKeptBytesOfMountedVolumes(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 100) // budget 20 GiB
	root := cfg.readCacheRoot()
	keptCache(t, root, "vol-ro", 6<<30, time.Minute)
	keptCache(t, root, "vol-small", 8<<30, time.Minute)
	cfg.refreshReadCacheAccounts(ctx)
	cfg.MountedVolumes = []MountedVolume{{Name: "vol-ro", ReadOnly: true}, {Name: "vol-small", ReadCacheMB: 1024}}
	_, mb := cfg.reserveReadCache(ctx, "vol-a", 100*rcGiB, false)
	assert.Equal(t, int64(20480-6144-8192), mb)
}

func TestReserveReadCacheConcurrentMountsShareOneBudget(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 100)
	var mu sync.Mutex
	var total int64
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			_, mb := cfg.reserveReadCache(ctx, "vol-"+strconv.Itoa(i), 20*rcGiB, false)
			mu.Lock()
			total += mb
			mu.Unlock()
		})
	}
	wg.Wait()
	assert.LessOrEqual(t, total, int64(20480))
	assert.Positive(t, total)
}

// TestReserveReadCacheDoesNotScan pins that a mount reads no directory and no
// process table: with the root unlistable it decides from the accounts.
func TestReserveReadCacheDoesNotScan(t *testing.T) {
	cfg := readCacheConfig(t, 100)
	keptCache(t, cfg.readCacheRoot(), "vol-kept", 2<<30, time.Minute)
	cfg.refreshReadCacheAccounts(t.Context())
	require.NoError(t, os.Chmod(cfg.readCacheRoot(), 0))
	t.Cleanup(func() { _ = os.Chmod(cfg.readCacheRoot(), 0o700) })
	cfg.procRoot = filepath.Join(t.TempDir(), "missing")

	begin := time.Now()
	_, mb := cfg.reserveReadCache(t.Context(), "vol-a", 100*rcGiB, false)
	assert.Equal(t, int64(16384), mb)
	assert.Less(t, time.Since(begin), time.Second)
}

func TestReadCacheRootCheck(t *testing.T) {
	ctx := t.Context()
	for name, c := range map[string]struct {
		dir  func(base string) string
		safe bool
	}{
		"default (wal_base_dir)": {func(string) string { return "" }, true},
		"base_dir":               {func(base string) string { return base }, true},
		"wal_base_dir":           {func(base string) string { return filepath.Join(base, "wal") }, true},
		"inside a volume dir":    {func(base string) string { return filepath.Join(base, "vol-x") }, false},
		"elsewhere":              {func(string) string { return t.TempDir() }, true},
	} {
		cfg := readCacheConfig(t, 1000)
		cfg.ReadCacheDir = c.dir(cfg.BaseDir)
		cfg.refreshReadCacheAccounts(ctx)
		dir, _ := cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
		assert.Equal(t, c.safe, dir != "", name)
	}

	// A root that is a symbolic link into a volume directory.
	cfg := readCacheConfig(t, 1000)
	cfg.ReadCacheDir = cfg.BaseDir
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.BaseDir, "vol-x"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(cfg.BaseDir, "vol-x"), cfg.readCacheRoot()))
	dir, _ := cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
	assert.Empty(t, dir)
	assert.Zero(t, cfg.sweepReadCache(ctx, 0))
}

// TestSweepReadCacheKeepsVolumeState checks that an unmounted volume's
// unsealed WAL survives the sweep: beside the cache root, inside a root that
// overlaps wal_base_dir, in a directory with an old marker, and in an
// unmarked trash directory.
func TestSweepReadCacheKeepsVolumeState(t *testing.T) {
	ctx := t.Context()
	unsealed := func(dir string) string {
		wal := filepath.Join(dir, "wal", "chunks", "wal.00000001.bin")
		require.NoError(t, os.MkdirAll(filepath.Dir(wal), 0o700))
		require.NoError(t, os.WriteFile(wal, []byte("unsealed"), 0o600))
		return wal
	}
	for _, where := range []string{"base_dir", "wal_base_dir"} {
		cfg := readCacheConfig(t, 1000)
		stateDir := cfg.BaseDir
		if where == "wal_base_dir" {
			stateDir = cfg.WALBaseDir
		}
		cfg.ReadCacheDir = stateDir
		beside := unsealed(filepath.Join(stateDir, "vol-a"))

		root := cfg.readCacheRoot()
		require.NoError(t, os.MkdirAll(root, 0o700))
		keptCache(t, root, "vol-a", 1<<20, time.Minute)
		keptCache(t, root, "vol-mounted", 1<<20, time.Minute)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "no-marker"), 0o700))
		require.NoError(t, os.Symlink(filepath.Join(stateDir, "vol-a"), filepath.Join(root, "vol-link")))
		marked := keptCache(t, root, "vol-old", 1<<20, time.Minute)
		inMarked := unsealed(marked)
		trash := filepath.Join(root, readCacheTrash+"x")
		inTrash := unsealed(trash)
		cfg.MountedVolumes = []MountedVolume{{Name: "vol-mounted"}}

		assert.Equal(t, 1, cfg.sweepReadCache(ctx, 0), where)
		assert.FileExists(t, beside, where)
		assert.FileExists(t, inMarked, "a marked directory with other files is not a cache: "+where)
		assert.FileExists(t, inTrash, "an unmarked trash directory stays: "+where)
		assert.NoDirExists(t, filepath.Join(root, "vol-a"), where)
		assert.DirExists(t, filepath.Join(root, "vol-mounted"), where)
		assert.DirExists(t, filepath.Join(root, "no-marker"), where)
	}

	// wal_base_dir is itself a former cache root.
	cfg := readCacheConfig(t, 1000)
	parent := t.TempDir()
	cfg.WALBaseDir = filepath.Join(parent, readCacheRootName)
	cfg.ReadCacheDir = parent
	wal := unsealed(filepath.Join(cfg.WALBaseDir, "vol-a"))
	require.NoError(t, os.WriteFile(filepath.Join(cfg.WALBaseDir, "vol-a", readCacheMarker), nil, 0o600))
	assert.Zero(t, cfg.sweepReadCache(ctx, 0))
	assert.FileExists(t, wal)
	dir, _ := cfg.reserveReadCache(ctx, "vol-b", 20*rcGiB, false)
	assert.Empty(t, dir, "a root equal to wal_base_dir is refused")
}

// TestSweepReadCacheSparesALiveExport keeps the cache of a volume that a
// running nbdkit serves although this daemon did not adopt it, and charges
// its cap in the budget.
func TestSweepReadCacheSparesALiveExport(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 100)
	root := cfg.readCacheRoot()
	keptCache(t, root, "vol-live", 1<<20, 7*time.Hour)
	liveNbdkit(t, cfg, 4242, "vol-live", 8192)
	assert.Zero(t, cfg.sweepReadCache(ctx, 0))
	assert.DirExists(t, filepath.Join(root, "vol-live"))

	cfg.refreshReadCacheAccounts(ctx)
	_, mb := cfg.reserveReadCache(ctx, "vol-a", 100*rcGiB, false)
	assert.Equal(t, int64(20480-8192), mb)
}

func TestSweepReadCacheIdleAge(t *testing.T) {
	cfg := readCacheConfig(t, 1000)
	root := cfg.readCacheRoot()
	keptCache(t, root, "vol-recent", 1<<20, time.Hour)
	keptCache(t, root, "vol-idle", 1<<20, 7*time.Hour)
	noUsage := keptCache(t, root, "vol-no-usage", 1<<20, 7*time.Hour)
	require.NoError(t, os.Remove(filepath.Join(noUsage, readCacheUsage)))
	assert.Equal(t, 2, cfg.sweepReadCache(t.Context(), readCacheIdleAge))
	assert.DirExists(t, filepath.Join(root, "vol-recent"))
	assert.NoDirExists(t, filepath.Join(root, "vol-idle"))
	assert.NoDirExists(t, noUsage, "a cache with no usage file ages by its marker")
}

func TestParseNbdkitCmdlineReadsReadCacheCap(t *testing.T) {
	disc, ok := parseNbdkitCmdline([]byte("nbdkit\x00--unix\x00/run/s.sock\x00/p/nbdkit-viperblock-plugin.so\x00volume=vol-a\x00read_cache_mb=5120\x00"))
	require.True(t, ok)
	assert.Equal(t, int64(5120), disc.ReadCacheMB)
}

// TestReadCacheDetachedCapStaysChargedUntilSeen mounts, detaches and mounts
// again before the next accounts pass: the first cap is still charged.
func TestReadCacheDetachedCapStaysChargedUntilSeen(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 100) // budget 20 GiB
	_, mb := cfg.reserveReadCache(ctx, "vol-a", 100*rcGiB, false)
	require.Equal(t, int64(16384), mb)
	cfg.MountedVolumes = []MountedVolume{{Name: "vol-a", ReadCacheMB: mb}}
	cfg.releaseReadCache("vol-a")
	cfg.MountedVolumes = nil
	cfg.noteReadCacheDetach("vol-a", mb)

	_, mb = cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Equal(t, int64(4096), mb, "the detached cap is charged before a pass sees its files")
	cfg.releaseReadCache("vol-b")

	keptCache(t, cfg.readCacheRoot(), "vol-a", 2<<30, 0)
	cfg.refreshReadCacheAccounts(ctx)
	_, mb = cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Equal(t, int64(16384), mb, "after the pass, the kept files are charged instead")
}

// TestReadCacheMountDuringASweepRename holds the sweep's rename: a mount of
// another volume is decided at once, and the volume being removed gets none.
func TestReadCacheMountDuringASweepRename(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 1000)
	keptCache(t, cfg.readCacheRoot(), "vol-old", 1<<20, time.Minute)
	entered, release := make(chan struct{}), make(chan struct{})
	cfg.readCacheSweepHook = func() { close(entered); <-release }
	done := make(chan int)
	go func() { done <- cfg.sweepReadCache(ctx, 0) }()
	<-entered

	begin := time.Now()
	dir, _ := cfg.reserveReadCache(ctx, "vol-new", 20*rcGiB, false)
	assert.NotEmpty(t, dir)
	dir, _ = cfg.reserveReadCache(ctx, "vol-old", 20*rcGiB, false)
	assert.Empty(t, dir, "a cache being removed is not handed out")
	assert.Less(t, time.Since(begin), time.Second)
	close(release)
	assert.Equal(t, 1, <-done)
}

// TestReadCacheIncompleteProcessScan treats a process table it cannot fully
// read as unsafe: no sweep and no new cache.
func TestReadCacheIncompleteProcessScan(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	ctx := t.Context()
	cfg := readCacheConfig(t, 1000)
	keptCache(t, cfg.readCacheRoot(), "vol-live", 1<<20, 7*time.Hour)
	liveNbdkit(t, cfg, 4242, "vol-live", 8192)
	cmdline := filepath.Join(cfg.procRoot, "4242", "cmdline")
	require.NoError(t, os.Chmod(cmdline, 0))
	t.Cleanup(func() { _ = os.Chmod(cmdline, 0o600) })

	assert.Zero(t, cfg.sweepReadCache(ctx, 0))
	assert.DirExists(t, filepath.Join(cfg.readCacheRoot(), "vol-live"))
	cfg.refreshReadCacheAccounts(ctx)
	dir, _ := cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
	assert.Empty(t, dir)

	cfg.procRoot = filepath.Join(t.TempDir(), "missing")
	assert.Zero(t, cfg.sweepReadCache(ctx, 0))
	cfg.refreshReadCacheAccounts(ctx)
	dir, _ = cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
	assert.Empty(t, dir)
}

// TestReadCacheDetachedCapStaysWhenUsageIsUnreadable keeps a detached cap
// charged while its cache directory exists but its usage cannot be read.
func TestReadCacheDetachedCapStaysWhenUsageIsUnreadable(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 100)
	dir := keptCache(t, cfg.readCacheRoot(), "vol-a", 2<<30, 0)
	require.NoError(t, os.Remove(filepath.Join(dir, readCacheUsage)))
	cfg.noteReadCacheDetach("vol-a", 16384)
	cfg.refreshReadCacheAccounts(ctx)
	_, mb := cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Zero(t, mb, "an uncounted cache directory stops admission")
	cfg.readCacheMu.Lock()
	_, carried := cfg.readCacheDetached["vol-a"]
	cfg.readCacheMu.Unlock()
	assert.True(t, carried, "and the detached cap is still carried")
}

// TestReadCacheUncountedDirectoryStopsAdmission leaves a cache directory whose
// usage mark is gone and whose files remain: no new cache is handed out.
func TestReadCacheUncountedDirectoryStopsAdmission(t *testing.T) {
	ctx := t.Context()
	cfg := readCacheConfig(t, 1000)
	dir := keptCache(t, cfg.readCacheRoot(), "vol-left", 2<<30, time.Minute)
	require.NoError(t, os.Remove(filepath.Join(dir, readCacheUsage)))
	cfg.refreshReadCacheAccounts(ctx)
	got, _ := cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
	assert.Empty(t, got)

	require.NoError(t, os.RemoveAll(dir))
	cfg.refreshReadCacheAccounts(ctx)
	got, _ = cfg.reserveReadCache(ctx, "vol-a", 20*rcGiB, false)
	assert.NotEmpty(t, got)
}

// TestReadCacheOffRemovesKeptCachesAtStart starts the loop with the cache off:
// a kept cache of a volume no nbdkit serves goes, with its trash copy, and the
// cache of a live export stays.
func TestReadCacheOffRemovesKeptCachesAtStart(t *testing.T) {
	cfg := readCacheConfig(t, 1000)
	cfg.ReadCache = false
	root := cfg.readCacheRoot()
	kept := keptCache(t, root, "vol-kept", 1<<20, time.Minute)
	keptCache(t, root, "vol-live", 1<<20, time.Minute)
	liveNbdkit(t, cfg, 4242, "vol-live", 8192)

	cfg.startReadCacheLoop(t.Context())

	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(root)
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.Name() == "vol-kept" || strings.HasPrefix(e.Name(), readCacheTrash) {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "the kept cache and its trash copy are removed")
	assert.NoDirExists(t, kept)
	assert.DirExists(t, filepath.Join(root, "vol-live"))
}
