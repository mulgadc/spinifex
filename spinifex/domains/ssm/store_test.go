package ssm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	acct   = "111122223333"
	region = "ap-southeast-2"
)

type fixture struct {
	store *Store
	js    jetstream.JetStream
	kv    jetstream.KeyValue
	now   time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clustersize.DeclareForTest(t, 1)
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	s, err := Open(ctx, js, testMasterKey)
	require.NoError(t, err)
	kv, err := js.KeyValue(ctx, Bucket)
	require.NoError(t, err)
	f := &fixture{store: s, js: js, kv: kv, now: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	s.Now = func() time.Time { return f.now }
	return f
}

// keys lists the keys left once every background cleanup has ended.
func (f *fixture) keys(t *testing.T, prefix string) []string {
	t.Helper()
	f.store.purging.Wait()
	return f.keysNow(t, prefix)
}

func (f *fixture) keysNow(t *testing.T, prefix string) []string {
	t.Helper()
	ks, err := f.kv.Keys(context.Background())
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil
	}
	require.NoError(t, err)
	var out []string
	for _, k := range ks {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func (f *fixture) put(t *testing.T, name, value string) Parameter {
	t.Helper()
	p, err := f.store.Put(context.Background(), PutRequest{
		Account: acct, Region: region, Name: name, Type: "String", Value: value, Overwrite: true, User: "arn:aws:iam::111122223333:user/leo",
	})
	require.NoError(t, err)
	return p
}

func (f *fixture) get(name string, sel Selector) (Parameter, error) {
	return f.store.Get(context.Background(), acct, region, name, sel)
}

func TestPutAndGet(t *testing.T) {
	f := newFixture(t)
	p, err := f.store.Put(context.Background(), PutRequest{
		Account: acct, Region: region, Name: "/app/db/host", Type: "String", Value: "db.internal", Description: "primary", User: "arn:aws:iam::111122223333:user/leo",
	})
	require.NoError(t, err)

	assert.Equal(t, int64(1), p.Version)
	assert.Equal(t, "text", p.DataType)
	assert.Equal(t, "Standard", p.Tier)
	assert.Equal(t, f.now, p.LastModifiedDate)
	assert.Equal(t, "arn:aws:iam::111122223333:user/leo", p.LastModifiedUser)

	// One history and one version record, both under the account and Region so
	// a listing can scope by prefix.
	assert.Equal(t, []string{"p.111122223333.ap-southeast-2." + segmentedName("/app/db/host")}, f.keys(t, "p."))
	vks := f.keys(t, "v.111122223333.ap-southeast-2.")
	require.Len(t, vks, 1)
	assert.Len(t, strings.Split(vks[0], "."), 5, "a version key holds no part of the name")

	got, err := f.get("/app/db/host", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "db.internal", got.Value)
	assert.Equal(t, "primary", got.Description)

	_, err = f.store.Get(context.Background(), acct, "us-east-1", "/app/db/host", Selector{})
	assert.ErrorIs(t, err, ErrParameterNotFound)
	_, err = f.store.Get(context.Background(), "999988887777", region, "/app/db/host", Selector{})
	assert.ErrorIs(t, err, ErrParameterNotFound)
}

// Names may hold dots, including repeated ones, which NATS would otherwise
// read as empty key tokens.
func TestPutNameWithDots(t *testing.T) {
	f := newFixture(t)
	f.put(t, "/a..b/c.d", "v")
	got, err := f.get("/a..b/c.d", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "v", got.Value)
}

// A refused Put leaves no version record behind, because the refusal is a
// decided failure.
func TestPutRefusalsWriteNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Value: "v"})
	assert.ErrorIs(t, err, ErrParameterTypeRequired)
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Type: "String", Value: "abc", AllowedPattern: `^\d+$`})
	assert.ErrorIs(t, err, ErrPatternMismatch)
	assert.Empty(t, f.keys(t, ""))

	f.put(t, "n", "v1")
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Type: "String", Value: "v2"})
	assert.ErrorIs(t, err, ErrParameterAlreadyExists)
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Type: "SecureString", Value: "v2", Overwrite: true})
	assert.ErrorIs(t, err, ErrHierarchyTypeMismatch)
	assert.Len(t, f.keys(t, "v."), 1)
}

func TestOverwriteInheritsFromLatest(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.store.Put(ctx, PutRequest{
		Account: acct, Region: region, Name: "n", Type: "String", Value: "42", Description: "port", AllowedPattern: `^\d+$`,
	})
	require.NoError(t, err)

	p, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Value: "43", Overwrite: true})
	require.NoError(t, err)
	assert.Equal(t, int64(2), p.Version)
	assert.Equal(t, "String", p.Type)
	assert.Equal(t, "port", p.Description)

	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Value: "abc", Overwrite: true})
	assert.ErrorIs(t, err, ErrPatternMismatch, "the inherited pattern applies")
}

