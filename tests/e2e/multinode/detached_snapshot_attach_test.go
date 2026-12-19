//go:build e2e

package multinode

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

// detachedSnapshotRounds bounds how often a snapshot can land on the node the
// next attach targets and hide a marker: each round misses with chance 1/nodes.
const detachedSnapshotRounds = 3

// runDetachedSnapshotThenCrossNodeAttach snapshots a detached volume and then
// attaches it to an instance on each node in turn (Q-129, Q-132). The snapshot
// is served by any node, so the rounds make a marker on the wrong node likely.
func runDetachedSnapshotThenCrossNodeAttach(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Multinode — Detached Snapshot Then Cross-Node Attach")

	az := needAZ(t, fix)
	trio := needInstanceTrio(t, fix)
	srcID, dstID, srcNode, dstNode := pickCrossNodePair(t, fix, trio)
	if srcID == "" {
		t.Skip("trio not spread across >=2 nodes; cannot test a cross-node attach")
	}
	harness.Detail(t, "src_instance", srcID, "src_node", srcNode, "dst_instance", dstID, "dst_node", dstNode)

	createOut, err := fix.AWS.EC2.CreateVolume(&ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(az),
		Size:             aws.Int64(1),
	})
	require.NoError(t, err, "create-volume")
	volID := aws.StringValue(createOut.VolumeId)
	harness.RegisterVolumeTeardown(t, fix.AWS, volID)
	harness.WaitForVolumeState(t, fix.AWS, volID, "available",
		harness.WithTimeout(60*time.Second), harness.WithPoll(2*time.Second))

	for round := range detachedSnapshotRounds {
		for _, instanceID := range []string{srcID, dstID} {
			harness.Step(t, "round %d: snapshot detached %s, then attach to %s", round, volID, instanceID)
			snap, err := fix.AWS.EC2.CreateSnapshot(&ec2.CreateSnapshotInput{VolumeId: aws.String(volID)})
			require.NoError(t, err, "create-snapshot of a detached volume")
			snapID := aws.StringValue(snap.SnapshotId)
			t.Cleanup(func() {
				_, _ = fix.AWS.EC2.DeleteSnapshot(&ec2.DeleteSnapshotInput{SnapshotId: aws.String(snapID)})
			})
			harness.WaitForSnapshotState(t, fix.AWS, snapID, ec2.SnapshotStateCompleted)

			harness.AttachVolumeWait(t, fix.AWS, volID, instanceID, "/dev/sdf")
			harness.DetachVolumeWait(t, fix.AWS, volID)
		}
	}
}
