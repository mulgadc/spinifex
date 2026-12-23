package activation_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/activationstub"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	kv    jetstream.KeyValue
	store activation.Store
	svc   *activation.Service
	clock *clock
}

// newFixture builds a service over a real JetStream bucket, talking to base.
func newFixture(t *testing.T, base string) *fixture {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "spinifex-cluster-config"})
	require.NoError(t, err)
	store := activation.Store{Open: func(context.Context) (jetstream.KeyValue, error) { return kv, nil }}
	c := newClock()
	return &fixture{kv: kv, store: store, clock: c, svc: &activation.Service{
		Store: store, API: testClient(base), Version: "v1.3.0", Now: c.Now,
	}}
}

func (f *fixture) seed(t *testing.T, rec activation.Record) {
	t.Helper()
	rec.Version = activation.RecordVersion
	if rec.ClusterID == "" {
		rec.ClusterID = testClusterID
	}
	if rec.Mode == "" {
		rec.Mode = activation.ModeRequired
	}
	if rec.State == "" {
		rec.State = activation.StatePending
	}
	_, err := f.store.Seed(t.Context(), rec)
	require.NoError(t, err)
}

func (f *fixture) record(t *testing.T) *activation.Record {
	t.Helper()
	rec, err := f.store.Get(t.Context())
	require.NoError(t, err)
	return rec
}

// failOnCall is an activation API that fails the test on any request.
func failOnCall(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected outbound call to %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestStore_SeedWritesOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	_, err := f.store.Get(t.Context())
	require.ErrorIs(t, err, activation.ErrNoRecord)

	f.seed(t, activation.Record{Email: "first@example.com"})
	second, err := f.store.Seed(t.Context(), activation.Record{Version: 1, ClusterID: "other", Mode: activation.ModeOff})
	require.NoError(t, err)
	assert.Equal(t, testClusterID, second.ClusterID, "a second gateway keeps the first record")
	assert.Equal(t, "first@example.com", second.Email)

	_, err = activation.Store{Open: f.store.Open}.Update(t.Context(), func(r *activation.Record) bool { return false })
	require.NoError(t, err)
}

func TestStore_RefusesUnknownVersion(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	_, err := f.kv.Put(t.Context(), activation.Key, []byte(`{"version":2,"cluster_id":"x","mode":"required","state":"pending"}`))
	require.NoError(t, err)

	_, err = f.store.Get(t.Context())
	require.ErrorIs(t, err, activation.ErrUnknownVersion)
	_, err = f.store.Update(t.Context(), func(*activation.Record) bool { return true })
	require.ErrorIs(t, err, activation.ErrUnknownVersion)
	_, err = f.store.Seed(t.Context(), activation.Record{Version: 1, ClusterID: testClusterID})
	require.ErrorIs(t, err, activation.ErrUnknownVersion)
}

func TestStore_UpdateWithoutRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	_, err := f.store.Update(t.Context(), func(*activation.Record) bool { return true })
	require.ErrorIs(t, err, activation.ErrNoRecord)
}

func TestService_FirstStartIsSentOnce(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "ops@example.com"})

	f.svc.Tick(t.Context())
	require.NotNil(t, stub.Cluster(testClusterID))
	assert.Equal(t, 1, stub.Cluster(testClusterID).Starts)
	assert.Equal(t, "ops@example.com", stub.Cluster(testClusterID).Email)
	assert.True(t, f.record(t).StartSent)
	assert.True(t, f.svc.Gated())

	f.clock.Advance(10 * time.Minute)
	f.svc.Tick(t.Context())
	assert.Equal(t, 1, stub.Cluster(testClusterID).Starts, "a later refresh does not send a second code")
}

// Every gateway runs its own service against the one shared record; only one
// of them sends the first code, so a fresh cluster does not burn its sends.
func TestService_ConcurrentGatewaysSendFirstStartOnce(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "ops@example.com"})

	var wg sync.WaitGroup
	for range 5 {
		svc := &activation.Service{Store: f.store, API: testClient(stub.URL), Version: "v1.3.0", Now: f.clock.Now}
		wg.Go(func() { svc.Tick(t.Context()) })
	}
	wg.Wait()
	require.NotNil(t, stub.Cluster(testClusterID))
	assert.Equal(t, 1, stub.Cluster(testClusterID).Starts)
	assert.Equal(t, 1, stub.Calls("/start"))
	assert.True(t, f.record(t).StartSent)
}