func TestGetBySelector(t *testing.T) {
	f := newFixture(t)
	f.put(t, "n", "v1")
	f.put(t, "n", "v2")
	_, err := f.store.Label(context.Background(), acct, region, "n", 1, []string{"stable"})
	require.NoError(t, err)

	latest, err := f.get("n", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "v2", latest.Value)

	first, err := f.get("n", Selector{Version: 1})
	require.NoError(t, err)
	assert.Equal(t, "v1", first.Value)
	assert.Equal(t, []string{"stable"}, first.Labels)

	labelled, err := f.get("n", Selector{Label: "stable"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), labelled.Version)

	_, err = f.get("n", Selector{Version: 3})
	assert.ErrorIs(t, err, ErrParameterVersionNotFound)
	_, err = f.get("n", Selector{Label: "missing"})
	assert.ErrorIs(t, err, ErrParameterVersionNotFound)
}

// Versions are records of their own rather than KV revisions, which is why
// the bucket keeps one revision per key.
func TestEachVersionIsItsOwnKey(t *testing.T) {
	f := newFixture(t)
	for i := range 3 {
		f.put(t, "n", strconv.Itoa(i))
	}
	assert.Len(t, f.keys(t, "v."), 3)
	assert.Len(t, f.keys(t, "p."), 1)

	h, _, err := f.store.History(context.Background(), acct, region, "n", 0, maxParameterVersions)
	require.NoError(t, err)
	require.Len(t, h, 3)
	for i, p := range h {
		assert.Equal(t, int64(i+1), p.Version)
		assert.Equal(t, strconv.Itoa(i), p.Value)
	}
}

func TestVersionLimitDisplacesOldest(t *testing.T) {
	f := newFixture(t)
	for i := range maxParameterVersions + 1 {
		f.put(t, "n", strconv.Itoa(i))
	}
	_, err := f.get("n", Selector{Version: 1})
	assert.ErrorIs(t, err, ErrParameterVersionNotFound)
	latest, err := f.get("n", Selector{})
	require.NoError(t, err)
	assert.Equal(t, int64(maxParameterVersions+1), latest.Version)

	// The displaced version's record is removed, not merely unreferenced.
	assert.Len(t, f.keys(t, "v."), maxParameterVersions)
}

func TestVersionLimitRefusesLabelledOldest(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for i := range maxParameterVersions {
		f.put(t, "n", strconv.Itoa(i))
	}
	_, err := f.store.Label(ctx, acct, region, "n", 1, []string{"keep"})
	require.NoError(t, err)

	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "n", Value: "x", Overwrite: true})
	assert.ErrorIs(t, err, ErrParameterMaxVersionLimitExceeded)
	assert.Len(t, f.keys(t, "v."), maxParameterVersions)

	_, _, err = f.store.Unlabel(ctx, acct, region, "n", 1, []string{"keep"})
	require.NoError(t, err)
	p := f.put(t, "n", "x")
	assert.Equal(t, int64(maxParameterVersions+1), p.Version)
}

func TestLabelMovesBetweenVersions(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "n", "v1")
	f.put(t, "n", "v2")

	v, err := f.store.Label(ctx, acct, region, "n", 1, []string{"prod"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), v)

	v, err = f.store.Label(ctx, acct, region, "n", 0, []string{"prod"})
	require.NoError(t, err)
	assert.Equal(t, int64(2), v, "zero labels the latest version")

	first, err := f.get("n", Selector{Version: 1})
	require.NoError(t, err)
	assert.Empty(t, first.Labels)

	_, err = f.store.Label(ctx, acct, region, "n", 9, []string{"prod"})
	assert.ErrorIs(t, err, ErrParameterVersionNotFound)
	_, err = f.store.Label(ctx, acct, region, "missing", 0, []string{"prod"})
	assert.ErrorIs(t, err, ErrParameterNotFound)
}

func TestLabelLimit(t *testing.T) {
	f := newFixture(t)
	f.put(t, "n", "v")
	labels := make([]string, maxLabelsPerVersion+1)
	for i := range labels {
		labels[i] = fmt.Sprintf("l%d", i)
	}
	_, err := f.store.Label(context.Background(), acct, region, "n", 1, labels[:maxLabelsPerVersion])
	require.NoError(t, err)
	_, err = f.store.Label(context.Background(), acct, region, "n", 1, labels[maxLabelsPerVersion:])
	assert.ErrorIs(t, err, ErrParameterVersionLabelLimitExceeded)
}

