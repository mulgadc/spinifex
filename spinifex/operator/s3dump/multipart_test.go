package s3dump_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// Test limits: an object above mpAbove bytes loads in parts of mpPart bytes.
const (
	mpAbove = 100
	mpPart  = 32
)

// mpStore wraps a memory store. Each hook runs before the call reaches the
// store, and an error from it fails the call. It counts the calls.
type mpStore struct {
	*objectprovider.MemoryObjectStore

	onCreateUpload func() error
	onPart         func(n int32) error
	// beforeCheck runs before a HeadObject that follows the last part.
	beforeCheck    func()
	afterCheck     func()
	beforeComplete func(ctx context.Context) error
	onAbort        func() error

	puts, createUploads, parts, completes, aborts atomic.Int64
}

var _ objectprovider.ObjectStore = (*mpStore)(nil)

func newMPStore() *mpStore {
	return &mpStore{MemoryObjectStore: newStore()}
}

func (s *mpStore) PutObject(ctx context.Context, req objectprovider.PutObjectRequest) (*objectprovider.PutObjectResponse, error) {
	s.puts.Add(1)
	return s.MemoryObjectStore.PutObject(ctx, req)
}

func (s *mpStore) CreateMultipartUpload(ctx context.Context, req objectprovider.CreateMultipartUploadRequest) (*objectprovider.CreateMultipartUploadResponse, error) {
	s.createUploads.Add(1)
	if s.onCreateUpload != nil {
		if err := s.onCreateUpload(); err != nil {
			return nil, err
		}
	}
	return s.MemoryObjectStore.CreateMultipartUpload(ctx, req)
}

func (s *mpStore) UploadPart(ctx context.Context, req objectprovider.UploadPartRequest) (*objectprovider.UploadPartResponse, error) {
	s.parts.Add(1)
	if s.onPart != nil {
		if err := s.onPart(req.PartNumber); err != nil {
			return nil, err
		}
	}
	return s.MemoryObjectStore.UploadPart(ctx, req)
}

func (s *mpStore) HeadObject(ctx context.Context, req objectprovider.HeadObjectRequest) (*objectprovider.HeadObjectResponse, error) {
	if s.parts.Load() > 0 && s.beforeCheck != nil {
		s.beforeCheck()
	}
	resp, err := s.MemoryObjectStore.HeadObject(ctx, req)
	if s.parts.Load() > 0 && s.afterCheck != nil {
		s.afterCheck()
	}
	return resp, err
}

func (s *mpStore) CompleteMultipartUpload(ctx context.Context, req objectprovider.CompleteMultipartUploadRequest) (*objectprovider.PutObjectResponse, error) {
	s.completes.Add(1)
	if s.beforeComplete != nil {
		if err := s.beforeComplete(ctx); err != nil {
			return nil, err
		}
	}
	return s.MemoryObjectStore.CompleteMultipartUpload(ctx, req)
}

func (s *mpStore) AbortMultipartUpload(ctx context.Context, req objectprovider.AbortMultipartUploadRequest) error {
	s.aborts.Add(1)
	if s.onAbort != nil {
		if err := s.onAbort(); err != nil {
			return err
		}
	}
	return s.MemoryObjectStore.AbortMultipartUpload(ctx, req)
}

// mpOpts are load options with the test limits.
func mpOpts(opts s3dump.LoadOptions) s3dump.LoadOptions {
	s3dump.SetMultipartLimits(&opts, mpAbove, mpPart, nil)
	return opts
}

// patterned is n bytes in which each part-sized block differs, so a part
// written in the wrong place changes the body.
func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i/mpPart*7 + i%mpPart)
	}
	return b
}

// largeDump is a dump of bucket alpha with "big" (250 bytes, 8 parts) and
// "small" (at the threshold, one PutObject).
func largeDump(t *testing.T, compress bool) []byte {
	t.Helper()
	src := newStore()
	mkBucket(t, src, "alpha")
	put(t, src, "alpha", "big", patterned(250), "application/x-big", map[string]string{"origin": "test"})
	put(t, src, "alpha", "small", patterned(mpAbove), "text/plain", nil)
	return dump(t, src, dumpOpts("s3://alpha"), compress)
}

