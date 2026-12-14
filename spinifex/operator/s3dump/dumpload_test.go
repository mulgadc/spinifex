package s3dump_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

const region = "ap-southeast-2"

// hookStore wraps a store. Each hook runs before the call reaches the store,
// and an error from it fails the call. It counts writes and deletes.
type hookStore struct {
	objectprovider.ObjectStore

	onGet         func(req objectprovider.GetObjectRequest) error
	onPut         func(n int64, req objectprovider.PutObjectRequest) error
	onCreate      func(bucket string) error
	extraKeys     map[string][]string // listed but not stored
	bucketPage    int32
	bucketRegions map[string]string

	puts, creates, deletes atomic.Int64
}

var _ objectprovider.ObjectStore = (*hookStore)(nil)

func (h *hookStore) GetObject(ctx context.Context, req objectprovider.GetObjectRequest) (*objectprovider.GetObjectResponse, error) {
	if h.onGet != nil {
		if err := h.onGet(req); err != nil {
			return nil, err
		}
	}
	return h.ObjectStore.GetObject(ctx, req)
}

func (h *hookStore) PutObject(ctx context.Context, req objectprovider.PutObjectRequest) (*objectprovider.PutObjectResponse, error) {
	n := h.puts.Add(1)
	if h.onPut != nil {
		if err := h.onPut(n, req); err != nil {
			return nil, err
		}
	}
	return h.ObjectStore.PutObject(ctx, req)
}

func (h *hookStore) CreateBucket(ctx context.Context, req objectprovider.CreateBucketRequest) (*objectprovider.CreateBucketResponse, error) {
	h.creates.Add(1)
	if h.onCreate != nil {
		if err := h.onCreate(req.Bucket); err != nil {
			return nil, err
		}
	}
	return h.ObjectStore.CreateBucket(ctx, req)
}

func (h *hookStore) DeleteObject(ctx context.Context, req objectprovider.DeleteObjectRequest) (*objectprovider.DeleteObjectResponse, error) {
	h.deletes.Add(1)
	return h.ObjectStore.DeleteObject(ctx, req)
}

func (h *hookStore) DeleteBucket(ctx context.Context, req objectprovider.DeleteBucketRequest) (*objectprovider.DeleteBucketResponse, error) {
	h.deletes.Add(1)
	return h.ObjectStore.DeleteBucket(ctx, req)
}

func (h *hookStore) ListObjects(ctx context.Context, req objectprovider.ListObjectsRequest) (*objectprovider.ListObjectsResponse, error) {
	resp, err := h.ObjectStore.ListObjects(ctx, req)
	if err != nil || resp.IsTruncated {
		return resp, err
	}
	for _, k := range h.extraKeys[req.Bucket] {
		resp.Objects = append(resp.Objects, objectprovider.Object{Key: k, Size: 1})
	}
	return resp, nil
}

func (h *hookStore) ListBuckets(ctx context.Context, req objectprovider.ListBucketsRequest) (*objectprovider.ListBucketsResponse, error) {
	if h.bucketPage > 0 {
		req.MaxBuckets = h.bucketPage
	}
	resp, err := h.ObjectStore.ListBuckets(ctx, req)
	if err != nil {
		return nil, err
	}
	for i, b := range resp.Buckets {
		if r, ok := h.bucketRegions[b.Name]; ok {
			resp.Buckets[i].Region = r
		}
	}
	return resp, nil
}

func newStore() *objectprovider.MemoryObjectStore {
	return objectprovider.NewMemoryObjectStore(region)
}

func put(t *testing.T, store objectprovider.ObjectStore, bucket, key string, body []byte, contentType string, md map[string]string) {
	t.Helper()
	_, err := store.PutObject(t.Context(), objectprovider.PutObjectRequest{
		Bucket: bucket, Key: key, Body: bytes.NewReader(body), Size: int64(len(body)), ContentType: contentType, Metadata: md,
	})
	require.NoError(t, err)
}

func mkBucket(t *testing.T, store objectprovider.ObjectStore, buckets ...string) {
	t.Helper()
	for _, b := range buckets {
		_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: b})
		require.NoError(t, err)
	}
}

// sourceStore holds several buckets, nested keys, empty objects, a directory
// marker, binary bodies, content types and metadata, and an empty bucket.
func sourceStore(t *testing.T) *objectprovider.MemoryObjectStore {
	t.Helper()
	s := newStore()
	mkBucket(t, s, "alpha", "beta", "gamma")
	bin := make([]byte, 100_000)
	for i := range bin {
		bin[i] = byte(i*31 + i/7)
	}
	put(t, s, "alpha", "a.txt", []byte("hello"), "text/plain", map[string]string{"owner": "ops"})
	put(t, s, "alpha", "nested/deep/x.bin", bin[:4096], "application/octet-stream", nil)
	put(t, s, "alpha", "empty", nil, "", nil)
	put(t, s, "alpha", "dir/", nil, "application/x-directory", nil)
	put(t, s, "beta", "b/c/d.json", []byte(`{"k":1}`), "application/json", map[string]string{"k": "v", "two-words": "a b"})
	put(t, s, "beta", "photo.jpg", bin, "image/jpeg", nil)
	return s
}

