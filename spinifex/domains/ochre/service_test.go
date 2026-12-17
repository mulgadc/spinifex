package ochre

import (
	"context"
	"errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sufficientGPU is a GPU snapshot with plenty of room for testModelID's
// 5120 MiB MinVRAMMiB floor.
func sufficientGPU() *stubSnapshotter {
	return &stubSnapshotter{entries: []gpu.PoolEntry{{Device: gpu.GPUDevice{MemoryMiB: 8192}, Available: true}}}
}

// newTestService wires a Service against an embedded JetStream server and h's
// fakes, with a short startup timeout/poll interval so readiness tests never
// wait out anything close to production timing. statusCode drives every
// readiness probe response via a stubRoundTripper.
func newTestService(t *testing.T, h *launchHarness, statusCode int32, gpuSnap gpuSnapshotter) (*Service, *nats.Conn) {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	deps := ServiceDeps{
		Config:         &config.Config{Region: "us-east-1", AZ: "us-east-1a"},
		Launch:         h.deps(),
		GPU:            gpuSnap,
		NodeID:         "node-1",
		StartupTimeout: 200 * time.Millisecond,
		HTTPClient:     &http.Client{Transport: &stubRoundTripper{statusCode: statusCode}},
		PollInterval:   5 * time.Millisecond,
		Replicas:       1,
	}
	return NewService(nc, deps), nc
}

func TestEnsure_ConcurrentSameProcessLaunchesExactlyOneVM(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	const n = 20
	var wg sync.WaitGroup
	outs := make([]*EnsureEndpointOutput, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
			outs[i], errs[i] = out, err
		}(i)
	}
	wg.Wait()
	s.WaitLaunches()

	for i := range n {
		require.NoError(t, errs[i])
		require.NotNil(t, outs[i])
	}
	assert.EqualValues(t, 1, h.launcher.launchCount.Load())

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateReady, desc.Endpoint.State)
}

// TestEnsure_CrossReplicaCASCollapsesToOneLaunch exercises the layer the
// per-process ensureMu cannot: two independent Service instances (standing in
// for two daemon replicas) sharing one JetStream backend. Only the KV
// Create/CAS in store.go decides the winner here.
func TestEnsure_CrossReplicaCASCollapsesToOneLaunch(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	_, nc, _ := testutil.StartTestJetStream(t)
	newDeps := func() ServiceDeps {
		return ServiceDeps{
			Launch:         h.deps(),
			GPU:            sufficientGPU(),
			StartupTimeout: 200 * time.Millisecond,
			HTTPClient:     &http.Client{Transport: &stubRoundTripper{statusCode: http.StatusOK}},
			PollInterval:   5 * time.Millisecond,
			Replicas:       1,
		}
	}
	s1 := NewService(nc, newDeps())
	s2 := NewService(nc, newDeps())

	var wg sync.WaitGroup
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = s1.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	}()
	go func() {
		defer wg.Done()
		_, err2 = s2.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	}()
	wg.Wait()
	s1.WaitLaunches()
	s2.WaitLaunches()

	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.EqualValues(t, 1, h.launcher.launchCount.Load())
}

func TestEnsure_CapacityRefusal(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, &stubSnapshotter{})

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorModelNotReadyException, awserrors.ValidErrorCodeFromError(err))
	assert.Zero(t, h.launcher.launchCount.Load())

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State, "a refused admission must never leave a STARTING record")
}

func TestEnsure_UnknownModelRejected(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: "no-such-model"}, "")
	require.Error(t, err)
	assert.Zero(t, h.launcher.launchCount.Load())
}

func TestEnsure_ReachesReady(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	out, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateStarting, out.Endpoint.State)

	s.WaitLaunches()

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateReady, desc.Endpoint.State)
	assert.NotEmpty(t, desc.Endpoint.BaseURL)
	assert.False(t, desc.Endpoint.ReadyAt.IsZero())
	assert.EqualValues(t, 9, desc.Endpoint.Generation,
		"claim, pending ENI, one weights acknowledgment per member, staged inventory, instance ID, started-VM identities, READY")
	require.NotEmpty(t, h.volumes.parents)
	for _, parent := range h.volumes.parents {
		assert.True(t, strings.HasPrefix(parent, "bedrock-endpoint/"+resolveKey(awsidentifiers.GlobalAccountID, testModelID)+"@"),
			"each clone names the acknowledging claim: %s", parent)
	}
}

