package awsapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwtest"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createMapping creates a mapping on queue, partial selecting the record format.
func createMapping(t *testing.T, e *env, queue string, partial bool) string {
	t.Helper()
	rec, err := e.do(http.MethodPost, mappingsPath, mappingBody(func(b map[string]any) {
		b["EventSourceArn"] = queue
		b["BatchSize"] = 7
		if partial {
			b["FunctionResponseTypes"] = []any{"ReportBatchItemFailures"}
		}
	}))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	uuid, _ := decodeMapping(t, rec.Body.Bytes())["UUID"].(string)
	require.NotEmpty(t, uuid)
	return uuid
}

func putEnabled(e *env, uuid string, enabled bool) (*httptest.ResponseRecorder, error) {
	return e.do(http.MethodPut, mappingsPath+uuid, map[string]any{"Enabled": enabled})
}

// putRaw sends body unchanged, so malformed JSON reaches the handler.
func putRaw(e *env, uuid, body string) error {
	req := httptest.NewRequest(http.MethodPut, mappingsPath+uuid, strings.NewReader(body))
	return e.h.Dispatch(awsapi.NewRegistration(e.deps), awsapi.ServiceName, httptest.NewRecorder(), req)
}

// finishStop records the poller's completed stop.
func finishStop(t *testing.T, store *eventsource.Store, uuid string) {
	t.Helper()
	m, rev, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	require.Equal(t, eventsource.StateDisabling, m.State)
	m.State = eventsource.StateDisabled
	_, err = store.Update(t.Context(), m, rev)
	require.NoError(t, err)
}

func (f *fakeSources) checks() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asRole)
}

// requireInUse asserts ResourceInUseException naming the operation and the
// state the mapping is in, with no advice about a later state.
func requireInUse(t *testing.T, err error, op, state string) {
	t.Helper()
	testutil.RequireAWSCode(t, err, awserrors.ErrorLambdaResourceInUse)
	assert.Contains(t, err.Error(), "Cannot "+op+" the event source mapping because it is in use. Its state is "+state+".")
	assert.NotContains(t, err.Error(), "Disabled")
}

// accepted asserts a 202 whose shape reports state for uuid.
func accepted(t *testing.T, rec *httptest.ResponseRecorder, err error, uuid, state string) map[string]any {
	t.Helper()
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	got := decodeMapping(t, rec.Body.Bytes())
	assert.Equal(t, uuid, got["UUID"])
	assert.Equal(t, state, got["State"])
	return got
}