func dumpOpts(src string, rules ...s3dump.FilterRule) s3dump.DumpOptions {
	source, err := s3dump.ParseSource(src)
	if err != nil {
		panic(err)
	}
	return s3dump.DumpOptions{Source: source, Filters: rules, Region: region, ToolVersion: "test"}
}

func dump(t *testing.T, store objectprovider.ObjectStore, opts s3dump.DumpOptions, compress bool) []byte {
	t.Helper()
	plan, err := s3dump.PlanDump(t.Context(), store, opts)
	require.NoError(t, err)
	var buf bytes.Buffer
	_, err = s3dump.WriteDump(t.Context(), store, plan, &buf, compress)
	require.NoError(t, err)
	return buf.Bytes()
}

// load runs both passes from r, as the CLI does.
func load(ctx context.Context, t *testing.T, store objectprovider.ObjectStore, r io.Reader, opts s3dump.LoadOptions) (*s3dump.LoadReport, error) {
	t.Helper()
	ar, err := s3dump.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer ar.Close()
	plan, err := s3dump.PlanLoad(ctx, store, ar, opts)
	if err != nil {
		return nil, err
	}
	return s3dump.RunLoad(ctx, store, ar, plan, opts)
}

type storedObject struct {
	Body        []byte
	ContentType string
	Metadata    map[string]string
}

// contents reads every object of every bucket.
func contents(t *testing.T, store objectprovider.ObjectStore) map[string]map[string]storedObject {
	t.Helper()
	out := map[string]map[string]storedObject{}
	resp, err := store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{})
	require.NoError(t, err)
	for _, b := range resp.Buckets {
		objs, _, err := objectprovider.ListAll(t.Context(), store, objectprovider.ListObjectsRequest{Bucket: b.Name})
		require.NoError(t, err)
		out[b.Name] = map[string]storedObject{}
		for _, o := range objs {
			g, err := store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: b.Name, Key: o.Key})
			require.NoError(t, err)
			body, err := io.ReadAll(g.Body)
			require.NoError(t, err)
			require.NoError(t, g.Body.Close())
			md := g.Object.Metadata
			if len(md) == 0 {
				md = nil
			}
			out[b.Name][o.Key] = storedObject{Body: body, ContentType: g.Object.ContentType, Metadata: md}
		}
	}
	return out
}

func TestDumpLoadRoundTrip(t *testing.T) {
	src := sourceStore(t)
	want := contents(t, src)
	require.Len(t, want["alpha"], 4)

	for _, tc := range []struct {
		name           string
		compress, pipe bool
	}{{"uncompressed", false, false}, {"zstd", true, false}, {"zstd through a pipe", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var in io.Reader
			if tc.pipe {
				plan, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://"))
				require.NoError(t, err)
				pr, pw := io.Pipe()
				go func() {
					_, err := s3dump.WriteDump(context.Background(), src, plan, pw, tc.compress)
					pw.CloseWithError(err)
				}()
				in = pr
			} else {
				in = bytes.NewReader(dump(t, src, dumpOpts("s3://"), tc.compress))
			}

			dst := &hookStore{ObjectStore: newStore()}
			rep, err := load(t.Context(), t, dst, in, s3dump.LoadOptions{})
			require.NoError(t, err)
			assert.True(t, rep.Complete)
			assert.Equal(t, []string{"alpha", "beta", "gamma"}, rep.CreatedBuckets)
			assert.Len(t, rep.Written, 6)
			assert.Equal(t, want, contents(t, dst))
			assert.Zero(t, dst.deletes.Load())
		})
	}
}

func TestDumpLoadDirectoryMarker(t *testing.T) {
	src := newStore()
	mkBucket(t, src, "alpha")
	put(t, src, "alpha", "dir/", nil, "", nil)
	put(t, src, "alpha", "dir/sub/", nil, "", nil)

	dst := newStore()
	_, err := load(t.Context(), t, dst, bytes.NewReader(dump(t, src, dumpOpts("s3://alpha"), true)), s3dump.LoadOptions{})
	require.NoError(t, err)

	got := contents(t, dst)["alpha"]
	assert.Equal(t, map[string]storedObject{"dir/": {Body: []byte{}}, "dir/sub/": {Body: []byte{}}}, got,
		"zero-byte keys that end in / are copied as they are")
}