func TestLoadMultipartRoundTrip(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(fmt.Sprintf("compress %v", compress), func(t *testing.T) {
			dst := newMPStore()
			rep, err := load(t.Context(), t, dst, bytes.NewReader(largeDump(t, compress)), mpOpts(s3dump.LoadOptions{}))
			require.NoError(t, err)

			got := contents(t, dst)["alpha"]
			assert.Equal(t, storedObject{Body: patterned(250), ContentType: "application/x-big", Metadata: map[string]string{"origin": "test"}}, got["big"])
			assert.Equal(t, storedObject{Body: patterned(mpAbove), ContentType: "text/plain"}, got["small"])
			assert.Equal(t, int64(1), dst.createUploads.Load())
			assert.Equal(t, int64(8), dst.parts.Load(), "250 bytes in parts of 32")
			assert.Equal(t, int64(1), dst.completes.Load())
			assert.Equal(t, int64(1), dst.puts.Load(), "an object at the threshold uses one PutObject")
			assert.Zero(t, dst.OpenUploads())

			head, err := dst.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "alpha", Key: "big"})
			require.NoError(t, err)
			require.Len(t, rep.Written, 2)
			for _, w := range rep.Written {
				if w.Key == "big" {
					assert.Equal(t, head.Object.ETag, w.ETag, "the report has the ETag that a read gives")
				}
			}
		})
	}
}

// TestLoadUsesTheVerifiedSize dumps an object whose size changes between the
// listing and the read, so the manifest and the body disagree.
func TestLoadUsesTheVerifiedSize(t *testing.T) {
	for _, tc := range []struct {
		name               string
		listed, read       int
		wantPuts, wantMPUs int64
	}{
		{name: "listed above, read below", listed: 250, read: 50, wantPuts: 1},
		{name: "listed below, read above", listed: 50, read: 250, wantMPUs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newStore()
			mkBucket(t, mem, "alpha")
			put(t, mem, "alpha", "k", patterned(tc.listed), "", nil)
			src := &hookStore{ObjectStore: mem, onGet: func(objectprovider.GetObjectRequest) error {
				put(t, mem, "alpha", "k", patterned(tc.read), "", nil)
				return nil
			}}
			data := dump(t, src, dumpOpts("s3://alpha"), false)

			dst := newMPStore()
			_, err := load(t.Context(), t, dst, bytes.NewReader(data), mpOpts(s3dump.LoadOptions{}))
			require.NoError(t, err)
			assert.Equal(t, patterned(tc.read), contents(t, dst)["alpha"]["k"].Body)
			assert.Equal(t, tc.wantPuts, dst.puts.Load())
			assert.Equal(t, tc.wantMPUs, dst.createUploads.Load())
		})
	}
}

func TestPartSize(t *testing.T) {
	const mib, gib, tib = int64(1) << 20, int64(1) << 30, int64(1) << 40
	maxObject := 10_000 * 5 * gib // the largest object that S3 can hold
	for _, tc := range []struct {
		size, want int64
	}{
		{size: 5*gib + 1, want: 64 * mib},
		{size: 6 * gib, want: 64 * mib},
		{size: 50 * gib, want: 64 * mib},
		{size: 5 * tib, want: 525 * mib},
		{size: maxObject, want: 5 * gib},
	} {
		got, err := s3dump.PartSize(tc.size, 64*mib)
		require.NoError(t, err, "size %d", tc.size)
		assert.Equal(t, tc.want, got, "size %d", tc.size)
		parts := (tc.size + got - 1) / got
		assert.LessOrEqual(t, parts, int64(10_000), "size %d", tc.size)
	}
	_, err := s3dump.PartSize(maxObject+1, 64*mib)
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, "a size that needs a part above 5 GiB")
}

func TestCompleteDeadlineGrowsWithSize(t *testing.T) {
	assert.Equal(t, 8*time.Minute, s3dump.CompleteDeadline(6<<30))
	assert.Equal(t, 9*time.Minute, s3dump.CompleteDeadline(6<<30+1))
}

func TestLoadMultipartKeyWrittenBeforeTheCheck(t *testing.T) {
	data := largeDump(t, false)
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip existing %v", skip), func(t *testing.T) {
			dst := newMPStore()
			dst.beforeCheck = func() {
				if _, err := dst.MemoryObjectStore.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "alpha", Key: "big"}); err != nil {
					put(t, dst.MemoryObjectStore, "alpha", "big", []byte("racer"), "text/x", nil)
				}
			}
			mkBucket(t, dst, "alpha")
			rep, err := load(t.Context(), t, dst, bytes.NewReader(data), mpOpts(s3dump.LoadOptions{SkipExisting: skip}))
			if skip {
				require.NoError(t, err)
				assert.Equal(t, []s3dump.SkippedKey{{Bucket: "alpha", Key: "big", Reason: "another client wrote the target object during the load"}}, rep.Skipped)
				assert.Equal(t, []string{"alpha/small"}, writtenKeys(rep), "the load goes on after the skip")
			} else {
				require.ErrorIs(t, err, objectprovider.ErrPreconditionFailed)
			}
			assert.Equal(t, storedObject{Body: []byte("racer"), ContentType: "text/x"}, contents(t, dst)["alpha"]["big"],
				"the other client's object is unchanged")
			assert.Equal(t, int64(1), dst.aborts.Load())
			assert.Zero(t, dst.completes.Load())
			assert.Zero(t, dst.OpenUploads())
		})
	}
}