// A VM the launch reported started has run, so a later readiness failure
// keeps it, its ENI, its weights volumes and the record naming them.
// Verifies: ADR-0003:S7.
func TestS7_ReadinessFailureKeepsStartedVMAndDependents(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusServiceUnavailable, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	require.Len(t, h.launcher.launches(), 1, "ADR-0003:S7: the fake launch must have started exactly one VM")
	assert.Empty(t, h.launcher.terminations(), "ADR-0003:S7: a started VM must not be terminated after readiness fails")
	assert.Empty(t, h.vpc.detached, "ADR-0003:S7: the started VM's ENI must not be detached")
	assert.Empty(t, h.vpc.deleted, "ADR-0003:S7: the started VM's ENI must not be deleted")
	assert.Empty(t, h.volumes.deleted, "ADR-0003:S7: the started VM's weights volumes must not be deleted")

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	got := desc.Endpoint
	assert.Equal(t, StateStarting, got.State, "ADR-0003:S7: the record stays STARTING, naming what it owns")
	assert.Equal(t, "i-1", got.InstanceID, "ADR-0003:S7: the record names the started VM")
	assert.Equal(t, "eni-2", got.ENIID, "ADR-0003:S7: the record names the VM's ENI")
	assert.NotEmpty(t, got.PrivateIP, "ADR-0003:S7: the record keeps the VM's address")
	assert.Empty(t, got.BaseURL, "ADR-0003:S7: an endpoint that never became ready publishes no address")
	volumes := make([]string, 0, len(got.Members))
	for _, m := range got.Members {
		volumes = append(volumes, m.WeightsVolumeID)
	}
	assert.ElementsMatch(t, []string{"vol-1", "vol-2", "vol-3"}, volumes, "ADR-0003:S7: the record names every weights volume")
	assert.Contains(t, volumes, got.WeightsVolumeID, "ADR-0003:S7: the primary weights volume is one of them")
	assert.Nil(t, got.PendingENI, "ADR-0003:S7: the staged inventory replaced the pending ENI")
	assert.EqualValues(t, 8, got.Generation, "ADR-0003:S7: three member acknowledgments precede the staged inventory and instance ID")
}

// definiteRefusal is a launcher refusal marked as made before any guest started.
func definiteRefusal() error {
	return systeminstance.NotLaunched(errors.New(awserrors.ErrorInsufficientInstanceCapacity))
}

// A marked refusal started no VM: its weights volumes are released, but the
// claim keeps its confirmed serving ENI.
func TestEnsure_DefiniteRefusalKeepsServingENI(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.launcher.failLaunch = definiteRefusal()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	got := endpointRecord(t, s)
	assert.Equal(t, StateStarting, got.State)
	assert.Equal(t, "eni-2", got.ENIID)
	assert.Empty(t, h.launcher.terminations(), "no VM started, so none is terminated")
	assert.Empty(t, h.vpc.deleted, "the serving ENI is kept")
	assert.ElementsMatch(t, []string{"vol-1", "vol-2", "vol-3"}, h.volumes.deleted, "the unused volumes are released")
	assert.Nil(t, got.PendingENI, "fixture: the refusal came after the inventory was staged")
	assert.Empty(t, got.Members, "the claim no longer names the released volumes")
	assert.Empty(t, got.WeightsVolumeID, "the claim no longer names the released primary volume")
}

// blockingAttacher holds every attach until release closes, and counts calls.
type blockingAttacher struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func newBlockingAttacher() *blockingAttacher {
	return &blockingAttacher{started: make(chan struct{}), release: make(chan struct{})}
}

func (a *blockingAttacher) AttachVolume(ctx context.Context, _, _, _, device string) (string, error) {
	a.calls.Add(1)
	a.once.Do(func() { close(a.started) })
	select {
	case <-a.release:
		return device, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// A started VM's ID is durable before its first weights attachment, so a
// restart during the attach still finds the VM through the claim.
func TestEnsure_StartedInstanceIDRecordedBeforeAttach(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	att := newBlockingAttacher()
	s, nc := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.Attacher = att })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	<-att.started

	reopened := newEndpointStore(serviceJetStream(nc))
	got, found, err := reopened.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	close(att.release)
	s.WaitLaunches()
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "i-1", got.InstanceID, "the started VM is named while its attach is pending")
	assert.Equal(t, "eni-2", got.ENIID)
}

// A refused instance-ID write keeps the started VM and stops the launch; the
// claim still names the staged ENI and weights.
func TestEnsure_RefusedInstanceRecordKeepsVM(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	att := newBlockingAttacher()
	close(att.release)
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	bump := func(s *Service, _ *nats.Conn) {
		rec, rev, found, err := s.store.getRevision(context.Background(), key)
		if assert.NoError(t, err) && assert.True(t, found) {
			rec.Generation++
			_, err = s.store.CompareAndSet(context.Background(), key, &rec, rev)
			assert.NoError(t, err, "fixture: another writer moves the revision")
		}
	}
	s, nc := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, bump,
		func(d *LaunchDeps) { d.Attacher = att })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assert.Empty(t, h.launcher.terminations(), "the started VM is kept")
	assert.Zero(t, att.calls.Load(), "the launch stops before any attach")
	assert.Empty(t, h.vpc.deleted, "the serving ENI is kept")
	assert.Empty(t, h.volumes.deleted, "the weights volumes are kept")
	reopened := newEndpointStore(serviceJetStream(nc))
	got, found, err := reopened.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "the claim is kept")
	assert.Equal(t, StateStarting, got.State)
	assert.Equal(t, "eni-2", got.ENIID, "the claim names the staged ENI")
	assert.Nil(t, got.PendingENI)
	assert.Len(t, got.Members, 3, "the claim names the staged weights")
}