func TestEventSourceMapping_PauseAndResumeKeepTheMapping(t *testing.T) {
	t.Parallel()
	for name, partial := range map[string]bool{"whole events": false, "partial batch": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, store, src := newMappingEnv(t)
			uuid := createMapping(t, e, queueARN, partial)
			created, _, err := store.Get(t.Context(), uuid)
			require.NoError(t, err)
			kept := func(t *testing.T, state string) uint64 {
				t.Helper()
				m, rev, err := store.Get(t.Context(), uuid)
				require.NoError(t, err)
				assert.Equal(t, state, m.State)
				assert.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)
				want := created
				want.State, want.LastModified = m.State, m.LastModified
				assert.Equal(t, want, m, "an update changes only the state")
				return rev
			}
			wantTypes := func(t *testing.T, got map[string]any) {
				t.Helper()
				if partial {
					assert.Equal(t, []any{"ReportBatchItemFailures"}, got["FunctionResponseTypes"])
				} else {
					assert.NotContains(t, got, "FunctionResponseTypes")
				}
				assert.EqualValues(t, 7, got["BatchSize"])
				assert.Equal(t, queueARN, got["EventSourceArn"])
			}

			checks := src.checks()
			rec, err := putEnabled(e, uuid, false)
			wantTypes(t, accepted(t, rec, err, uuid, "Disabling"))
			rev := kept(t, eventsource.StateDisabling)

			rec, err = putEnabled(e, uuid, false)
			accepted(t, rec, err, uuid, "Disabling")
			assert.Equal(t, rev, kept(t, eventsource.StateDisabling), "a repeated disable writes nothing")

			_, err = putEnabled(e, uuid, true)
			requireInUse(t, err, "update", "Disabling")
			_, err = e.do(http.MethodDelete, mappingsPath+uuid, nil)
			requireInUse(t, err, "delete", "Disabling")
			assert.Equal(t, rev, kept(t, eventsource.StateDisabling), "a refused request keeps the stop intent")

			finishStop(t, store, uuid)
			rev = kept(t, eventsource.StateDisabled)
			rec, err = putEnabled(e, uuid, false)
			accepted(t, rec, err, uuid, "Disabled")
			assert.Equal(t, rev, kept(t, eventsource.StateDisabled))

			rec, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
			require.NoError(t, err)
			got := decodeMapping(t, rec.Body.Bytes())
			assert.Equal(t, "Disabled", got["State"])
			wantTypes(t, got)
			page, err := listMappings(t, e, "")
			require.NoError(t, err)
			require.Len(t, page.EventSourceMappings, 1)
			assert.Equal(t, "Disabled", page.EventSourceMappings[0].State)
			assert.EqualValues(t, 7, page.EventSourceMappings[0].BatchSize)
			assert.Equal(t, partial, len(page.EventSourceMappings[0].FunctionResponseTypes) == 1)

			rec, err = putEnabled(e, uuid, true)
			wantTypes(t, accepted(t, rec, err, uuid, "Enabling"))
			rev = kept(t, eventsource.StateEnabled)
			rec, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
			require.NoError(t, err)
			assert.Equal(t, "Enabled", decodeMapping(t, rec.Body.Bytes())["State"])

			rec, err = putEnabled(e, uuid, true)
			accepted(t, rec, err, uuid, "Enabled")
			assert.Equal(t, rev, kept(t, eventsource.StateEnabled), "a repeated resume writes nothing")
			assert.Equal(t, checks+5, src.checks(), "every accepted update reads the queue, refusals do not")
		})
	}
}

func TestEventSourceMapping_DeleteFromDisabledAndUpdateWhileDeleting(t *testing.T) {
	t.Parallel()
	e, store, _ := newMappingEnv(t)
	uuid := createMapping(t, e, queueARN, false)
	_, err := putEnabled(e, uuid, false)
	require.NoError(t, err)
	finishStop(t, store, uuid)

	rec, err := e.do(http.MethodDelete, mappingsPath+uuid, nil)
	accepted(t, rec, err, uuid, "Deleting")
	_, rev, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	for _, enabled := range []bool{true, false} {
		_, err = putEnabled(e, uuid, enabled)
		requireInUse(t, err, "update", "Deleting")
	}
	m, after, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	assert.Equal(t, eventsource.StateDeleting, m.State)
	assert.Equal(t, rev, after)
}