func TestDumpPrefixSourceIsADirectory(t *testing.T) {
	src := newStore()
	mkBucket(t, src, "alpha")
	for _, k := range []string{"pre/a", "pre/b/c", "prefix-other/d", "pre.txt"} {
		put(t, src, "alpha", k, []byte(k), "", nil)
	}
	for _, uri := range []string{"s3://alpha/pre", "s3://alpha/pre/"} {
		plan, err := s3dump.PlanDump(t.Context(), src, dumpOpts(uri, exc("b/*")))
		require.NoError(t, err)
		var keys []string
		for _, o := range plan.Manifest.Objects {
			keys = append(keys, o.Key)
		}
		assert.Equal(t, []string{"pre/a"}, keys, uri)
	}
}

func TestDumpReportsTotals(t *testing.T) {
	plan, err := s3dump.PlanDump(t.Context(), sourceStore(t), dumpOpts("s3://", exc("beta/photo.jpg")))
	require.NoError(t, err)
	assert.Equal(t, []s3dump.BucketTotal{
		{Name: "alpha", Objects: 4, Bytes: 5 + 4096},
		{Name: "beta", Objects: 1, Bytes: 7},
		{Name: "gamma"},
	}, plan.Buckets)
	assert.Equal(t, 5, plan.Objects)
	assert.Equal(t, int64(5+4096+7), plan.Bytes)
}

func TestLoadAppliesFilters(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), false)
	dst := newStore()
	_, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{Filters: []s3dump.FilterRule{exc("beta/*"), exc("alpha/nested/*")}})
	require.NoError(t, err)

	got := contents(t, dst)
	assert.NotContains(t, got, "beta", "a bucket that the filters exclude is not created")
	assert.Contains(t, got, "gamma")
	assert.ElementsMatch(t, []string{"a.txt", "empty", "dir/"}, slices.Collect(mapKeys(got["alpha"])))
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func TestLoadConflicts(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), false)
	newTarget := func() *hookStore {
		dst := &hookStore{ObjectStore: newStore()}
		mkBucket(t, dst.ObjectStore, "alpha")
		put(t, dst.ObjectStore, "alpha", "a.txt", []byte("theirs"), "text/x", nil)
		return dst
	}

	t.Run("stop", func(t *testing.T) {
		dst := newTarget()
		_, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{})
		var conflict *s3dump.ConflictError
		require.ErrorAs(t, err, &conflict)
		require.ErrorIs(t, err, s3dump.ErrConflict)
		assert.Equal(t, "alpha", conflict.Keys[0].Bucket)
		assert.Equal(t, "a.txt", conflict.Keys[0].Key)
		assert.Zero(t, dst.puts.Load(), "no object is written")
		assert.Zero(t, dst.creates.Load(), "no bucket is created")
	})
	t.Run("skip existing", func(t *testing.T) {
		dst := newTarget()
		rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{SkipExisting: true})
		require.NoError(t, err)
		assert.Len(t, rep.Written, 5)
		assert.Equal(t, []s3dump.SkippedKey{{Bucket: "alpha", Key: "a.txt", Reason: "the target object exists"}}, rep.Skipped)
		got := contents(t, dst)
		assert.Equal(t, storedObject{Body: []byte("theirs"), ContentType: "text/x"}, got["alpha"]["a.txt"])
		assert.Len(t, got["alpha"], 4)
		assert.Len(t, got["beta"], 2)
	})
}

func TestLoadRaceIsRefused(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://alpha"), false)
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip existing %v", skip), func(t *testing.T) {
			dst := newStore()
			mkBucket(t, dst, "alpha")
			opts := s3dump.LoadOptions{SkipExisting: skip}
			ar, err := s3dump.NewReader(bytes.NewReader(data))
			require.NoError(t, err)
			defer ar.Close()
			plan, err := s3dump.PlanLoad(t.Context(), dst, ar, opts)
			require.NoError(t, err)

			put(t, dst, "alpha", "a.txt", []byte("racer"), "text/x", nil)
			rep, err := s3dump.RunLoad(t.Context(), dst, ar, plan, opts)
			if skip {
				require.NoError(t, err)
				assert.Equal(t, "a.txt", rep.Skipped[0].Key)
			} else {
				require.ErrorIs(t, err, objectprovider.ErrPreconditionFailed)
			}
			assert.Equal(t, storedObject{Body: []byte("racer"), ContentType: "text/x"}, contents(t, dst)["alpha"]["a.txt"],
				"the other client's object is unchanged")
		})
	}
}

// writtenKeys returns the keys of a report, in write order.
func writtenKeys(rep *s3dump.LoadReport) []string {
	var keys []string
	for _, w := range rep.Written {
		keys = append(keys, w.Bucket+"/"+w.Key)
	}
	return keys
}