func TestUnlabel(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "n", "v")
	_, err := f.store.Label(ctx, acct, region, "n", 1, []string{"a", "b"})
	require.NoError(t, err)

	removed, invalid, err := f.store.Unlabel(ctx, acct, region, "n", 1, []string{"a", "a", "zzz"})
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, removed)
	assert.Equal(t, []string{"zzz"}, invalid)

	got, err := f.get("n", Selector{})
	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, got.Labels)

	_, _, err = f.store.Unlabel(ctx, acct, region, "n", 9, []string{"b"})
	assert.ErrorIs(t, err, ErrParameterVersionNotFound)
}

func TestListScopesToAccountAndRegion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/a", "1")
	f.put(t, "/b", "1")
	f.put(t, "/b", "2")
	_, err := f.store.Put(ctx, PutRequest{Account: "999988887777", Region: region, Name: "/a", Type: "String", Value: "other"})
	require.NoError(t, err)
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: "us-east-1", Name: "/a", Type: "String", Value: "other"})
	require.NoError(t, err)

	got, err := f.store.List(ctx, acct, region)
	require.NoError(t, err)
	slices.SortFunc(got, func(a, b Parameter) int { return strings.Compare(a.Name, b.Name) })
	require.Len(t, got, 2)
	assert.Equal(t, "/a", got[0].Name)
	assert.Equal(t, "2", got[1].Value, "List returns the latest version")
}

// A deleted parameter's name can be used again at once, from version 1, as
// the run recorded on Store.Delete showed real AWS allows.
func TestDeleteRemovesEveryRecord(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "n", "v1")
	f.put(t, "n", "v2")

	require.NoError(t, f.store.Delete(ctx, acct, region, "n"))
	assert.Empty(t, f.keys(t, ""))
	_, err := f.get("n", Selector{})
	assert.ErrorIs(t, err, ErrParameterNotFound)
	assert.ErrorIs(t, f.store.Delete(ctx, acct, region, "n"), ErrParameterNotFound)

	p := f.put(t, "n", "fresh")
	assert.Equal(t, int64(1), p.Version, "a recreated parameter starts again at version one")
}

// Concurrent overwrites each take a distinct version, and a writer that runs
// out of attempts removes the record it wrote, so every version record left
// is one the history names.
func TestConcurrentOverwrites(t *testing.T) {
	f := newFixture(t)
	f.put(t, "n", "0")
	const n = 8
	versions := make([]int64, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			p, err := f.store.Put(context.Background(), PutRequest{Account: acct, Region: region, Name: "n", Value: strconv.Itoa(i), Overwrite: true})
			versions[i], errs[i] = p.Version, err
		})
	}
	wg.Wait()

	seen := map[int64]bool{}
	for i := range n {
		if errs[i] != nil {
			assert.ErrorIs(t, errs[i], ErrTooManyUpdates)
			continue
		}
		assert.False(t, seen[versions[i]], "version %d granted twice", versions[i])
		seen[versions[i]] = true
	}
	h, _, err := f.store.History(context.Background(), acct, region, "n", 0, maxParameterVersions)
	require.NoError(t, err)
	assert.Len(t, h, len(seen)+1)
	assert.Len(t, f.keys(t, "v."), len(h))
}

func TestOpenRefusesNonDurableBucket(t *testing.T) {
	clustersize.DeclareForTest(t, 1)
	ctx := context.Background()
	for name, cfg := range map[string]jetstream.KeyValueConfig{
		"expiring": {Bucket: Bucket, History: 1, Storage: jetstream.FileStorage, TTL: time.Hour},
		"memory":   {Bucket: Bucket, History: 1, Storage: jetstream.MemoryStorage},
		"capped":   {Bucket: Bucket, History: 1, Storage: jetstream.FileStorage, MaxBytes: 1 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, js := testutil.StartTestJetStream(t)
			_, err := js.CreateKeyValue(ctx, cfg)
			require.NoError(t, err)
			_, err = Open(ctx, js, testMasterKey)
			assert.Error(t, err, "opened a bucket that can lose records")
		})
	}
}

// SSM treats a root name with and without its leading slash as one
// parameter, and keeps the name it was created with.
func TestRootNameWithAndWithoutSlashIsOneParameter(t *testing.T) {
	f := newFixture(t)
	f.put(t, "TestParam1", "v1")
	p := f.put(t, "/TestParam1", "v2")
	assert.Equal(t, int64(2), p.Version)
	assert.Equal(t, "TestParam1", p.Name)
	assert.Len(t, f.keys(t, "p."), 1)

	got, err := f.get("/TestParam1", Selector{Version: 1})
	require.NoError(t, err)
	assert.Equal(t, "v1", got.Value)
	require.NoError(t, f.store.Delete(context.Background(), acct, region, "/TestParam1"))
	assert.Empty(t, f.keys(t, ""))
}

