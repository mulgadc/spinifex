//test:in-package — drives the owner's buckets through fault-injecting KV wrappers.
package function

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pinA = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	pinB = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

var errLostReply = errors.New("nats: timeout")

// lossyKV commits a write, then loses its reply when lose names the key. Each
// before hook runs once, ahead of the next call of its kind.
type lossyKV struct {
	jetstream.KeyValue

	mu           sync.Mutex
	lose         map[string]bool
	beforeDelete func(key string)
	beforeUpdate func(key string)
	beforeCreate func(key string)
}

func (f *lossyKV) lost(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lose[key] {
		delete(f.lose, key)
		return true
	}
	return false
}

func (f *lossyKV) loseNext(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lose == nil {
		f.lose = map[string]bool{}
	}
	f.lose[key] = true
}

func (f *lossyKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	f.mu.Lock()
	hook := f.beforeCreate
	f.beforeCreate = nil
	f.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	rev, err := f.KeyValue.Create(ctx, key, value, opts...)
	if err == nil && f.lost(key) {
		return 0, errLostReply
	}
	return rev, err
}

func (f *lossyKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	f.mu.Lock()
	hook := f.beforeUpdate
	f.beforeUpdate = nil
	f.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	rev, err := f.KeyValue.Update(ctx, key, value, last)
	if err == nil && f.lost(key) {
		return 0, errLostReply
	}
	return rev, err
}

func (f *lossyKV) Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	f.mu.Lock()
	hook := f.beforeDelete
	f.beforeDelete = nil
	f.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	return f.KeyValue.Delete(ctx, key, opts...)
}

func newVersionService(t *testing.T) (*MetaService, *clock) {
	t.Helper()
	svc, c := newTestService(t)
	require.NoError(t, svc.EnableVersions(pinA))
	return svc, c
}

// faults wraps the account's function and history buckets.
func faults(t *testing.T, svc *MetaService) (records, history *lossyKV) {
	t.Helper()
	kv, err := svc.bucket(t.Context(), testAccount)
	require.NoError(t, err)
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	records, history = &lossyKV{KeyValue: kv}, &lossyKV{KeyValue: hkv}
	svc.mu.Lock()
	svc.buckets[testAccount], svc.histories[testAccount] = records, history
	svc.mu.Unlock()
	return records, history
}

func publishReq(got *GetResponse) *PublishVersionRequest {
	return &PublishVersionRequest{Region: testRegion, FunctionName: got.Record.FunctionName,
		FunctionID: got.Record.FunctionID, Revision: got.Revision}
}

func mustPublish(t *testing.T, svc *MetaService, req *PublishVersionRequest) *PublishVersionResponse {
	t.Helper()
	resp, err := svc.PublishVersion(t.Context(), req, testAccount)
	require.NoError(t, err)
	return resp
}

func reconfigure(t *testing.T, svc *MetaService, got *GetResponse, change func(*Configuration)) *GetResponse {
	t.Helper()
	rec := got.Record
	cfg := Configuration{Role: rec.Role, Handler: rec.Handler, Description: rec.Description,
		Timeout: rec.Timeout, MemorySize: rec.MemorySize, EnvCipher: rec.EnvCipher}
	change(&cfg)
	_, err := svc.UpdateConfiguration(t.Context(), &ConfigurationUpdatedRequest{Region: testRegion, FunctionName: rec.FunctionName,
		FunctionID: rec.FunctionID, Revision: got.Revision, Configuration: cfg}, testAccount)
	require.NoError(t, err)
	return mustGet(t, svc, rec.FunctionName)
}

// replaceCode commits code revision rev-2 to the function read as got.
func replaceCode(t *testing.T, svc *MetaService, got *GetResponse) {
	t.Helper()
	_, err := svc.BeginCodeUpdate(t.Context(), beginReq(got.Revision, "rev-2"), testAccount)
	require.NoError(t, err)
	_, err = svc.CodeUpdated(t.Context(), commitReq(got.Revision, "rev-2"), testAccount)
	require.NoError(t, err)
}

func archived(t *testing.T, svc *MetaService, functionID string, version uint64) (Version, bool) {
	t.Helper()
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	entry, err := hkv.Get(t.Context(), KVVersionKey(testRegion, functionID, version))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Version{}, false
	}
	require.NoError(t, err)
	var v Version
	require.NoError(t, json.Unmarshal(entry.Value(), &v))
	return v, true
}

