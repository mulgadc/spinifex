package s3dump

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FormatVersion is the archive format version that this package writes.
const FormatVersion = 1

// MaxObjects is the largest object index that a numbered entry name holds.
const MaxObjects = 999_999_999

// Entry names in an archive.
const (
	manifestName  = "manifest.json"
	endName       = "end.json"
	objectsDir    = "objects/"
	recordSuffix  = ".json"
	indexDigits   = 9
	entryFileMode = 0o600
)

var (
	// ErrUnsupportedFormat is returned for an archive with an unknown format version.
	ErrUnsupportedFormat = errors.New("unsupported archive format")
	// ErrCorrupt is returned for an archive with a bad entry, record or checksum.
	ErrCorrupt = errors.New("corrupt archive")
	// ErrChecksum is returned when a body does not agree with its record.
	// It wraps ErrCorrupt.
	ErrChecksum = fmt.Errorf("%w: body does not match its record", ErrCorrupt)
	// ErrIncomplete is returned for an archive that ends before it is complete.
	ErrIncomplete = errors.New("incomplete archive")
)

// Manifest is the first entry of an archive. Objects holds every selected
// object in index order, with its size at list time.
type Manifest struct {
	FormatVersion int              `json:"format_version"`
	Source        string           `json:"source"`
	Filters       []FilterRule     `json:"filters"`
	Created       time.Time        `json:"created"`
	ToolVersion   string           `json:"tool_version"`
	Buckets       []ManifestBucket `json:"buckets"`
	Objects       []ManifestObject `json:"objects"`
}

// ManifestBucket is a bucket in the dump, also when it has no objects.
type ManifestBucket struct {
	Name string `json:"name"`
}

// ManifestObject is one listed object. Index starts at 1 and increases.
type ManifestObject struct {
	Index  int    `json:"index"`
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Size   int64  `json:"size"`
}

// ObjectInfo is the object data that a record keeps, as read from the store.
type ObjectInfo struct {
	ETag         string            `json:"etag"`
	ContentType  string            `json:"content_type"`
	Metadata     map[string]string `json:"metadata"`
	LastModified time.Time         `json:"last_modified"`
}

// ObjectRecord follows each body: its size and SHA-256 as written, and the
// object data with the SHA-256 of its JSON encoding.
type ObjectRecord struct {
	ObjectInfo

	Bucket     string `json:"bucket"`
	Key        string `json:"key"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	InfoSHA256 string `json:"info_sha256"`
}

// infoSum is the SHA-256 of the JSON encoding of info. Map keys encode in
// sorted order, so a decoded copy of info gives the same sum.
func infoSum(info ObjectInfo) (string, error) {
	b, err := json.Marshal(info)
	if err != nil {
		return "", fmt.Errorf("encode object data: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// End is the last entry: the count of object bodies and the skipped objects.
type End struct {
	Objects int             `json:"objects"`
	Skipped []SkippedObject `json:"skipped"`
}

// SkippedObject is a listed object that the dump did not write.
type SkippedObject struct {
	Index  int    `json:"index"`
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// validate checks the rules that the writer and the reader share.
func (m *Manifest) validate() error {
	if m.FormatVersion != FormatVersion {
		return fmt.Errorf("%w: version %d", ErrUnsupportedFormat, m.FormatVersion)
	}
	buckets := make(map[string]bool, len(m.Buckets))
	for _, b := range m.Buckets {
		if b.Name == "" || buckets[b.Name] {
			return fmt.Errorf("manifest: empty or repeated bucket %q", b.Name)
		}
		buckets[b.Name] = true
	}
	prev := 0
	for _, o := range m.Objects {
		if o.Index <= prev || o.Index > MaxObjects {
			return fmt.Errorf("manifest: object index %d is out of order or range", o.Index)
		}
		if !buckets[o.Bucket] {
			return fmt.Errorf("manifest: object %d is in bucket %q, which is not listed", o.Index, o.Bucket)
		}
		if o.Size < 0 {
			return fmt.Errorf("manifest: object %d has size %d", o.Index, o.Size)
		}
		prev = o.Index
	}
	return nil
}

// objectsByIndex indexes the manifest objects.
func (m *Manifest) objectsByIndex() map[int]ManifestObject {
	byIndex := make(map[int]ManifestObject, len(m.Objects))
	for _, o := range m.Objects {
		byIndex[o.Index] = o
	}
	return byIndex
}

// reconcile checks that each manifest object has a body or a skipped entry,
// and not both.
func reconcile(byIndex map[int]ManifestObject, written map[int]bool, skipped []SkippedObject) error {
	done := maps.Clone(written)
	for _, s := range skipped {
		o, ok := byIndex[s.Index]
		if !ok || done[s.Index] {
			return fmt.Errorf("skipped object %d is not in the manifest or also has a body", s.Index)
		}
		if o.Bucket != s.Bucket || o.Key != s.Key {
			return fmt.Errorf("skipped object %d does not match the manifest", s.Index)
		}
		done[s.Index] = true
	}
	var missing []int
	for i := range byIndex {
		if !done[i] {
			missing = append(missing, i)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("%d objects have no body and no skipped entry, first index %d", len(missing), missing[0])
	}
	return nil
}

func bodyName(index int) string {
	return fmt.Sprintf("%s%0*d", objectsDir, indexDigits, index)
}

func recordName(index int) string {
	return bodyName(index) + recordSuffix
}

// parseBodyName returns the index of a body entry name, or false.
func parseBodyName(name string) (int, bool) {
	digits, ok := strings.CutPrefix(name, objectsDir)
	if !ok || len(digits) != indexDigits {
		return 0, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	index, err := strconv.Atoi(digits)
	if err != nil || index < 1 {
		return 0, false
	}
	return index, true
}
