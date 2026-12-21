// Package releasebuild is the formation's recorded release: the highest build
// any node has started on. A daemon refuses to start below it.
package releasebuild

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// versionForm matches v1.2.3, v1.2.3-dev, v1.2.3-12-gabc1234, and that
// form with -dev or -dirty.<tree>. The suffixes do not order.
var versionForm = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?(?:-dev|-dirty\.[0-9a-f]+)?$`)

// Parse reads a build version. A build without one of the forms above, such
// as "dev" from a plain go build, has no order and reports false.
func Parse(build string) (Version, bool) {
	m := versionForm.FindStringSubmatch(build)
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
// record. A build with no version form starts only alone on a formation with no
// record. raise reports that this build must be recorded.
func Admit(own, recorded string, multiNode bool) (raise bool, err error) {
	ownV, ok := Parse(own)
	if !ok {
		if multiNode || recorded != "" {
			return false, fmt.Errorf("%w: build %q has no release version, so the formation cannot check it; install a release build", ErrRefused, own)
		}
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