func TestEventSourceMapping_UpdateRefusesBodiesThisBuildDoesNotImplement(t *testing.T) {
	t.Parallel()
	e, store, src := newMappingEnv(t)
	uuid := createMapping(t, e, queueARN, false)
	_, rev, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	checks := src.checks()
	for name, body := range map[string]string{
		"empty":            ``,
		"null":             `null`,
		"array":            `[]`,
		"malformed":        `{"Enabled":`,
		"trailing data":    `{"Enabled":false} {}`,
		"no member":        `{}`,
		"null Enabled":     `{"Enabled":null}`,
		"string Enabled":   `{"Enabled":"false"}`,
		"number Enabled":   `{"Enabled":0}`,
		"batch size":       `{"Enabled":false,"BatchSize":5}`,
		"function name":    `{"FunctionName":"hello","Enabled":false}`,
		"response types":   `{"Enabled":false,"FunctionResponseTypes":[]}`,
		"lowercase member": `{"enabled":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			testutil.RequireAWSCode(t, putRaw(e, uuid, body), awserrors.ErrorInvalidParameterValueException)
		})
	}
	m, after, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	assert.Equal(t, eventsource.StateEnabled, m.State)
	assert.Equal(t, rev, after)
	assert.Equal(t, checks, src.checks(), "a refused body reads no queue")
}

func TestEventSourceMapping_UpdateAuthorizesAgainstTheMappingARN(t *testing.T) {
	t.Parallel()
	const uuid = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	mapping := "arn:aws:lambda:" + gwtest.Region + ":" + gwtest.AccountID + ":event-source-mapping:" + uuid
	e, store, src := newMappingEnv(t, gwtest.Statement("Allow", "*", "*"), gwtest.Statement("Deny", "lambda:UpdateEventSourceMapping", mapping))
	other := createMapping(t, e, queueARN+"-other", false)
	require.NoError(t, store.Create(t.Context(), eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: uuid, AccountID: gwtest.AccountID, Region: gwtest.Region,
		FunctionName: "hello", EventSourceARN: queueARN, BatchSize: 1, State: eventsource.StateEnabled,
	}))
	checks := src.checks()
	_, err := putEnabled(e, uuid, false)
	gwtest.AssertDenied(t, err)
	gwtest.AssertDenied(t, putRaw(e, uuid, `{"BatchSize":5}`))
	_, err = e.do(http.MethodGet, mappingsPath+uuid, nil)
	require.NoError(t, err, "the deny names only the update action")
	m, _, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	assert.Equal(t, eventsource.StateEnabled, m.State)
	assert.Equal(t, checks, src.checks())

	rec, err := putEnabled(e, other, false)
	accepted(t, rec, err, other, "Disabling")
}

func TestEventSourceMapping_UpdateFindsOnlyTheCallersMapping(t *testing.T) {
	t.Parallel()
	e, store, src := newMappingEnv(t)
	foreign := []eventsource.Mapping{
		{UUID: "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", AccountID: "210987654321", Region: gwtest.Region},
		{UUID: "1a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", AccountID: gwtest.AccountID, Region: "us-east-1"},
	}
	revs := map[string]uint64{}
	for _, m := range foreign {
		m.FormatVersion, m.FunctionName, m.EventSourceARN, m.BatchSize, m.State = eventsource.FormatVersion, "hello", queueARN, 1, eventsource.StateEnabled
		require.NoError(t, store.Create(t.Context(), m))
		_, revs[m.UUID], _ = store.Get(t.Context(), m.UUID)
	}
	for _, uuid := range []string{foreign[0].UUID, foreign[1].UUID, "2a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", "not-a-uuid"} {
		_, err := putEnabled(e, uuid, false)
		testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	}
	for _, m := range foreign {
		got, rev, err := store.Get(t.Context(), m.UUID)
		require.NoError(t, err)
		assert.Equal(t, eventsource.StateEnabled, got.State)
		assert.Equal(t, revs[m.UUID], rev, "the foreign record is not written")
	}
	assert.Zero(t, src.checks())
}

func TestEventSourceMapping_UpdateChecksTheQueueVisibility(t *testing.T) {
	t.Parallel()
	e, store, src := newMappingEnv(t)
	uuid := createMapping(t, e, queueARN, false)
	disabled := createMapping(t, e, queueARN+"-disabled", true)
	_, err := putEnabled(e, disabled, false)
	require.NoError(t, err)
	finishStop(t, store, disabled)
	revs := map[string]uint64{}
	for _, id := range []string{uuid, disabled} {
		_, revs[id], err = store.Get(t.Context(), id)
		require.NoError(t, err)
	}

	refused := func(t *testing.T, code string) {
		t.Helper()
		for _, req := range []struct {
			uuid    string
			enabled bool
		}{{uuid, false}, {uuid, true}, {disabled, true}, {disabled, false}} {
			_, err := putEnabled(e, req.uuid, req.enabled)
			testutil.RequireAWSCode(t, err, code)
		}
	}
	src.visibility = 29
	refused(t, awserrors.ErrorInvalidParameterValueException)
	src.visibility, src.err = 0, awserrors.Errorf(awserrors.ErrorAccessDeniedException, "denied")
	refused(t, awserrors.ErrorAccessDeniedException)
	src.visibility, src.err = 30, nil
	_, err = e.do(http.MethodDelete, "/2015-03-31/functions/hello", nil)
	require.NoError(t, err)
	refused(t, awserrors.ErrorResourceNotFoundException)

	for id, rev := range revs {
		_, after, err := store.Get(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, rev, after, "a failed check leaves the record in place")
	}
}

// racingStore applies race once, at the handler's first write, so that write
// meets a revision conflict.
type racingStore struct {
	*eventsource.Store
	once    sync.Once
	race    func(m eventsource.Mapping) eventsource.Mapping
	raceRev uint64
}

func (s *racingStore) Update(ctx context.Context, m eventsource.Mapping, rev uint64) (uint64, error) {
	s.once.Do(func() {
		cur, curRev, err := s.Store.Get(ctx, m.UUID)
		if err == nil {
			s.raceRev, _ = s.Store.Update(ctx, s.race(cur), curRev)
		}
	})
	return s.Store.Update(ctx, m, rev)
}

func withState(state string) func(eventsource.Mapping) eventsource.Mapping {
	return func(m eventsource.Mapping) eventsource.Mapping {
		m.State = state
		return m
	}
}

func TestEventSourceMapping_UpdateAndDeleteRecheckAfterAConflict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		disabled   bool
		method     string
		body       map[string]any
		race       string
		wantCode   string
		wantShown  string
		wantStored string
	}{
		{name: "disable meets a delete", method: http.MethodPut, body: map[string]any{"Enabled": false},
			race: eventsource.StateDeleting, wantCode: awserrors.ErrorLambdaResourceInUse, wantStored: eventsource.StateDeleting},
		{name: "resume meets a delete", disabled: true, method: http.MethodPut, body: map[string]any{"Enabled": true},
			race: eventsource.StateDeleting, wantCode: awserrors.ErrorLambdaResourceInUse, wantStored: eventsource.StateDeleting},
		{name: "disable meets a disable", method: http.MethodPut, body: map[string]any{"Enabled": false},
			race: eventsource.StateDisabling, wantShown: "Disabling", wantStored: eventsource.StateDisabling},
		{name: "resume meets a resume", disabled: true, method: http.MethodPut, body: map[string]any{"Enabled": true},
			race: eventsource.StateEnabled, wantShown: "Enabled", wantStored: eventsource.StateEnabled},
		{name: "delete meets a disable", method: http.MethodDelete,
			race: eventsource.StateDisabling, wantCode: awserrors.ErrorLambdaResourceInUse, wantStored: eventsource.StateDisabling},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, store, _ := newMappingEnv(t)
			uuid := createMapping(t, e, queueARN, tc.disabled)
			if tc.disabled {
				_, err := putEnabled(e, uuid, false)
				require.NoError(t, err)
				finishStop(t, store, uuid)
			}
			racing := &racingStore{Store: store, race: withState(tc.race)}
			e.deps.Mappings = func(context.Context) (awsapi.MappingStore, error) { return racing, nil }

			rec, err := e.do(tc.method, mappingsPath+uuid, tc.body)
			if tc.wantCode != "" {
				testutil.RequireAWSCode(t, err, tc.wantCode)
			} else {
				accepted(t, rec, err, uuid, tc.wantShown)
			}
			require.NotZero(t, racing.raceRev, "the competing write landed")
			m, rev, err := store.Get(t.Context(), uuid)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStored, m.State)
			assert.Equal(t, racing.raceRev, rev, "the recheck writes nothing over the competing state")
		})
	}
}
