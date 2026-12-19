package s3compat_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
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
		{http.StatusConflict, "ConditionalRequestConflict", objectprovider.ErrUnavailable},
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
		w.Header().Set("ETag", `"e"`)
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
		w.Header().Set("ETag", `"e"`)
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

func TestDeleteOfCurrentVersionIsNotRetried(t *testing.T) {
	for _, versionID := range []string{"", "null"} {
		t.Run("version "+versionID, func(t *testing.T) {
			rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
				s3Error(w, http.StatusBadGateway, "BadGateway")
			})
			store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
			_, err := store.DeleteObject(t.Context(), objectprovider.DeleteObjectRequest{Bucket: "b", Key: "k", VersionID: versionID})
			require.ErrorIs(t, err, objectprovider.ErrUnavailable)
			assert.Len(t, rec.all(), 1, "a retried delete can remove a newer write of the same key")
		})
	}
}

const encodedListing = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Name>b</Name><Prefix></Prefix><KeyCount>3</KeyCount><MaxKeys>1000</MaxKeys><Delimiter>%2F</Delimiter><EncodingType>url</EncodingType><IsTruncated>false</IsTruncated>
<Contents><Key>ctl%01key</Key><Size>1</Size></Contents>
<Contents><Key>100%25+done</Key><Size>2</Size></Contents>
<CommonPrefixes><Prefix>dir%2Bx/</Prefix></CommonPrefixes>
</ListBucketResult>`

func TestListObjectsDecodesURLEncodedKeys(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, encodedListing) })
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

	resp, err := store.ListObjects(t.Context(), objectprovider.ListObjectsRequest{Bucket: "b", Delimiter: "/"})
	require.NoError(t, err)
	require.Len(t, resp.Objects, 2)
	assert.Equal(t, "ctl\x01key", resp.Objects[0].Key)
	assert.Equal(t, "100% done", resp.Objects[1].Key, "S3 encodes a space as +")
	assert.Equal(t, []string{"dir+x/"}, resp.CommonPrefixes)
	requests := rec.all()
	require.Len(t, requests, 1)
	assert.Equal(t, "url", requests[0].query.Get("encoding-type"))
}

func TestNewRefusesCredentialsInEndpoint(t *testing.T) {
	for _, endpoint := range []string{
		"https://user:hunter2@s3.example.test",
		"https://s3.example.test/?X-Amz-Security-Token=hunter2",
		"https://s3.example.test/#hunter2",
	} {
		_, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: endpoint, Region: "r", AccessKey: "AKID", SecretKey: "s"})
		require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, endpoint)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}

func TestNewRefusesUnsupportedScheme(t *testing.T) {
	for _, endpoint := range []string{"ftp://s3.example.test", "s3://bucket.example.test"} {
		_, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: endpoint, Region: "r", AccessKey: "AKID", SecretKey: "s"})
		require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, endpoint)
	}
}

func TestPutObjectIsNeverRetried(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		s3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable")
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	_, err := store.PutObject(t.Context(), objectprovider.PutObjectRequest{
		Bucket: "b", Key: "k", Body: bytes.NewReader([]byte("x")), Size: 1,
	})
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
	assert.Len(t, rec.all(), 1, "a retried write that landed can replace a newer write of the same key")
}

// TestSlowConsumerDoesNotTimeOut pauses between two reads for longer than the
// idle timeout while the next chunk is ready.
func TestSlowConsumerDoesNotTimeOut(t *testing.T) {
	const idleLimit = 30 * time.Millisecond
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("first"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("later"))
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{IdleTimeout: idleLimit})

	resp, err := store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: "b", Key: "k"})
	require.NoError(t, err)
	defer resp.Body.Close()
	first := make([]byte, 5)
	_, err = io.ReadFull(resp.Body, first)
	require.NoError(t, err)

	<-time.After(3 * idleLimit) // the consumer is busy with the first chunk
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "firstlater", string(first)+string(rest))
}

func TestGetStatusResponseHeaderTimeoutIsUnavailable(t *testing.T) {
	_, endpoint := newRecorder(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{ResponseHeaderTimeout: 20 * time.Millisecond})

	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthUnavailable, status.Health, "%+v", status.Details)
}

func TestGetStatusStalledBodyIsUnavailable(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult>`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{ResponseHeaderTimeout: 50 * time.Millisecond, IdleTimeout: 50 * time.Millisecond})

	start := time.Now()
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthUnavailable, status.Health)
	assert.Less(t, time.Since(start), 5*time.Second, "the status probe must end at its own deadline")
}