// afterLaunchLauncher runs after once a fake launch has started its VM.
type afterLaunchLauncher struct {
	*fakeInstanceLauncher

	after func()
}

func (l *afterLaunchLauncher) LaunchSystemInstance(in *systeminstance.SystemInstanceInput) (*systeminstance.SystemInstanceOutput, error) {
	out, err := l.fakeInstanceLauncher.LaunchSystemInstance(in)
	if err == nil {
		l.after()
	}
	return out, err
}

// newServiceWithTransport is newTestService with an explicit probe transport,
// an optional hook that runs once the fake VM has started, and deps overrides.
func newServiceWithTransport(t *testing.T, h *launchHarness, rt http.RoundTripper, afterStart func(*Service, *nats.Conn), opts ...func(*LaunchDeps)) (*Service, *nats.Conn) {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	launch := h.deps()
	for _, opt := range opts {
		opt(&launch)
	}
	var s *Service
	if afterStart != nil {
		launch.Instance = &afterLaunchLauncher{fakeInstanceLauncher: h.launcher, after: func() { afterStart(s, nc) }}
	}
	s = NewService(nc, ServiceDeps{
		Config:         &config.Config{Region: "us-east-1", AZ: "us-east-1a"},
		Launch:         launch,
		GPU:            sufficientGPU(),
		NodeID:         "node-1",
		StartupTimeout: 200 * time.Millisecond,
		HTTPClient:     &http.Client{Transport: rt},
		PollInterval:   5 * time.Millisecond,
		Replicas:       1,
	})
	return s, nc
}

// supersede replaces key's record with a new incarnation, as a purge and a
// fresh claim by another replica would, and returns the replacement.
func supersede(ctx context.Context, s *Service, key string) (EndpointRecord, error) {
	if err := s.store.Purge(ctx, key); err != nil {
		return EndpointRecord{}, err
	}
	replacement := EndpointRecord{
		AccountID:  awsidentifiers.GlobalAccountID,
		ModelID:    testModelID,
		State:      StateStarting,
		NodeID:     "node-2",
		CreatedAt:  time.Now().UTC().Add(time.Hour),
		Generation: 1,
	}
	_, err := s.store.Create(ctx, key, &replacement)
	return replacement, err
}

func assertNothingTornDown(t *testing.T, h *launchHarness) {
	t.Helper()
	assert.Empty(t, h.launcher.terminations(), "the started VM must be kept")
	assert.Empty(t, h.vpc.detached, "its ENI must stay attached")
	assert.Empty(t, h.vpc.deleted, "its ENI must be kept")
	assert.Empty(t, h.volumes.deleted, "its weights volumes must be kept")
}

func TestEnsure_SupersededClaimBeforeIdentityWriteKeepsVMAndReplacement(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var replacement EndpointRecord
	var supersedeErr error
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, func(s *Service, _ *nats.Conn) {
		replacement, supersedeErr = supersede(t.Context(), s, key)
	})

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	assertNothingTornDown(t, h)
	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement, got, "the replacement incarnation must not be overwritten")
}

func TestEnsure_FailedIdentityWriteKeepsVMAndDependents(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, func(_ *Service, nc *nats.Conn) {
		nc.Close()
	})

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	require.Len(t, h.launcher.launches(), 1)
	assertNothingTornDown(t, h)
}

// A panic inside the launcher leaves the outcome unknown: the staged claim and
// every resource it names are kept, and a second Ensure does not dispatch.
func TestEnsure_PanicAfterDispatchRetainsInventory(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, func(*Service, *nats.Conn) {
		panic("launch interrupted")
	})

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assertStagedClaimRetained(t, s, h)
}

// A panic after the ENI is acknowledged keeps the claim that names it.
func TestEnsure_PanicAfterENIAcknowledgedRetainsClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withVolumeHook(h, func() {
		panic("staging interrupted")
	}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assert.Zero(t, h.launcher.launchCount.Load(), "the launcher was never called")
	assert.Empty(t, h.vpc.deleted, "the acknowledged ENI is kept")
	got, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, StateStarting, got.State)
	require.NotNil(t, got.PendingENI)
	assert.Equal(t, "eni-2", got.PendingENI.ID)
}