// A name is unique only within a Region, so the same name in two Regions of
// one account is two parameters.
func TestSameNameInTwoRegionsIsTwoParameters(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/db", "sydney")
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: "us-east-1", Name: "/app/db", Type: "String", Value: "virginia"})
	require.NoError(t, err)

	got, err := f.get("/app/db", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "sydney", got.Value)
	assert.Equal(t, int64(1), got.Version)

	require.NoError(t, f.store.Delete(ctx, acct, "us-east-1", "/app/db"))
	got, err = f.get("/app/db", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "sydney", got.Value)
}

// The segmented key layout gives each level of a name its own key token, so a
// path read is a NATS filter over the levels.
func TestSegmentedKeys(t *testing.T) {
	f := newFixture(t)
	f.put(t, "/app/prod/db", "v")
	assert.Equal(t, []string{"p.111122223333.ap-southeast-2.YXBw.cHJvZA.ZGI"}, f.keys(t, "p."))
}

func TestListPath(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range []string{"/app", "/app/db", "/app/v1.2", "/app/prod/db", "/other/x", "root"} {
		f.put(t, name, name)
	}
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: "us-east-1", Name: "/app/db", Type: "String", Value: "elsewhere"})
	require.NoError(t, err)

	names := func(path string, recursive bool) []string {
		got, err := f.store.ListPath(ctx, acct, region, path, recursive)
		require.NoError(t, err)
		var out []string
		for _, p := range got {
			out = append(out, p.Name)
		}
		slices.Sort(out)
		return out
	}
	assert.Equal(t, []string{"/app/db", "/app/v1.2"}, names("/app", false), "a dot in a name is not a level")
	assert.Equal(t, []string{"/app/db", "/app/prod/db", "/app/v1.2"}, names("/app", true))
	assert.Equal(t, []string{"/app/db", "/app/prod/db", "/app/v1.2"}, names("/app/", true))
	assert.Equal(t, []string{"/app", "root"}, names("/", false))
	assert.Len(t, names("/", true), 6)
	assert.Empty(t, names("/missing", true))
}

// An empty level is encoded as "=", because NATS refuses an empty key token.
func TestEmptyLevelInName(t *testing.T) {
	f := newFixture(t)
	f.put(t, "/a//b", "v")
	got, err := f.get("/a//b", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "v", got.Value)
	assert.Equal(t, []string{"p.111122223333.ap-southeast-2.YQ.=.Yg"}, f.keys(t, "p."))
}

// The history holds a copy of the latest version, so reading the latest
// version, alone or through a path, needs no version record.
func TestLatestVersionComesFromTheHistory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/db", "v1")
	f.put(t, "/app/db", "v2")
	_, err := f.store.Label(ctx, acct, region, "/app/db", 0, []string{"live"})
	require.NoError(t, err)

	for _, k := range f.keys(t, "v.") {
		require.NoError(t, f.kv.Delete(ctx, k))
	}

	got, err := f.get("/app/db", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "v2", got.Value)
	assert.Equal(t, int64(2), got.Version)
	assert.Equal(t, []string{"live"}, got.Labels)

	listed, err := f.store.ListPath(ctx, acct, region, "/app", false)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "v2", listed[0].Value)

	_, err = f.get("/app/db", Selector{Version: 1})
	assert.ErrorIs(t, err, ErrParameterVersionNotFound, "an older version still needs its record")
}

func TestListTaggedParametersScopedToAccountAndRegion(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	for _, scope := range []struct{ account, region, name string }{
		{acct, region, "/app/db"},
		{acct, "us-east-1", "/foreign/region"},
		{"999988887777", region, "/foreign/account"},
	} {
		_, err := f.store.Put(ctx, PutRequest{
			Account: scope.account, Region: scope.region, Name: scope.name,
			Type: "String", Value: "v", Tags: []Tag{{"env", "dev"}},
		})
		require.NoError(t, err)
	}
	got, err := f.store.ListTaggedParameters(ctx, acct, region)
	require.NoError(t, err)
	assert.Equal(t, []ParameterTags{{Name: "/app/db", Tags: map[string]string{"env": "dev"}}}, got)

	require.NoError(t, f.store.RemoveTags(ctx, acct, region, "/app/db", []string{"env"}))
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/app/db", Value: "v2", Overwrite: true})
	require.NoError(t, err)
	got, err = f.store.ListTaggedParameters(ctx, acct, region)
	require.NoError(t, err)
	assert.Equal(t, []ParameterTags{{Name: "/app/db", Tags: map[string]string{}}}, got)
}