// singleBucket is a dump of four objects in one bucket, in this key order.
func singleBucket(t *testing.T) []byte {
	t.Helper()
	src := newStore()
	mkBucket(t, src, "alpha")
	for i := range 4 {
		put(t, src, "alpha", fmt.Sprintf("k%d", i+1), bytes.Repeat([]byte{byte('a' + i)}, 1000), "", nil)
	}
	return dump(t, src, dumpOpts("s3://alpha"), false)
}

func TestLoadStopsBeforeACorruptObject(t *testing.T) {
	data := singleBucket(t)
	for name, edit := range map[string]func(string, []byte) ([]byte, bool){
		"changed body byte": func(name string, body []byte) ([]byte, bool) {
			if name == "objects/000000003" {
				body = bytes.Clone(body)
				body[10]++
			}
			return body, true
		},
		"missing record": func(name string, body []byte) ([]byte, bool) {
			return body, name != "objects/000000003.json"
		},
	} {
		t.Run(name, func(t *testing.T) {
			dst := newStore()
			rep, err := load(t.Context(), t, dst, bytes.NewReader(rewriteTar(t, data, edit)), s3dump.LoadOptions{ReportDir: t.TempDir()})
			require.ErrorIs(t, err, s3dump.ErrCorrupt)
			assert.Equal(t, []string{"alpha/k1", "alpha/k2"}, writtenKeys(rep))
			assert.NotContains(t, contents(t, dst)["alpha"], "k3", "the corrupt object is not written")
		})
	}
}

func TestLoadStopsBeforeAnObjectWithChangedMetadata(t *testing.T) {
	src := newStore()
	mkBucket(t, src, "alpha")
	for i := range 4 {
		put(t, src, "alpha", fmt.Sprintf("k%d", i+1), []byte("body"), "text/plain", map[string]string{"owner": "alice"})
	}
	data := dump(t, src, dumpOpts("s3://alpha"), false)
	for name, change := range map[string][2]string{
		"user metadata": {`"alice"`, `"alicf"`},
		"content type":  {`"text/plain"`, `"text/plaio"`},
	} {
		t.Run(name, func(t *testing.T) {
			edited := rewriteTar(t, data, func(entry string, body []byte) ([]byte, bool) {
				if entry == "objects/000000003.json" {
					require.Equal(t, 1, bytes.Count(body, []byte(change[0])))
					body = bytes.Replace(body, []byte(change[0]), []byte(change[1]), 1)
				}
				return body, true
			})
			dst := newStore()
			rep, err := load(t.Context(), t, dst, bytes.NewReader(edited), s3dump.LoadOptions{ReportDir: t.TempDir()})
			require.ErrorIs(t, err, s3dump.ErrChecksum)
			assert.Equal(t, []string{"alpha/k1", "alpha/k2"}, writtenKeys(rep))
			assert.NotContains(t, contents(t, dst)["alpha"], "k3", "the object with changed metadata is not written")
		})
	}
}

func readReport(t *testing.T, rep *s3dump.LoadReport) s3dump.LoadReport {
	t.Helper()
	require.NotEmpty(t, rep.ReportPath)
	b, err := os.ReadFile(rep.ReportPath)
	require.NoError(t, err)
	var saved s3dump.LoadReport
	require.NoError(t, json.Unmarshal(b, &saved))
	return saved
}

func TestLoadTruncated(t *testing.T) {
	data := singleBucket(t)

	t.Run("cut after two objects", func(t *testing.T) {
		cut := bytes.Index(data, []byte("objects/000000003\x00"))
		require.Positive(t, cut)
		dst := newStore()
		rep, err := load(t.Context(), t, dst, bytes.NewReader(data[:cut]), s3dump.LoadOptions{ReportDir: t.TempDir()})
		require.ErrorIs(t, err, s3dump.ErrIncomplete)
		assert.False(t, rep.Complete)
		saved := readReport(t, rep)
		assert.Equal(t, []string{"alpha/k1", "alpha/k2"}, writtenKeys(&saved))
		assert.Equal(t, []string{"alpha"}, saved.CreatedBuckets)
	})

	t.Run("zstd frame cut after end.json", func(t *testing.T) {
		var buf bytes.Buffer
		enc, err := zstd.NewWriter(&buf)
		require.NoError(t, err)
		_, err = enc.Write(data)
		require.NoError(t, err)
		require.NoError(t, enc.Flush())
		cut := buf.Len()
		require.NoError(t, enc.Close())

		rep, err := load(t.Context(), t, newStore(), bytes.NewReader(buf.Bytes()[:cut]), s3dump.LoadOptions{ReportDir: t.TempDir()})
		require.ErrorIs(t, err, s3dump.ErrIncomplete)
		assert.False(t, rep.Complete)
		assert.Len(t, readReport(t, rep).Written, 4)
	})

	t.Run("object with no body and no skipped entry", func(t *testing.T) {
		bad := rewriteTar(t, data, func(name string, body []byte) ([]byte, bool) {
			switch name {
			case "objects/000000002", "objects/000000002.json":
				return nil, false
			case "end.json":
				return []byte(`{"objects":3,"skipped":[]}`), true
			}
			return body, true
		})
		rep, err := load(t.Context(), t, newStore(), bytes.NewReader(bad), s3dump.LoadOptions{})
		require.ErrorIs(t, err, s3dump.ErrIncomplete)
		assert.False(t, rep.Complete)
	})
}