// A panic before the ENI is acknowledged keeps the pre-dispatch recovery: the
// claim reverts so a retry gets a clean record.
func TestEnsure_PanicBeforeENIAcknowledgedRevertsToAbsent(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	vpc := &ackHookVPC{fakeVPC: h.vpc, beforeAck: func(context.Context, string) { panic("create interrupted") }}
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.VPC = vpc })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assert.Zero(t, h.launcher.launchCount.Load(), "the launcher was never called")
	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
}

// gatedWeights runs during, then refuses resolution while refuse is set, so a
// launch fails before anything is created and reaches the abort.
type gatedWeights struct {
	WeightsResolver

	refuse atomic.Bool
	during func()
}

func (w *gatedWeights) Resolve(ctx context.Context, modelID string) (string, bool, error) {
	if w.during != nil {
		w.during()
	}
	if w.refuse.Load() {
		return "", false, nil
	}
	return w.WeightsResolver.Resolve(ctx, modelID)
}

func withWeights(w *gatedWeights) func(*LaunchDeps) {
	return func(d *LaunchDeps) { d.Weights = w }
}

func TestEnsure_LaunchErrorWithSupersededClaimKeepsReplacement(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var s *Service
	var replacement EndpointRecord
	var supersedeErr error
	var once sync.Once
	weights := &gatedWeights{WeightsResolver: h.weights, during: func() {
		once.Do(func() { replacement, supersedeErr = supersede(t.Context(), s, key) })
	}}
	weights.refuse.Store(true)
	s, _ = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withWeights(weights))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "the abort must not delete a later claim")
	assert.Equal(t, replacement, got)
	assert.Zero(t, h.vpc.nextID, "the launch failed before any ENI")
}

func TestEnsure_PanicWithSupersededClaimKeepsReplacement(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var s *Service
	var replacement EndpointRecord
	var supersedeErr error
	s, _ = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withVolumeHook(h, func() {
		replacement, supersedeErr = supersede(t.Context(), s, key)
		panic("staging interrupted")
	}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "the abort must not delete a later claim")
	assert.Equal(t, replacement, got)
}

func TestEnsure_RetryClaimsAfterAbortedLaunch(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	weights := &gatedWeights{WeightsResolver: h.weights}
	weights.refuse.Store(true)
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withWeights(weights))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	assert.Zero(t, h.vpc.nextID, "the aborted launch created nothing")

	weights.refuse.Store(false)
	_, err = s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assert.EqualValues(t, 1, h.launcher.launchCount.Load(), "the retry must claim and launch")
	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateReady, desc.Endpoint.State)
}

func withAttacher(a volumeAttacher) func(*LaunchDeps) {
	return func(d *LaunchDeps) { d.Attacher = a }
}

// A later weights attachment failure after a started VM keeps the VM, ENI and
// every assigned volume, and records them on the STARTING claim.
func TestEnsure_AttachFailureAfterStartRetainsVMAndRecordsIdentities(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	attacher := &nthFailAttacher{failOn: 2}
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withAttacher(attacher))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	require.Len(t, attacher.attached, 1, "the first member attached before the failure")
	assertNothingTornDown(t, h)
	assert.EqualValues(t, 1, h.launcher.launchCount.Load())

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	got := desc.Endpoint
	assert.Equal(t, StateStarting, got.State, "no readiness after a failed attachment")
	assert.Equal(t, "i-1", got.InstanceID)
	assert.Equal(t, "eni-2", got.ENIID)
	assert.Empty(t, got.BaseURL)
	volumes := make([]string, 0, len(got.Members))
	for _, m := range got.Members {
		volumes = append(volumes, m.WeightsVolumeID)
	}
	assert.ElementsMatch(t, []string{"vol-1", "vol-2", "vol-3"}, volumes, "attached and unattached volumes are recorded")
}

// A refused identity write after a failed attachment still keeps everything.
func TestEnsure_AttachFailureWithSupersededClaimKeepsVMAndReplacement(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var replacement EndpointRecord
	var supersedeErr error
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, func(s *Service, _ *nats.Conn) {
		replacement, supersedeErr = supersede(t.Context(), s, key)
	}, withAttacher(&nthFailAttacher{failOn: 2}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	assertNothingTornDown(t, h)
	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement, got, "the replacement incarnation must not be overwritten")
}

// supersedingTransport replaces the record on the first readiness probe and
// then reports every member ready.
type supersedingTransport struct {
	once        sync.Once
	onFirstCall func()
}

func (rt *supersedingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	rt.once.Do(rt.onFirstCall)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
}

func TestEnsure_SupersededClaimBeforeReadyWriteKeepsVMAndReplacement(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var replacement EndpointRecord
	var supersedeErr error
	rt := &supersedingTransport{}
	s, _ := newServiceWithTransport(t, h, rt, nil)
	rt.onFirstCall = func() { replacement, supersedeErr = supersede(t.Context(), s, key) }

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	assertNothingTornDown(t, h)
	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement, got, "a READY write must not land on a replacement incarnation")
}

