//go:build e2e

package single

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// volumeLeaseBucket is the KV bucket viperblock keeps one entry in for
	// each volume a node has open, keyed by the volume ID.
	volumeLeaseBucket = "VIPERBLOCK_VOLUME_LEASES"

	// fenceForgedOwner names no node, so the holder reads the entry as taken.
	fenceForgedOwner = "e2e-fence-forged-owner"

	// The fence shows stopped before its kill of QEMU ends, and a detach is
	// refused until the guest is gone. The kill is bounded at 10s.
	fencedDetachTimeout = 30 * time.Second
	fencedDetachPoll    = 500 * time.Millisecond

	// The holder renews every 10s and fences on the first refused renewal,
	// so a fence takes about one interval. The rest is margin.
	fenceObservedTimeout = 3 * time.Minute
)

// runFencedInstanceAPIParity fences a dedicated guest by moving its data
// volume's lease to another owner, then asserts what AWS does for a stopped
// instance: StopInstances is a stopped-to-stopped no-op, DetachVolume works.
func runFencedInstanceAPIParity(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Single — API parity on an instance a volume fence stopped")

	az := needAZ(t, fix)
	instType, _ := harness.DiscoverNanoInstanceType(t, fix.Harness)
	keyName, _ := harness.EnsureKeyPair(t, fix.Harness)
	amiID := needAMI(t, fix)
	vpc := harness.EnsureDefaultVPC(t, fix.Harness)

	harness.Step(t, "launch a dedicated guest; the fence stops it")
	instanceID := launchBaselineInstance(t, fix, amiID, instType, keyName, vpc.SubnetID, []string{vpc.SGID})
	harness.Detail(t, "instance", instanceID)

	harness.Step(t, "create and attach a data volume")
	createOut, err := fix.AWS.EC2.CreateVolume(&ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(az),
		Size:             aws.Int64(1),
	})
	require.NoError(t, err, "create-volume")
	volumeID := aws.StringValue(createOut.VolumeId)
	require.NotEmpty(t, volumeID, "CreateVolume returned an empty VolumeId")
	harness.Detail(t, "volume", volumeID)
	harness.RegisterVolumeTeardown(t, fix.AWS, volumeID)
	harness.WaitForVolumeState(t, fix.AWS, volumeID, "available", harness.WithPoll(500*time.Millisecond))
	harness.AttachVolumeWait(t, fix.AWS, volumeID, instanceID, "/dev/sdf")

	kv := volumeLeaseKV(t, fix)
	forgeVolumeLease(t, kv, volumeID)

	harness.Step(t, "wait for the node to fence %s", instanceID)
	fenced := waitForVolumeFence(t, fix, instanceID)
	harness.Detail(t, "state_reason", aws.StringValue(fenced.StateReason.Message))

	// The forged entry has done its work. Removing it lets the detach and the
	// teardown use the volume like any other.
	clearForgedVolumeLease(t, kv, volumeID)

	harness.Step(t, "stop-instances on the fenced instance is a stopped-to-stopped no-op")
	stopOut, err := fix.AWS.EC2.StopInstances(&ec2.StopInstancesInput{
		InstanceIds: []*string{aws.String(instanceID)},
	})
	// assert, not require: a stop failure must not hide the detach result below.
	if assert.NoError(t, err, "AWS answers StopInstances on a stopped instance with success, not IncorrectInstanceState") &&
		assert.Len(t, stopOut.StoppingInstances, 1, "one state change per instance") {
		change := stopOut.StoppingInstances[0]
		assert.Equal(t, "stopped", aws.StringValue(change.PreviousState.Name), "PreviousState")
		assert.Equal(t, int64(80), aws.Int64Value(change.PreviousState.Code), "PreviousState code")
		assert.Equal(t, "stopped", aws.StringValue(change.CurrentState.Name), "CurrentState")
		assert.Equal(t, int64(80), aws.Int64Value(change.CurrentState.Code), "CurrentState code")
	}

	after := describeSingletonInstance(t, fix, instanceID)
	assert.Equal(t, "stopped", aws.StringValue(after.State.Name), "the no-op stop must leave the instance stopped")
	require.NotNil(t, after.StateReason, "the no-op stop must keep the fence reason")
	assert.Equal(t, "Server.VolumeFenced", aws.StringValue(after.StateReason.Code),
		"the no-op stop must keep the fence reason, which keeps the guest out of automatic relaunch")

	harness.Step(t, "detach-volume %s from the fenced instance", volumeID)
	detachFencedVolume(t, fix, volumeID, instanceID)
	vol := harness.WaitForVolumeState(t, fix.AWS, volumeID, "available", harness.WithTimeout(2*time.Minute))
	assert.Empty(t, vol.Attachments, "a detached volume has no attachment")

	desc := describeSingletonInstance(t, fix, instanceID)
	for _, bdm := range desc.BlockDeviceMappings {
		if bdm.Ebs != nil {
			assert.NotEqualf(t, volumeID, aws.StringValue(bdm.Ebs.VolumeId),
				"%s still lists the detached volume %s", instanceID, volumeID)
		}
	}
}