func TestLoadFailureReport(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), false)
	errBoom := errors.New("boom")
	dst := &hookStore{ObjectStore: newStore(), onPut: func(n int64, _ objectprovider.PutObjectRequest) error {
		if n == 3 {
			return errBoom
		}
		return nil
	}}
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
	require.ErrorIs(t, err, errBoom)

	saved := readReport(t, rep)
	assert.False(t, saved.Complete)
	assert.Contains(t, saved.Error, "boom")
	assert.Equal(t, []string{"alpha", "beta", "gamma"}, saved.CreatedBuckets)
	require.Len(t, saved.Written, 2)
	for _, w := range saved.Written {
		assert.NotEmpty(t, w.ETag)
	}
	assert.Equal(t, writtenKeys(&saved), writtenKeys(rep))
	assert.Zero(t, dst.deletes.Load(), "a failed load deletes nothing")
	assert.Len(t, contents(t, dst)["alpha"], 2)
	require.Len(t, saved.Uncertain, 1, "the failed write is listed for the operator to check")
	assert.NotContains(t, writtenKeys(&saved), saved.Uncertain[0].Bucket+"/"+saved.Uncertain[0].Key)
}

func TestLoadRefusesKeysThatLoseTheirSlash(t *testing.T) {
	src := newStore()
	mkBucket(t, src, "alpha")
	put(t, src, "alpha", "dir/", nil, "", nil)
	put(t, src, "alpha", "dir/file", []byte("x"), "", nil)
	data := dump(t, src, dumpOpts("s3://alpha"), false)

	dst := &hookStore{ObjectStore: newStore()}
	_, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{DropsTrailingSlash: true})
	require.ErrorIs(t, err, s3dump.ErrTrailingSlash)
	assert.Contains(t, err.Error(), "alpha/dir/")
	assert.Zero(t, dst.creates.Load(), "the refusal comes before any write")
	assert.Zero(t, dst.puts.Load())

	exclude := []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "*/"}}
	_, err = load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{DropsTrailingSlash: true, Filters: exclude})
	require.NoError(t, err)
	assert.Equal(t, []string{"dir/file"}, slices.Sorted(mapKeys(contents(t, dst)["alpha"])))
}

func TestLoadRefusesAManifestKeyThatDoesNotMatchItsRecord(t *testing.T) {
	data := rewriteTar(t, singleBucket(t), func(name string, body []byte) ([]byte, bool) {
		if name == "manifest.json" {
			require.Equal(t, 1, bytes.Count(body, []byte(`"k3"`)))
			body = bytes.Replace(body, []byte(`"k3"`), []byte(`"k9"`), 1)
		}
		return body, true
	})
	dst := newStore()
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{})
	require.ErrorIs(t, err, s3dump.ErrCorrupt)
	assert.Equal(t, []string{"alpha/k1", "alpha/k2"}, writtenKeys(rep))
	assert.NotContains(t, contents(t, dst)["alpha"], "k9", "the body is not written under another key")
}

func TestLoadErrorHidesTheEndpointPath(t *testing.T) {
	data := singleBucket(t)
	errDown := errors.New("connection refused")
	dst := &hookStore{ObjectStore: newStore(), onPut: func(_ int64, req objectprovider.PutObjectRequest) error {
		return &url.Error{Op: "Put", URL: "https://user:pw@proxy.example:8443/tok3n/" + req.Bucket + "/" + req.Key + "?sig=s3cret", Err: errDown}
	}}
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
	require.ErrorIs(t, err, errDown)
	saved := readReport(t, rep)
	for _, msg := range []string{err.Error(), saved.Error} {
		assert.Contains(t, msg, "https://proxy.example:8443")
		for _, secret := range []string{"tok3n", "s3cret", "pw@"} {
			assert.NotContains(t, msg, secret)
		}
	}
	var ue *url.Error
	assert.ErrorAs(t, err, &ue, "callers can still inspect the transport error")
}

