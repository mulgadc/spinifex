package viperblock

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rcGiB = uint64(1) << 30

// readCacheConfig is a node with the cache on, a key, and a cache filesystem
// of totalGiB.
func readCacheConfig(t *testing.T, totalGiB uint64) *Config {
	t.Helper()
	base := t.TempDir()
	return &Config{
		BaseDir:         base,
		WALBaseDir:      filepath.Join(base, "wal"),
		ReadCache:       true,
		masterKey:       testMasterKey(t),
		readCacheStatfs: func(string) (uint64, error) { return totalGiB * rcGiB, nil },
	}
}

// keptCache makes a cache directory as a previous mount leaves it.
func keptCache(t *testing.T, root, volume string, usage int64, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(root, volume)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "ab"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, readCacheMarker), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, readCacheUsage), []byte(strconv.FormatInt(usage, 10)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ab", "unit-262144"), []byte("x"), 0o600))
	old := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(filepath.Join(dir, readCacheUsage), old, old))
	return dir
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
		"off":        func(c *Config) (string, bool) { c.ReadCache = false; return "vol-b", false },
		"cleartext":  func(c *Config) (string, bool) { c.masterKey = nil; return "vol-b", false },
		"read-only":  func(c *Config) (string, bool) { return "vol-b", true },
		"efi volume": func(c *Config) (string, bool) { return "vol-b-efi", false },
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
	root := cfg.readCacheRoot()
	require.NoError(t, os.MkdirAll(root, 0o700))
	keptCache(t, root, "vol-kept", 3<<30, time.Minute) // kept bytes count

	cfg.MountedVolumes = []MountedVolume{{Name: "vol-m", ReadCacheMB: 8192}}
	_, mb := cfg.reserveReadCache(ctx, "vol-a", 100*rcGiB, false)
	assert.Equal(t, int64(20480-8192-3072), mb, "the cap is cut to what is left")

	_, mb = cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Zero(t, mb, "no budget left")

	cfg.releaseReadCache("vol-a")
	_, mb = cfg.reserveReadCache(ctx, "vol-b", 100*rcGiB, false)
	assert.Positive(t, mb, "a failed mount gives its reservation back")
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

// TestReserveReadCacheDoesNotListCacheDirectories pins that the mount reads
// only each kept cache's usage file. A cache directory that cannot be listed
// does not stop or slow the decision.
func TestReserveReadCacheDoesNotListCacheDirectories(t *testing.T) {
	cfg := readCacheConfig(t, 100)
	root := cfg.readCacheRoot()
	require.NoError(t, os.MkdirAll(root, 0o700))
	dir := keptCache(t, root, "vol-kept", 2<<30, time.Minute)
	require.NoError(t, os.Chmod(filepath.Join(dir, "ab"), 0))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "ab"), 0o700) })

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

// TestSweepReadCacheKeepsVolumeState sets the cache root on the volume state
// directories and checks that an unmounted volume's unsealed WAL survives.
func TestSweepReadCacheKeepsVolumeState(t *testing.T) {
	ctx := t.Context()
	for _, where := range []string{"base_dir", "wal_base_dir"} {
		cfg := readCacheConfig(t, 1000)
		stateDir := cfg.BaseDir
		if where == "wal_base_dir" {
			stateDir = cfg.WALBaseDir
		}
		cfg.ReadCacheDir = stateDir
		wal := filepath.Join(stateDir, "vol-a", "wal", "chunks", "wal.00000001.bin")
		require.NoError(t, os.MkdirAll(filepath.Dir(wal), 0o700))
		require.NoError(t, os.WriteFile(wal, []byte("unsealed"), 0o600))

		root := cfg.readCacheRoot()
		require.NoError(t, os.MkdirAll(root, 0o700))
		keptCache(t, root, "vol-a", 1<<20, time.Minute)
		keptCache(t, root, "vol-mounted", 1<<20, time.Minute)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "no-marker"), 0o700))
		require.NoError(t, os.Symlink(filepath.Join(stateDir, "vol-a"), filepath.Join(root, "vol-link")))
		cfg.MountedVolumes = []MountedVolume{{Name: "vol-mounted"}}

		assert.Equal(t, 1, cfg.sweepReadCache(ctx, 0), where)
		assert.FileExists(t, wal, where)
		assert.NoDirExists(t, filepath.Join(root, "vol-a"), where)
		assert.DirExists(t, filepath.Join(root, "vol-mounted"), where)
		assert.DirExists(t, filepath.Join(root, "no-marker"), where)
		assert.FileExists(t, filepath.Join(root, "vol-link", "wal", "chunks", "wal.00000001.bin"), where)
	}
}

func TestSweepReadCacheIdleAge(t *testing.T) {
	cfg := readCacheConfig(t, 1000)
	root := cfg.readCacheRoot()
	require.NoError(t, os.MkdirAll(root, 0o700))
	keptCache(t, root, "vol-recent", 1<<20, time.Hour)
	keptCache(t, root, "vol-idle", 1<<20, 7*time.Hour)
	assert.Equal(t, 1, cfg.sweepReadCache(t.Context(), readCacheIdleAge))
	assert.DirExists(t, filepath.Join(root, "vol-recent"))
	assert.NoDirExists(t, filepath.Join(root, "vol-idle"))
}

func TestParseNbdkitCmdlineReadsReadCacheCap(t *testing.T) {
	disc, ok := parseNbdkitCmdline([]byte("nbdkit\x00--unix\x00/run/s.sock\x00/p/nbdkit-viperblock-plugin.so\x00volume=vol-a\x00read_cache_mb=5120\x00"))
	require.True(t, ok)
	assert.Equal(t, int64(5120), disc.ReadCacheMB)
}