func floorOf(t *testing.T, svc *MetaService, name string) (uint64, bool) {
	t.Helper()
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	entry, err := hkv.Get(t.Context(), KVFloorKey(testRegion, name))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, false
	}
	require.NoError(t, err)
	var f versionFloor
	require.NoError(t, json.Unmarshal(entry.Value(), &f))
	return f.Floor, true
}

func putRaw(t *testing.T, svc *MetaService, name string, rec any) {
	t.Helper()
	kv, err := svc.bucket(t.Context(), testAccount)
	require.NoError(t, err)
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), KVFunctionKey(testRegion, name), data)
	require.NoError(t, err)
}

func getErr(t *testing.T, svc *MetaService, name string) error {
	t.Helper()
	_, err := svc.Get(t.Context(), &GetRequest{Region: testRegion, FunctionName: name}, testAccount)
	return err
}

func TestVersionFormat_ReadersCheckThePublishedSnapshot(t *testing.T) {
	svc, _ := newVersionService(t)
	legacy := mustServe(t, svc).Record
	assert.Equal(t, FormatVersion, legacy.FormatVersion)
	assert.Nil(t, legacy.Published, "a record that never published stays format 1")

	published := mustGet(t, svc, "hello")
	mustPublish(t, svc, publishReq(published))
	good := mustGet(t, svc, "hello").Record
	require.Equal(t, FormatPublished, good.FormatVersion)

	cases := map[string]func(r *Record){
		"format 2 without a version": func(r *Record) { r.Published = nil },
		"format 2 without a range":   func(r *Record) { r.VersionStart = 0 },
		"version below the range":    func(r *Record) { r.VersionStart = r.Published.Version + 1 },
		"format 1 with a version":    func(r *Record) { r.FormatVersion = FormatVersion },
		"version of another ID":      func(r *Record) { v := *r.Published; v.FunctionID = "f9"; r.Published = &v },
		"version without a pin":      func(r *Record) { v := *r.Published; v.ImagePin = ""; r.Published = &v },
		"unknown version format":     func(r *Record) { v := *r.Published; v.FormatVersion = 2; r.Published = &v },
		"unknown record format":      func(r *Record) { r.FormatVersion = 3 },
		"version without a source":   func(r *Record) { v := *r.Published; v.Source = Source{}; r.Published = &v },
		"version without a time":     func(r *Record) { v := *r.Published; v.LastModified = time.Time{}; r.Published = &v },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			rec := good
			mutate(&rec)
			putRaw(t, svc, "bad", rec)
			testutil.RequireAWSCode(t, getErr(t, svc, "bad"), awserrors.ErrorServiceException)
		})
	}
	forged := createReq("forged", "f3")
	forged.Record.FormatVersion, forged.Record.Published, forged.Record.VersionStart = FormatPublished, good.Published, 1
	_, err := svc.Create(t.Context(), forged, testAccount)
	require.NoError(t, err)
	created := mustGet(t, svc, "forged").Record
	assert.Equal(t, FormatVersion, created.FormatVersion, "the owner sets the format of a new record")
	assert.Nil(t, created.Published)
	assert.Zero(t, created.VersionStart)

	rec := good
	rec.FunctionName = "bad"
	v := *rec.Published
	v.FunctionName = "bad"
	rec.Published = &v
	putRaw(t, svc, "bad", rec)
	assert.NoError(t, getErr(t, svc, "bad"), "the unmutated control decodes")
}

func TestVersionFormat_LatestWritersKeepThePublication(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := mustServe(t, svc)
	v1 := mustPublish(t, svc, publishReq(got)).Version
	got = reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.MemorySize = 256 })
	assert.Equal(t, &v1, got.Record.Published)
	assert.Equal(t, uint64(1), got.Record.VersionStart)

	replaceCode(t, svc, got)
	got = mustGet(t, svc, "hello")
	assert.Equal(t, FormatPublished, got.Record.FormatVersion)
	assert.Equal(t, &v1, got.Record.Published)
	assert.Equal(t, "rev-2", got.Record.Code.RevisionID)
}

