package daemon

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerProvider answers the unsealed-writes question from a fixed set, which
// stands in for the dirty markers that name this node.
type markerProvider struct {
	*ebsprovider.MemoryProvider
	held []string
	err  error
}

func (p *markerProvider) HoldsUnsealedWrites(_ context.Context, _ string, volumeIDs []string) ([]string, error) {
	if p.err != nil {
		return nil, p.err
	}
	var held []string
	for _, id := range volumeIDs {
		if slices.Contains(p.held, id) {
			held = append(held, id)
		}
	}
	return held, nil
}

// volumeFencedHere puts a running guest on this node, fences it the way a
// surrendered lease does, and waits for the fence teardown to finish.
func volumeFencedHere(t *testing.T, d *Daemon, id string, volumes ...string) *vm.VM {
	t.Helper()
	requests := make([]vm.EBSRequest, 0, len(volumes))
	for _, volume := range volumes {
		requests = append(requests, vm.EBSRequest{Name: volume})
	}
	instance := &vm.VM{
		ID: id, Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance:    &ec2.Instance{InstanceId: aws.String(id)},
		EBSRequests: vm.EBSRequests{Requests: requests},
	}
	d.vmMgr.Insert(instance)
	require.Equal(t, id, d.vmMgr.FenceVolume(t.Context(), volumes[0],
		"volume lease moved to unknown while this node had the volume open"))
	d.vmMgr.WaitForBackgroundWork()
	require.Equal(t, vm.StateError, d.vmMgr.Status(instance))
	return instance
}

// heartbeatsConfirmedFor makes the rejoin state show an unbroken run of
// acknowledged heartbeats of length run, ending at now.
func heartbeatsConfirmedFor(d *Daemon, now time.Time, run time.Duration) {
	d.rejoin.confirmedSince.Store(now.Add(-run).UnixNano())
	d.rejoin.confirmedAt.Store(now.UnixNano())
}

// The F6 sequence: a lease surrenders with no new owner, the fence stops the
// guest, and the store answers again. The record still names this node, every
// marker still names this node, so the guest restarts here.
func TestAVolumeFencedGuestRestartsWhenItsVolumesAreStillHeldHere(t *testing.T) {
	s := newRecoveryStore(t)
	d, _ := recoveryDaemon(t, s)
	id := "i-fenced"
	s.put(t, id, d.node, "")
	root := bootVolumeID(id)
	d.ebsProvider = &markerProvider{MemoryProvider: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}), held: []string{root}}
	volumeFencedHere(t, d, id, root)
	now := time.Now()
	heartbeatsConfirmedFor(d, now, time.Minute)

	_, relaunched := d.reconcileAssignments(now)

	assert.Equal(t, 1, relaunched, "a guest fenced with no new owner must run again once the store answers")
	assert.Equal(t, vm.StatePending, s.load(t, id).Status.Status, "the restart moves the record to pending under a CAS")
	d.vmMgr.WaitForBackgroundWork()
}
