package awsapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwtest"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSources struct {
	mu         sync.Mutex
	visibility int64
	err        error
	asRole     []string
}

func (f *fakeSources) QueueVisibilityTimeout(_ context.Context, rec function.Record, _ string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asRole = append(f.asRole, rec.Role)
	return f.visibility, f.err
}

const mappingsPath = "/2015-03-31/event-source-mappings/"

var queueARN = "arn:aws:sqs:" + gwtest.Region + ":" + gwtest.AccountID + ":orders"

func newMappingEnv(t *testing.T, statements ...iamdomain.Statement) (*env, *eventsource.Store, *fakeSources) {
	t.Helper()
	e := newEnv(t, statements...)
	_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("hello", func(b map[string]any) { b["Timeout"] = 30 }))
	require.NoError(t, err)
	_, _, js := testutil.StartTestJetStream(t)
	store, err := eventsource.Open(t.Context(), js)
	require.NoError(t, err)
	src := &fakeSources{visibility: 30}
	e.deps.Mappings = func(context.Context) (awsapi.MappingStore, error) { return store, nil }
	e.deps.Sources = src
	return e, store, src
}

func mappingBody(mutate func(map[string]any)) map[string]any {
	b := map[string]any{"FunctionName": "hello", "EventSourceArn": queueARN}
	if mutate != nil {
		mutate(b)
	}
	return b
}

func decodeMapping(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestEventSourceMapping_CreateGetDelete(t *testing.T) {
	t.Parallel()
	e, store, src := newMappingEnv(t)
	rec, err := e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) { b["BatchSize"] = 4 }))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	created := decodeMapping(t, rec.Body.Bytes())
	assert.Equal(t, "Creating", created["State"])
	assert.EqualValues(t, 4, created["BatchSize"])
	assert.Equal(t, queueARN, created["EventSourceArn"])
	assert.Equal(t, []string{roleARN}, src.asRole, "the queue is read as the function's execution role")
	uuid, _ := created["UUID"].(string)

	stored, _, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	assert.Equal(t, eventsource.StateEnabled, stored.State)

	rec, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
	require.NoError(t, err)
	assert.Equal(t, "Enabled", decodeMapping(t, rec.Body.Bytes())["State"])

	_, err = e.do(http.MethodPost, mappingsPath, mappingBody(nil))
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)

	for range 2 {
		rec, err = e.do(http.MethodDelete, mappingsPath+uuid, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, rec.Code)
		assert.Equal(t, "Deleting", decodeMapping(t, rec.Body.Bytes())["State"])
	}
	stored, _, err = store.Get(t.Context(), uuid)
	require.NoError(t, err, "delete leaves the record for the poller to remove")
	assert.Equal(t, eventsource.StateDeleting, stored.State)
}

func TestEventSourceMapping_ConcurrentDuplicateCreatesYieldOneMapping(t *testing.T) {
	t.Parallel()
	first, store, src := newMappingEnv(t)
	const n = 8
	gateways := []*env{first}
	for len(gateways) < n {
		e := newEnv(t)
		_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("hello", func(b map[string]any) { b["Timeout"] = 30 }))
		require.NoError(t, err)
		e.deps.Mappings = first.deps.Mappings
		e.deps.Sources = src
		gateways = append(gateways, e)
	}
	codes := make(chan error, n)
	var wg sync.WaitGroup
	for _, e := range gateways {
		wg.Go(func() {
			_, err := e.do(http.MethodPost, mappingsPath, mappingBody(nil))
			codes <- err
		})
	}
	wg.Wait()
	close(codes)
	created := 0
	for err := range codes {
		if err == nil {
			created++
			continue
		}
		testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
	}
	assert.Equal(t, 1, created)
	entries, err := store.List(t.Context())
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

type mappingPage struct {
	EventSourceMappings []struct {
		FunctionArn           string   `json:"FunctionArn"`
		EventSourceArn        string   `json:"EventSourceArn"`
		FunctionResponseTypes []string `json:"FunctionResponseTypes"`
		State                 string   `json:"State"`
		BatchSize             int64    `json:"BatchSize"`
	} `json:"EventSourceMappings"`
	NextMarker string `json:"NextMarker"`
}

func listMappings(t *testing.T, e *env, query string) (mappingPage, error) {
	t.Helper()
	var page mappingPage
	rec, err := e.do(http.MethodGet, mappingsPath+"?"+query, nil)
	if err != nil {
		return page, err
	}
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.NotNil(t, page.EventSourceMappings, "an empty page still names the list")
	return page, nil
}