func TestTagsApplyOnCreate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/app/db", Type: "String", Value: "v1", Tags: []Tag{{"Owner", "leo"}}})
	require.NoError(t, err)
	f.put(t, "/app/db", "v2")

	tags, err := f.store.ListTags(ctx, acct, region, "/app/db")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Owner": "leo"}, tags, "an overwrite keeps the tags")

	_, err = f.store.ListTags(ctx, acct, region, "/missing")
	assert.ErrorIs(t, err, ErrParameterNotFound)
}

// AWS refuses Tags with Overwrite whether or not the parameter exists. This
// replays the put-parameter calls tried against real AWS on 2026-12-18; see
// TagsWithOverwriteMessage for the commands and the error AWS returned.
func TestTagsWithOverwriteRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	req := PutRequest{Account: acct, Region: region, Name: "/test/tags", Type: "String", Value: "v1", Overwrite: true, Tags: []Tag{{"k", "v"}}}
	_, err := f.store.Put(ctx, req)
	assert.ErrorIs(t, err, ErrTagsWithOverwrite)
	assert.Empty(t, f.keys(t, ""))

	f.put(t, "/test/tags", "v1")
	_, err = f.store.Put(ctx, req)
	assert.ErrorIs(t, err, ErrTagsWithOverwrite)
	assert.Len(t, f.keys(t, "v."), 1)
}

func TestAddAndRemoveTags(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/db", "v")

	var tags []Tag
	for i := range maxTagsPerParameter {
		tags = append(tags, Tag{"k" + strconv.Itoa(i), "v"})
	}
	require.NoError(t, f.store.AddTags(ctx, acct, region, "/app/db", tags))
	require.NoError(t, f.store.AddTags(ctx, acct, region, "/app/db", []Tag{{"k0", "replaced"}}), "replacing a key adds no tag")
	err := f.store.AddTags(ctx, acct, region, "/app/db", []Tag{{"one-too-many", "v"}})
	assert.ErrorIs(t, err, ErrTooManyTags)

	require.NoError(t, f.store.RemoveTags(ctx, acct, region, "/app/db", []string{"k1", "not-there"}))
	got, err := f.store.ListTags(ctx, acct, region, "/app/db")
	require.NoError(t, err)
	assert.Len(t, got, maxTagsPerParameter-1)
	assert.Equal(t, "replaced", got["k0"])

	assert.ErrorIs(t, f.store.AddTags(ctx, acct, region, "/missing", []Tag{{"k", "v"}}), ErrParameterNotFound)
	assert.ErrorIs(t, f.store.RemoveTags(ctx, acct, region, "/missing", []string{"k"}), ErrParameterNotFound)
}

// PutParameter refuses more than 50 tags and creates nothing. This replays the
// put-parameter call tried against real AWS on 2026-12-18; see
// TooManyTagsOnPutMessage for the command and the error AWS returned.
func TestPutRefusesTooManyTags(t *testing.T) {
	f := newFixture(t)
	var tags []Tag
	for i := range maxTagsPerParameter + 1 {
		tags = append(tags, Tag{"k" + strconv.Itoa(i), "v"})
	}
	_, err := f.store.Put(context.Background(), PutRequest{Account: acct, Region: region, Name: "/test/tags51", Type: "String", Value: "v", Tags: tags})
	assert.ErrorIs(t, err, ErrTooManyTags)
	assert.Empty(t, f.keys(t, ""))

	tags = tags[1:]
	_, err = f.store.Put(context.Background(), PutRequest{Account: acct, Region: region, Name: "/test/tags50", Type: "String", Value: "v", Tags: tags})
	require.NoError(t, err)
}

func TestInvalidTagsWriteNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	bad := []Tag{{"k#", "v"}}
	var ve *ValidationError

	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/test/badtag", Type: "String", Value: "v", Tags: bad})
	assert.ErrorAs(t, err, &ve)
	assert.Empty(t, f.keys(t, ""))

	f.put(t, "/app/db", "v")
	assert.ErrorAs(t, f.store.AddTags(ctx, acct, region, "/app/db", bad), &ve)
	assert.ErrorAs(t, f.store.RemoveTags(ctx, acct, region, "/app/db", []string{""}), &ve)
	tags, err := f.store.ListTags(ctx, acct, region, "/app/db")
	require.NoError(t, err)
	assert.Empty(t, tags)
}

var testMasterKey = bytes.Repeat([]byte{7}, 32)

