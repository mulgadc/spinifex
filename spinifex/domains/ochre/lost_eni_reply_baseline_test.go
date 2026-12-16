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

func (v *lostReplyVPC) CreateNetworkInterfaceAcknowledged(ctx context.Context, in *ec2.CreateNetworkInterfaceInput, accountID string, ack eniAcknowledger) (*ec2.CreateNetworkInterfaceOutput, error) {
	out, err := v.fakeVPC.CreateNetworkInterfaceAcknowledged(ctx, in, accountID, ack)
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
		assert.Equal(t, StateStarting, got.State)
		if assert.NotNil(t, got.PendingENI, "the claim names the acknowledged ENI") {
			assert.Equal(t, lost[0], got.PendingENI.ID)
			assert.Equal(t, h.vpc.records[lost[0]].SubnetId, aws.String(got.PendingENI.SubnetID))
		}
		assert.Empty(t, got.ENIID, "an unconfirmed ENI is not promoted")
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

// ackHookVPC wraps the fake's acknowledged create: beforeAck runs first, ackID
// replaces the acknowledged ID and replyID replaces the reply's ID.
type ackHookVPC struct {
	*fakeVPC

	beforeAck func(ctx context.Context, eniID string)
	ackID     *string
	replyID   string
}

func (v *ackHookVPC) CreateNetworkInterfaceAcknowledged(ctx context.Context, in *ec2.CreateNetworkInterfaceInput, accountID string, ack eniAcknowledger) (*ec2.CreateNetworkInterfaceOutput, error) {
	out, err := v.fakeVPC.CreateNetworkInterfaceAcknowledged(ctx, in, accountID, func(ctx context.Context, eniID, subnetID string) error {
		if v.beforeAck != nil {
			v.beforeAck(ctx, eniID)
		}
		if v.ackID != nil {
			eniID = *v.ackID
		}
		return ack(ctx, eniID, subnetID)
	})
	if err == nil && v.replyID != "" {
		ni := *out.NetworkInterface
		ni.NetworkInterfaceId = aws.String(v.replyID)
		out = &ec2.CreateNetworkInterfaceOutput{NetworkInterface: &ni}
	}
	return out, err
}

func endpointRecord(t *testing.T, s *Service) EndpointRecord {
	t.Helper()
	got, found, err := s.store.get(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	require.True(t, found, "the claim is kept")
	return got
}

func assertNothingAfterENI(t *testing.T, h *launchHarness) {
	t.Helper()
	assert.Empty(t, h.volumes.created, "no weights volume is allocated")
	assert.Zero(t, h.launcher.launchCount.Load(), "no VM is dispatched")
}

// A claim superseded before acknowledgment refuses the ID, so VPC makes no
// effects and the newer record is left as it is.
func TestEnsure_StaleClaimAcknowledgmentMakesNoENI(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	var s *Service
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	vpc := &ackHookVPC{fakeVPC: h.vpc, beforeAck: func(ctx context.Context, _ string) {
		rec, rev, _, err := s.store.getRevision(ctx, key)
		assert.NoError(t, err)
		rec.Generation = 99
		_, err = s.store.CompareAndSet(ctx, key, &rec, rev)
		assert.NoError(t, err)
	}}
	s, _ = newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.VPC = vpc })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	got := endpointRecord(t, s)
	assert.EqualValues(t, 99, got.Generation, "the newer record is not overwritten or removed")
	assert.Nil(t, got.PendingENI)
	assert.Empty(t, h.vpc.acked, "the refused acknowledgment allocates nothing")
	assert.Empty(t, servingENIs(h))
	assertNothingAfterENI(t, h)
}

// An empty acknowledged ID is refused before the claim records it.
func TestEnsure_EmptyAcknowledgedIDRevertsToAbsent(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	empty := ""
	vpc := &ackHookVPC{fakeVPC: h.vpc, ackID: &empty}
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.VPC = vpc })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
	assert.Empty(t, servingENIs(h))
	assertNothingAfterENI(t, h)
}

// A reply that names another ID does not confirm the acknowledged one.
func TestEnsure_MismatchedReplyKeepsPendingENI(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	vpc := &ackHookVPC{fakeVPC: h.vpc, replyID: "eni-999"}
	s, _ := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.VPC = vpc })

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	got := endpointRecord(t, s)
	require.NotNil(t, got.PendingENI)
	assert.Equal(t, "eni-2", got.PendingENI.ID)
	assert.Empty(t, got.ENIID)
	assert.Empty(t, h.vpc.deleted)
	assertNothingAfterENI(t, h)
}

// A reopened service returns the unresolved claim and allocates nothing new.
func TestEnsure_LostENIReplySurvivesReopen(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	vpc := &lostReplyVPC{fakeVPC: h.vpc, lose: true}
	s, nc := newServiceWithTransport(t, h, &stubRoundTripper{statusCode: http.StatusOK}, nil,
		func(d *LaunchDeps) { d.VPC = vpc })
	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	reopened := newServiceOn(nc, h)
	out, err := reopened.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	reopened.WaitLaunches()

	assert.Equal(t, StateStarting, out.Endpoint.State)
	require.NotNil(t, out.Endpoint.PendingENI)
	assert.Equal(t, "eni-2", out.Endpoint.PendingENI.ID)
	assert.Len(t, servingENIs(h), 1)
	assert.Len(t, h.vpc.acked, 1, "no second acknowledgment")
	assertNothingAfterENI(t, h)
}

// A proven no-allocation refusal releases the claim, so a retry can succeed.
func TestEnsure_FullSubnetRefusalAllowsRetry(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.vpc.refuseAllocation = errors.New("subnet exhausted")
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
	assert.Len(t, h.vpc.acked, 1)
	assert.Empty(t, servingENIs(h))
	assertNothingAfterENI(t, h)

	h.vpc.mu.Lock()
	h.vpc.refuseAllocation = nil
	h.vpc.mu.Unlock()
	_, err = s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	got := endpointRecord(t, s)
	assert.Equal(t, StateReady, got.State)
	enis := servingENIs(h)
	require.Len(t, enis, 1)
	assert.Equal(t, enis[0], got.ENIID)
	assert.Nil(t, got.PendingENI)
}

// A failure after the ENI is confirmed keeps the existing rollback, which
// releases the claim.
func TestEnsure_RollbackAfterConfirmedENIReleasesClaim(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.volumes.failCreate = errors.New("clone failed")
	s, _ := newTestService(t, h, http.StatusOK, sufficientGPU())

	_, err := s.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	s.WaitLaunches()

	desc, err := s.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, desc.Endpoint.State)
	assert.Equal(t, []string{"eni-2"}, h.vpc.deleted)
}
