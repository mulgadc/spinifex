package vpc

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newGuardTestENI(t *testing.T) (*VPCServiceImpl, string) {
	t.Helper()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")
	subnetID := createTestSubnet(t, svc, vpcID, "10.0.1.0/24")
	return svc, createTestENI(t, svc, subnetID)
}

// assertNoAttachment fails when any attachment or hot-plug field survives.
func assertNoAttachment(t *testing.T, rec ENIRecord) {
	t.Helper()
	assert.Equal(t, "available", rec.Status)
	assert.Empty(t, rec.InstanceId)
	assert.Empty(t, rec.AttachmentId)
	assert.Zero(t, rec.DeviceIndex)
	assert.True(t, rec.AttachTime.IsZero())
	assert.Empty(t, rec.AttachmentStatus)
	assert.Zero(t, rec.HotPlugSlot)
	assert.False(t, rec.DetachForce)
	assert.True(t, rec.AttachmentStateAt.IsZero())
}

// A detach that leaves the hot-plug state behind lets the reconciler judge the
// next attachment by the last one's slot.
func TestDetachENI_LeavesNoAttachmentField(t *testing.T) {
	t.Parallel()
	svc, eniID := newGuardTestENI(t)
	_, err := svc.AttachENIWithOwner(testAccountID, eniID, "i-one", 1, "999988887777")
	require.NoError(t, err)
	require.NoError(t, svc.UpdateENI(testAccountID, eniID, func(r *ENIRecord) {
		r.AttachmentStatus = "detaching"
		r.HotPlugSlot = 2
		r.DetachForce = true
		r.AttachmentStateAt = time.Now()
		r.LastAttachError = "earlier failure"
		r.DeleteOnTermination = aws.Bool(false)
	}))

	require.NoError(t, svc.DetachENI(context.Background(), testAccountID, eniID))

	rec, err := svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	assertNoAttachment(t, rec)
	assert.Equal(t, "earlier failure", rec.LastAttachError, "the detach keeps the last attach error")
	assert.Equal(t, "999988887777", rec.InstanceOwnerId)
	assert.False(t, aws.BoolValue(rec.DeleteOnTermination), "the detach keeps the owner's DeleteOnTermination choice")
}

// A record detached by older code still holds hot-plug state; the next attach
// must not inherit it.
func TestAttachENI_ClearsAnEarlierAttachmentsHotPlugState(t *testing.T) {
	t.Parallel()
	svc, eniID := newGuardTestENI(t)
	require.NoError(t, svc.UpdateENI(testAccountID, eniID, func(r *ENIRecord) {
		r.AttachmentStatus = "attached"
		r.HotPlugSlot = 3
		r.DetachForce = true
		r.AttachmentStateAt = time.Now().Add(-time.Hour)
	}))

	_, err := svc.AttachENI(testAccountID, eniID, "i-next", 0)
	require.NoError(t, err)

	rec, err := svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	assert.Equal(t, "in-use", rec.Status)
	assert.Empty(t, rec.AttachmentStatus)
	assert.Zero(t, rec.HotPlugSlot)
	assert.False(t, rec.DetachForce)
	assert.True(t, rec.AttachmentStateAt.IsZero())
}

// The customer attach is one write: no reader sees in-use without attaching,
// and the earlier attach's error goes with it.
func TestAttachNetworkInterface_WritesAttachingInTheAttachWrite(t *testing.T) {
	t.Parallel()
	svc, eniID := newGuardTestENI(t)
	require.NoError(t, svc.UpdateENI(testAccountID, eniID, func(r *ENIRecord) {
		r.LastAttachError = "rolled back"
	}))

	attachID, err := svc.AttachNetworkInterface(testAccountID, eniID, "i-hot", 1)
	require.NoError(t, err)

	rec, err := svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	assert.Equal(t, attachID, rec.AttachmentId)
	assert.Equal(t, "in-use", rec.Status)
	assert.Equal(t, "attaching", rec.AttachmentStatus)
	assert.False(t, rec.AttachmentStateAt.IsZero())
	assert.Empty(t, rec.LastAttachError)
}

