// Package releasebuild is the formation's recorded release: the highest
// versioned build any node has started on. A daemon refuses to start below it.
package releasebuild

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// Key is the record in the cluster-config bucket, which has no TTL.
const Key = "release-build"

// Version is the order of a build: its release and the commits after it.
type Version struct {
	Major, Minor, Patch, Commits int
}

// buildTag is the tag a build carries for how it was made: a dev release, or
// a changed tree or active workspace. It names no release and does not order.
var buildTag = regexp.MustCompile(`(?:-dev|-dirty(?:\.[0-9a-f]+)?)$`)

// versionForm matches v1.2.3 and v1.2.3-12-gabc1234, without a build tag.
var versionForm = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?$`)

func untagged(build string) string { return buildTag.ReplaceAllString(build, "") }

// Same reports whether a and b are one build, whatever their build tags.
func Same(a, b string) bool { return untagged(a) == untagged(b) }

// Parse reads a build version. A build without one, such as "dev" from a plain
// go build or a bare commit from an untagged checkout, reports false.
func Parse(build string) (Version, bool) {
	m := versionForm.FindStringSubmatch(untagged(build))
	if m == nil {
		return Version{}, false
	}
	n := func(s string) int {
		v, _ := strconv.Atoi(s) // digits only; an empty count is 0
		return v
	}
	return Version{Major: n(m[1]), Minor: n(m[2]), Patch: n(m[3]), Commits: n(m[4])}, true
}

// Compare orders v against o: -1, 0 or +1.
func (v Version) Compare(o Version) int {
	return cmp.Or(cmp.Compare(v.Major, o.Major), cmp.Compare(v.Minor, o.Minor),
		cmp.Compare(v.Patch, o.Patch), cmp.Compare(v.Commits, o.Commits))
}

// ErrRefused marks every refusal: no retry clears one.
var ErrRefused = errors.New("refusing to start")

// Admit checks this build against the record. recorded is "" when there is no
// record. raise reports that this build must be recorded. A build with no
// version has no order, so it starts with a warning and is never recorded.
func Admit(own, recorded string) (raise bool, err error) {
	ownV, ok := Parse(own)
	if !ok {
		slog.Warn("This build has no release version, so it is not checked against the formation's recorded build",
			"build", own, "recorded", recorded)
		return false, nil
	}
	if recorded == "" {
		return true, nil
	}
	recV, ok := Parse(recorded)
	if !ok {
		return false, fmt.Errorf("%w: the formation records build %q, which this build cannot read", ErrRefused, recorded)
	}
	switch ownV.Compare(recV) {
	case -1:
		return false, fmt.Errorf("%w: this build %s is older than %s, which the formation already runs; install %s or later", ErrRefused, own, recorded, recorded)
	case 1:
		return true, nil
	}
	return false, nil
}

// KV is the part of a JetStream key-value bucket the store uses.
type KV interface {
	Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error)
	Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error)
	Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error)
}

// Store reads and compare-and-sets the record.
type Store struct{ kv KV }

// NewStore returns a store over kv, which should read through the stream leader.
func NewStore(kv KV) *Store { return &Store{kv: kv} }

type record struct {
	Build string `json:"build"`
}

// Read returns the recorded build and its revision; "" at 0 when absent.
func (s *Store) Read(ctx context.Context) (string, uint64, error) {
	e, err := s.kv.Get(ctx, Key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("read %s: %w", Key, err)
	}
	var r record
	if err := json.Unmarshal(e.Value(), &r); err != nil {
		return "", 0, fmt.Errorf("decode %s: %w", Key, err)
	}
	return r.Build, e.Revision(), nil
}

// Write records build if the record is still at rev (0: absent). A record
// that changed returns an error kvstore.IsRevisionConflict accepts.
func (s *Store) Write(ctx context.Context, build string, rev uint64) error {
	data, err := json.Marshal(record{Build: build})
	if err != nil {
		return err
	}
	if rev == 0 {
		_, err = s.kv.Create(ctx, Key, data)
	} else {
		_, err = s.kv.Update(ctx, Key, data, rev)
	}
	if err != nil && !kvstore.IsRevisionConflict(err) {
		return fmt.Errorf("write %s: %w", Key, err)
	}
	return err
}