func TestOpenRefusesMissingMasterKey(t *testing.T) {
	clustersize.DeclareForTest(t, 1)
	_, _, js := testutil.StartTestJetStream(t)
	_, err := Open(context.Background(), js, nil)
	assert.Error(t, err)
	_, err = Open(context.Background(), js, []byte("short"))
	assert.Error(t, err)
}

func TestSecureStringIsEncryptedAtRest(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	secret := "hunter2-correct-horse"
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/app/db/password", Type: TypeSecureString, Value: secret})
	require.NoError(t, err)
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/app/db/password", Type: TypeSecureString, Value: "rotated-" + secret, Overwrite: true})
	require.NoError(t, err)

	for _, k := range f.keys(t, "") {
		e, err := f.kv.Get(ctx, k)
		require.NoError(t, err)
		assert.NotContains(t, string(e.Value()), secret, "key %s holds the plaintext", k)
	}

	p, err := f.store.Get(ctx, acct, region, "/app/db/password", Selector{Version: 1})
	require.NoError(t, err)
	assert.NotEqual(t, secret, p.Value, "a read without decryption returns the ciphertext")
	assert.Equal(t, defaultKeyID, p.KeyID)
	p, err = f.store.Decrypt(acct, region, p)
	require.NoError(t, err)
	assert.Equal(t, secret, p.Value)

	latest, err := f.store.Get(ctx, acct, region, "/app/db/password", Selector{})
	require.NoError(t, err)
	latest, err = f.store.Decrypt(acct, region, latest)
	require.NoError(t, err)
	assert.Equal(t, "rotated-"+secret, latest.Value)
	assert.Equal(t, defaultKeyID, latest.KeyID, "an overwrite keeps the key")
}

func TestSecureStringOpensOnlyForItsOwnParameter(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/a", Type: TypeSecureString, Value: "s"})
	require.NoError(t, err)
	p, err := f.store.Get(ctx, acct, region, "/a", Selector{})
	require.NoError(t, err)

	moved := p
	moved.Name = "/b"
	_, err = f.store.Decrypt(acct, region, moved)
	assert.ErrorIs(t, err, ErrValueUndecryptable, "another parameter's name")
	_, err = f.store.Decrypt("444455556666", region, p)
	assert.ErrorIs(t, err, ErrValueUndecryptable, "another account")
	_, err = f.store.Decrypt(acct, "us-east-1", p)
	assert.ErrorIs(t, err, ErrValueUndecryptable, "another region")

	noSlash := p
	noSlash.Name = "a"
	got, err := f.store.Decrypt(acct, region, noSlash)
	require.NoError(t, err, "a root name opens with and without its slash")
	assert.Equal(t, "s", got.Value)
}

func TestPlainStringIsNotEncrypted(t *testing.T) {
	f := newFixture(t)
	f.put(t, "/app/host", "db.internal")
	p, err := f.store.Get(context.Background(), acct, region, "/app/host", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "db.internal", p.Value)
	assert.Empty(t, p.KeyID)
	same, err := f.store.Decrypt(acct, region, p)
	require.NoError(t, err)
	assert.Equal(t, p, same)
}

// Replays the put-parameter calls tried against real AWS on 2026-12-18; see
// KeyIDWithoutSecureStringMessage and InvalidKeyIDMessage.
func TestKeyID(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	put := func(name, typ, keyID string) error {
		_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: name, Type: typ, Value: "s", KeyID: keyID})
		return err
	}

	assert.ErrorIs(t, put("/test/plain", "String", defaultKeyID), ErrKeyIDWithoutSecureString)
	assert.ErrorIs(t, put("/test/secure2", TypeSecureString, "alias/does-not-exist"), ErrInvalidKeyID)
	assert.ErrorIs(t, put("/test/secure3", TypeSecureString, "1234abcd-12ab-34cd-56ef-1234567890ab"), ErrInvalidKeyID)
	assert.ErrorIs(t, put("/test/secure4", TypeSecureString, "arn:aws:kms:us-east-1:"+acct+":alias/aws/ssm"), ErrInvalidKeyID, "another Region's alias")
	assert.Empty(t, f.keys(t, ""))

	require.NoError(t, put("/test/secure", TypeSecureString, defaultKeyID))
	require.NoError(t, put("/test/arn", TypeSecureString, "arn:aws:kms:"+region+":"+acct+":alias/aws/ssm"))

	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/test/secure", Value: "s2", Overwrite: true, KeyID: "alias/other"})
	assert.ErrorIs(t, err, ErrInvalidKeyID, "an overwrite checks the KeyId against the parameter's type")
	f.put(t, "/test/str", "v")
	_, err = f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/test/str", Value: "v2", Overwrite: true, KeyID: defaultKeyID})
	assert.ErrorIs(t, err, ErrKeyIDWithoutSecureString)
}