func TestLoadMultipartSkipWithAFailedAbortStops(t *testing.T) {
	dst := newMPStore()
	mkBucket(t, dst, "alpha")
	dst.beforeCheck = func() { put(t, dst.MemoryObjectStore, "alpha", "big", []byte("racer"), "", nil) }
	dst.onAbort = func() error { return objectprovider.ErrUnavailable }
	rep, err := load(t.Context(), t, dst, bytes.NewReader(largeDump(t, false)), mpOpts(s3dump.LoadOptions{SkipExisting: true, ReportDir: t.TempDir()}))
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
	saved := readReport(t, rep)
	require.Len(t, saved.OpenUploads, 1)
	assert.Equal(t, "big", saved.OpenUploads[0].Key)
	assert.NotEmpty(t, saved.OpenUploads[0].UploadID)
}

// TestLoadMultipartWindowReplacesCurrentBehaviour pins the window between the
// check and the complete: the complete has no condition, so it replaces an
// object that another client writes in that window.
func TestLoadMultipartWindowReplacesCurrentBehaviour(t *testing.T) {
	dst := newMPStore()
	dst.beforeComplete = func(context.Context) error {
		put(t, dst.MemoryObjectStore, "alpha", "big", []byte("racer"), "", nil)
		return nil
	}
	_, err := load(t.Context(), t, dst, bytes.NewReader(largeDump(t, false)), mpOpts(s3dump.LoadOptions{}))
	require.NoError(t, err)
	assert.Equal(t, patterned(250), contents(t, dst)["alpha"]["big"].Body)
}

func TestLoadMultipartFailures(t *testing.T) {
	data := largeDump(t, false)
	errBoom := errors.New("connection reset")
	for _, tc := range []struct {
		name        string
		setup       func(s *mpStore, cancel context.CancelFunc)
		wantErr     error
		wantAborts  int64
		wantOpen    []s3dump.OpenUpload // upload IDs are checked as set or empty
		wantUncert  bool
		openInStore int
	}{
		{
			name:       "a failed part aborts",
			setup:      func(s *mpStore, _ context.CancelFunc) { s.onPart = failPart(2, objectprovider.ErrAccessDenied) },
			wantErr:    objectprovider.ErrAccessDenied,
			wantAborts: 1,
		},
		{
			name: "an interrupt during the parts aborts",
			setup: func(s *mpStore, cancel context.CancelFunc) {
				s.onPart = func(n int32) error {
					if n == 3 {
						cancel()
					}
					return nil
				}
			},
			wantErr:    context.Canceled,
			wantAborts: 1,
		},
		{
			name:       "an interrupt after the check aborts",
			setup:      func(s *mpStore, cancel context.CancelFunc) { s.afterCheck = cancel },
			wantErr:    context.Canceled,
			wantAborts: 1,
		},
		{
			name: "an abort that fails is an open upload",
			setup: func(s *mpStore, _ context.CancelFunc) {
				s.onPart = failPart(2, objectprovider.ErrAccessDenied)
				s.onAbort = func() error { return objectprovider.ErrUnavailable }
			},
			wantErr:     objectprovider.ErrAccessDenied,
			wantAborts:  1,
			wantOpen:    []s3dump.OpenUpload{{Bucket: "alpha", Key: "big", UploadID: "set"}},
			openInStore: 1,
		},
		{
			name:     "a create with no reply is an open upload with no ID",
			setup:    func(s *mpStore, _ context.CancelFunc) { s.onCreateUpload = func() error { return errBoom } },
			wantErr:  errBoom,
			wantOpen: []s3dump.OpenUpload{{Bucket: "alpha", Key: "big"}},
		},
		{
			name: "a refused create is not an open upload",
			setup: func(s *mpStore, _ context.CancelFunc) {
				s.onCreateUpload = func() error { return objectprovider.ErrAccessDenied }
			},
			wantErr:  objectprovider.ErrAccessDenied,
			wantOpen: nil,
		},
		{
			name: "a complete with no reply is uncertain and not aborted",
			setup: func(s *mpStore, _ context.CancelFunc) {
				s.beforeComplete = func(context.Context) error { return errBoom }
			},
			wantErr:     errBoom,
			wantOpen:    []s3dump.OpenUpload{{Bucket: "alpha", Key: "big", UploadID: "set"}},
			wantUncert:  true,
			openInStore: 1,
		},
		{
			name: "a refused complete aborts",
			setup: func(s *mpStore, _ context.CancelFunc) {
				s.beforeComplete = func(context.Context) error { return objectprovider.ErrInvalidArgument }
			},
			wantErr:    objectprovider.ErrInvalidArgument,
			wantAborts: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dst := newMPStore()
			tc.setup(dst, cancel)
			rep, err := load(ctx, t, dst, bytes.NewReader(data), mpOpts(s3dump.LoadOptions{ReportDir: t.TempDir()}))
			require.ErrorIs(t, err, tc.wantErr)
			saved := readReport(t, rep)

			assert.Equal(t, tc.wantAborts, dst.aborts.Load(), "aborts")
			assert.Equal(t, tc.openInStore, dst.OpenUploads(), "uploads left open in the store")
			require.Len(t, saved.OpenUploads, len(tc.wantOpen))
			for i, want := range tc.wantOpen {
				got := saved.OpenUploads[i]
				assert.Equal(t, want.Bucket+"/"+want.Key, got.Bucket+"/"+got.Key)
				assert.Equal(t, want.UploadID != "", got.UploadID != "", "upload ID set")
			}
			if tc.wantUncert {
				assert.Equal(t, []s3dump.UncertainKey{{Bucket: "alpha", Key: "big"}}, saved.Uncertain)
			} else {
				assert.Empty(t, saved.Uncertain)
			}
			_, err = dst.MemoryObjectStore.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "alpha", Key: "big"})
			require.ErrorIs(t, err, objectprovider.ErrNoSuchKey, "no object is written")
		})
	}
}