func TestDelete_ReadyToAbsent(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	require.Equal(t, StateReady, desc.Endpoint.State)
	instanceID := desc.Endpoint.InstanceID

	del, err := s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.True(t, del.Removed, "a real teardown must report Removed")

	desc, err = s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
	assert.Contains(t, h.launcher.terminated, instanceID)
}

func TestDelete_IdempotentOnAbsent(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	out, err := s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.NotNil(t, out)
	assert.False(t, out.Removed, "a delete that found no record must not report Removed")
	assert.Empty(t, h.launcher.terminated)
}

func TestDelete_RefusesNonReadyState(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	rec := EndpointRecord{
		AccountID: awsidentifiers.GlobalAccountID, ModelID: testModelID, State: StateStarting, Generation: 1,
	}
	_, err := s.store.Create(t.Context(), key, &rec)
	require.NoError(t, err)

	_, err = s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorModelNotReadyException, awserrors.ValidErrorCodeFromError(err))
}

// TestDelete_ResumesFromDraining covers a teardown that failed partway: the
// record is already DRAINING and its VM may be gone. Without a resume the
// record is stranded, since nothing else moves it and the resolver treats
// DRAINING as neither servable nor relaunchable.
func TestDelete_ResumesFromDraining(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	rec := EndpointRecord{
		AccountID: awsidentifiers.GlobalAccountID, ModelID: testModelID, State: StateDraining,
		InstanceID: "i-stranded", Generation: 2,
	}
	_, err := s.store.Create(t.Context(), key, &rec)
	require.NoError(t, err)

	_, err = s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
	assert.Contains(t, h.launcher.terminated, "i-stranded", "the resume must still tear the VM down")
}

// A failed ENI delete during an explicit Delete must keep the DRAINING record,
// so a retry can finish the teardown instead of leaking the ENI.
func TestDelete_FailedENIDeleteKeepsDrainingRecord(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	ready, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, ready.ENIID, "fixture: the endpoint owns an ENI")

	h.vpc.mu.Lock()
	h.vpc.deleteErr = errors.New("eni delete unavailable")
	h.vpc.mu.Unlock()
	_, err = s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.Error(t, err, "a failed ENI delete must fail the Delete")

	kept, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "the record that names the ENI must stay")
	assert.Equal(t, StateDraining, kept.State)
	assert.Equal(t, ready.ENIID, kept.ENIID)

	h.vpc.mu.Lock()
	h.vpc.deleteErr = nil
	h.vpc.mu.Unlock()
	_, err = s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	_, found, err = s.store.get(t.Context(), key)
	require.NoError(t, err)
	assert.False(t, found, "the retry finishes the teardown")
	assert.Contains(t, h.vpc.deleted, ready.ENIID)
}

// testAccountID is a non-Global account, distinct from awsidentifiers.GlobalAccountID,
// standing in for a real tenant across the account-scoping tests below.
const testAccountID = "111111111111"

// TestEnsure_EmptyAccountIDKeysGlobalAndUnpinned pins down existing-caller
// behaviour under the widened input: an Ensure that leaves AccountID and
// Pinned at their zero values must still land under GlobalAccountID,
// unpinned, exactly as every pre-existing caller relies on.
func TestEnsure_EmptyAccountIDKeysGlobalAndUnpinned(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	out, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, awsidentifiers.GlobalAccountID, out.Endpoint.AccountID)
	assert.False(t, out.Endpoint.Pinned)
	s.WaitLaunches()

	rec, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found, "an empty AccountID must key the record under GlobalAccountID")
	assert.False(t, rec.Pinned)
}

// TestEnsure_RealAccountIDKeysUnderAccountAndPersistsPinned is the PT shape:
// a real AccountID plus Pinned:true must key the record away from the shared
// GlobalAccountID endpoint and persist Pinned on it.
func TestEnsure_RealAccountIDKeysUnderAccountAndPersistsPinned(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	out, err := s.Ensure(t.Context(), &EnsureEndpointInput{
		ModelID: testModelID, AccountID: testAccountID, Pinned: true,
	}, "")
	require.NoError(t, err)
	assert.Equal(t, testAccountID, out.Endpoint.AccountID)
	assert.True(t, out.Endpoint.Pinned)
	s.WaitLaunches()

	rec, found, err := s.store.get(t.Context(), resolveKey(testAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found, "a real AccountID must key the record under that account, not Global")
	assert.True(t, rec.Pinned)

	// Nothing must have landed under the shared Global key.
	_, foundGlobal, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	assert.False(t, foundGlobal)
}

// TestDescribeDelete_AccountScopedRoundTrip covers Describe/Delete resolving
// the same account-scoped key an account-scoped Ensure wrote.
func TestDescribeDelete_AccountScopedRoundTrip(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{
		ModelID: testModelID, AccountID: testAccountID, Pinned: true,
	}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID, AccountID: testAccountID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateReady, desc.Endpoint.State)
	assert.Equal(t, testAccountID, desc.Endpoint.AccountID)
	assert.True(t, desc.Endpoint.Pinned)

	// The Global account never had an endpoint created, so it must read ABSENT.
	globalDesc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, globalDesc.Endpoint.State)

	_, err = s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID, AccountID: testAccountID}, "")
	require.NoError(t, err)

	desc, err = s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID, AccountID: testAccountID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
}