// walkMappings follows NextMarker and requires every page before the last to be full.
func walkMappings(t *testing.T, e *env, query string, size int) []string {
	t.Helper()
	var got []string
	marker := ""
	for {
		q := query + "&MaxItems=" + strconv.Itoa(size)
		if marker != "" {
			q += "&Marker=" + url.QueryEscape(marker)
		}
		page, err := listMappings(t, e, q)
		require.NoError(t, err)
		for _, m := range page.EventSourceMappings {
			got = append(got, m.FunctionArn+" "+m.EventSourceArn)
		}
		if page.NextMarker == "" {
			return got
		}
		require.Len(t, page.EventSourceMappings, size, "a page before the last is full")
		marker = page.NextMarker
	}
}

func foreignMapping(i int) eventsource.Mapping {
	return eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: "foreign-" + strconv.Itoa(i), AccountID: "210987654321",
		Region: gwtest.Region, FunctionName: "hello", EventSourceARN: queueARN, State: eventsource.StateEnabled,
	}
}

func TestEventSourceMapping_ListPagesByFilter(t *testing.T) {
	t.Parallel()
	e, store, _ := newMappingEnv(t)
	_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("other", func(b map[string]any) { b["Timeout"] = 30 }))
	require.NoError(t, err)
	fn := func(name string) string {
		return "arn:aws:lambda:" + gwtest.Region + ":" + gwtest.AccountID + ":function:" + name
	}
	q2 := queueARN + "-2"
	// Mappings the filters exclude sort inside the first page.
	require.NoError(t, store.Create(t.Context(), foreignMapping(0)))
	for _, b := range []map[string]any{
		{"FunctionName": "other", "EventSourceArn": q2},
		{"FunctionName": "hello", "EventSourceArn": queueARN},
		{"FunctionName": "other", "EventSourceArn": queueARN},
		{"FunctionName": "hello", "EventSourceArn": q2},
	} {
		_, err := e.do(http.MethodPost, mappingsPath, b)
		require.NoError(t, err)
	}

	assert.Equal(t, []string{fn("hello") + " " + queueARN, fn("hello") + " " + q2},
		walkMappings(t, e, "FunctionName=hello", 1))
	assert.Equal(t, []string{fn("hello") + " " + q2},
		walkMappings(t, e, "FunctionName="+url.QueryEscape(fn("hello"))+"&EventSourceArn="+url.QueryEscape(q2), 1))
	assert.Equal(t, []string{fn("hello") + " " + queueARN, fn("other") + " " + queueARN},
		walkMappings(t, e, "EventSourceArn="+url.QueryEscape(queueARN), 1))
	assert.Equal(t, []string{fn("other") + " " + q2, fn("hello") + " " + queueARN, fn("other") + " " + queueARN, fn("hello") + " " + q2},
		walkMappings(t, e, "", 3))
	assert.Empty(t, walkMappings(t, e, "FunctionName=hello:live", 2), "no mapping names a qualified function")
}

func TestEventSourceMapping_ListRefusesBadMarkerAndMaxItems(t *testing.T) {
	t.Parallel()
	e, _, _ := newMappingEnv(t)
	for _, q := range []string{"queue-a", "queue-b"} {
		_, err := e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) { b["EventSourceArn"] = queueARN + q }))
		require.NoError(t, err)
	}
	page, err := listMappings(t, e, "FunctionName=hello&MaxItems=1")
	require.NoError(t, err)
	require.NotEmpty(t, page.NextMarker)

	// A ListFunctions marker of the same account and Region, without filters.
	functionsMarker := base64.RawURLEncoding.EncodeToString([]byte(
		`{"v":1,"o":"ListFunctions","a":"` + gwtest.AccountID + `","r":"` + gwtest.Region + `","s":1}`))
	for _, q := range []string{
		"Marker=not-a-marker",
		"Marker=" + functionsMarker,
		"FunctionName=other&Marker=" + url.QueryEscape(page.NextMarker),
		"Marker=" + url.QueryEscape(page.NextMarker),
		"MaxItems=0",
		"MaxItems=10001",
		"MaxItems=x",
		"EventSourceArn=orders",
		"EventSourceArn=" + url.QueryEscape("arn:aws:kinesis:"+gwtest.Region+":"+gwtest.AccountID+":stream/s"),
		"EventSourceArn=" + url.QueryEscape(queueARN+".fifo"),
		"EventSourceArn=" + url.QueryEscape("arn:aws:sqs:"+gwtest.Region+":210987654321:orders"),
		"FunctionName=bad%20name",
	} {
		_, err := listMappings(t, e, q)
		testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	}
	page, err = listMappings(t, e, "FunctionName=hello&MaxItems=10000&Marker="+url.QueryEscape(page.NextMarker))
	require.NoError(t, err)
	assert.Len(t, page.EventSourceMappings, 1, "the marker resumes after the first page")
	assert.Empty(t, page.NextMarker)
}