// A proxy that answers an unserved route with an empty 200 is not a healthy
// store, and a valid listing of no buckets is.
func TestGetStatusNeedsABucketListing(t *testing.T) {
	tests := []struct {
		name string
		body string
		want objectprovider.Health
	}{
		{"empty 200", "", objectprovider.HealthDegraded},
		{"html 200", "<html><body>welcome</body></html>", objectprovider.HealthDegraded},
		{"listing name in a comment", "<!-- <ListAllMyBucketsResult> --><html></html>", objectprovider.HealthDegraded},
		{"listing over 1 MiB", `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>o</ID></Owner><Buckets>` +
			strings.Repeat("<Bucket><Name>bucket-with-a-long-name</Name><CreationDate>2026-01-01T00:00:00.000Z</CreationDate></Bucket>", 12000) +
			`</Buckets></ListAllMyBucketsResult>`, objectprovider.HealthHealthy},
		{"no buckets", `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>o</ID></Owner><Buckets></Buckets></ListAllMyBucketsResult>`, objectprovider.HealthHealthy},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			})
			store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

			status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, status.Health, "%+v", status.Details)
		})
	}
}

func TestGetStatusErrorShowsNoErrorText(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>see https://leak.example.test/?token=s3cret</Message></Error>`)
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthDegraded, status.Health)
	require.Len(t, status.Details, 1)
	detail := status.Details[0].Fields[0].Value
	for _, leak := range []string{"s3cret", "leak.example.test", strings.TrimPrefix(endpoint, "http://")} {
		assert.NotContains(t, detail, leak)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	other, otherURL := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherURL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

	_, err := store.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "b", Key: "k"})
	require.Error(t, err)
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.NotEqual(t, objectprovider.HealthHealthy, status.Health)
	assert.Empty(t, other.all(), "signed headers must not reach another origin")
}