// TestDelete_BareDeleteMissesAccountScopedPinnedButScopedClearsGoneVM is
// 6z9vg's core: a bare (Global) delete resolves a key that never held the
// pinned, account-scoped record, so it is a no-op that must report Removed=false
// and leave the record; scoped to the owning account it clears the record even
// when the VM was terminated out of band.
func TestDelete_BareDeleteMissesAccountScopedPinnedButScopedClearsGoneVM(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{
		ModelID: testModelID, AccountID: testAccountID, Pinned: true,
	}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	bare, err := s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.False(t, bare.Removed, "a bare delete must not claim a teardown it did not do")

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID, AccountID: testAccountID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateReady, desc.Endpoint.State, "the pinned record must survive a mis-scoped delete")

	// The instance vanished out of band: the scoped delete must still clear the
	// record rather than stall on a gone VM.
	h.launcher.terminateErr = systeminstance.ErrSystemInstanceNotFound

	scoped, err := s.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID, AccountID: testAccountID}, "")
	require.NoError(t, err)
	assert.True(t, scoped.Removed, "a scoped delete of a gone-VM record must clear it")

	desc, err = s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID, AccountID: testAccountID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
}

func TestList_ReturnsAllEnsuredEndpoints(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	out, err := s.List(t.Context(), &ListEndpointsInput{}, "")
	require.NoError(t, err)
	require.Len(t, out.Endpoints, 1)
	assert.Equal(t, testModelID, out.Endpoints[0].ModelID)
}

// TestList_ReturnsEndpointsAcrossAllAccountsIncludingPinned is Bug 2's core
// regression guard: a pinned, account-scoped endpoint must appear in List
// alongside the shared GlobalAccountID one, carrying its own AccountID and
// Pinned — an operator listing must not key on GlobalAccountID only.
func TestList_ReturnsEndpointsAcrossAllAccountsIncludingPinned(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)

	pinnedModelID := "meta.llama3-2-3b-instruct-v1:0"
	_, err = s.Ensure(t.Context(), &EnsureEndpointInput{
		ModelID: pinnedModelID, AccountID: testAccountID, Pinned: true,
	}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	out, err := s.List(t.Context(), &ListEndpointsInput{}, "")
	require.NoError(t, err)
	require.Len(t, out.Endpoints, 2)

	byModel := map[string]EndpointRecord{}
	for _, e := range out.Endpoints {
		byModel[e.ModelID] = e
	}
	global, ok := byModel[testModelID]
	require.True(t, ok, "the shared GlobalAccountID endpoint must still list unchanged")
	assert.Equal(t, awsidentifiers.GlobalAccountID, global.AccountID)
	assert.False(t, global.Pinned)

	pinned, ok := byModel[pinnedModelID]
	require.True(t, ok, "a pinned, account-scoped endpoint must appear in List")
	assert.Equal(t, testAccountID, pinned.AccountID)
	assert.True(t, pinned.Pinned)
}

// TestEnsure_GroupMemberConvergesOnOneBundle guards the co-serve seam: a second
// member of an already-serving group must resolve to the ONE shared VM, not
// launch a second. testModelID (the vLLM primary) and the embedder below both
// resolve to coServeGroupOchreDemo, so Ensure keys them the same. Each member
// still resolves to its own port on that VM.
func TestEnsure_GroupMemberConvergesOnOneBundle(t *testing.T) {
	t.Parallel()
	const embedModelID = "nomic-embed-text-v1.5"
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	out, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: embedModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	assert.EqualValues(t, 1, h.launcher.launchCount.Load(), "a group member must not launch a second VM")
	assert.Equal(t, embedModelID, out.Endpoint.ModelID, "the record mirrors the member actually asked for")

	list, err := s.List(t.Context(), &ListEndpointsInput{}, "")
	require.NoError(t, err)
	require.Len(t, list.Endpoints, 1, "the whole group is one endpoint record")

	llmDesc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	embDesc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: embedModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateReady, embDesc.Endpoint.State)

	llmURL := llmDesc.Endpoint.MemberBaseURL(testModelID)
	embURL := embDesc.Endpoint.MemberBaseURL(embedModelID)
	require.NotEmpty(t, llmURL)
	require.NotEmpty(t, embURL)
	assert.NotEqual(t, llmURL, embURL, "each member resolves to its own port on the shared VM")
	assert.Contains(t, llmURL, ":8000", "the vLLM primary keeps the well-known port")
	assert.Contains(t, embURL, ":8001", "a TEI member takes a port above the vLLM one")
}