func TestEventSourceMapping_ListPageDoesNotReadTheWholeStore(t *testing.T) {
	t.Parallel()
	e, store, _ := newMappingEnv(t)
	for i := range 250 {
		require.NoError(t, store.Create(t.Context(), foreignMapping(i)))
	}
	_, err := e.do(http.MethodPost, mappingsPath, mappingBody(nil))
	require.NoError(t, err)

	page, err := listMappings(t, e, "")
	require.NoError(t, err)
	assert.Empty(t, page.EventSourceMappings, "the scan stops before the store end")
	require.NotEmpty(t, page.NextMarker)
	page, err = listMappings(t, e, "Marker="+url.QueryEscape(page.NextMarker))
	require.NoError(t, err)
	assert.Len(t, page.EventSourceMappings, 1)
	assert.Empty(t, page.NextMarker)
}

func TestEventSourceMapping_RefusesWhatThisBuildDoesNotImplement(t *testing.T) {
	e, store, _ := newMappingEnv(t)
	cases := map[string]func(map[string]any){
		"FIFO queue":      func(b map[string]any) { b["EventSourceArn"] = queueARN + ".fifo" },
		"another account": func(b map[string]any) { b["EventSourceArn"] = "arn:aws:sqs:" + gwtest.Region + ":210987654321:orders" },
		"another Region":  func(b map[string]any) { b["EventSourceArn"] = "arn:aws:sqs:us-east-1:" + gwtest.AccountID + ":orders" },
		"not SQS": func(b map[string]any) {
			b["EventSourceArn"] = "arn:aws:kinesis:" + gwtest.Region + ":" + gwtest.AccountID + ":stream/s"
		},
		"filter criteria":   func(b map[string]any) { b["FilterCriteria"] = map[string]any{"Filters": []any{}} },
		"disabled":          func(b map[string]any) { b["Enabled"] = false },
		"batching window":   func(b map[string]any) { b["MaximumBatchingWindowInSeconds"] = 5 },
		"batch over 10":     func(b map[string]any) { b["BatchSize"] = 11 },
		"batch zero":        func(b map[string]any) { b["BatchSize"] = 0 },
		"qualified name":    func(b map[string]any) { b["FunctionName"] = "hello:1" },
		"missing source":    func(b map[string]any) { delete(b, "EventSourceArn") },
		"missing function":  func(b map[string]any) { delete(b, "FunctionName") },
		"starting position": func(b map[string]any) { b["StartingPosition"] = "LATEST" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := e.do(http.MethodPost, mappingsPath, mappingBody(mutate))
			testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
		})
	}
	entries, err := store.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestEventSourceMapping_VisibilityTimeoutMustCoverTheFunctionTimeout(t *testing.T) {
	t.Parallel()
	e, store, src := newMappingEnv(t)
	src.visibility = 29
	_, err := e.do(http.MethodPost, mappingsPath, mappingBody(nil))
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)

	src.visibility, src.err = 0, awserrors.Errorf(awserrors.ErrorAccessDeniedException, "denied")
	_, err = e.do(http.MethodPost, mappingsPath, mappingBody(nil))
	testutil.RequireAWSCode(t, err, awserrors.ErrorAccessDeniedException)

	entries, err := store.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, entries)

	_, err = e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) { b["FunctionName"] = "absent" }))
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
}

func TestEventSourceMapping_AnotherAccountsMappingIsNotFound(t *testing.T) {
	t.Parallel()
	e, store, _ := newMappingEnv(t)
	m := eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", AccountID: "210987654321",
		Region: gwtest.Region, FunctionName: "hello", EventSourceARN: "arn:aws:sqs:" + gwtest.Region + ":210987654321:orders",
		BatchSize: 1, State: eventsource.StateEnabled,
	}
	require.NoError(t, store.Create(t.Context(), m))
	_, err := e.do(http.MethodGet, mappingsPath+m.UUID, nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	_, err = e.do(http.MethodDelete, mappingsPath+m.UUID, nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	_, err = e.do(http.MethodGet, mappingsPath+"not-a-uuid", nil)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
}

func TestEventSourceMapping_GetAndDeleteAuthorizeAgainstTheMappingARN(t *testing.T) {
	t.Parallel()
	const uuid = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	mapping := "arn:aws:lambda:" + gwtest.Region + ":" + gwtest.AccountID + ":event-source-mapping:" + uuid
	e, store, _ := newMappingEnv(t, gwtest.Statement("Allow", "*", "*"), gwtest.Statement("Deny", "lambda:*", mapping))
	require.NoError(t, store.Create(t.Context(), eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: uuid, AccountID: gwtest.AccountID, Region: gwtest.Region,
		FunctionName: "hello", EventSourceARN: queueARN, BatchSize: 1, State: eventsource.StateEnabled,
	}))
	_, err := e.do(http.MethodGet, mappingsPath+uuid, nil)
	gwtest.AssertDenied(t, err)
	_, err = e.do(http.MethodDelete, mappingsPath+uuid, nil)
	gwtest.AssertDenied(t, err)
	m, _, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	assert.Equal(t, eventsource.StateEnabled, m.State)
}