func TestListingsNeedTheirRootElement(t *testing.T) {
	const objectsPage = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>b</Name><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken><Contents><Key>a</Key><Size>1</Size></Contents></ListBucketResult>`
	for _, body := range []string{"", "<html><body>welcome</body></html>"} {
		_, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if r.URL.Query().Get("continuation-token") == "" && r.URL.Query().Has("list-type") {
				_, _ = io.WriteString(w, objectsPage)
				return
			}
			_, _ = io.WriteString(w, body)
		})
		store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

		first, err := store.ListObjects(t.Context(), objectprovider.ListObjectsRequest{Bucket: "b"})
		require.NoError(t, err)
		require.Len(t, first.Objects, 1)
		_, err = store.ListObjects(t.Context(), objectprovider.ListObjectsRequest{Bucket: "b", ContinuationToken: first.NextContinuationToken})
		require.Error(t, err, "a continuation page with no listing is not an empty final page: %q", body)
		_, err = store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{})
		require.Error(t, err, "a bucket listing with no listing is not an empty account: %q", body)
		assert.NotContains(t, err.Error(), strings.TrimPrefix(endpoint, "http://"))
	}
}

func TestPutObjectWithNoETagIsNotWritten(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

	_, err := store.PutObject(t.Context(), objectprovider.PutObjectRequest{Bucket: "b", Key: "k", Body: strings.NewReader("x"), Size: 1})
	require.Error(t, err)
	for _, refusal := range []error{objectprovider.ErrAccessDenied, objectprovider.ErrInvalidArgument, objectprovider.ErrNoSuchBucket, objectprovider.ErrUnsupportedOperation, objectprovider.ErrPreconditionFailed} {
		assert.NotErrorIs(t, err, refusal, "the write may have landed, so it is not a refusal")
	}
}

func TestGetObjectWithNoETagIsNotTheObject(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})

	_, err := store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: "b", Key: "k"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, objectprovider.ErrNoSuchKey, "dump must stop, not skip the key")
}

const completeResult = `<?xml version="1.0" encoding="UTF-8"?>
<CompleteMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Bucket>b</Bucket><Key>k</Key><ETag>"abc-2"</ETag></CompleteMultipartUploadResult>`

var twoParts = []objectprovider.CompletedPart{{PartNumber: 1, ETag: `"p1"`}, {PartNumber: 2, ETag: `"p2"`}}

// TestCompleteHasNoResponseHeaderTimeout holds the complete reply until a
// HeadObject on the same store has failed its header timeout, so the complete
// is known to wait longer than that timeout.
func TestCompleteHasNoResponseHeaderTimeout(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
			close(arrived)
			<-release
			_, _ = io.WriteString(w, completeResult)
			return
		}
		<-r.Context().Done()
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{ResponseHeaderTimeout: 20 * time.Millisecond})

	done := make(chan error, 1)
	var resp *objectprovider.PutObjectResponse
	go func() {
		var err error
		resp, err = store.CompleteMultipartUpload(t.Context(), objectprovider.CompleteMultipartUploadRequest{Bucket: "b", Key: "k", UploadID: "u1", Parts: twoParts})
		done <- err
	}()
	<-arrived
	_, err := store.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "b", Key: "k"})
	require.ErrorIs(t, err, objectprovider.ErrUnavailable, "the other operations keep the header timeout")
	close(release)
	require.NoError(t, <-done)
	assert.Equal(t, `"abc-2"`, resp.ETag)
}

func TestCompleteAndCreateAreNeverRetried(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		s3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable")
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	_, err := store.CreateMultipartUpload(t.Context(), objectprovider.CreateMultipartUploadRequest{Bucket: "b", Key: "k"})
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
	assert.Len(t, rec.all(), 1, "a retried create that landed opens an upload that no caller knows of")

	_, err = store.CompleteMultipartUpload(t.Context(), objectprovider.CompleteMultipartUploadRequest{Bucket: "b", Key: "k", UploadID: "u1", Parts: twoParts})
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
	assert.Len(t, rec.all(), 2, "a retried complete that landed can replace a newer write of the same key")
}

func TestCompleteSendsThePartsInOrder(t *testing.T) {
	rec, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, completeResult)
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	_, err := store.CompleteMultipartUpload(t.Context(), objectprovider.CompleteMultipartUploadRequest{Bucket: "b", Key: "k", UploadID: "u1", Parts: twoParts})
	require.NoError(t, err)
	reqs := rec.all()
	require.Len(t, reqs, 1)
	assert.Equal(t, "u1", reqs[0].query.Get("uploadId"))
	first, second := strings.Index(reqs[0].body, "<PartNumber>1<"), strings.Index(reqs[0].body, "<PartNumber>2<")
	assert.True(t, first >= 0 && second > first, "parts in order: %s", reqs[0].body)
}

func TestMultipartRepliesWithNoIdentityAreNotSuccess(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Has("uploads") {
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>k</Key></InitiateMultipartUploadResult>`)
			return
		}
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>k</Key></CompleteMultipartUploadResult>`)
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	_, err := store.CreateMultipartUpload(t.Context(), objectprovider.CreateMultipartUploadRequest{Bucket: "b", Key: "k"})
	require.Error(t, err, "a create with no upload ID")
	_, err = store.CompleteMultipartUpload(t.Context(), objectprovider.CompleteMultipartUploadRequest{Bucket: "b", Key: "k", UploadID: "u1", Parts: twoParts})
	require.Error(t, err, "a complete with no ETag")
}

func TestAbortOfUnknownUploadIsNoSuchUpload(t *testing.T) {
	_, endpoint := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		s3Error(w, http.StatusNotFound, "NoSuchUpload")
	})
	store := newStore(t, endpoint, "eu-west-1", s3compat.Config{})
	err := store.AbortMultipartUpload(t.Context(), objectprovider.AbortMultipartUploadRequest{Bucket: "b", Key: "k", UploadID: "gone"})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchUpload)
}
