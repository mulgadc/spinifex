//go:build e2e

package single

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"regexp"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

// ebsBucket is the reserved bucket that holds every Viperblock volume prefix.
const ebsBucket = "predastore"

// restoredEpochGap puts the restored head far above any lease revision this
// cluster has issued, as a backup from an older cluster's longer history is.
const restoredEpochGap = 1_000_000_000

var mapHeadKey = regexp.MustCompile(`/map/head\.(\d{20})\.(\d{20})$`)

// runRestoredVolumeAttach restores a volume whose map heads carry epochs that
// this cluster's lease stream has not reached, which is what a backup from a
// destroyed cluster is to a rebuilt one, then attaches it and starts the
// instance. The restored volume must open.
func runRestoredVolumeAttach(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Single — Restored Volume With Epochs Above the Lease Revision")

	inst, _ := needInstance(t, fix)
	instanceID := aws.StringValue(inst.InstanceId)
	az := needAZ(t, fix)

	harness.Step(t, "stop-instances %s (precondition)", instanceID)
	_, err := fix.AWS.EC2.StopInstances(&ec2.StopInstancesInput{InstanceIds: []*string{aws.String(instanceID)}})
	require.NoError(t, err, "stop-instances")
	harness.WaitForInstanceState(t, fix.AWS, instanceID, "stopped")
	t.Cleanup(func() {
		_, _ = fix.AWS.EC2.StartInstances(&ec2.StartInstancesInput{InstanceIds: []*string{aws.String(instanceID)}})
		harness.WaitForInstanceState(t, fix.AWS, instanceID, "running")
	})

	harness.Step(t, "create-volume size=1 az=%s", az)
	create, err := fix.AWS.EC2.CreateVolume(&ec2.CreateVolumeInput{Size: aws.Int64(1), AvailabilityZone: aws.String(az)})
	require.NoError(t, err, "create-volume")
	volID := aws.StringValue(create.VolumeId)
	harness.Detail(t, "restored_volume", volID)
	harness.RegisterVolumeTeardown(t, fix.AWS, volID)
	harness.WaitForVolumeState(t, fix.AWS, volID, "available")

	accessKey, secretKey := harness.SystemCredentials(t, fix.Env)
	cli, err := harness.PredastoreS3WithCreds(fix.Env.NodeIPs[0], accessKey, secretKey)
	require.NoError(t, err)

	harness.Step(t, "restore %s with a map head %d epochs above its newest", volID, restoredEpochGap)
	epoch, id, head := newestMapHead(t, cli, volID)
	restored := epoch + restoredEpochGap
	body := reframeMapHead(t, head, epoch, restored)
	key := fmt.Sprintf("%s/map/head.%020d.%020d", volID, restored, id)
	_, err = cli.PutObject(&s3.PutObjectInput{Bucket: aws.String(ebsBucket), Key: aws.String(key), Body: bytes.NewReader(body)})
	require.NoError(t, err, "put restored head %s", key)
	harness.Detail(t, "restored_head_epoch", strconv.FormatUint(restored, 10))

	// Load advances the lease stream above the restored epoch, so the volume opens.
	dir := t.TempDir()
	filters := []string{"--exclude", "*", "--include", "*/" + volID}
	harness.Step(t, "spx admin ebs dump and load %s", volID)
	t.Logf("dump:\n%s", harness.SpxRun(t, false, append([]string{"admin", "ebs", "dump", dir}, filters...)...))
	t.Logf("load:\n%s", harness.SpxRun(t, false, append([]string{"admin", "ebs", "load", dir}, filters...)...))

	harness.Step(t, "attach-volume %s -> %s (stopped)", volID, instanceID)
	harness.AttachVolumeWait(t, fix.AWS, volID, instanceID, "/dev/sdh")

	harness.Step(t, "start-instances %s with the restored volume attached", instanceID)
	_, err = fix.AWS.EC2.StartInstances(&ec2.StartInstancesInput{InstanceIds: []*string{aws.String(instanceID)}})
	require.NoError(t, err, "start-instances with restored volume %s (head epoch %d)", volID, restored)
	harness.WaitForInstanceState(t, fix.AWS, instanceID, "running")

	harness.Step(t, "stop-instances %s and detach %s", instanceID, volID)
	_, err = fix.AWS.EC2.StopInstances(&ec2.StopInstancesInput{InstanceIds: []*string{aws.String(instanceID)}})
	require.NoError(t, err, "stop-instances")
	harness.WaitForInstanceState(t, fix.AWS, instanceID, "stopped")
	harness.DetachVolumeWait(t, fix.AWS, volID)
}