// detachFencedVolume detaches volumeID, and retries only the refusal that the
// fence gives while it still kills the guest. Any other error fails at once.
func detachFencedVolume(t *testing.T, fix *Fixture, volumeID, instanceID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), fencedDetachTimeout)
	defer cancel()
	refusals := 0
	var lastRefusal error
	for {
		_, err := fix.AWS.EC2.DetachVolumeWithContext(ctx, &ec2.DetachVolumeInput{
			VolumeId:   aws.String(volumeID),
			InstanceId: aws.String(instanceID),
		})
		var aerr awserr.Error
		if errors.As(err, &aerr) && aerr.Code() == "IncorrectInstanceState" {
			refusals++
			lastRefusal = err
			select {
			case <-ctx.Done():
				err = fmt.Errorf("still refused after %s: %w", fencedDetachTimeout, err)
			case <-time.After(fencedDetachPoll):
				continue
			}
		} else if err != nil && ctx.Err() != nil && lastRefusal != nil {
			err = fmt.Errorf("%w (last refusal: %v)", err, lastRefusal)
		}
		harness.Detail(t, "detach_refusals", refusals)
		require.NoError(t, err, "AWS detaches a volume from a stopped instance; a fenced instance shows stopped")
		return
	}
}

// volumeLeaseKV opens the volume lease bucket on the cluster NATS.
func volumeLeaseKV(t *testing.T, fix *Fixture) jetstream.KeyValue {
	t.Helper()
	nc := harness.DialClusterNATS(t, fix.Env)
	js, err := jetstream.New(nc)
	require.NoError(t, err, "jetstream context")
	kv, err := js.KeyValue(t.Context(), volumeLeaseBucket)
	require.NoErrorf(t, err, "open KV bucket %s", volumeLeaseBucket)
	return kv
}

type forgedLeaseRecord struct {
	Owner      string    `json:"owner"`
	Generation uint64    `json:"generation"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// forgeVolumeLease writes another owner into the volume's lease entry. The
// holder's next renewal is refused, it reads the new owner, and it fences.
func forgeVolumeLease(t *testing.T, kv jetstream.KeyValue, volumeID string) {
	t.Helper()
	harness.Step(t, "move the lease of %s to an owner that is not this node", volumeID)
	entry, err := kv.Get(t.Context(), volumeID)
	require.NoErrorf(t, err, "the attached volume %s must hold a lease entry keyed by its ID", volumeID)

	var held forgedLeaseRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &held), "parse lease entry")
	harness.Detail(t, "lease_owner", held.Owner, "lease_generation", held.Generation)
	require.NotEqual(t, fenceForgedOwner, held.Owner, "the lease must start with the node that attached the volume")

	payload, err := json.Marshal(forgedLeaseRecord{
		Owner:      fenceForgedOwner,
		Generation: held.Generation + 1,
		AcquiredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = kv.Update(t.Context(), volumeID, payload, entry.Revision())
	require.NoErrorf(t, err, "forge the lease of %s", volumeID)

	t.Cleanup(func() { clearForgedVolumeLease(t, kv, volumeID) })
}

// clearForgedVolumeLease deletes the lease entry only while it still names the
// forged owner, so it never removes a lease a node took afterwards.
func clearForgedVolumeLease(t *testing.T, kv jetstream.KeyValue, volumeID string) {
	t.Helper()
	// Runs from t.Cleanup too, where t.Context() is already cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	entry, err := kv.Get(ctx, volumeID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return
	}
	if err != nil {
		t.Errorf("read the lease of %s to clear it: %v", volumeID, err)
		return
	}
	var rec forgedLeaseRecord
	if json.Unmarshal(entry.Value(), &rec) != nil || rec.Owner != fenceForgedOwner {
		return
	}
	if err := kv.Delete(ctx, volumeID, jetstream.LastRevision(entry.Revision())); err != nil {
		t.Errorf("clear the forged lease of %s: %v", volumeID, err)
	}
}

// waitForVolumeFence waits until the API shows the instance stopped with the
// fence reason, and returns that instance.
func waitForVolumeFence(t *testing.T, fix *Fixture, instanceID string) *ec2.Instance {
	t.Helper()
	var last *ec2.Instance
	harness.EventuallyErr(t, func() error {
		out, err := fix.AWS.EC2.DescribeInstances(&ec2.DescribeInstancesInput{
			InstanceIds: []*string{aws.String(instanceID)},
		})
		if err != nil {
			return fmt.Errorf("describe %s: %w", instanceID, err)
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return fmt.Errorf("%s not found", instanceID)
		}
		last = out.Reservations[0].Instances[0]
		state := aws.StringValue(last.State.Name)
		reason := ""
		if last.StateReason != nil {
			reason = aws.StringValue(last.StateReason.Code)
		}
		if state != "stopped" || reason != "Server.VolumeFenced" {
			return fmt.Errorf("%s state=%s reason=%q, want stopped with Server.VolumeFenced", instanceID, state, reason)
		}
		return nil
	}, fenceObservedTimeout, 3*time.Second)
	return last
}
