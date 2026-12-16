package ochre

import (
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exhaustedGPU reports a device that is present but taken, which is what a
// node running one serving VM on its only GPU looks like.
func exhaustedGPU() *stubSnapshotter {
	return &stubSnapshotter{entries: []gpu.PoolEntry{{Device: gpu.GPUDevice{MemoryMiB: 8192}, Available: false}}}
}

// Capacity contention breaches no quota, so the refusal that comes back is
// the retryable one, never ServiceQuotaExceededException.
func TestEnsure_CapacityRefusalWithPinnedEndpointIsModelNotReady(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, 200, exhaustedGPU())
	rec := seedReadyEndpoint(t, s, "other.model-v1:0", time.Now().UTC().Add(-time.Hour))
	pinEndpoint(t, s, rec.ModelID)

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	s.WaitLaunches()

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorModelNotReadyException, awserrors.ValidErrorCodeFromError(err))
	assert.NotEqual(t, awserrors.ErrorServiceQuotaExceededException, awserrors.ValidErrorCodeFromError(err))
	assertNothingTornDown(t, h)
	assert.Zero(t, h.launcher.launchCount.Load())
}

// A freshly READY endpoint on the only device keeps it, and the refusal stands.
func TestEnsure_CapacityRefusalKeepsFreshEndpoint(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, 200, exhaustedGPU())
	seedReadyEndpoint(t, s, "other.model-v1:0", time.Now().UTC())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	s.WaitLaunches()

	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorModelNotReadyException, awserrors.ValidErrorCodeFromError(err))
	assertNothingTornDown(t, h)
	assert.Zero(t, h.launcher.launchCount.Load())
}

// seedReadyEndpoint writes a READY record directly, which is the only way to
// stand up a second serving endpoint: the catalog carries one self-host model
// today, so a launched one cannot be joined by a second through Ensure.
func seedReadyEndpoint(t *testing.T, s *Service, modelID string, readyAt time.Time) EndpointRecord {
	t.Helper()
	rec := EndpointRecord{
		AccountID:  awsidentifiers.GlobalAccountID,
		ModelID:    modelID,
		State:      StateReady,
		NodeID:     s.deps.NodeID,
		InstanceID: "i-other",
		BaseURL:    "http://10.244.1.9:8000",
		ReadyAt:    readyAt,
		Generation: 2,
	}
	_, err := s.store.Create(t.Context(), EndpointKey(awsidentifiers.GlobalAccountID, modelID), &rec)
	require.NoError(t, err)
	return rec
}

func pinEndpoint(t *testing.T, s *Service, modelID string) {
	t.Helper()
	key := EndpointKey(awsidentifiers.GlobalAccountID, modelID)
	rec, rev, found, err := s.store.getRevision(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	rec.Pinned = true
	_, casErr := s.store.CompareAndSet(t.Context(), key, &rec, rev)
	require.NoError(t, casErr)
}

// A no-headroom Ensure for another model returns its refusal and keeps the aged
// READY endpoint and every child.
// Verifies: ADR-0003:S7.
func TestS7_CapacityEnsureWithoutDecisionKeepsServingBundle(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, 200, exhaustedGPU())
	const other = "other.model-v1:0"
	readyAt := time.Now().UTC().Add(-time.Hour)
	victim := EndpointRecord{
		AccountID: awsidentifiers.GlobalAccountID, ModelID: other, State: StateReady, NodeID: s.deps.NodeID,
		InstanceID: "i-other", ENIID: "eni-other", PrivateIP: "10.244.1.9", BaseURL: "http://10.244.1.9:8000",
		WeightsVolumeID: "vol-other",
		Members:         map[string]MemberEndpoint{other: {Port: 8000, WeightsVolumeID: "vol-other"}},
		CreatedAt:       readyAt.Add(-time.Minute), ReadyAt: readyAt, LastActiveAt: readyAt, Generation: 2,
	}
	key := EndpointKey(awsidentifiers.GlobalAccountID, other)
	_, err := s.store.Create(t.Context(), key, &victim)
	require.NoError(t, err)

	_, err = s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	s.WaitLaunches()
	if assert.Error(t, err, "no headroom means a refusal") {
		assert.Equal(t, awserrors.ErrorModelNotReadyException, awserrors.ValidErrorCodeFromError(err))
	}

	got, found, gerr := s.store.get(t.Context(), key)
	require.NoError(t, gerr)
	if assert.True(t, found, "ADR-0003:S7: a capacity refusal keeps the other endpoint's record") {
		assert.Equal(t, StateReady, got.State, "ADR-0003:S7: the other endpoint stays READY")
		assert.Equal(t, victim.InstanceID, got.InstanceID, "ADR-0003:S7: its serving VM is kept")
		assert.Equal(t, victim.ENIID, got.ENIID, "ADR-0003:S7: its serving ENI is kept")
		assert.Equal(t, victim.Members, got.Members, "ADR-0003:S7: each member keeps its own weights volume")
	}
	assertNothingTornDown(t, h)
	_, claimed, cerr := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, cerr)
	assert.False(t, claimed, "the refused model holds no claim")
	assert.Zero(t, h.launcher.launchCount.Load(), "no replacement launch")
}
