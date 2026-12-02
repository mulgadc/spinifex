package s3compat_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recorded is one request that reached the recording server.
type recorded struct {
	method string
	path   string
	query  url.Values
	body   string
}

// recorder is an S3 endpoint that records each request and answers with the
// handler of the test.
type recorder struct {
	mu       sync.Mutex
	requests []recorded
}

func (r *recorder) all() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorded(nil), r.requests...)
}

func newRecorder(t *testing.T, handler http.HandlerFunc) (*recorder, string) {
	t.Helper()
	rec := &recorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.requests = append(rec.requests, recorded{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: string(body)})
		rec.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return rec, server.URL
}

func newStore(t *testing.T, endpoint, region string, cfg s3compat.Config) *s3compat.Store {
	t.Helper()
	cfg.Endpoint, cfg.Region, cfg.AccessKey, cfg.SecretKey = endpoint, region, "AKID", "secret"
	store, err := s3compat.New(t.Context(), cfg)
	require.NoError(t, err)
	return store
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>test</Message></Error>`)
}

const listBucketsPage1 = `<?xml version="1.0" encoding="UTF-8"?>
<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Owner><ID>owner</ID></Owner>
<Buckets><Bucket><Name>far-away</Name><CreationDate>2026-01-02T03:04:05.000Z</CreationDate><BucketRegion>ap-southeast-2</BucketRegion></Bucket></Buckets>
<ContinuationToken>next-page</ContinuationToken>
</ListAllMyBucketsResult>`

const listBucketsPage2 = `<?xml version="1.0" encoding="UTF-8"?>
<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Owner><ID>owner</ID></Owner>
<Buckets><Bucket><Name>no-region</Name><CreationDate>2026-01-02T03:04:05.000Z</CreationDate></Bucket></Buckets>
</ListAllMyBucketsResult>`

func TestListBucketsSendsNoRegionFilter(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("continuation-token") == "next-page" {
			_, _ = io.WriteString(w, listBucketsPage2)
			return
		}
		_, _ = io.WriteString(w, listBucketsPage1)
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

	page1, err := store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{MaxBuckets: 1})
	require.NoError(t, err)
	require.Len(t, page1.Buckets, 1)
	assert.Equal(t, "far-away", page1.Buckets[0].Name)
	assert.Equal(t, "ap-southeast-2", page1.Buckets[0].Region, "a bucket of another Region carries its BucketRegion")
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), page1.Buckets[0].CreationDate)
	assert.Equal(t, "next-page", page1.ContinuationToken)

	page2, err := store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{ContinuationToken: page1.ContinuationToken})
	require.NoError(t, err)
	require.Len(t, page2.Buckets, 1)
	assert.Empty(t, page2.Buckets[0].Region)
	assert.Empty(t, page2.ContinuationToken)

	requests := rec.all()
	require.Len(t, requests, 2)
	for _, r := range requests {
		assert.False(t, r.query.Has("bucket-region"), "ListBuckets must not filter by Region: %v", r.query)
	}
	assert.Equal(t, "1", requests[0].query.Get("max-buckets"))
	assert.Equal(t, "10000", requests[1].query.Get("max-buckets"), "an unset page size still pages")
	assert.Equal(t, "next-page", requests[1].query.Get("continuation-token"))
}

func TestCreateBucketInUSEast1SendsNoRequest(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	store := newStore(t, endpoint, "us-east-1", s3compat.Config{})

	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "new-bucket"})
	require.ErrorIs(t, err, objectprovider.ErrUnsupportedOperation)
	assert.Empty(t, rec.all(), "CreateBucket in us-east-1 must send no request")
}

func TestCreateBucketSendsRegionAndMapsOwned(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/owned" {
			s3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		if r.URL.Path == "/taken" {
			s3Error(w, http.StatusConflict, "BucketAlreadyExists")
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	store := newStore(t, endpoint, "ap-southeast-2", s3compat.Config{})

	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "fresh"})
	require.NoError(t, err)
	_, err = store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "owned"})
	require.ErrorIs(t, err, objectprovider.ErrBucketAlreadyOwned)
	_, err = store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "taken"})
	require.ErrorIs(t, err, objectprovider.ErrBucketAlreadyExists)

	requests := rec.all()
	require.NotEmpty(t, requests)
	assert.Equal(t, http.MethodPut, requests[0].method)
	assert.Equal(t, "/fresh", requests[0].path, "path-style addressing")
	assert.Contains(t, requests[0].body, "<LocationConstraint>ap-southeast-2</LocationConstraint>")
}

func TestUnsafeKeySendsNoRequest(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	ctx := t.Context()

	_, err := store.GetObject(ctx, objectprovider.GetObjectRequest{Bucket: "b", Key: "a/../b"})
	require.ErrorIs(t, err, objectprovider.ErrUnsafeKey)
	_, err = store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: "b", Key: ".."})
	require.ErrorIs(t, err, objectprovider.ErrUnsafeKey)
	_, err = store.PutObject(ctx, objectprovider.PutObjectRequest{Bucket: "b", Key: "./k", Body: bytes.NewReader(nil)})
	require.ErrorIs(t, err, objectprovider.ErrUnsafeKey)
	_, err = store.DeleteObject(ctx, objectprovider.DeleteObjectRequest{Bucket: "b", Key: "k/."})
	require.ErrorIs(t, err, objectprovider.ErrUnsafeKey)
	_, err = store.ListObjects(ctx, objectprovider.ListObjectsRequest{Bucket: ".."})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)
	assert.Empty(t, rec.all())
}

func TestErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   error
	}{
		{http.StatusPreconditionFailed, "PreconditionFailed", objectprovider.ErrPreconditionFailed},
		{http.StatusConflict, "ConditionalRequestConflict", objectprovider.ErrPreconditionFailed},
		{http.StatusForbidden, "AccessDenied", objectprovider.ErrAccessDenied},
		{http.StatusForbidden, "SomeOtherDenial", objectprovider.ErrAccessDenied},
		{http.StatusNotFound, "NoSuchBucket", objectprovider.ErrNoSuchBucket},
		{http.StatusBadRequest, "InvalidArgument", objectprovider.ErrInvalidArgument},
		{http.StatusNotImplemented, "NotImplemented", objectprovider.ErrUnsupportedOperation},
		{http.StatusServiceUnavailable, "SlowDown", objectprovider.ErrUnavailable},
		{http.StatusInternalServerError, "Unrecognised", objectprovider.ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.status)+"-"+tc.code, func(t *testing.T) {
			_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { s3Error(w, tc.status, tc.code) })
			store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
			_, err := store.PutObject(t.Context(), objectprovider.PutObjectRequest{
				Bucket: "b", Key: "k", Body: bytes.NewReader([]byte("x")), Size: 1, IfNoneMatch: true,
			})
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestConditionalPutIsNotRetried(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		s3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable")
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	_, err := store.PutObject(t.Context(), objectprovider.PutObjectRequest{
		Bucket: "b", Key: "k", Body: bytes.NewReader([]byte("x")), Size: 1, IfNoneMatch: true,
	})
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
	requests := rec.all()
	require.Len(t, requests, 1, "a retry of a conditional write that landed would be refused")
	assert.Equal(t, "x", requests[0].body)
}

func TestDeleteObjectOfAbsentKeySucceeds(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { s3Error(w, http.StatusNotFound, "NoSuchKey") })
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	_, err := store.DeleteObject(t.Context(), objectprovider.DeleteObjectRequest{Bucket: "b", Key: "k"})
	require.NoError(t, err, "a provider that answers 404 for an absent key is treated as S3 is")
}

// slowReader releases one chunk on each tick, so the body arrives over many
// ticks but never stops for long.
type slowReader struct {
	chunks [][]byte
	tick   <-chan time.Time
}

func (r *slowReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	<-r.tick
	n := copy(p, r.chunks[0])
	r.chunks = r.chunks[1:]
	return n, nil
}

// TestSlowGetThatMakesProgressSucceeds streams a body over a longer time than
// both timeouts. Each chunk arrives well inside the idle timeout.
func TestSlowGetThatMakesProgressSucceeds(t *testing.T) {
	const (
		chunks      = 20
		chunkSize   = 512
		tick        = 10 * time.Millisecond
		headerLimit = 20 * time.Millisecond
		idleLimit   = 100 * time.Millisecond
	)
	want := bytes.Repeat([]byte("0123456789abcdef"), chunks*chunkSize/16)

	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		reader := &slowReader{tick: ticker.C}
		for i := range chunks {
			reader.chunks = append(reader.chunks, want[i*chunkSize:(i+1)*chunkSize])
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(want)))
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		buf := make([]byte, chunkSize)
		for {
			n, err := reader.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				flusher.Flush()
			}
			if err != nil {
				return
			}
		}
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{ResponseHeaderTimeout: headerLimit, IdleTimeout: idleLimit})

	start := time.Now()
	resp, err := store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: "b", Key: "large"})
	require.NoError(t, err)
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, want, got)
	require.Greater(t, time.Since(start), idleLimit, "the stream must outlast both timeouts for this test to mean anything")
}

// TestStalledGetFailsUnavailable sends one chunk and then stops until the
// client gives up.
func TestStalledGetFailsUnavailable(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("first"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{IdleTimeout: 50 * time.Millisecond})

	resp, err := store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: "b", Key: "stalled"})
	require.NoError(t, err)
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
}