func TestLoadErrorHidesABadRedirectLocation(t *testing.T) {
	data := singleBucket(t)
	badLocation := errors.New(`failed to parse Location header "https://proxy.example/tok3n/%zz": invalid URL escape "%zz"`)
	dst := &hookStore{ObjectStore: newStore(), onPut: func(_ int64, req objectprovider.PutObjectRequest) error {
		return &url.Error{Op: "Put", URL: "https://proxy.example:8443/" + req.Bucket + "/" + req.Key, Err: badLocation}
	}}
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
	require.ErrorIs(t, err, badLocation)
	saved := readReport(t, rep)
	for _, msg := range []string{err.Error(), saved.Error} {
		assert.Contains(t, msg, "https://proxy.example:8443")
		assert.Contains(t, msg, "(transport detail hidden)")
		assert.NotContains(t, msg, "tok3n")
	}
}

func TestLoadErrorHidesAStoreMessage(t *testing.T) {
	data := singleBucket(t)
	dst := &hookStore{ObjectStore: newStore(), onPut: func(int64, objectprovider.PutObjectRequest) error {
		apiErr := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied at https://proxy.example/tok3n/alpha"}
		return fmt.Errorf("%w: %w", objectprovider.ErrAccessDenied, apiErr)
	}}
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
	require.ErrorIs(t, err, objectprovider.ErrAccessDenied)
	saved := readReport(t, rep)
	for _, msg := range []string{err.Error(), saved.Error} {
		assert.Contains(t, msg, "AccessDenied", "the error code stays")
		assert.NotContains(t, msg, "tok3n")
	}
	assert.Empty(t, saved.Uncertain, "a refused write is not uncertain")
}

func TestLoadErrorHidesAnUnknownStoreCode(t *testing.T) {
	data := singleBucket(t)
	dst := &hookStore{ObjectStore: newStore(), onPut: func(int64, objectprovider.PutObjectRequest) error {
		return &smithy.GenericAPIError{Code: "https://proxy.example/tok3n/alpha", Message: "denied"}
	}}
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
	require.Error(t, err)
	saved := readReport(t, rep)
	for _, msg := range []string{err.Error(), saved.Error} {
		assert.Contains(t, msg, "(error code hidden)")
		assert.NotContains(t, msg, "tok3n")
	}
}

func TestLoadErrorKeepsNoPartOfAnS3ErrorReply(t *testing.T) {
	data := singleBucket(t)
	const token = "https://proxy.example/tok3n/alpha"
	for name, apiErr := range map[string]*smithy.GenericAPIError{
		"code is the URL, message is its scheme": {Code: token, Message: "https"},
		"message is the URL, code is unknown":    {Code: "Teapot", Message: token},
		"known code, message holds the URL":      {Code: "AccessDenied", Message: "see " + token},
	} {
		t.Run(name, func(t *testing.T) {
			dst := &hookStore{ObjectStore: newStore(), onPut: func(int64, objectprovider.PutObjectRequest) error {
				return &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: &awshttp.ResponseError{
					ResponseError: &smithyhttp.ResponseError{
						Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
						Err:      apiErr,
					},
					RequestID: "req-tok3n",
				}}
			}}
			rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
			require.Error(t, err)
			var got *smithy.GenericAPIError
			require.ErrorAs(t, err, &got, "callers can still inspect the store error")
			saved := readReport(t, rep)
			for _, msg := range []string{err.Error(), saved.Error} {
				assert.Contains(t, msg, "operation error S3: PutObject, HTTP 403")
				assert.NotContains(t, msg, "tok3n")
			}
		})
	}
}

func TestContextReaderStopsABlockedRead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	ctx, cancel := context.WithCancel(t.Context())
	r := s3dump.NewContextReader(ctx, pr)
	done := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 10))
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("the read did not stop when the context ended")
	}
}

func TestContextReaderPassesData(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), true)
	got, err := io.ReadAll(iotest.OneByteReader(s3dump.NewContextReader(t.Context(), bytes.NewReader(data))))
	require.NoError(t, err)
	assert.Equal(t, data, got)
	got, err = io.ReadAll(s3dump.NewContextReader(t.Context(), iotest.DataErrReader(bytes.NewReader(data))))
	require.NoError(t, err)
	assert.Equal(t, data, got)
}

func TestLoadInterrupt(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst := &hookStore{ObjectStore: newStore(), onPut: func(n int64, _ objectprovider.PutObjectRequest) error {
		if n == 2 {
			cancel()
		}
		return nil
	}}
	rep, err := load(ctx, t, dst, bytes.NewReader(data), s3dump.LoadOptions{ReportDir: t.TempDir()})
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, readReport(t, rep).Written, 1)
	assert.Zero(t, dst.deletes.Load())
}