func TestConditionalENIWrites_ApplyOnlyToTheAttachmentTheyName(t *testing.T) {
	t.Parallel()
	svc, eniID := newGuardTestENI(t)
	earlier, err := svc.AttachENI(testAccountID, eniID, "i-one", 0)
	require.NoError(t, err)
	require.NoError(t, svc.DetachENI(context.Background(), testAccountID, eniID))
	current, err := svc.AttachENI(testAccountID, eniID, "i-two", 0)
	require.NoError(t, err)
	listed, err := svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)

	applied, err := svc.UpdateENIIf(context.Background(), testAccountID, eniID, HoldsAttachment(earlier), func(r *ENIRecord) {
		r.AttachmentStatus = "attached"
	})
	require.NoError(t, err)
	assert.False(t, applied, "a write for an ended attachment must not touch the current one")

	detached, err := svc.DetachENIIf(context.Background(), testAccountID, eniID, HoldsAttachment(earlier))
	require.NoError(t, err)
	assert.False(t, detached)

	deleted, err := svc.DeleteENIIf(context.Background(), testAccountID, eniID, HoldsAttachment(earlier))
	require.NoError(t, err)
	assert.False(t, deleted)

	rec, err := svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	assert.Equal(t, current, rec.AttachmentId)
	assert.Equal(t, "i-two", rec.InstanceId)
	assert.Empty(t, rec.AttachmentStatus)

	// The listed record's state is what SameAttachment holds to.
	applied, err = svc.UpdateENIIf(context.Background(), testAccountID, eniID, SameAttachment(&listed), func(r *ENIRecord) {
		r.AttachmentStatus = "detaching"
	})
	require.NoError(t, err)
	assert.True(t, applied)
	detached, err = svc.DetachENIIf(context.Background(), testAccountID, eniID, SameAttachment(&listed))
	require.NoError(t, err)
	assert.False(t, detached, "the record moved from the listed state to detaching")

	detached, err = svc.DetachENIIf(context.Background(), testAccountID, eniID, HoldsAttachment(current))
	require.NoError(t, err)
	assert.True(t, detached)
	rec, err = svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	assertNoAttachment(t, rec)
}

// A delete tells an absent ENI from one that moved, so terminate can release
// the absent ENI's EIP and leave the moved one's.
func TestConditionalENIWrites_AbsentRecordIsNotApplied(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	always := func(*ENIRecord) bool { return true }

	applied, err := svc.DetachENIIf(context.Background(), testAccountID, "eni-00000000000000000", always)
	require.NoError(t, err)
	assert.False(t, applied)
	deleted, err := svc.DeleteENIIf(context.Background(), testAccountID, "eni-00000000000000000", always)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorInvalidNetworkInterfaceIDNotFound), "got %v", err)
	assert.False(t, deleted)
}

// A delete releases the interface's address only when it wins. A declined
// delete leaves a live interface, and its address must not go to another.
func TestDeleteENIIf_ReleasesTheAddressOnlyWhenItDeletes(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	eniID := createTestENI(t, svc, subnetID)
	attachID, err := svc.AttachENI(testAccountID, eniID, "i-one", 0)
	require.NoError(t, err)
	rec, err := svc.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	claimSameIP := func() error {
		_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
			SubnetId:         aws.String(subnetID),
			PrivateIpAddress: aws.String(rec.PrivateIpAddress),
		}, testAccountID)
		return err
	}

	deleted, err := svc.DeleteENIIf(context.Background(), testAccountID, eniID, HoldsAttachment("eni-attach-other"))
	require.NoError(t, err)
	require.False(t, deleted)
	require.Error(t, claimSameIP(), "a declined delete gave the live interface's address away")

	deleted, err = svc.DeleteENIIf(context.Background(), testAccountID, eniID, HoldsAttachment(attachID))
	require.NoError(t, err)
	require.True(t, deleted)
	require.NoError(t, claimSameIP(), "a delete must return the interface's address")
}