func TestInvalidKeyIDMessage(t *testing.T) {
	const tail = " (Service: AWSKMS; Status Code: 400; Error Code: NotFoundException; Request ID: rid; Proxy: null)"
	assert.Equal(t, "Alias arn:aws:kms:ap-southeast-2:111122223333:alias/does-not-exist is not found."+tail,
		InvalidKeyIDMessage("111122223333", "ap-southeast-2", "alias/does-not-exist", "rid"))
	assert.Equal(t, "Alias arn:aws:kms:us-east-1:111122223333:alias/x is not found."+tail,
		InvalidKeyIDMessage("111122223333", "ap-southeast-2", "arn:aws:kms:us-east-1:111122223333:alias/x", "rid"))
	assert.Equal(t, "Key 'arn:aws:kms:ap-southeast-2:111122223333:key/k1' does not exist"+tail,
		InvalidKeyIDMessage("111122223333", "ap-southeast-2", "k1", "rid"))
}

func TestReaperRemovesEveryRegion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/a", "1")
	f.put(t, "/app/a", "2")
	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: "us-east-1", Name: "b.c", Type: "SecureString", Value: "s"})
	require.NoError(t, err)
	_, err = f.store.Put(ctx, PutRequest{Account: "444455556666", Region: region, Name: "/other", Type: "String", Value: "x"})
	require.NoError(t, err)

	r, err := OpenReaper(ctx, f.js)
	require.NoError(t, err)
	refs, err := r.Parameters(ctx, acct)
	require.NoError(t, err)
	assert.ElementsMatch(t, []ParameterRef{{Region: region, Name: "/app/a"}, {Region: "us-east-1", Name: "b.c"}}, refs)

	for _, ref := range refs {
		require.NoError(t, r.Delete(ctx, acct, ref.Region, ref.Name))
	}
	assert.Empty(t, f.keys(t, "p."+acct+"."))
	assert.Empty(t, f.keys(t, "v."+acct+"."), "the version records go with their histories")
	assert.Len(t, f.keys(t, "p.444455556666."), 1, "another account keeps its parameters")
	refs, err = r.Parameters(ctx, acct)
	require.NoError(t, err)
	assert.Empty(t, refs)
}

// Verifies: ADR-0003:S8
// A delete returns while the purge of its version records is still held.
func TestS8_DeleteParameterReturnsBeforeItsVersionsArePurged(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/a", "1")
	f.put(t, "/app/a", "2")
	release := make(chan struct{})
	purge := f.store.purge
	f.store.purge = func(ctx context.Context, filter string) error {
		<-release
		return purge(ctx, filter)
	}

	require.NoError(t, f.store.Delete(ctx, acct, region, "/app/a"),
		"ADR-0003:S8: a request never waits for work whose cost scales with the resource")
	require.Len(t, f.keysNow(t, "v."), 2, "the purge is still held")
	_, err := f.get("/app/a", Selector{Version: 1})
	require.ErrorIs(t, err, ErrParameterNotFound)
	again := f.put(t, "/app/a", "new")
	assert.EqualValues(t, 1, again.Version)

	close(release)
	assert.Len(t, f.keys(t, "v."), 1, "the purge spares the parameter created since")
	history, _, err := f.store.History(ctx, acct, region, "/app/a", 0, maxParameterVersions)
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, "new", history[0].Value)
}

// A displaced version leaves no delete marker, or every overwrite past the
// limit would grow the stream for good.
func TestDisplacedVersionLeavesNoMarker(t *testing.T) {
	f := newFixture(t)
	for range maxParameterVersions + 5 {
		f.put(t, "/app/a", "v")
	}
	f.store.purging.Wait()
	stream, err := f.js.Stream(context.Background(), "KV_"+Bucket)
	require.NoError(t, err)
	info, err := stream.Info(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, maxParameterVersions+1, info.State.Msgs, "one history and the retained versions")
}

func TestTypeChange(t *testing.T) {
	f := newFixture(t)
	put := func(typ string) error {
		_, err := f.store.Put(context.Background(), PutRequest{Account: acct, Region: region, Name: "/t", Type: typ, Value: "a,b", Overwrite: true})
		return err
	}
	require.NoError(t, put("String"))
	require.NoError(t, put("StringList"))
	p, err := f.get("/t", Selector{})
	require.NoError(t, err)
	assert.Equal(t, "StringList", p.Type)
	assert.ErrorIs(t, put(TypeSecureString), ErrHierarchyTypeMismatch)
}