func TestLoadBucketCreationRefused(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), false)
	dst := &hookStore{ObjectStore: newStore(), onCreate: func(bucket string) error {
		if bucket == "beta" {
			return fmt.Errorf("%w: us-east-1", objectprovider.ErrUnsupportedOperation)
		}
		return nil
	}}
	_, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{})
	require.ErrorIs(t, err, objectprovider.ErrUnsupportedOperation)
	assert.ErrorContains(t, err, "beta")
	assert.Zero(t, dst.puts.Load(), "no object is written before every bucket exists")
}

func TestLoadRename(t *testing.T) {
	data := dump(t, sourceStore(t), dumpOpts("s3://"), false)

	dst := newStore()
	mkBucket(t, dst, "alpha")
	put(t, dst, "alpha", "keep", []byte("mine"), "", nil)
	rep, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{Renames: map[string]string{"alpha": "alpha-copy", "beta": "beta-copy"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha-copy", "beta-copy", "gamma"}, rep.CreatedBuckets)
	got := contents(t, dst)
	assert.Equal(t, map[string]storedObject{"keep": {Body: []byte("mine")}}, got["alpha"], "the source name is untouched")
	assert.Len(t, got["alpha-copy"], 4)

	for name, renames := range map[string]map[string]string{
		"invalid name":      {"alpha": "Bad_Name"},
		"two into one":      {"alpha": "beta"},
		"two renamed alike": {"alpha": "same", "beta": "same"},
		"not in the dump":   {"delta": "epsilon"},
	} {
		t.Run(name, func(t *testing.T) {
			dst := &hookStore{ObjectStore: newStore()}
			_, err := load(t.Context(), t, dst, bytes.NewReader(data), s3dump.LoadOptions{Renames: renames})
			require.Error(t, err)
			assert.Zero(t, dst.creates.Load()+dst.puts.Load())
		})
	}
}

func TestParseRenames(t *testing.T) {
	got, err := s3dump.ParseRenames([]string{"a:b", "c:d"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"a": "b", "c": "d"}, got)
	for _, bad := range [][]string{{"a"}, {":b"}, {"a:"}, {"a:b", "a:c"}} {
		_, err := s3dump.ParseRenames(bad)
		require.Error(t, err, bad)
	}
}

func TestDumpSkipsAnObjectDeletedAfterListing(t *testing.T) {
	src := sourceStore(t)
	plan, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://"))
	require.NoError(t, err)
	_, err = src.DeleteObject(t.Context(), objectprovider.DeleteObjectRequest{Bucket: "beta", Key: "photo.jpg"})
	require.NoError(t, err)

	var buf bytes.Buffer
	res, err := s3dump.WriteDump(t.Context(), src, plan, &buf, false)
	require.NoError(t, err)
	require.Len(t, res.Skipped, 1)
	data := bytes.Clone(buf.Bytes())

	ar, err := s3dump.NewReader(&buf)
	require.NoError(t, err)
	defer ar.Close()
	for {
		if _, err := ar.Next(); err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
	}
	require.Len(t, ar.End().Skipped, 1)
	assert.Equal(t, "photo.jpg", ar.End().Skipped[0].Key)

	rep, err := load(t.Context(), t, newStore(), bytes.NewReader(data), s3dump.LoadOptions{})
	require.NoError(t, err)
	assert.Equal(t, "photo.jpg", rep.Skipped[0].Key)
}

func TestDumpStopsOnAnotherGetError(t *testing.T) {
	src := &hookStore{ObjectStore: sourceStore(t), onGet: func(objectprovider.GetObjectRequest) error {
		return objectprovider.ErrAccessDenied
	}}
	plan, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://"))
	require.NoError(t, err)
	_, err = s3dump.WriteDump(t.Context(), src, plan, io.Discard, true)
	require.ErrorIs(t, err, objectprovider.ErrAccessDenied)
}

func TestDumpUnsafeKey(t *testing.T) {
	src := &hookStore{ObjectStore: sourceStore(t), extraKeys: map[string][]string{"alpha": {"x/../y"}}}
	_, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://"))
	require.ErrorIs(t, err, objectprovider.ErrUnsafeKey)
	assert.ErrorContains(t, err, "x/../y")

	_, err = s3dump.PlanDump(t.Context(), src, dumpOpts("s3://", exc("alpha/x/*")))
	require.NoError(t, err, "an excluded unsafe key does not stop the dump")
}

func TestDumpRegionsAndPaging(t *testing.T) {
	mem := newStore()
	mkBucket(t, mem, "b1", "b2", "b3", "b4", "b5", "w1", "w2")
	for _, b := range []string{"b1", "b3", "b5"} {
		put(t, mem, b, "k", []byte(b), "", nil)
	}
	src := &hookStore{ObjectStore: mem, bucketPage: 2, bucketRegions: map[string]string{"w1": "us-west-1", "w2": "us-west-2", "b4": ""}}

	_, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://"))
	var other *s3dump.OtherRegionError
	require.ErrorAs(t, err, &other)
	assert.Equal(t, []objectprovider.Bucket{{Name: "w1", Region: "us-west-1"}, {Name: "w2", Region: "us-west-2"}},
		[]objectprovider.Bucket{{Name: other.Buckets[0].Name, Region: other.Buckets[0].Region}, {Name: other.Buckets[1].Name, Region: other.Buckets[1].Region}})
	assert.ErrorContains(t, err, `--exclude "<bucket>/*"`)

	plan, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://", exc("w1/*"), exc("w2/*")))
	require.NoError(t, err)
	var names []string
	for _, b := range plan.Buckets {
		names = append(names, b.Name)
	}
	assert.Equal(t, []string{"b1", "b2", "b3", "b4", "b5"}, names, "every page is read, and a bucket with no Region is dumped")
	assert.Equal(t, 3, plan.Objects)

	_, err = s3dump.PlanDump(t.Context(), src, dumpOpts("s3://", exc("w1/*"), exc("w2/*"), inc("w2/keep/*")))
	require.ErrorAs(t, err, &other, "a bucket that a later include can select is still selected")
}

func TestDumpToFile(t *testing.T) {
	src := sourceStore(t)
	plan, err := s3dump.PlanDump(t.Context(), src, dumpOpts("s3://"))
	require.NoError(t, err)
	lots := func(string) (uint64, error) { return 1 << 40, nil }

	entries := func(t *testing.T, dir string) []string {
		t.Helper()
		des, err := os.ReadDir(dir)
		require.NoError(t, err)
		var names []string
		for _, de := range des {
			names = append(names, de.Name())
		}
		return names
	}

	t.Run("publishes the archive", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "dump.tar.zst")
		_, err := s3dump.DumpToFile(t.Context(), src, plan, path, true, lots)
		require.NoError(t, err)
		assert.Equal(t, []string{"dump.tar.zst"}, entries(t, dir), "no temporary file is left")
		f, err := os.Open(path)
		require.NoError(t, err)
		defer f.Close()
		_, err = load(t.Context(), t, newStore(), f, s3dump.LoadOptions{})
		require.NoError(t, err)
	})
	t.Run("not enough space", func(t *testing.T) {
		dir := t.TempDir()
		_, err := s3dump.DumpToFile(t.Context(), src, plan, filepath.Join(dir, "d"), true, func(string) (uint64, error) { return 1000, nil })
		require.ErrorIs(t, err, s3dump.ErrNoSpace)
		assert.Empty(t, entries(t, dir), "nothing is written")
	})
	t.Run("prior archive", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "d")
		require.NoError(t, os.WriteFile(path, []byte("prior"), 0o600))
		_, err := s3dump.DumpToFile(t.Context(), src, plan, path, true, lots)
		require.ErrorIs(t, err, s3dump.ErrOutputExists)
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "prior", string(b))
		assert.Equal(t, []string{"d"}, entries(t, dir))
	})
	t.Run("failed dump", func(t *testing.T) {
		dir := t.TempDir()
		bad := &hookStore{ObjectStore: src, onGet: func(objectprovider.GetObjectRequest) error { return objectprovider.ErrUnavailable }}
		_, err := s3dump.DumpToFile(t.Context(), bad, plan, filepath.Join(dir, "d"), true, lots)
		require.ErrorIs(t, err, objectprovider.ErrUnavailable)
		assert.Empty(t, entries(t, dir), "no file and no temporary file")
	})
	t.Run("two dumps at once", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "d")
		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		slow := &hookStore{ObjectStore: src, onGet: func(objectprovider.GetObjectRequest) error {
			once.Do(func() { close(started) })
			<-release
			return nil
		}}
		errc := make(chan error, 1)
		go func() {
			_, err := s3dump.DumpToFile(context.Background(), slow, plan, path, true, lots)
			errc <- err
		}()
		<-started
		require.Len(t, entries(t, dir), 1, "the first dump has its temporary file")

		_, err := s3dump.DumpToFile(t.Context(), src, plan, path, true, lots)
		require.NoError(t, err, "the second dump publishes")
		assert.Len(t, entries(t, dir), 2, "the second dump leaves the first one's temporary file")
		published, err := os.ReadFile(path)
		require.NoError(t, err)

		close(release)
		require.ErrorIs(t, <-errc, s3dump.ErrOutputExists, "the first dump fails")
		assert.Equal(t, []string{"d"}, entries(t, dir))
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, published, after, "the published archive is unchanged")
	})
}