// hookVolumes runs onCreate before each weights volume is created, which is
// before the launch inventory is staged.
type hookVolumes struct {
	*fakeVolume

	onCreate func()
}

func (v *hookVolumes) CreateWeightsCloneAcknowledged(ctx context.Context, in *ec2.CreateVolumeInput, accountID, parent string, ack func(ctx context.Context, volumeID string) error) (*ec2.Volume, error) {
	v.onCreate()
	return v.fakeVolume.CreateWeightsCloneAcknowledged(ctx, in, accountID, parent, ack)
}

func withVolumeHook(h *launchHarness, onCreate func()) func(*LaunchDeps) {
	var once sync.Once
	return func(d *LaunchDeps) {
		d.Volume = &hookVolumes{fakeVolume: h.volumes, onCreate: func() { once.Do(onCreate) }}
	}
}

// testMemberCount is the number of bundle members testModelID launches.
const testMemberCount = 3

// confirmedCloneHook runs onDone once, after clone number n succeeds and
// before the launch writes its staged inventory.
type confirmedCloneHook struct {
	*fakeVolume

	mu     sync.Mutex
	n      int
	done   int
	onDone func()
}

func (v *confirmedCloneHook) CreateWeightsCloneAcknowledged(ctx context.Context, in *ec2.CreateVolumeInput, accountID, parent string, ack func(ctx context.Context, volumeID string) error) (*ec2.Volume, error) {
	out, err := v.fakeVolume.CreateWeightsCloneAcknowledged(ctx, in, accountID, parent, ack)
	if err != nil {
		return out, err
	}
	v.mu.Lock()
	v.done++
	fire := v.done == v.n
	v.mu.Unlock()
	if fire {
		v.onDone()
	}
	return out, nil
}

func withClonesConfirmed(h *launchHarness, n int, onDone func()) func(*LaunchDeps) {
	return func(d *LaunchDeps) {
		d.Volume = &confirmedCloneHook{fakeVolume: h.volumes, n: n, onDone: onDone}
	}
}

// failingVolumeDeletes records each delete and then refuses it.
type failingVolumeDeletes struct {
	*fakeVolume
}

func (v *failingVolumeDeletes) DeleteVolume(ctx context.Context, in *ec2.DeleteVolumeInput, accountID string) (*ec2.DeleteVolumeOutput, error) {
	_, _ = v.fakeVolume.DeleteVolume(ctx, in, accountID)
	return nil, errors.New(awserrors.ErrorVolumeInUse)
}

// resultLauncher counts each call and then returns a fixed result.
type resultLauncher struct {
	*fakeInstanceLauncher

	out *systeminstance.SystemInstanceOutput
	err error
}

func (l *resultLauncher) LaunchSystemInstance(in *systeminstance.SystemInstanceInput) (*systeminstance.SystemInstanceOutput, error) {
	_, _ = l.fakeInstanceLauncher.LaunchSystemInstance(in)
	return l.out, l.err
}

// newServiceOn opens a second service over nc's existing store, as a restart would.
func newServiceOn(nc *nats.Conn, h *launchHarness) *Service {
	return NewService(nc, ServiceDeps{
		Config:         &config.Config{Region: "us-east-1", AZ: "us-east-1a"},
		Launch:         h.deps(),
		GPU:            sufficientGPU(),
		NodeID:         "node-1",
		StartupTimeout: 200 * time.Millisecond,
		HTTPClient:     &http.Client{Transport: &stubRoundTripper{statusCode: http.StatusOK}},
		PollInterval:   5 * time.Millisecond,
		Replicas:       1,
	})
}

// assertStagedClaimRetained checks that the STARTING claim still names the
// staged ENI and weights, nothing was removed, and Ensure does not dispatch.
func assertStagedClaimRetained(t *testing.T, s *Service, h *launchHarness) {
	t.Helper()
	launches := h.launcher.launchCount.Load()
	assert.Empty(t, h.launcher.terminations())
	assert.Empty(t, h.vpc.detached, "the ENI must stay attached")
	assert.Empty(t, h.vpc.deleted, "the ENI must be kept")
	assert.Empty(t, h.volumes.deleted, "every weights volume must be kept")

	got, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found, "the STARTING claim must be kept")
	assert.Equal(t, StateStarting, got.State)
	assert.Equal(t, "eni-2", got.ENIID)
	assert.NotEmpty(t, got.PrivateIP)
	assert.Empty(t, got.InstanceID)
	assert.Empty(t, got.BaseURL, "no address is published")
	assert.ElementsMatch(t, []string{"vol-1", "vol-2", "vol-3"}, memberVolumeIDs(got.Members))

	out, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	assert.Equal(t, StateStarting, out.Endpoint.State)
	assert.Equal(t, launches, h.launcher.launchCount.Load(), "a second Ensure must not dispatch")
}

