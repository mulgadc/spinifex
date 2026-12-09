package objectstore

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func putIfInput(body string) *s3.PutObjectInput {
	return &s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader([]byte(body))}
}

func readKey(t *testing.T, store *MemoryObjectStore) (string, string) {
	t.Helper()
	out, err := store.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String("k")})
	require.NoError(t, err)
	var buf bytes.Buffer
	_, err = buf.ReadFrom(out.Body)
	require.NoError(t, err)
	return buf.String(), aws.StringValue(out.ETag)
}

func TestMemoryPutObjectIf_IfMatch(t *testing.T) {
	store := NewMemoryObjectStore()
	_, err := store.PutObject(t.Context(), putIfInput("one"))
	require.NoError(t, err)
	_, etag := readKey(t, store)
	require.NotEmpty(t, etag)

	out, err := store.PutObjectIf(t.Context(), putIfInput("two"), WriteCondition{IfMatch: etag})
	require.NoError(t, err, "a matching ETag writes")
	body, newTag := readKey(t, store)
	assert.Equal(t, "two", body)
	assert.Equal(t, newTag, aws.StringValue(out.ETag), "the write answers the ETag a read then sees")

	_, err = store.PutObjectIf(t.Context(), putIfInput("three"), WriteCondition{IfMatch: etag})
	require.ErrorIs(t, err, ErrPreconditionFailed, "a stale ETag is refused")
	body, _ = readKey(t, store)
	assert.Equal(t, "two", body, "a refused write changes nothing")

	_, err = store.PutObjectIf(t.Context(), &s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("absent"),
		Body: bytes.NewReader([]byte("x"))}, WriteCondition{IfMatch: etag})
	assert.True(t, IsNoSuchKeyError(err), "If-Match on an absent key is NoSuchKey, got %v", err)
}

func TestMemoryPutObjectIf_IfNoneMatch(t *testing.T) {
	store := NewMemoryObjectStore()
	_, err := store.PutObjectIf(t.Context(), putIfInput("one"), WriteCondition{IfNoneMatch: true})
	require.NoError(t, err, "an absent key is created")

	_, err = store.PutObjectIf(t.Context(), putIfInput("two"), WriteCondition{IfNoneMatch: true})
	require.ErrorIs(t, err, ErrPreconditionFailed, "an existing key is refused")
	body, _ := readKey(t, store)
	assert.Equal(t, "one", body)
}

func TestMemoryPutObjectIf_NeedsExactlyOneCondition(t *testing.T) {
	store := NewMemoryObjectStore()
	_, err := store.PutObjectIf(t.Context(), putIfInput("x"), WriteCondition{})
	require.Error(t, err)
	_, err = store.PutObjectIf(t.Context(), putIfInput("x"), WriteCondition{IfMatch: `"a"`, IfNoneMatch: true})
	require.Error(t, err)
	assert.Zero(t, store.Count(), "an invalid condition writes nothing")
}

// conditionalFake answers every PUT with one canned status and records the
// condition headers and the number of attempts.
type conditionalFake struct {
	mu          sync.Mutex
	code        int
	body        string
	attempts    int
	ifMatch     string
	ifNoneMatch string
}

func (f *conditionalFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.ifMatch = r.Header.Get("If-Match")
	f.ifNoneMatch = r.Header.Get("If-None-Match")
	w.WriteHeader(f.code)
	_, _ = w.Write([]byte(f.body))
}

func TestS3PutObjectIf_SendsTheCondition(t *testing.T) {
	fake := &conditionalFake{code: http.StatusOK}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	store := newS3Store(t, srv.URL)

	_, err := store.PutObjectIf(t.Context(), putIfInput("x"), WriteCondition{IfMatch: `"abc"`})
	require.NoError(t, err)
	assert.Equal(t, `"abc"`, fake.ifMatch)
	assert.Empty(t, fake.ifNoneMatch)

	_, err = store.PutObjectIf(t.Context(), putIfInput("x"), WriteCondition{IfNoneMatch: true})
	require.NoError(t, err)
	assert.Equal(t, "*", fake.ifNoneMatch)
	assert.Empty(t, fake.ifMatch)
}

func TestS3PutObjectIf_MapsTheAnswer(t *testing.T) {
	cases := []struct {
		name  string
		code  int
		body  string
		check func(t *testing.T, err error)
	}{
		{"412 is a refusal", http.StatusPreconditionFailed,
			`<Error><Code>PreconditionFailed</Code><Message>m</Message></Error>`,
			func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrPreconditionFailed) }},
		{"409 ConditionalRequestConflict is a refusal", http.StatusConflict,
			`<Error><Code>ConditionalRequestConflict</Code><Message>m</Message></Error>`,
			func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrPreconditionFailed) }},
		{"404 is NoSuchKey", http.StatusNotFound,
			`<Error><Code>NoSuchKey</Code><Message>m</Message></Error>`,
			func(t *testing.T, err error) { assert.True(t, IsNoSuchKeyError(err), "got %v", err) }},
		{"500 is unknown", http.StatusInternalServerError,
			`<Error><Code>InternalError</Code><Message>m</Message></Error>`,
			func(t *testing.T, err error) {
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrPreconditionFailed)
				assert.False(t, IsNoSuchKeyError(err))
			}},
		{"501 is unknown", http.StatusNotImplemented,
			`<Error><Code>NotImplemented</Code><Message>m</Message></Error>`,
			func(t *testing.T, err error) {
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrPreconditionFailed)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &conditionalFake{code: tc.code, body: tc.body}
			srv := httptest.NewServer(fake)
			defer srv.Close()
			_, err := newS3Store(t, srv.URL).PutObjectIf(t.Context(), putIfInput("x"), WriteCondition{IfMatch: `"abc"`})
			tc.check(t, err)
			assert.Equal(t, 1, fake.attempts, "a conditional write is never retried")
		})
	}
}
