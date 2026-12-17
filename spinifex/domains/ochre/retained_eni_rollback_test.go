//test:in-package — the cases drive the package launch harness and fakes and read
//the private claim store to check the retained ENI.

package ochre

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ensureAndWait(t *testing.T, s *Service) {
	t.Helper()
	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
}

// servingCreates lists every acknowledged ENI the fake created, including any
// later deleted, so a delete cannot hide an allocation.
func servingCreates(h *launchHarness) []string {
	h.vpc.mu.Lock()
	defer h.vpc.mu.Unlock()
	var ids []string
	for _, id := range h.vpc.created {
		if slices.Contains(h.vpc.acked, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// claimFor reads the claim without stopping the test, so every invariant reports.
func claimFor(t *testing.T, s *Service, pass int) (EndpointRecord, bool) {
	t.Helper()
	got, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	return got, assert.True(t, found, "pass %d: the claim is kept", pass)
}

func assertServingENIUntouched(t *testing.T, h *launchHarness) {
	t.Helper()
	h.vpc.mu.Lock()
	defer h.vpc.mu.Unlock()
	assert.Empty(t, h.vpc.detached, "no serving ENI detach")
	assert.Empty(t, h.vpc.deleted, "no serving ENI delete")
}

// A weights failure after a confirmed serving ENI keeps the claim naming that
// ENI, and a repeated Ensure allocates nothing more.
func TestEnsure_WeightsFailureAfterConfirmedENIRetainsClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.volumes.failCreate = errors.New("clone failed")
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	ensureAndWait(t, s)
	enis := servingCreates(h)
	require.Len(t, enis, 1, "one serving ENI is confirmed")

	for pass := range 2 {
		if got, ok := claimFor(t, s, pass); ok {
			assert.Equal(t, StateStarting, got.State, "pass %d", pass)
			if assert.NotNil(t, got.PendingENI, "pass %d: the claim names the ENI", pass) {
				assert.Equal(t, enis[0], got.PendingENI.ID)
			}
		}
		assertServingENIUntouched(t, h)
		assert.Len(t, h.vpc.acked, 1, "pass %d: no further acknowledgment", pass)
		assert.Len(t, servingCreates(h), 1, "pass %d: no further serving ENI", pass)
		assert.Zero(t, h.launcher.launchCount.Load(), "pass %d: no VM is dispatched", pass)
		if pass == 0 {
			ensureAndWait(t, s)
		}
	}
}

// A marked AMI refusal after the full inventory is staged keeps the claim
// naming the staged ENI but not the released volumes, and a repeated Ensure
// launches nothing more.
func TestEnsure_MarkedAMIRefusalAfterStageRetainsClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.launcher.failLaunch = systeminstance.NotLaunched(errors.New(awserrors.ErrorInvalidAMIIDNotFound))
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	ensureAndWait(t, s)
	enis := servingCreates(h)
	require.Len(t, enis, 1, "one serving ENI is confirmed")
	volumes := len(h.volumes.created)
	require.NotZero(t, volumes, "the full inventory is staged")

	for pass := range 2 {
		if got, ok := claimFor(t, s, pass); ok {
			assert.Equal(t, StateStarting, got.State, "pass %d", pass)
			assert.Equal(t, enis[0], got.ENIID, "pass %d: the claim names the staged ENI", pass)
			assert.Nil(t, got.PendingENI, "pass %d", pass)
			assert.Empty(t, got.Members, "pass %d: the released members are dropped", pass)
			assert.Empty(t, got.InstanceID, "pass %d", pass)
		}
		assertServingENIUntouched(t, h)
		assert.Len(t, h.vpc.acked, 1, "pass %d: no further acknowledgment", pass)
		assert.Len(t, servingCreates(h), 1, "pass %d: no further serving ENI", pass)
		assert.Len(t, h.volumes.created, volumes, "pass %d: no further weights volume", pass)
		assert.Len(t, h.volumes.deleted, volumes, "pass %d: the refused launch released its volumes", pass)
		assert.EqualValues(t, 1, h.launcher.launchCount.Load(), "pass %d: no further launch", pass)
		if pass == 0 {
			ensureAndWait(t, s)
		}
	}
}