func TestPublish_RefusesWithoutTheImagePinOrAgainstAnother(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	got := mustServe(t, svc)
	_, err := svc.PublishVersion(t.Context(), publishReq(got), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	assert.Equal(t, got.Revision, mustGet(t, svc, "hello").Revision, "no pin writes nothing")
	_, ok := floorOf(t, svc, "hello")
	assert.False(t, ok)

	require.Error(t, svc.EnableVersions("not-a-digest"))
	require.NoError(t, svc.EnableVersions(pinA))
	mustPublish(t, svc, publishReq(got))
	got = reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.Timeout = 9 })

	require.NoError(t, svc.EnableVersions(pinB))
	_, err = svc.PublishVersion(t.Context(), publishReq(got), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	after := mustGet(t, svc, "hello")
	assert.Equal(t, got.Revision, after.Revision, "a pin mismatch writes nothing")
	_, ok = archived(t, svc, "f1", 1)
	assert.False(t, ok)

	restored := reconfigure(t, svc, after, func(c *Configuration) { c.Timeout = 3 })
	_, err = svc.PublishVersion(t.Context(), publishReq(restored), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
}

func TestPublish_FirstUnchangedAndChangedConfiguration(t *testing.T) {
	t.Parallel()
	svc, c := newVersionService(t)
	got := mustServe(t, svc)
	c.t = c.t.Add(time.Hour)

	req := publishReq(got)
	req.Description = "first"
	req.CodeSHA256 = testDigest
	first := mustPublish(t, svc, req)
	require.True(t, first.Created)
	v1 := first.Version
	assert.Equal(t, uint64(1), v1.Version)
	assert.Equal(t, "first", v1.Description)
	assert.Equal(t, sourceOf(got.Record), v1.Source)
	assert.Equal(t, got.Record.Code, v1.Code)
	assert.Equal(t, pinA, v1.ImagePin)
	assert.Equal(t, got.Record.LastModified, v1.LastModified, "a version shows its source's time")
	assert.NotEqual(t, c.t, v1.LastModified)
	assert.NotEmpty(t, v1.RevisionID)

	head := mustGet(t, svc, "hello")
	assert.Equal(t, first.Revision, head.Revision)
	assert.NotEqual(t, got.Revision, head.Revision, "publication changes the $LATEST revision")
	assert.Equal(t, FormatPublished, head.Record.FormatVersion)
	assert.Equal(t, uint64(1), head.Record.VersionStart)
	assert.Equal(t, &v1, head.Record.Published)
	floor, ok := floorOf(t, svc, "hello")
	assert.True(t, ok)
	assert.Zero(t, floor)

	again := publishReq(head)
	again.Description = "ignored"
	same := mustPublish(t, svc, again)
	assert.False(t, same.Created)
	assert.Equal(t, v1, same.Version, "an unchanged publish keeps its description and revision")
	assert.Equal(t, head.Revision, mustGet(t, svc, "hello").Revision, "an unchanged publish writes nothing")
	_, ok = archived(t, svc, "f1", 1)
	assert.False(t, ok)

	c.t = c.t.Add(time.Hour)
	changed := reconfigure(t, svc, head, func(c *Configuration) { c.MemorySize, c.Description = 256, "bigger" })
	c.t = c.t.Add(time.Hour)
	second := mustPublish(t, svc, publishReq(changed))
	assert.Equal(t, changed.Record.LastModified, second.Version.LastModified)
	assert.NotEqual(t, v1.LastModified, second.Version.LastModified)
	require.True(t, second.Created)
	assert.Equal(t, uint64(2), second.Version.Version)
	assert.Equal(t, int64(256), second.Version.Source.MemorySize)
	assert.Equal(t, v1.Code, second.Version.Code, "the code is unchanged")
	assert.NotEqual(t, v1.RevisionID, second.Version.RevisionID)
	kept, ok := archived(t, svc, "f1", 1)
	require.True(t, ok)
	assert.Equal(t, v1, kept, "a later update leaves the archived time intact")
	_, ok = archived(t, svc, "f1", 2)
	assert.False(t, ok, "the newest version lives on the function record")
	assert.Equal(t, uint64(1), mustGet(t, svc, "hello").Record.VersionStart)
}

func TestPublish_EnvironmentMatchesOnlyAtTheComparedRevision(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := reconfigure(t, svc, mustServe(t, svc), func(c *Configuration) { c.EnvCipher = "sealed-a" })
	v1 := mustPublish(t, svc, publishReq(got)).Version
	resealed := reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.EnvCipher = "sealed-b" })

	stale := publishReq(resealed)
	stale.Revision, stale.EnvEqual = got.Revision, true
	_, err := svc.PublishVersion(t.Context(), stale, testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)

	equal := publishReq(resealed)
	equal.EnvEqual = true
	same := mustPublish(t, svc, equal)
	assert.False(t, same.Created)
	assert.Equal(t, v1, same.Version, "equal values under another ciphertext are unchanged")

	differs := mustPublish(t, svc, publishReq(resealed))
	assert.True(t, differs.Created)
	assert.Equal(t, uint64(2), differs.Version.Version)
	assert.Equal(t, "sealed-b", differs.Version.Source.EnvCipher)
}