// A first /start that cannot reach the API gives back its claim, so a later
// refresh sends it.
func TestService_FirstStartRetriedAfterOutage(t *testing.T) {
	t.Parallel()
	down := httptest.NewServer(http.NotFoundHandler())
	stub := activationstub.New(t)
	f := newFixture(t, down.URL)
	f.seed(t, activation.Record{Email: "ops@example.com"})
	down.Close()

	f.svc.Tick(t.Context())
	assert.False(t, f.record(t).StartSent)
	f.svc.API = testClient(stub.URL)
	f.clock.Advance(10 * time.Minute)
	f.svc.Tick(t.Context())
	require.NotNil(t, stub.Cluster(testClusterID))
	assert.Equal(t, 1, stub.Cluster(testClusterID).Starts)
	assert.True(t, f.record(t).StartSent)
}

func TestService_RateLimitedFirstStartIsRetried(t *testing.T) {
	t.Parallel()
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"too many activation emails, try again later"}`))
	}))
	t.Cleanup(limited.Close)
	stub := activationstub.New(t)
	f := newFixture(t, limited.URL)
	f.seed(t, activation.Record{Email: "ops@example.com"})

	f.svc.Tick(t.Context())
	assert.False(t, f.record(t).StartSent, "a rate-limited first email was not sent")

	f.svc.API = testClient(stub.URL)
	f.clock.Advance(5 * time.Minute)
	f.svc.Tick(t.Context())
	assert.Nil(t, stub.Cluster(testClusterID), "no retry inside the backoff")

	f.clock.Advance(6 * time.Minute)
	f.svc.Tick(t.Context())
	require.NotNil(t, stub.Cluster(testClusterID))
	assert.Equal(t, 1, stub.Cluster(testClusterID).Starts)
	assert.True(t, f.record(t).StartSent)
}

// changeEmailDuring writes a new email to the record while the API answers
// path, as a second console tab does.
func changeEmailDuring(t *testing.T, f *fixture, stub *activationstub.Stub, path, email string) {
	t.Helper()
	stub.Before = func(p string) {
		if p != path {
			return
		}
		_, err := f.store.Update(context.Background(), func(r *activation.Record) bool {
			r.Email = email
			return true
		})
		assert.NoError(t, err)
	}
}

func TestService_CodeForAnOldEmailDoesNotVerifyTheNewOne(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "a@example.com", StartSent: true})
	require.NoError(t, f.svc.API.Start(t.Context(), testClusterID, "a@example.com", "v1.3.0"))
	changeEmailDuring(t, f, stub, "/code", "b@example.com")

	_, err := f.svc.SubmitCode(t.Context(), activationstub.Code, false)
	require.ErrorIs(t, err, activation.ErrEmailChanged)
	rec := f.record(t)
	assert.Equal(t, "b@example.com", rec.Email)
	assert.Equal(t, activation.StatePending, rec.State, "the code confirmed a@, so b@ is not verified")
}

func TestService_LinkForAnOldEmailDoesNotVerifyTheNewOne(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "a@example.com", StartSent: true})
	require.NoError(t, f.svc.API.Start(t.Context(), testClusterID, "a@example.com", "v1.3.0"))
	stub.Activate(testClusterID)
	changeEmailDuring(t, f, stub, "/state", "b@example.com")

	f.svc.Tick(t.Context())
	rec := f.record(t)
	assert.Equal(t, "b@example.com", rec.Email)
	assert.Equal(t, activation.StatePending, rec.State, "the link confirmed a@, so b@ is not verified")
}

func TestService_NoEmailMakesNoCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	f.seed(t, activation.Record{})
	f.svc.Tick(t.Context())
	st, err := f.svc.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activation.Status{Mode: activation.ModeRequired, State: activation.StateNoEmail, Reachable: true}, st)
	_, err = f.svc.Resend(t.Context(), false)
	require.ErrorIs(t, err, activation.ErrNoEmail)
}

func TestService_BackgroundRefreshClearsGate(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})
	stub.Activate(testClusterID)

	f.svc.Tick(t.Context())
	assert.Equal(t, activation.StateActivated, f.record(t).State)
	assert.False(t, f.svc.Gated())
}

func TestService_BackgroundRefreshIsPaced(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})

	f.svc.Tick(t.Context())
	f.clock.Advance(time.Minute)
	f.svc.Tick(t.Context())
	assert.Equal(t, 1, stub.Calls("/state"), "a tick inside five minutes reads only KV")
	f.clock.Advance(5 * time.Minute)
	f.svc.Tick(t.Context())
	assert.Equal(t, 2, stub.Calls("/state"))
}

func TestService_StateReadAtMostEveryFiveSeconds(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})

	for range 3 {
		_, err := f.svc.Status(t.Context())
		require.NoError(t, err)
	}
	assert.Equal(t, 1, stub.Calls("/state"))
	f.clock.Advance(5 * time.Second)
	_, err := f.svc.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, stub.Calls("/state"))
}

func TestService_UnreachableKeepsPending(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	f := newFixture(t, srv.URL)
	srv.Close()
	f.seed(t, activation.Record{Email: "ops@example.com"})

	st, err := f.svc.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activation.Status{Mode: activation.ModeRequired, State: activation.StatePending, Reachable: false, EmailMasked: "o***@example.com"}, st)
	assert.False(t, f.record(t).StartSent, "the first /start stays owed")

	st, err = f.svc.Status(t.Context())
	require.NoError(t, err)
	assert.False(t, st.Reachable, "a read inside the window repeats the last reachability")
}

func TestService_ModeOffMakesNoOutboundCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	f.seed(t, activation.Record{Email: "ops@example.com", Mode: activation.ModeOff})

	f.svc.Tick(t.Context())
	st, err := f.svc.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activation.ModeOff, st.Mode)
	assert.False(t, f.svc.Gated())
	up, err := f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activation.UpdateStatus{Current: "v1.3.0"}, up)
	_, err = f.svc.SubmitCode(t.Context(), "123456", true)
	require.ErrorIs(t, err, activation.ErrClosed)
	_, err = f.svc.Resend(t.Context(), true)
	require.ErrorIs(t, err, activation.ErrClosed)
	_, err = f.svc.SetEmail(t.Context(), "new@example.com", true)
	require.ErrorIs(t, err, activation.ErrClosed)
}

func TestService_UpdateStatusCachesForOneHour(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	stub.Latest, stub.ChangelogURL = "v1.4.0", "https://mulgadc.com/changelog?ref=abcd1234"
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "ops@example.com", State: activation.StateActivated})

	want := activation.UpdateStatus{Current: "v1.3.0", Latest: "v1.4.0", ChangelogURL: "https://mulgadc.com/changelog?ref=abcd1234", UpdateAvailable: true}
	got, err := f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, got)

	f.clock.Advance(59 * time.Minute)
	got, err = f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, 1, stub.Calls("/status"), "an answer under an hour old is served from the record")

	f.clock.Advance(time.Minute)
	_, err = f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, stub.Calls("/status"))
}

func TestService_UpdateStatusComparesVersions(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	stub.Latest = "1.3.0"
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{State: activation.StateActivated})
	got, err := f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, got.UpdateAvailable, "the same release with no v prefix is not newer")

	f.svc.Version = "dev-build"
	f.clock.Advance(time.Hour)
	got, err = f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, got.UpdateAvailable, "a build with no version has no order")
}

func TestService_UpdateStatusHidesAnAnswerOlderThanAnHour(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	f := newFixture(t, srv.URL)
	srv.Close()
	f.seed(t, activation.Record{State: activation.StateActivated, Latest: "v1.4.0", LatestAt: f.clock.Now().Add(-61 * time.Minute)})
	got, err := f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activation.UpdateStatus{Current: "v1.3.0"}, got, "a failed refresh must not show a stale release")
}

func TestService_UpdateStatusShowsAnAnswerInsideTheHour(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	at := f.clock.Now().Add(-30 * time.Minute)
	f.seed(t, activation.Record{State: activation.StateActivated, Latest: "v1.4.0", LatestAt: at, LatestCheckedAt: at})
	got, err := f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "v1.4.0", got.Latest)
	assert.True(t, got.UpdateAvailable)
}

func TestService_SetEmailAfterActivationIsAdminOnly(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "old@example.com", State: activation.StateActivated})

	_, err := f.svc.SetEmail(t.Context(), "new@example.com", false)
	require.ErrorIs(t, err, activation.ErrClosed)
	_, err = f.svc.SetEmail(t.Context(), "bad", true)
	require.ErrorIs(t, err, activation.ErrInvalidEmail)
	_, err = f.svc.SubmitCode(t.Context(), activationstub.Code, true)
	require.ErrorIs(t, err, activation.ErrClosed, "with no replacement waiting there is nothing to confirm")
}

// A replacement that is never confirmed leaves the verified contact in place
// and does not re-gate the console.
func TestService_UnconfirmedReplacementKeepsVerifiedEmail(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "old@example.com", State: activation.StateActivated})

	st, err := f.svc.SetEmail(t.Context(), "typo@exmaple.com", true)
	require.NoError(t, err)
	assert.Equal(t, activation.StateActivated, st.State)
	assert.Equal(t, "o***@example.com", st.EmailMasked)
	rec := f.record(t)
	assert.Equal(t, "old@example.com", rec.Email, "the verified email stays until the new one is confirmed")
	assert.Equal(t, "typo@exmaple.com", rec.PendingEmail)
	assert.Equal(t, "typo@exmaple.com", stub.Cluster(testClusterID).Email, "the code goes to the new address")
	assert.False(t, f.svc.Gated())

	_, err = f.svc.Resend(t.Context(), true)
	require.NoError(t, err)
	assert.Equal(t, 2, stub.Cluster(testClusterID).Starts, "a resend goes to the pending address")
	_, err = f.svc.Resend(t.Context(), false)
	require.ErrorIs(t, err, activation.ErrClosed, "the console route cannot touch an activated cluster")

	_, err = f.svc.SubmitCode(t.Context(), "000000", true)
	var re *activation.RejectedError
	require.ErrorAs(t, err, &re)
	admin, err := f.svc.AdminStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "old@example.com", admin.Email)
	assert.Equal(t, "typo@exmaple.com", admin.PendingEmail)
}

func TestService_ConfirmedReplacementBecomesVerified(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{Email: "old@example.com", State: activation.StateActivated})

	_, err := f.svc.SetEmail(t.Context(), "new@example.com", true)
	require.NoError(t, err)
	_, err = f.svc.SubmitCode(t.Context(), activationstub.Code, false)
	require.ErrorIs(t, err, activation.ErrClosed)
	st, err := f.svc.SubmitCode(t.Context(), activationstub.Code, true)
	require.NoError(t, err)
	assert.Equal(t, activation.StateActivated, st.State)
	rec := f.record(t)
	assert.Equal(t, "new@example.com", rec.Email)
	assert.Empty(t, rec.PendingEmail)
}

func TestService_UpdateStatusConcurrentReadsCallOnce(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	stub.Latest = "v1.4.0"
	f := newFixture(t, stub.URL)
	f.seed(t, activation.Record{State: activation.StateActivated})
	second := &activation.Service{Store: f.store, API: testClient(stub.URL), Version: "v1.3.0", Now: f.clock.Now}

	var wg sync.WaitGroup
	for _, svc := range []*activation.Service{f.svc, second, f.svc, second} {
		wg.Go(func() {
			_, err := svc.UpdateStatus(t.Context())
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, 1, stub.Calls("/status"), "one gateway claims the hourly check")
}

func TestService_UpdateStatusFailedCheckWaitsAnHour(t *testing.T) {
	t.Parallel()
	down := httptest.NewServer(http.NotFoundHandler())
	stub := activationstub.New(t)
	stub.Latest = "v1.4.0"
	f := newFixture(t, down.URL)
	f.seed(t, activation.Record{State: activation.StateActivated})

	got, err := f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activation.UpdateStatus{Current: "v1.3.0"}, got)
	f.svc.API = testClient(stub.URL)
	f.clock.Advance(30 * time.Minute)
	_, err = f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Zero(t, stub.Calls("/status"), "a failed check still counts for the hour")

	f.clock.Advance(30 * time.Minute)
	got, err = f.svc.UpdateStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stub.Calls("/status"))
	assert.Equal(t, "v1.4.0", got.Latest)
	rec := f.record(t)
	assert.Equal(t, f.clock.Now(), rec.LatestAt)
	assert.Equal(t, f.clock.Now(), rec.LatestCheckedAt)
	down.Close()
}

func TestService_SubmitCodeValidates(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		_, err := f.svc.SubmitCode(t.Context(), bad, false)
		require.ErrorIs(t, err, activation.ErrInvalidCode, bad)
	}
}

func TestService_HeaderWhileGated(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	h := f.svc.Header(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	get := func() string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return w.Header().Get(activation.HeaderName)
	}
	assert.Empty(t, get(), "no header before the record is read")

	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})
	f.svc.Tick(t.Context())
	assert.Equal(t, "required", get())

	stub.Activate(testClusterID)
	f.clock.Advance(5 * time.Minute)
	f.svc.Tick(t.Context())
	assert.Empty(t, get())
}

func TestService_RunSeedsFromConfig(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	f.svc.PollEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.svc.Run(ctx, activation.Seed{ClusterID: testClusterID, Email: "ops@example.com", Activation: "required"})
	}()
	require.Eventually(t, func() bool {
		c := stub.Cluster(testClusterID)
		rec, err := f.store.Get(t.Context())
		return c != nil && c.Starts == 1 && err == nil && rec.StartSent
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	assert.Equal(t, 1, stub.Cluster(testClusterID).Starts)
}

func TestService_RunRetriesUntilBucketExists(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	var (
		mu sync.Mutex
		kv jetstream.KeyValue
	)
	open := func(ctx context.Context) (jetstream.KeyValue, error) {
		mu.Lock()
		defer mu.Unlock()
		if kv == nil {
			return nil, jetstream.ErrBucketNotFound
		}
		return kv, nil
	}
	svc := &activation.Service{Store: activation.Store{Open: open}, SeedRetry: 5 * time.Millisecond, PollEvery: time.Hour}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.Run(ctx, activation.Seed{Activation: "off"})
	}()
	created, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "spinifex-cluster-config"})
	require.NoError(t, err)
	mu.Lock()
	kv = created
	mu.Unlock()
	require.Eventually(t, svc.Gated, 5*time.Second, 5*time.Millisecond, "an upgraded cluster is gated")
	cancel()
	<-done
}

func TestHandler_PostRateLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})
	h := activation.NewHandler(f.svc)
	post := func(ip string) int {
		req := httptest.NewRequest(http.MethodPost, activation.PublicPath, strings.NewReader(`{"action":"code","code":"1"}`))
		req.RemoteAddr = ip + ":5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	for i := range 10 {
		require.Equal(t, http.StatusBadRequest, post("10.0.0.1"), "call %d", i+1)
	}
	assert.Equal(t, http.StatusTooManyRequests, post("10.0.0.1"))
	assert.Equal(t, http.StatusBadRequest, post("10.0.0.2"), "another source has its own limit")
	f.clock.Advance(time.Minute)
	assert.Equal(t, http.StatusBadRequest, post("10.0.0.1"), "the limit resets after a minute")
}

func TestHandler_RateLimitPerBrowserIP(t *testing.T) {
	t.Parallel()
	f := newFixture(t, failOnCall(t))
	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})
	h := activation.NewHandler(f.svc)
	post := func(remote, realIP string) int {
		req := httptest.NewRequest(http.MethodPost, activation.PublicPath, strings.NewReader(`{"action":"code","code":"1"}`))
		req.RemoteAddr = remote
		req.Header.Set("X-Real-IP", realIP)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	for range 10 {
		require.Equal(t, http.StatusBadRequest, post("127.0.0.1:5000", "198.51.100.1"))
	}
	assert.Equal(t, http.StatusTooManyRequests, post("127.0.0.1:5000", "198.51.100.1"))
	assert.Equal(t, http.StatusBadRequest, post("127.0.0.1:5000", "198.51.100.2"), "a second browser behind the console proxy has its own bucket")

	for range 10 {
		require.Equal(t, http.StatusBadRequest, post("203.0.113.9:5000", "198.51.100.3"))
	}
	assert.Equal(t, http.StatusTooManyRequests, post("203.0.113.9:5000", "198.51.100.4"),
		"a direct client cannot choose its bucket with X-Real-IP")
}

func TestHandler_Errors(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	f := newFixture(t, stub.URL)
	h := activation.NewHandler(f.svc)
	do := func(method, body string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, activation.PublicPath, strings.NewReader(body)))
		var out struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Error
	}

	code, _ := do(http.MethodGet, "")
	assert.Equal(t, http.StatusServiceUnavailable, code, "no record yet")

	f.seed(t, activation.Record{Email: "ops@example.com", StartSent: true})
	code, _ = do(http.MethodPut, "")
	assert.Equal(t, http.StatusMethodNotAllowed, code)
	code, _ = do(http.MethodPost, "{")
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = do(http.MethodPost, `{"action":"delete"}`)
	assert.Equal(t, http.StatusBadRequest, code)
	code, msg := do(http.MethodPost, `{"action":"code","code":"111111"}`)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "That code is not correct or has expired.", msg)
	code, msg = do(http.MethodPost, `{"action":"email","email":"nope"}`)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "Enter a valid email address.", msg)
}

func TestErrorStatus(t *testing.T) {
	t.Parallel()
	cases := map[error]int{
		activation.ErrNoEmail:     http.StatusBadRequest,
		activation.ErrClosed:      http.StatusConflict,
		activation.ErrRateLimited: http.StatusTooManyRequests,
		activation.ErrUnreachable: http.StatusServiceUnavailable,
		activation.ErrNoRecord:    http.StatusServiceUnavailable,
	}
	for err, want := range cases {
		got, msg := activation.ErrorStatus(err)
		assert.Equal(t, want, got, err.Error())
		assert.NotEmpty(t, msg)
	}
}
