// Package ebsdump holds the backup directory format and the dump flow of spx
// admin ebs dump. A backup directory holds manifest.json, which names every
// object, and blobs/<sha256>, which holds each object body once.
package ebsdump

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
)

// FormatVersion is the manifest format that this package writes and reads.
const FormatVersion = 1

// Provider is the only EBS provider whose volumes a backup can hold.
const Provider = config.EBSProviderViperblockd

// Names in the backup directory.
const (
	ManifestName = "manifest.json"
	LockName     = ".lock"
	BlobsDir     = "blobs"
)

// ErrLocked is returned when another run holds the backup directory lock.
var ErrLocked = errors.New("another dump or load uses the backup directory")

// Role says why the backup holds an object.
type Role string

const (
	// RoleSelected is an object under a selected volume's prefix.
	RoleSelected Role = "selected"
	// RoleDependency is an object under a prefix that a selected volume reads.
	RoleDependency Role = "dependency"
	// RoleRecord is a volume or snapshot record of the control plane.
	RoleRecord Role = "record"
)

// Manifest is manifest.json, the commit point of a dump.
type Manifest struct {
	FormatVersion  int                 `json:"format_version"`
	Provider       string              `json:"provider"`
	CreatedAt      time.Time           `json:"created_at"`
	ToolVersion    string              `json:"tool_version"`
	Filters        []s3dump.FilterRule `json:"filters"`
	KeyFingerprint string              `json:"key_fingerprint"`
	MaxEpoch       uint64              `json:"max_epoch"`
	Accounts       []Account           `json:"accounts"`
	Volumes        []Volume            `json:"volumes"`
	Objects        []Object            `json:"objects"`
}

// Account is an account that owns a selected volume.
type Account struct {
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
}

// Volume is a selected volume. Snapshots are the snapshot IDs in the backup
// that read the volume; DependsOn are the prefixes that the volume reads.
type Volume struct {
	AccountID string   `json:"account_id"`
	VolumeID  string   `json:"volume_id"`
	Encrypted bool     `json:"encrypted"`
	Snapshots []string `json:"snapshots"`
	DependsOn []string `json:"depends_on"`
}

// Object is one object of the bucket. Its body is blobs/<SHA256>.
type Object struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	ETag   string `json:"etag"`
	SHA256 string `json:"sha256"`
	Role   Role   `json:"role"`
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Backup is a backup directory with a committed manifest.
type Backup struct {
	Dir      string
	Manifest Manifest
}

// LockDir takes flock(LOCK_EX) on <dir>/.lock without waiting. The caller
// holds it for the whole run and calls the returned function to release it.
func LockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, LockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the backup directory lock: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, dir)
		}
		return nil, fmt.Errorf("lock the backup directory: %w", err)
	}
	return func() { _ = f.Close() }, nil
}

// ReadBackup reads and checks the manifest of dir. It does not read blobs.
func ReadBackup(dir string) (*Backup, error) {
	m, err := readManifest(dir)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("%s has no %s", dir, ManifestName)
	}
	return &Backup{Dir: dir, Manifest: *m}, nil
}

// readManifest returns nil with no error when dir has no manifest.
func readManifest(dir string) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse the manifest: %w", err)
	}
	if m.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("the manifest has format version %d; this spx reads version %d", m.FormatVersion, FormatVersion)
	}
	for _, o := range m.Objects {
		if !sha256Pattern.MatchString(o.SHA256) {
			return nil, fmt.Errorf("the manifest names object %s with an invalid sha256 %q", o.Key, o.SHA256)
		}
	}
	return &m, nil
}

// BlobPath is the path of the blob with sha256 sum.
func (b *Backup) BlobPath(sum string) string {
	return blobPath(b.Dir, sum)
}

func blobPath(dir, sum string) string {
	return filepath.Join(dir, BlobsDir, sum)
}

// OpenBlob opens the body of o.
func (b *Backup) OpenBlob(o Object) (*os.File, error) {
	if !sha256Pattern.MatchString(o.SHA256) {
		return nil, fmt.Errorf("object %s has an invalid sha256 %q", o.Key, o.SHA256)
	}
	return os.Open(b.BlobPath(o.SHA256))
}

// VerifyBlob reads the body of o and checks its size and SHA-256.
func (b *Backup) VerifyBlob(o Object) error {
	f, err := b.OpenBlob(o)
	if err != nil {
		return fmt.Errorf("object %s: %w", o.Key, err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("object %s: read blob: %w", o.Key, err)
	}
	if n != o.Size {
		return fmt.Errorf("object %s: blob has %d bytes, the manifest names %d", o.Key, n, o.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != o.SHA256 {
		return fmt.Errorf("object %s: blob sha256 is %s, the manifest names %s", o.Key, got, o.SHA256)
	}
	return nil
}

// writeManifest writes m to <dir>/manifest.json through a synced temporary
// file and a rename, so a reader sees the old or the new manifest.
func writeManifest(dir string, m *Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".manifest-*.tmp")
	if err != nil {
		return fmt.Errorf("write the manifest: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write the manifest: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync the manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write the manifest: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, ManifestName)); err != nil {
		return fmt.Errorf("commit the manifest: %w", err)
	}
	return syncDir(dir)
}

// writeBlob copies r to blobs/<sha256> through a synced temporary file and
// returns the sum and the byte count.
func writeBlob(dir string, r io.Reader) (string, int64, error) {
	blobs := filepath.Join(dir, BlobsDir)
	tmp, err := os.CreateTemp(blobs, ".blob-*.tmp")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err := os.Rename(tmp.Name(), blobPath(dir, sum)); err != nil {
		return "", 0, err
	}
	return sum, n, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}