func TestPublish_ConcurrentPublishersAcceptOneVersion(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	mustPublish(t, svc, publishReq(mustServe(t, svc)))
	changed := reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.Timeout = 7 })

	const n = 8
	var wg sync.WaitGroup
	results := make([]*PublishVersionResponse, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			results[i], errs[i] = svc.PublishVersion(context.Background(), publishReq(changed), testAccount)
		})
	}
	wg.Wait()
	won := 0
	for i := range n {
		if errs[i] == nil {
			won++
			assert.Equal(t, uint64(2), results[i].Version.Version)
			continue
		}
		testutil.RequireAWSCode(t, errs[i], awserrors.ErrorResourceConflictException)
		assert.ErrorIs(t, errs[i], ErrRevisionConflict)
	}
	assert.Equal(t, 1, won)
	head := mustGet(t, svc, "hello").Record
	assert.Equal(t, uint64(2), head.Published.Version)
	_, ok := archived(t, svc, "f1", 1)
	assert.True(t, ok)
}

func TestPublish_RefusesStalePreconditions(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := mustServe(t, svc)
	pending := mustCreate(t, svc, "waiting", "f2")

	cases := map[string]struct {
		req  func() *PublishVersionRequest
		code string
	}{
		"revision": {func() *PublishVersionRequest { r := publishReq(got); r.Revision++; return r }, awserrors.ErrorResourceConflictException},
		"function ID": {func() *PublishVersionRequest { r := publishReq(got); r.FunctionID = "f9"; return r },
			awserrors.ErrorResourceConflictException},
		"code hash": {func() *PublishVersionRequest { r := publishReq(got); r.CodeSHA256 = updateDigest; return r },
			awserrors.ErrorInvalidParameterValueException},
		"description": {func() *PublishVersionRequest {
			r := publishReq(got)
			r.Description = strings.Repeat("x", 257)
			return r
		},
			awserrors.ErrorInvalidParameterValueException},
		"absent function": {func() *PublishVersionRequest { r := publishReq(got); r.FunctionName = "absent"; return r },
			awserrors.ErrorResourceNotFoundException},
		"not active": {func() *PublishVersionRequest {
			return &PublishVersionRequest{Region: testRegion, FunctionName: "waiting", FunctionID: "f2", Revision: pending}
		}, awserrors.ErrorResourceConflictException},
	}
	for name, tc := range cases {
		_, err := svc.PublishVersion(t.Context(), tc.req(), testAccount)
		testutil.RequireAWSCode(t, err, tc.code)
		assert.Equal(t, name == "revision", errors.Is(err, ErrRevisionConflict), "%s: only a revision check marks the cause", name)
		assert.Equal(t, got.Revision, mustGet(t, svc, "hello").Revision, name)
	}
	ok := publishReq(got)
	ok.Description = strings.Repeat("é", 256)
	assert.Equal(t, uint64(1), mustPublish(t, svc, ok).Version.Version, "256 characters is the limit")
}