// newestMapHead returns the epoch, id and body of the volume's newest map head.
func newestMapHead(t *testing.T, cli *s3.S3, volID string) (uint64, uint64, []byte) {
	t.Helper()
	out, err := cli.ListObjectsV2(&s3.ListObjectsV2Input{Bucket: aws.String(ebsBucket), Prefix: aws.String(volID + "/map/head.")})
	require.NoError(t, err, "list map heads of %s", volID)
	var keys []string
	for _, o := range out.Contents {
		if mapHeadKey.MatchString(aws.StringValue(o.Key)) {
			keys = append(keys, aws.StringValue(o.Key))
		}
	}
	require.NotEmpty(t, keys, "%s has no map head; is it a format-2 volume?", volID)
	sort.Strings(keys)
	newest := keys[len(keys)-1]
	m := mapHeadKey.FindStringSubmatch(newest)
	epoch, err := strconv.ParseUint(m[1], 10, 64)
	require.NoError(t, err)
	id, err := strconv.ParseUint(m[2], 10, 64)
	require.NoError(t, err)

	obj, err := cli.GetObject(&s3.GetObjectInput{Bucket: aws.String(ebsBucket), Key: aws.String(newest)})
	require.NoError(t, err, "get %s", newest)
	defer func() { _ = obj.Body.Close() }()
	body, err := io.ReadAll(obj.Body)
	require.NoError(t, err, "read %s", newest)
	return epoch, id, body
}

// reframeMapHead rewrites a map head's frame epoch and CRC32C, so the head is
// valid under a key at the new epoch. The frame layout is RFC3-2 "The frame".
func reframeMapHead(t *testing.T, frame []byte, from, to uint64) []byte {
	t.Helper()
	require.Greater(t, len(frame), 6+1+16+1+4, "map head too short")
	require.Equal(t, []byte("VBM2"), frame[:4], "map head magic")
	out := bytes.Clone(frame[:len(frame)-4])
	vlen, n := binary.Uvarint(out[6:])
	require.Positive(t, n, "map head volume name length")
	at := 6 + n + int(vlen)
	require.Equal(t, from, binary.BigEndian.Uint64(out[at:]), "map head frame epoch")
	binary.BigEndian.PutUint64(out[at:], to)
	return binary.BigEndian.AppendUint32(out, crc32.Checksum(out, crc32.MakeTable(crc32.Castagnoli)))
}

// ebsClobberLabel names the filesystem the clobber test writes its sentinel to.
const ebsClobberLabel = "e2eebsload"

