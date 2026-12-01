//test:in-package: asserts on buildArgs, the unexported nbdkit argv builder.

package nbd

import (
	"slices"
	"strings"
	"testing"
)

// TestBuildArgsForwardsReadCache pins that a cache directory and cap reach the
// plugin together, and that neither is sent unless both are set.
func TestBuildArgsForwardsReadCache(t *testing.T) {
	cfg := baseNBDKitConfig()
	cfg.ReadCacheDir = "/wal/viperblock-read-cache/vol-abc123"
	cfg.ReadCacheMB = 5120
	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Contains(args, "read_cache_dir=/wal/viperblock-read-cache/vol-abc123") || !slices.Contains(args, "read_cache_mb=5120") {
		t.Errorf("read cache not forwarded: %v", args)
	}

	for _, c := range []struct {
		dir string
		mb  int64
	}{{"", 5120}, {"/wal/x", 0}, {"", 0}} {
		cfg := baseNBDKitConfig()
		cfg.ReadCacheDir, cfg.ReadCacheMB = c.dir, c.mb
		args, err := cfg.buildArgs()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, a := range args {
			if strings.HasPrefix(a, "read_cache_") {
				t.Errorf("dir %q mb %d: unexpected %q", c.dir, c.mb, a)
			}
		}
	}
}
