//test:in-package — the case drives the package launch harness and volume fakes
//and reads the private claim store after reopening the service.

package ochre

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secondCloneFails clones the first volume, fails the second clone before it
// creates anything, and refuses every delete after recording it.
type secondCloneFails struct {
	*fakeVolume

	mu         sync.Mutex
	calls      int
	firstModel string
	// onDelete, when set, runs before each refused delete.
	onDelete func()
}

func (v *secondCloneFails) CreateWeightsCloneAcknowledged(ctx context.Context, in *ec2.CreateVolumeInput, accountID, parent string, ack func(ctx context.Context, volumeID string) error) (*ec2.Volume, error) {
	v.mu.Lock()
	v.calls++
	call := v.calls
	if call == 1 {
		for _, tag := range in.TagSpecifications[0].Tags {
			if aws.StringValue(tag.Key) == bedrockInstanceTagKey {
				v.firstModel = aws.StringValue(tag.Value)
			}
		}
	}
	v.mu.Unlock()
	if call == 2 {
		return nil, errors.New("synthetic clone failure before any volume")
	}
	return v.fakeVolume.CreateWeightsCloneAcknowledged(ctx, in, accountID, parent, ack)
}

func (v *secondCloneFails) DeleteVolume(ctx context.Context, in *ec2.DeleteVolumeInput, accountID string) (*ec2.DeleteVolumeOutput, error) {
	if v.onDelete != nil {
		v.onDelete()
	}
	_, _ = v.fakeVolume.DeleteVolume(ctx, in, accountID)
	return nil, errors.New(awserrors.ErrorVolumeInUse)
}

// A weights volume whose undo failed stays named on the incumbent claim, with
// the pending ENI, across a reopened service and a repeated Ensure.
func TestEnsure_FailedWeightsUndoRecordsVolumeOnClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	vols := &secondCloneFails{fakeVolume: h.volumes}
	s, nc := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.Volume = vols })

	ensureAndWait(t, s)
	require.Len(t, h.volumes.created, 1, "fixture: one clone returned a volume")
	require.NotEmpty(t, vols.firstModel, "fixture: the first clone names its member")
	assert.Equal(t, []string{"vol-1"}, h.volumes.deleted, "the undo attempted the exact volume")
	enis := servingCreates(h)
	require.Len(t, enis, 1, "fixture: one serving ENI is confirmed")

	reopened := newServiceOn(nc, h)
	for pass := range 2 {
		if got, ok := claimFor(t, reopened, pass); ok {
			assert.Equal(t, StateStarting, got.State, "pass %d", pass)
			if assert.NotNil(t, got.PendingENI, "pass %d: the claim names the ENI", pass) {
				assert.Equal(t, enis[0], got.PendingENI.ID)
			}
			assert.Equal(t, "vol-1", got.Members[vols.firstModel].WeightsVolumeID,
				"pass %d: the claim names the volume whose undo failed", pass)
			assert.Empty(t, got.BaseURL, "pass %d", pass)
			assert.Empty(t, got.InstanceID, "pass %d", pass)
		}
		assert.Zero(t, h.launcher.launchCount.Load(), "pass %d: no VM is dispatched", pass)
		assert.Len(t, h.volumes.created, 1, "pass %d: no further weights volume", pass)
		assert.Len(t, h.vpc.acked, 1, "pass %d: no further acknowledgment", pass)
		if pass == 0 {
			ensureAndWait(t, reopened)
		}
	}
}

// A claim superseded before the unreleased volumes are recorded is left as the
// replacement wrote it.
func TestEnsure_FailedWeightsUndoLeavesSupersedingClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	var s *Service
	var replacement EndpointRecord
	var supersedeErr error
	var once sync.Once
	vols := &secondCloneFails{fakeVolume: h.volumes, onDelete: func() {
		once.Do(func() { replacement, supersedeErr = supersede(t.Context(), s, key) })
	}}
	s, _ = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.Volume = vols })

	ensureAndWait(t, s)
	require.NoError(t, supersedeErr)
	assert.Equal(t, []string{"vol-1"}, h.volumes.deleted, "the undo attempted the exact volume")

	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "the failed record write must not delete a later claim")
	assert.Equal(t, replacement, got)
	assert.Zero(t, h.launcher.launchCount.Load(), "no VM is dispatched")
}