// runEBSLoadRestoresClobberedVolume dumps a volume that carries a guest-written
// sentinel, overwrites the sentinel from the guest, loads the dump back over
// the same volume, and requires the guest to read the original sentinel again.
func runEBSLoadRestoresClobberedVolume(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Single — EBS Load Restores a Clobbered Volume")

	inst, _ := needInstance(t, fix)
	instanceID := aws.StringValue(inst.InstanceId)
	az := needAZ(t, fix)
	_, keyPath := harness.EnsureKeyPair(t, fix.Harness)

	harness.Step(t, "create-volume size=1 az=%s", az)
	create, err := fix.AWS.EC2.CreateVolume(&ec2.CreateVolumeInput{Size: aws.Int64(1), AvailabilityZone: aws.String(az)})
	require.NoError(t, err, "create-volume")
	volID := aws.StringValue(create.VolumeId)
	harness.Detail(t, "volume", volID)
	harness.RegisterVolumeTeardown(t, fix.AWS, volID)
	harness.WaitForVolumeState(t, fix.AWS, volID, "available")

	tgt := resolveGuestSSHTarget(t, fix, instanceID, keyPath)
	attach := func() string {
		before := harness.GuestDiskSet(t, tgt)
		harness.AttachVolumeWait(t, fix.AWS, volID, instanceID, "/dev/sdh")
		return harness.WaitForNewGuestDisk(t, tgt, before, 60*time.Second)
	}

	harness.Step(t, "attach %s and write the original sentinel", volID)
	dev := attach()
	wantSha := harness.GuestFormatWriteSentinel(t, tgt, dev, ebsClobberLabel, 4)
	harness.Detail(t, "guest_dev", dev, "original_sha256", wantSha)
	harness.DetachVolumeWait(t, fix.AWS, volID)

	dir := t.TempDir()
	filters := []string{"--exclude", "*", "--include", "*/" + volID}
	harness.Step(t, "spx admin ebs dump %s", volID)
	t.Logf("dump:\n%s", harness.SpxRun(t, false, append([]string{"admin", "ebs", "dump", dir}, filters...)...))

	harness.Step(t, "attach %s and clobber the sentinel", volID)
	dev = attach()
	clobberSha := harness.GuestFormatWriteSentinel(t, tgt, dev, ebsClobberLabel, 4)
	harness.Detail(t, "guest_dev", dev, "clobber_sha256", clobberSha)
	require.NotEqual(t, wantSha, clobberSha, "clobber wrote the same bytes as the original")
	harness.DetachVolumeWait(t, fix.AWS, volID)

	harness.Step(t, "spx admin ebs load %s", volID)
	t.Logf("load:\n%s", harness.SpxRun(t, false, append([]string{"admin", "ebs", "load", dir}, filters...)...))

	harness.Step(t, "attach %s and read the sentinel back", volID)
	dev = attach()
	gotSha := harness.GuestReadSentinelSha(t, tgt, "/dev/"+dev, ebsClobberLabel)
	harness.Detail(t, "guest_dev", dev, "restored_sha256", gotSha)
	require.Equal(t, wantSha, gotSha, "load did not restore the dumped sentinel of %s", volID)
	harness.DetachVolumeWait(t, fix.AWS, volID)
}

// ebsLiveLabel names the filesystem the live dump test writes its sentinel to.
const ebsLiveLabel = "e2eebslive"