// An entered launch that returns an unclassified error may hide a started VM.
func TestEnsure_UnknownLaunchOutcomeRetainsClaimAndInventory(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.launcher.failLaunch = errors.New("sysinstance: instance i-1 did not reach running state (status \"pending\")")
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	require.EqualValues(t, 1, h.launcher.launchCount.Load())
	assertStagedClaimRetained(t, s, h)
}

func TestEnsure_InvalidLaunchResultRetainsClaimAndInventory(t *testing.T) {
	t.Parallel()
	cases := map[string]*systeminstance.SystemInstanceOutput{
		"no output":   nil,
		"no instance": {InstanceID: ""},
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newLaunchHarness()
			launcher := &resultLauncher{fakeInstanceLauncher: h.launcher, out: result}
			s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
				func(d *LaunchDeps) { d.Instance = launcher })

			_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
			require.NoError(t, err)
			s.WaitLaunches()

			require.EqualValues(t, 1, h.launcher.launchCount.Load())
			assertStagedClaimRetained(t, s, h)
		})
	}
}

// A superseded claim refuses the first weights acknowledgment, so no clone
// request is sent and nothing is dispatched.
func TestEnsure_WeightsAckConflictPreventsClone(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var s *Service
	var replacement EndpointRecord
	var supersedeErr error
	s, _ = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withVolumeHook(h, func() {
		replacement, supersedeErr = supersede(t.Context(), s, key)
	}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	assert.Zero(t, h.launcher.launchCount.Load(), "the launcher must not be called")
	assert.Empty(t, h.volumes.created, "a refused weights acknowledgment sends no clone request")
	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement, got, "the replacement claim is untouched")
}

// An unconfirmed weights acknowledgment sends no clone request.
func TestEnsure_WeightsAckWriteErrorPreventsClone(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	var nc *nats.Conn
	var s *Service
	s, nc = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withVolumeHook(h, func() {
		nc.Close()
	}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assert.Zero(t, h.launcher.launchCount.Load(), "the launcher must not be called")
	assert.Empty(t, h.volumes.created, "an unconfirmed weights acknowledgment sends no clone request")
}

// A superseded claim refuses the staging write after every clone is
// confirmed, so nothing is dispatched.
func TestEnsure_StagingConflictPreventsDispatch(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var s *Service
	var replacement EndpointRecord
	var supersedeErr error
	s, _ = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withClonesConfirmed(h, testMemberCount, func() {
		replacement, supersedeErr = supersede(t.Context(), s, key)
	}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	require.NoError(t, supersedeErr)

	assert.Len(t, h.volumes.created, testMemberCount, "fixture: every clone was confirmed before the staging write")
	assert.Zero(t, h.launcher.launchCount.Load(), "the launcher must not be called")
	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, replacement, got, "the replacement claim is untouched")
}

func TestEnsure_StagingWriteErrorPreventsDispatch(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	var nc *nats.Conn
	var s *Service
	s, nc = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil, withClonesConfirmed(h, testMemberCount, func() {
		nc.Close()
	}))

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	assert.Len(t, h.volumes.created, testMemberCount, "fixture: every clone was confirmed before the staging write")
	assert.Zero(t, h.launcher.launchCount.Load(), "the launcher must not be called")
}

// A marked refusal whose resources cannot all be released keeps the claim
// that names them, so nothing is lost and no duplicate launch starts.
func TestEnsure_DefiniteRefusalWithFailedRollbackRetainsInventory(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.launcher.failLaunch = definiteRefusal()
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.Volume = &failingVolumeDeletes{fakeVolume: h.volumes} })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	got, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found, "the claim must be kept while resources remain")
	assert.Equal(t, StateStarting, got.State)
	assert.Equal(t, "eni-2", got.ENIID)
	assert.ElementsMatch(t, []string{"vol-1", "vol-2", "vol-3"}, memberVolumeIDs(got.Members))

	_, err = s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	assert.EqualValues(t, 1, h.launcher.launchCount.Load(), "a second Ensure must not dispatch")
}

// A restarted service on the same store still sees the retained claim.
func TestEnsure_RestartedServiceKeepsUnknownLaunchClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.launcher.failLaunch = errors.New("sysinstance: instance i-1 did not reach running state")
	s, nc := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	h.launcher.failLaunch = nil
	assertStagedClaimRetained(t, newServiceOn(nc, h), h)
	assert.EqualValues(t, 1, h.launcher.launchCount.Load())
}