func TestPublish_LostAcknowledgementLeavesTheVersionVisible(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := mustServe(t, svc)
	records, _ := faults(t, svc)
	records.loseNext(KVFunctionKey(testRegion, "hello"))

	_, err := svc.PublishVersion(t.Context(), publishReq(got), testAccount)
	require.ErrorIs(t, err, errLostReply)
	head := mustGet(t, svc, "hello")
	require.NotNil(t, head.Record.Published, "the write reached the store")
	v1 := *head.Record.Published

	_, err = svc.PublishVersion(t.Context(), publishReq(got), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
	again := mustPublish(t, svc, publishReq(head))
	assert.False(t, again.Created)
	assert.Equal(t, v1, again.Version)
}

func TestPublish_ArchiveMustMatchThePublishedVersion(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	v1 := mustPublish(t, svc, publishReq(mustServe(t, svc))).Version
	changed := reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.Timeout = 7 })
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	key := KVVersionKey(testRegion, "f1", 1)

	other := v1
	other.Description = "forged"
	data, err := json.Marshal(other)
	require.NoError(t, err)
	_, err = hkv.Put(t.Context(), key, data)
	require.NoError(t, err)
	_, err = svc.PublishVersion(t.Context(), publishReq(changed), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	assert.Equal(t, changed.Revision, mustGet(t, svc, "hello").Revision)

	exact, err := json.Marshal(v1)
	require.NoError(t, err)
	extra := append(exact[:len(exact)-1:len(exact)-1], []byte(`,"extra":1}`)...)
	_, err = hkv.Put(t.Context(), key, extra)
	require.NoError(t, err)
	_, err = svc.PublishVersion(t.Context(), publishReq(changed), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	assert.Equal(t, changed.Revision, mustGet(t, svc, "hello").Revision, "an added field is a conflict")

	_, err = hkv.Put(t.Context(), key, []byte("{"))
	require.NoError(t, err)
	_, err = svc.PublishVersion(t.Context(), publishReq(changed), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	assert.Equal(t, changed.Revision, mustGet(t, svc, "hello").Revision)

	require.NoError(t, hkv.Purge(t.Context(), key))
	_, history := faults(t, svc)
	history.loseNext(key)
	_, err = svc.PublishVersion(t.Context(), publishReq(changed), testAccount)
	require.ErrorIs(t, err, errLostReply)
	assert.Equal(t, changed.Revision, mustGet(t, svc, "hello").Revision)
	second := mustPublish(t, svc, publishReq(changed))
	assert.Equal(t, uint64(2), second.Version.Version, "the retry accepts the identical copy")
	kept, ok := archived(t, svc, "f1", 1)
	require.True(t, ok)
	assert.Equal(t, v1, kept)
}

func TestPublish_KeepsThePublishedArtifactAcrossCodeUpdates(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := mustServe(t, svc)
	v1 := mustPublish(t, svc, publishReq(got)).Version
	head := mustGet(t, svc, "hello")

	replaceCode(t, svc, head)
	updated := mustGet(t, svc, "hello")
	assert.Equal(t, "rev-2", updated.Record.Code.RevisionID)
	assert.Equal(t, "rev-f1", updated.Record.Published.Code.RevisionID, "the version keeps its code reference")

	v2 := mustPublish(t, svc, publishReq(updated)).Version
	assert.Equal(t, uint64(2), v2.Version)
	assert.Equal(t, "rev-2", v2.Code.RevisionID)
	kept, ok := archived(t, svc, "f1", 1)
	require.True(t, ok)
	assert.Equal(t, v1.Code, kept.Code)
	_, ok = uploadOf(t, svc, "rev-f1")
	assert.True(t, ok, "the first artifact's upload record is retained")
	_, ok = uploadOf(t, svc, "rev-2")
	assert.True(t, ok)
}

func TestDelete_PublicationRacingThePrerequisitesWins(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	mustPublish(t, svc, publishReq(mustServe(t, svc)))
	stale := mustGet(t, svc, "hello")
	records, _ := faults(t, svc)
	records.beforeDelete = func(string) {
		changed := reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.Timeout = 7 })
		mustPublish(t, svc, publishReq(changed))
	}

	_, err := svc.Delete(t.Context(), deleteReq(stale), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
	head := mustGet(t, svc, "hello")
	require.True(t, head.Found, "the stale delete leaves the name bound")
	assert.Equal(t, uint64(2), head.Record.Published.Version)
	floor, _ := floorOf(t, svc, "hello")
	assert.Equal(t, uint64(1), floor)

	_, err = svc.Delete(t.Context(), deleteReq(head), testAccount)
	require.NoError(t, err)
	floor, _ = floorOf(t, svc, "hello")
	assert.Equal(t, uint64(2), floor)
	_, ok := archived(t, svc, "f1", 2)
	assert.True(t, ok)
}

func TestDelete_LostFloorReplyKeepsTheName(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	_, history := faults(t, svc)
	history.loseNext(KVFloorKey(testRegion, "hello"))
	got := mustServe(t, svc)
	_, err := svc.PublishVersion(t.Context(), publishReq(got), testAccount)
	require.ErrorIs(t, err, errLostReply, "a lost floor create stops publication")
	assert.Equal(t, got.Revision, mustGet(t, svc, "hello").Revision)
	mustPublish(t, svc, publishReq(got))
	head := mustGet(t, svc, "hello")

	history.loseNext(KVFloorKey(testRegion, "hello"))
	_, err = svc.Delete(t.Context(), deleteReq(head), testAccount)
	require.ErrorIs(t, err, errLostReply)
	assert.True(t, mustGet(t, svc, "hello").Found, "the name stays bound")
	_, ok := deletion(t, svc, "f1")
	assert.False(t, ok, "the obligation waits for a confirmed floor")

	_, err = svc.Delete(t.Context(), deleteReq(head), testAccount)
	require.NoError(t, err)
	floor, _ := floorOf(t, svc, "hello")
	assert.Equal(t, uint64(1), floor)
	requireRetained(t, svc, "hello", "f1")
}

func TestDelete_RecreatedNamePublishesAboveTheDeletedHistory(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	unversioned := serveAs(t, svc, "plain", "p1")
	_, err := svc.Delete(t.Context(), deleteReq(unversioned), testAccount)
	require.NoError(t, err)
	_, ok := floorOf(t, svc, "plain")
	assert.False(t, ok, "an unversioned delete leaves no history")

	v1 := mustPublish(t, svc, publishReq(mustServe(t, svc))).Version
	head := mustGet(t, svc, "hello")
	replaceCode(t, svc, head)
	_, err = svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
	require.NoError(t, err)

	kept, ok := archived(t, svc, "f1", 1)
	require.True(t, ok)
	assert.Equal(t, v1, kept)
	assert.Equal(t, "rev-f1", kept.Code.RevisionID, "cleanup can find the replaced artifact by function ID")
	requireRetained(t, svc, "hello", "f1")

	recreated := serveAs(t, svc, "hello", "f2")
	assert.Nil(t, recreated.Record.Published)
	next := mustPublish(t, svc, publishReq(recreated)).Version
	assert.Equal(t, uint64(2), next.Version, "a recreated name never reuses a version number")
	assert.Equal(t, "f2", next.FunctionID)
	assert.Equal(t, uint64(2), mustGet(t, svc, "hello").Record.VersionStart)
	_, ok = archived(t, svc, "f2", 1)
	assert.False(t, ok, "the new function ID has no history of the old one")
	_, ok = archived(t, svc, "f1", 1)
	assert.True(t, ok)
}

func TestPublish_RecreatedNameRefusesAMalformedFloor(t *testing.T) {
	t.Parallel()
	for name, floor := range map[string]string{
		"omitted": `{"formatVersion":1,"accountId":"` + testAccount + `","region":"` + testRegion + `","functionName":"hello"}`,
		"null":    `{"formatVersion":1,"accountId":"` + testAccount + `","region":"` + testRegion + `","functionName":"hello","floor":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			mustPublish(t, svc, publishReq(mustServe(t, svc)))
			_, err := svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
			require.NoError(t, err)
			hkv, err := svc.history(t.Context(), testAccount)
			require.NoError(t, err)
			_, err = hkv.Put(t.Context(), KVFloorKey(testRegion, "hello"), []byte(floor))
			require.NoError(t, err)

			recreated := serveAs(t, svc, "hello", "f2")
			_, err = svc.PublishVersion(t.Context(), publishReq(recreated), testAccount)
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			after := mustGet(t, svc, "hello")
			assert.Equal(t, recreated.Revision, after.Revision, "nothing is published")
			assert.Nil(t, after.Record.Published)
		})
	}
	svc, _ := newVersionService(t)
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	_, err = hkv.Put(t.Context(), KVFloorKey(testRegion, "hello"),
		[]byte(`{"formatVersion":1,"accountId":"`+testAccount+`","region":"`+testRegion+`","functionName":"hello","floor":0}`))
	require.NoError(t, err)
	assert.Equal(t, uint64(1), mustPublish(t, svc, publishReq(mustServe(t, svc))).Version.Version, "an explicit zero floor is valid")
}

func TestPublish_FailedSwapMarksARevisionConflict(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := mustServe(t, svc)
	records, _ := faults(t, svc)
	records.beforeUpdate = func(string) {
		reconfigure(t, svc, got, func(c *Configuration) { c.Timeout = 9 })
	}

	_, err := svc.PublishVersion(t.Context(), publishReq(got), testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
	require.ErrorIs(t, err, ErrRevisionConflict)
	assert.Nil(t, mustGet(t, svc, "hello").Record.Published)
}

func TestPublish_RefusesARecordStoredUnderAnotherKey(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(r *Record){
		"account": func(r *Record) { r.AccountID = "000000000009" },
		"region":  func(r *Record) { r.Region = "us-west-2" },
		"name":    func(r *Record) { r.FunctionName = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			rec := mustServe(t, svc).Record
			change(&rec)
			putRaw(t, svc, "hello", rec)
			req := publishReq(mustGet(t, svc, "hello"))
			req.FunctionName = "hello"
			_, err := svc.PublishVersion(t.Context(), req, testAccount)
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			assert.Nil(t, mustGet(t, svc, "hello").Record.Published)
		})
	}
}
