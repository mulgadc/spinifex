package s3dump

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// ErrOutputExists is returned when the dump file already exists. A dump never
// replaces a file.
var ErrOutputExists = errors.New("output file exists")

// ErrNoSpace is returned when the target filesystem cannot hold the dump.
var ErrNoSpace = errors.New("not enough free space for the dump")

// Bytes that an archive adds for each object (two tar headers, the record and
// padding) and once (manifest overhead and end.json), as an upper estimate.
const (
	objectOverhead  = 4 * tarBlockSize
	archiveOverhead = 64 << 10
)

// FreeSpaceFunc returns the bytes that an unprivileged user can write in dir.
type FreeSpaceFunc func(dir string) (uint64, error)

// StatfsFreeSpace is the free space of the filesystem that holds dir.
func StatfsFreeSpace(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // Bsize is a positive block size.
}

// EstimatedSize is the largest archive that plan gives without compression.
func (p *DumpPlan) EstimatedSize() int64 {
	var meta int64
	for _, o := range p.Manifest.Objects {
		meta += int64(len(o.Bucket)+len(o.Key)) + 64
	}
	return p.Bytes + int64(p.Objects)*objectOverhead + 2*meta + archiveOverhead
}

// CheckOutput stops when path exists or when its filesystem cannot hold the
// archive of plan. It writes nothing.
func CheckOutput(plan *DumpPlan, path string, freeSpace FreeSpaceFunc) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrOutputExists, path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if freeSpace == nil {
		freeSpace = StatfsFreeSpace
	}
	free, err := freeSpace(filepath.Dir(path))
	if err != nil {
		return err
	}
	need := plan.EstimatedSize()
	if need > 0 && uint64(need) > free {
		return fmt.Errorf("%w: %s needs up to %d bytes, %d are free", ErrNoSpace, filepath.Dir(path), need, free)
	}
	return nil
}

// DumpToFile writes the archive to a new temporary file next to path, syncs
// it and publishes it with link(2), which fails if path now exists. It removes
// only its own temporary file, on success and on failure.
func DumpToFile(ctx context.Context, store objectprovider.ObjectStore, plan *DumpPlan, path string, compress bool, freeSpace FreeSpaceFunc) (*DumpResult, error) {
	if err := CheckOutput(plan, path, freeSpace); err != nil {
		return nil, err
	}
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, "."+base+".*.partial")
	if err != nil {
		return nil, fmt.Errorf("create temporary file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()

	res, err := WriteDump(ctx, store, plan, tmp, compress)
	if err != nil {
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("sync %s: %w", tmp.Name(), err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close %s: %w", tmp.Name(), err)
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("%w: %s", ErrOutputExists, path)
		}
		return nil, fmt.Errorf("publish %s: %w", path, err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return res, nil
}
