package ochre

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostReplyVPC records each serving NIC in the fake and then loses the reply.
type lostReplyVPC struct {
	*fakeVPC

	lose bool
}

func (v *lostReplyVPC) CreateNetworkInterface(ctx context.Context, in *ec2.CreateNetworkInterfaceInput, accountID string) (*ec2.CreateNetworkInterfaceOutput, error) {
	out, err := v.fakeVPC.CreateNetworkInterface(ctx, in, accountID)
	if v.lose && strings.HasPrefix(aws.StringValue(in.Description), "Bedrock serving NIC") {
		return nil, errors.New("synthetic late failure after the ENI record was written")
	}
	return out, err
}

func servingENIs(h *launchHarness) []string {
	h.vpc.mu.Lock()
	defer h.vpc.mu.Unlock()
	var ids []string
	for _, id := range h.vpc.created {
		if strings.HasPrefix(aws.StringValue(h.vpc.records[id].Description), "Bedrock serving NIC") {
			ids = append(ids, id)
		}
	}
	return ids
}

// An ENI created by the service whose reply is lost must stay nameable by
// Ochre, and a second Ensure must not allocate another one.
func TestEnsure_LostENIReplyKeepsENINameable(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	vpc := &lostReplyVPC{fakeVPC: h.vpc, lose: true}
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.VPC = vpc })
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	lost := servingENIs(h)
	require.Len(t, lost, 1, "the service recorded one serving ENI")
	assert.Empty(t, h.volumes.created, "no weights volume is allocated")
	assert.Zero(t, h.launcher.launchCount.Load(), "no VM is dispatched")
	assert.Empty(t, h.vpc.deleted, "the lost ENI is not deleted")

	got, found, err := s.store.get(t.Context(), key)
	require.NoError(t, err)
	if assert.True(t, found, "Ochre must keep a record that can name the lost ENI") {
		assert.Equal(t, lost[0], got.ENIID)
	}

	vpc.lose = false
	_, err = s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()
	assert.Len(t, servingENIs(h), 1, "a second Ensure must not allocate another serving ENI")
}

// Control: with the reply delivered, one serving ENI is created and recorded.
func TestEnsure_ControlServingENIRecorded(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	enis := servingENIs(h)
	require.Len(t, enis, 1)
	got, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, enis[0], got.ENIID)
	assert.Equal(t, StateReady, got.State)
}