// runEBSDumpOfAnAttachedVolume dumps a volume while it is attached and the
// guest writes to it, then loads the dump over the volume and requires the
// guest to read the sentinel that was synced before the dump.
func runEBSDumpOfAnAttachedVolume(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Single — EBS Dump of an Attached Volume")

	inst, _ := needInstance(t, fix)
	instanceID := aws.StringValue(inst.InstanceId)
	az := needAZ(t, fix)
	_, keyPath := harness.EnsureKeyPair(t, fix.Harness)

	harness.Step(t, "create-volume size=1 az=%s", az)
	create, err := fix.AWS.EC2.CreateVolume(&ec2.CreateVolumeInput{Size: aws.Int64(1), AvailabilityZone: aws.String(az)})
	require.NoError(t, err, "create-volume")
	volID := aws.StringValue(create.VolumeId)
	harness.Detail(t, "volume", volID)
	harness.RegisterVolumeTeardown(t, fix.AWS, volID)
	harness.WaitForVolumeState(t, fix.AWS, volID, "available")

	tgt := resolveGuestSSHTarget(t, fix, instanceID, keyPath)
	attach := func() string {
		before := harness.GuestDiskSet(t, tgt)
		harness.AttachVolumeWait(t, fix.AWS, volID, instanceID, "/dev/sdh")
		return harness.WaitForNewGuestDisk(t, tgt, before, 60*time.Second)
	}
	accessKey, secretKey := harness.SystemCredentials(t, fix.Env)
	cli, err := harness.PredastoreS3WithCreds(fix.Env.NodeIPs[0], accessKey, secretKey)
	require.NoError(t, err)

	harness.Step(t, "attach %s, write and sync the sentinel", volID)
	dev := attach()
	wantSha := harness.GuestFormatWriteSentinel(t, tgt, dev, ebsLiveLabel, 4)
	synced, syncedID, _ := newestMapHead(t, cli, volID)
	harness.Detail(t, "guest_dev", dev, "sentinel_sha256", wantSha)

	// The writer stops at the end of a pass when the stop file exists, so no
	// write is open when the test unmounts.
	harness.Step(t, "keep the guest writing to another file")
	mnt := "/mnt/" + ebsLiveLabel
	stop, done := "/tmp/"+ebsLiveLabel+".stop", "/tmp/"+ebsLiveLabel+".done"
	out, err := harness.GuestExec(tgt, fmt.Sprintf("sudo rm -f %[3]s %[4]s && sudo mkdir -p %[1]s && sudo mount /dev/%[2]s %[1]s && "+
		"(sudo nohup sh -c 'while [ ! -e %[3]s ]; do dd if=/dev/urandom of=%[1]s/noise bs=1M count=8 conv=fsync status=none; done; touch %[4]s' >/dev/null 2>&1 &)",
		mnt, dev, stop, done))
	require.NoError(t, err, "start the guest writer: %s", out)

	// Drains are serial, so the second head committed after the sync holds it.
	harness.Step(t, "wait for the second map head after the sync")
	harness.EventuallyErr(t, func() error {
		if epoch, id, _ := newestMapHead(t, cli, volID); epoch > synced || id >= syncedID+2 {
			return nil
		}
		return fmt.Errorf("%s has no second head after %d.%d", volID, synced, syncedID)
	}, 3*time.Minute, 2*time.Second)

	dir := t.TempDir()
	filters := []string{"--exclude", "*", "--include", "*/" + volID}
	harness.Step(t, "spx admin ebs dump %s while it is attached", volID)
	t.Logf("dump:\n%s", harness.SpxRun(t, false, append([]string{"admin", "ebs", "dump", dir}, filters...)...))

	// The load must put the sentinel back, so a load that writes nothing fails.
	harness.Step(t, "stop the guest writer, overwrite the sentinel and detach %s", volID)
	out, err = harness.GuestExec(tgt, fmt.Sprintf("sudo touch %[1]s && for i in $(seq 120); do [ -e %[2]s ] && break; sleep 1; done && [ -e %[2]s ] && "+
		"sudo dd if=/dev/urandom of=%[3]s/%[4]s bs=1M count=4 conv=fsync status=none && sync && sudo umount %[3]s", stop, done, mnt, harness.GuestSentinelFile))
	require.NoError(t, err, "stop the guest writer and overwrite the sentinel: %s", out)
	changed := harness.GuestReadSentinelSha(t, tgt, "/dev/"+dev, ebsLiveLabel)
	require.NotEqual(t, wantSha, changed, "the sentinel of %s did not change before the load", volID)
	harness.DetachVolumeWait(t, fix.AWS, volID)
	harness.WaitForVolumeState(t, fix.AWS, volID, "available")

	harness.Step(t, "spx admin ebs load %s", volID)
	t.Logf("load:\n%s", harness.SpxRun(t, false, append([]string{"admin", "ebs", "load", dir}, filters...)...))

	harness.Step(t, "attach %s and read the sentinel back", volID)
	dev = attach()
	gotSha := harness.GuestReadSentinelSha(t, tgt, "/dev/"+dev, ebsLiveLabel)
	harness.Detail(t, "guest_dev", dev, "restored_sha256", gotSha)
	require.Equal(t, wantSha, gotSha, "the live dump of %s did not hold the synced sentinel", volID)
	harness.DetachVolumeWait(t, fix.AWS, volID)
}