// TestLoadMultipartCompleteDeadline gives the complete a short deadline and
// a store that waits for it, so the test does not sleep.
func TestLoadMultipartCompleteDeadline(t *testing.T) {
	dst := newMPStore()
	dst.beforeComplete = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	opts := s3dump.LoadOptions{ReportDir: t.TempDir()}
	var gotSize int64
	s3dump.SetMultipartLimits(&opts, mpAbove, mpPart, func(size int64) time.Duration {
		gotSize = size
		return time.Millisecond
	})
	rep, err := load(t.Context(), t, dst, bytes.NewReader(largeDump(t, false)), opts)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int64(250), gotSize, "the deadline is set from the verified size")
	saved := readReport(t, rep)
	assert.Equal(t, []s3dump.UncertainKey{{Bucket: "alpha", Key: "big"}}, saved.Uncertain)
	require.Len(t, saved.OpenUploads, 1)
	assert.Zero(t, dst.aborts.Load(), "a complete that can have landed is not aborted")
}

func failPart(n int32, err error) func(int32) error {
	return func(got int32) error {
		if got == n {
			return err
		}
		return nil
	}
}

// TestLoadAbortErrorKeepsNoPartOfEitherS3Reply fails a part and then the abort,
// both with an S3 reply that holds a token.
func TestLoadAbortErrorKeepsNoPartOfEitherS3Reply(t *testing.T) {
	s3Err := func(op string) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: op, Err: &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
				Err:      &smithy.GenericAPIError{Code: "AccessDenied", Message: "see https://proxy.example/tok3n/" + op},
			},
		}}
	}
	dst := newMPStore()
	dst.onPart = failPart(2, s3Err("UploadPart"))
	dst.onAbort = func() error { return s3Err("AbortMultipartUpload") }
	rep, err := load(t.Context(), t, dst, bytes.NewReader(largeDump(t, false)), mpOpts(s3dump.LoadOptions{ReportDir: t.TempDir()}))
	require.Error(t, err)
	saved := readReport(t, rep)
	for _, msg := range []string{err.Error(), saved.Error} {
		assert.Contains(t, msg, "operation error S3: UploadPart, HTTP 403")
		assert.Contains(t, msg, "operation error S3: AbortMultipartUpload, HTTP 403")
		assert.NotContains(t, msg, "tok3n")
	}
}