func TestEventSourceMapping_CreateWithReportBatchItemFailures(t *testing.T) {
	t.Parallel()
	e, store, _ := newMappingEnv(t)
	partial := []any{"ReportBatchItemFailures"}

	rec, err := e.do(http.MethodPost, mappingsPath, mappingBody(nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	plain := decodeMapping(t, rec.Body.Bytes())
	assert.NotContains(t, plain, "FunctionResponseTypes", "a mapping without the setting reports none")

	rec, err = e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) {
		b["EventSourceArn"] = queueARN + "-empty"
		b["FunctionResponseTypes"] = []any{}
	}))
	require.NoError(t, err)
	empty := decodeMapping(t, rec.Body.Bytes())
	assert.NotContains(t, empty, "FunctionResponseTypes", "an empty setting keeps whole-event acknowledgement")

	rec, err = e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) {
		b["EventSourceArn"] = queueARN + "-partial"
		b["FunctionResponseTypes"] = partial
	}))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	created := decodeMapping(t, rec.Body.Bytes())
	assert.Equal(t, partial, created["FunctionResponseTypes"])
	uuid, _ := created["UUID"].(string)

	for id, want := range map[string]int{plain["UUID"].(string): eventsource.FormatVersion, empty["UUID"].(string): eventsource.FormatVersion, uuid: eventsource.FormatPartialBatch} {
		stored, _, err := store.Get(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, stored.FormatVersion)
	}

	rec, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
	require.NoError(t, err)
	assert.Equal(t, partial, decodeMapping(t, rec.Body.Bytes())["FunctionResponseTypes"])

	page, err := listMappings(t, e, "")
	require.NoError(t, err)
	byQueue := map[string][]string{}
	for _, m := range page.EventSourceMappings {
		byQueue[m.EventSourceArn] = m.FunctionResponseTypes
	}
	assert.Equal(t, map[string][]string{queueARN: nil, queueARN + "-empty": nil, queueARN + "-partial": {"ReportBatchItemFailures"}}, byQueue)

	for range 2 {
		rec, err = e.do(http.MethodDelete, mappingsPath+uuid, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, rec.Code)
		deleted := decodeMapping(t, rec.Body.Bytes())
		assert.Equal(t, "Deleting", deleted["State"])
		assert.Equal(t, partial, deleted["FunctionResponseTypes"])
	}
	rec, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
	require.NoError(t, err)
	got := decodeMapping(t, rec.Body.Bytes())
	assert.Equal(t, "Deleting", got["State"])
	assert.Equal(t, partial, got["FunctionResponseTypes"], "a deleting mapping keeps its setting until the poller removes it")
}

func TestEventSourceMapping_RefusesInvalidFunctionResponseTypes(t *testing.T) {
	e, store, _ := newMappingEnv(t)
	cases := map[string]any{
		"lower case":   []any{"reportbatchitemfailures"},
		"unknown":      []any{"ReportBatchFailures"},
		"repeated":     []any{"ReportBatchItemFailures", "ReportBatchItemFailures"},
		"null element": []any{nil},
		"empty string": []any{""},
		"not a list":   "ReportBatchItemFailures",
		"number":       []any{1},
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) { b["FunctionResponseTypes"] = value }))
			testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
		})
	}
	entries, err := store.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, entries, "a refused setting creates no mapping")
}

func TestEventSourceMapping_UpdateEnabledFalsePausesTheMapping(t *testing.T) {
	t.Parallel()
	e, _, _ := newMappingEnv(t)
	rec, err := e.do(http.MethodPost, mappingsPath, mappingBody(nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	uuid, _ := decodeMapping(t, rec.Body.Bytes())["UUID"].(string)
	require.NotEmpty(t, uuid)

	rec, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
	require.NoError(t, err)
	require.Equal(t, "Enabled", decodeMapping(t, rec.Body.Bytes())["State"])

	rec, err = e.do(http.MethodPut, mappingsPath+uuid, map[string]any{"Enabled": false})
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	paused := decodeMapping(t, rec.Body.Bytes())
	assert.Equal(t, uuid, paused["UUID"])
	assert.Equal(t, "Disabling", paused["State"])
}