// A crash between a version write and its history write leaves a version
// record no parameter names. Closing the account must still remove it.
func TestReaperRemovesOrphanedVersionRecords(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/a", "1")
	require.NoError(t, f.store.versions.Set(ctx, "v."+acct+"."+region+".lost.orphan", &Parameter{Name: "/app/b", Value: "customer data"}))
	f.put(t, "/app/secret-project", "1")
	require.NoError(t, f.store.histories.Delete(ctx, historyKey(acct, region, "/app/secret-project")))

	r, err := OpenReaper(ctx, f.js)
	require.NoError(t, err)
	refs, err := r.Parameters(ctx, acct)
	require.NoError(t, err)
	for _, ref := range refs {
		require.NoError(t, r.Delete(ctx, acct, ref.Region, ref.Name))
	}
	stream, err := f.js.Stream(ctx, "KV_"+Bucket)
	require.NoError(t, err)
	info, err := stream.Info(ctx, jetstream.WithSubjectFilter(">"))
	require.NoError(t, err)
	assert.Empty(t, info.State.Subjects, "a delete marker still spells a parameter's name")
}

// An overwrite that a delete overtakes creates a new parameter, and its first
// attempt leaves no version record behind.
func TestDeleteDuringAnOverwrite(t *testing.T) {
	f := newFixture(t)
	f.put(t, "/app/a", "1")
	raced := false
	f.store.Now = func() time.Time {
		if !raced {
			raced = true
			require.NoError(t, f.store.Delete(context.Background(), acct, region, "/app/a"))
		}
		return f.now
	}
	p := f.put(t, "/app/a", "2")
	assert.EqualValues(t, 1, p.Version)
	assert.Len(t, f.keys(t, "v."), 1)
	history, _, err := f.store.History(context.Background(), acct, region, "/app/a", 0, maxParameterVersions)
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, "2", history[0].Value)
}

// A create that loses its race returns while the purge of its record is held.
func TestS8_LosingPutReturnsBeforeItsRecordIsPurged(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	raced := false
	f.store.Now = func() time.Time {
		if !raced {
			raced = true
			f.put(t, "/app/a", "winner")
		}
		return f.now
	}
	release := make(chan struct{})
	purge := f.store.purge
	f.store.purge = func(ctx context.Context, filter string) error {
		<-release
		return purge(ctx, filter)
	}

	_, err := f.store.Put(ctx, PutRequest{Account: acct, Region: region, Name: "/app/a", Type: "String", Value: "loser"})
	require.ErrorIs(t, err, ErrParameterAlreadyExists,
		"ADR-0003:S8: a request never waits for work whose cost scales with the resource")
	require.Len(t, f.keysNow(t, "v."), 2, "the purge is still held")

	close(release)
	assert.Len(t, f.keys(t, "v."), 1)
	p, err := f.get("/app/a", Selector{Version: 1})
	require.NoError(t, err)
	assert.Equal(t, "winner", p.Value)
}

// A page reads only its own versions: the others here cannot be decoded.
func TestS8_HistoryPageReadsOnlyItsVersions(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, "/app/a", "1")
	first := f.keys(t, "v.")
	for _, v := range []string{"2", "3", "4"} {
		f.put(t, "/app/a", v)
	}
	for _, k := range f.keys(t, "v.") {
		if !slices.Contains(first, k) {
			_, err := f.kv.Put(ctx, k, []byte("not a version"))
			require.NoError(t, err)
		}
	}

	page, next, err := f.store.History(ctx, acct, region, "/app/a", 0, 1)
	require.NoError(t, err, "ADR-0003:S8: a page does not read the versions after it")
	require.Len(t, page, 1)
	assert.Equal(t, "1", page[0].Value)
	assert.EqualValues(t, 2, next)
	_, _, err = f.store.History(ctx, acct, region, "/app/a", 0, 2)
	require.Error(t, err, "the control: the second version is unreadable")
}

// A SecureString is limited in bytes, also when an overwrite inherits the type.
func TestSecureStringLimitCountsBytes(t *testing.T) {
	f := newFixture(t)
	put := func(typ, value string) error {
		_, err := f.store.Put(context.Background(), PutRequest{
			Account: acct, Region: region, Name: "/s", Type: typ, Value: value, Overwrite: true,
		})
		return err
	}
	atLimit, over := strings.Repeat("\u00e9", 2048), strings.Repeat("\u00e9", 2049)
	require.ErrorIs(t, put(TypeSecureString, over), ErrSecureValueTooLong)
	assert.Empty(t, f.keys(t, ""))
	require.NoError(t, put(TypeSecureString, atLimit))
	require.ErrorIs(t, put("", over), ErrSecureValueTooLong)
	f.put(t, "/plain", over)
}
