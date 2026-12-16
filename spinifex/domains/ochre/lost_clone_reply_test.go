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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostCloneReply lets clone number loseOn create its volume and then drops the
// reply. Only the test can read the lost ID and the member it was cloned for.
type lostCloneReply struct {
	*fakeVolume

	mu        sync.Mutex
	calls     int
	loseOn    int
	lostID    string
	lostModel string
}

func (v *lostCloneReply) CreateWeightsCloneAcknowledged(ctx context.Context, in *ec2.CreateVolumeInput, accountID, parent string, ack func(ctx context.Context, volumeID string) error) (*ec2.Volume, error) {
	v.mu.Lock()
	v.calls++
	call := v.calls
	v.mu.Unlock()
	out, err := v.fakeVolume.CreateWeightsCloneAcknowledged(ctx, in, accountID, parent, ack)
	if err != nil || call != v.loseOn {
		return out, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.lostID = aws.StringValue(out.VolumeId)
	for _, tag := range in.TagSpecifications[0].Tags {
		if aws.StringValue(tag.Key) == bedrockInstanceTagKey {
			v.lostModel = aws.StringValue(tag.Value)
		}
	}
	return nil, errors.New("synthetic lost reply after the clone was created")
}

// A clone whose reply is lost after it was created stays named on the
// incumbent claim, with the pending ENI, across a reopened service and a
// repeated Ensure.
func TestEnsure_LostCloneReplyRecordsVolumeOnClaim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		loseOn int
	}{
		{name: "first clone", loseOn: 1},
		{name: "later clone", loseOn: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newLaunchHarness()
			vols := &lostCloneReply{fakeVolume: h.volumes, loseOn: tc.loseOn}
			s, nc := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
				func(d *LaunchDeps) { d.Volume = vols })

			ensureAndWait(t, s)
			require.NotEmpty(t, vols.lostID, "fixture: the lost clone was allocated")
			require.NotEmpty(t, vols.lostModel, "fixture: the lost clone names its member")
			require.Len(t, h.volumes.created, tc.loseOn, "fixture: no clone after the lost one")
			assert.NotContains(t, h.volumes.deleted, vols.lostID, "the undo leaves the uncertain clone")
			enis := servingCreates(h)
			require.Len(t, enis, 1, "fixture: one serving ENI is confirmed")

			reopened := newServiceOn(nc, h)
			for pass := range 2 {
				if got, ok := claimFor(t, reopened, pass); ok {
					assert.Equal(t, StateStarting, got.State, "pass %d", pass)
					if assert.NotNil(t, got.PendingENI, "pass %d: the claim names the ENI", pass) {
						assert.Equal(t, enis[0], got.PendingENI.ID)
					}
					assert.Equal(t, vols.lostID, got.Members[vols.lostModel].WeightsVolumeID,
						"pass %d: the claim names the clone whose reply was lost", pass)
					assert.Empty(t, got.InstanceID, "pass %d", pass)
				}
				assert.Zero(t, h.launcher.launchCount.Load(), "pass %d: no VM is dispatched", pass)
				assert.Len(t, h.volumes.created, tc.loseOn, "pass %d: no further weights volume", pass)
				assert.Len(t, h.vpc.acked, 1, "pass %d: no further acknowledgment", pass)
				if pass == 0 {
					ensureAndWait(t, reopened)
				}
			}
		})
	}
}
