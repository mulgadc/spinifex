package daemon

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verifies: Q-63 ("detach, reattach ... fence the previous attachment before
// another workload uses the interface"). A kept ENI hot-plugged into an earlier
// instance and then launched with this one must stay attached to this one.
func TestQ63_ReconcilerKeepsAKeptENIOnItsNextInstance(t *testing.T) {
	f, r := newReconcilerFixture(t)
	vpcSvc := f.daemon.vpcService

	// Hot-plugged into an earlier instance at slot 1; AttachNetworkInterface keeps the ENI on terminate.
	_, err := vpcSvc.AttachNetworkInterface(testAccountID, f.eniID, "i-earlier", 1)
	require.NoError(t, err)
	require.NoError(t, vpcSvc.UpdateENI(testAccountID, f.eniID, func(rec *ec2vpc.ENIRecord) {
		rec.AttachmentStatus = "attached"
		rec.HotPlugSlot = 1
		rec.AttachmentStateAt = time.Now().Add(-time.Hour)
	}))
	// Terminate keeps it (vm_adapters.go releaseAttachedENIs), then a launch takes it as its primary interface.
	require.NoError(t, vpcSvc.DetachENI(t.Context(), testAccountID, f.eniID))
	_, err = vpcSvc.AttachENI(testAccountID, f.eniID, f.vmInst.ID, 0)
	require.NoError(t, err)

	_, err = r.Sweep(t.Context())
	require.NoError(t, err)

	rec := eniStatus(t, f)
	assert.Equalf(t, f.vmInst.ID, rec.InstanceId,
		"Q-63: the reconciler detached a running instance's interface using the earlier attachment's hot-plug slot (eni.go DetachENI leaves AttachmentStatus and HotPlugSlot behind; fix: clear every attachment field in the detach write)")
	assert.Equal(t, "in-use", rec.Status)
}

// Verifies: Q-63. The reconciler reads the guest's devices before the ENI
// records, so an attach that finishes between the two reads looks attached with
// no device. It must wait, as it does for attaching and detaching.
func TestQ63_ReconcilerLeavesAFreshAttachAlone(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attached", 1, 0, false, false)

	_, err := r.Sweep(t.Context())
	require.NoError(t, err)

	rec := eniStatus(t, f)
	assert.Equalf(t, f.vmInst.ID, rec.InstanceId,
		"Q-63: the reconciler detached an attach that finished during its sweep (eni_reconciler.go reconcileENI row 2 has no age gate; fix: act only once the attached state is stale)")
	assert.Equal(t, "attached", rec.AttachmentStatus)
}

// movingInstanceIndex re-attaches the ENI to a live instance on the reaper's
// second listing, after the reaper has read its candidates.
type movingInstanceIndex struct {
	calls int
	move  func()
	live  []string
}

var _ instanceIndex = (*movingInstanceIndex)(nil)

func (m *movingInstanceIndex) ListInstanceRecords() ([]*vm.InstanceRecord, error) {
	m.calls++
	if m.calls == 2 {
		m.move()
	}
	return instanceRecords(m.live), nil
}

func (m *movingInstanceIndex) ListTerminatedInstanceRecords() ([]*vm.InstanceRecord, error) {
	return nil, nil
}

// Verifies: Q-63. The orphan reaper judges an ENI by the attachment it listed.
// When that attachment ends and the ENI moves to a live instance before the
// reaper acts, the reaper must leave the new attachment alone.
func TestQ63_OrphanReaperLeavesAnENIThatMovedToALiveInstance(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete on termination", true: "kept on termination"}[keep], func(t *testing.T) {
			t.Parallel()
			index := &movingInstanceIndex{live: []string{"i-somebody-else", "i-live"}}
			eip := &fakeEIPDisassociator{associated: map[string]bool{}}
			r, vpcSvc, eniID := staleReaperFixture(t, "i-gone", index, eip)
			require.NoError(t, vpcSvc.UpdateENI(reaperTestAccountID, eniID, func(rec *ec2vpc.ENIRecord) {
				rec.DeleteOnTermination = aws.Bool(!keep)
			}))
			index.move = func() {
				require.NoError(t, vpcSvc.DetachENI(t.Context(), reaperTestAccountID, eniID))
				_, err := vpcSvc.AttachENI(reaperTestAccountID, eniID, "i-live", 0)
				require.NoError(t, err)
			}

			require.NoError(t, sweepTwice(t, r))
			require.Equal(t, 2, index.calls)

			rec, err := vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
			require.NoErrorf(t, err,
				"Q-63: the orphan reaper deleted an interface attached to a live instance (eni_orphan_reaper.go reapStale acts on the listed record; fix: act only while the record holds the listed attachment)")
			assert.Equalf(t, "i-live", rec.InstanceId,
				"Q-63: the orphan reaper detached an interface from a live instance (eni_orphan_reaper.go detachStale acts on the listed record; fix: act only while the record holds the listed attachment)")
			assert.Empty(t, eip.calls, "the reaper took the EIP of an interface attached to a live instance")
		})
	}
}
