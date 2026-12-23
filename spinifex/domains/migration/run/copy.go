package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	awsv1 "github.com/aws/aws-sdk-go/aws"
	ec2v1 "github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/smithy-go"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/datacopy"
)

// TagVolumeKey names the address of the plan that a target volume is for.
const TagVolumeKey = "spinifex-migration-volume"

// copyAll copies the buckets and the volumes of the claimed migration. Every
// copy runs to its end or its error, and the errors are joined.
func (t *task) copyAll() error {
	m := t.snapshot()
	errs := make([]error, len(m.Volumes)+len(m.Buckets))
	var wg sync.WaitGroup
	for i := range m.Buckets {
		wg.Go(func() { errs[i] = t.copyBucket(i) })
	}
	for i := range m.Volumes {
		wg.Go(func() { errs[len(m.Buckets)+i] = t.copyVolume(i) })
	}
	wg.Wait()
	if err := t.flush(); err != nil && !errors.Is(err, errDeleteStop) {
		return err
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	return nil
}

func (t *task) setVol(i int, fn func(*VolumeCopy)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn(&t.m.Volumes[i])
	t.m.setCopyProgress()
}

// setVolDurable changes a volume and writes the record before it returns.
func (t *task) setVolDurable(i int, fn func(*VolumeCopy)) error {
	t.setVol(i, fn)
	return t.flush()
}

func (t *task) vol(i int) VolumeCopy {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.Volumes[i]
}

func (t *task) setBucket(i int, fn func(*BucketCopy)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn(&t.m.Buckets[i])
	t.m.setCopyProgress()
}

func (t *task) bucket(i int) BucketCopy {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.Buckets[i]
}

// retain keeps a volume as it is, still creating, and says why. The copy of
// the migration then fails.
func (t *task) retain(i int, format string, args ...any) error {
	reason := fmt.Sprintf(format, args...)
	t.setVol(i, func(v *VolumeCopy) { v.Step, v.Status, v.Reason, v.Error = StepRetained, StatusFailed, reason, reason })
	_ = t.flush()
	return fmt.Errorf("volume %s is retained: %s", t.vol(i).SourceVolumeID, reason)
}

// CloseRecordTimeout bounds the write that records a confirmed export close.
// A daemon stop waits for it, so the daemon stop budget includes it.
const CloseRecordTimeout = 10 * time.Second

// clearExportOpen records the confirmed close of the holder's own export. A
// delete request that came during the close does not stop it. A close that is
// not recorded retains the volume with its export open.
func (t *task) clearExportOpen(i int) error { return t.recordClose(i, t.node) }

// recordClose records that node confirmed the close of the volume's export,
// while this task holds the claim and the record names that node and target.
func (t *task) recordClose(i int, node string) error {
	src, target := t.vol(i).SourceVolumeID, t.vol(i).TargetVolumeID
	err := func() error {
		// A daemon stop must not lose a close the node confirmed.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.base), CloseRecordTimeout)
		defer cancel()
		t.wmu.Lock()
		defer t.wmu.Unlock()
		_, err := t.e.Store.UpdateMigration(ctx, t.accountID, t.id, func(cur *Migration) error {
			if !cur.holds(t.node, t.epoch) {
				return errLostClaim
			}
			for k := range cur.Volumes {
				if v := &cur.Volumes[k]; v.SourceVolumeID == src {
					if v.ExportNode != node || v.TargetVolumeID != target {
						return fmt.Errorf("the record names export node %q and target %q for volume %s", v.ExportNode, v.TargetVolumeID, src)
					}
					v.ExportOpen, v.PublishDone = false, false
					return nil
				}
			}
			return fmt.Errorf("the record has no volume %s", src)
		})
		if err == nil {
			t.setVol(i, func(v *VolumeCopy) { v.ExportOpen, v.PublishDone = false, false })
		}
		return err
	}()
	if err != nil {
		return t.retainOpen(i, "the close of the export was not recorded: %v", err)
	}
	return nil
}

// retainOpen retains a volume whose export a node did not confirm closed.
func (t *task) retainOpen(i int, format string, args ...any) error {
	t.setVol(i, func(v *VolumeCopy) { v.ExportOpen = true })
	return t.retain(i, format, args...)
}

// copyVolume takes a volume from its step to done. A resumed volume starts at
// the step the record shows.
func (t *task) copyVolume(i int) (err error) {
	held := false
	defer func() {
		if held {
			<-t.e.slots
		}
		if err == nil {
			return
		}
		src := t.vol(i).SourceVolumeID
		t.setVol(i, func(v *VolumeCopy) {
			if v.Step != StepRetained {
				v.Status, v.Error = StatusFailed, err.Error()
			}
		})
		err = fmt.Errorf("volume %s: %w", src, err)
	}()
	acquire := func() error {
		if held {
			return nil
		}
		select {
		case t.e.slots <- struct{}{}:
			held = true
			return nil
		case <-t.ctx.Done():
			return context.Cause(t.ctx)
		}
	}
	for {
		switch step := t.vol(i).Step; step {
		case StepDone:
			return nil
		case StepRetained:
			return fmt.Errorf("retained: %s", t.vol(i).Reason)
		case "", StepPending:
			if err := t.setVolDurable(i, func(v *VolumeCopy) { v.Step, v.Status = StepSnapshot, StatusRunning }); err != nil {
				return err
			}
		case StepSnapshot:
			if err := t.sourceSnapshot(i); err != nil {
				return err
			}
			if err := acquire(); err != nil {
				return err
			}
			if err := t.createTarget(i); err != nil {
				return err
			}
		case StepWriting:
			if err := acquire(); err != nil {
				return err
			}
			if err := t.writeVolume(i); err != nil {
				return err
			}
		case StepReleased, StepImaged:
			if err := t.finishVolume(i); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown copy step %q", step)
		}
	}
}

// sourceSnapshot makes the AWS snapshot, or finds the one that an earlier
// holder recorded, and waits until it is complete.
func (t *task) sourceSnapshot(i int) error {
	v := t.vol(i)
	snapID := v.SourceSnapshotID
	if snapID != "" {
		ok, err := t.snapshotExists(t.src.EC2, snapID)
		if err != nil {
			return err
		}
		if !ok {
			// No target exists at this step, so a new snapshot is safe.
			snapID = ""
		}
	}
	if snapID == "" {
		if err := t.guard(); err != nil {
			return err
		}
		snap, err := t.src.EC2.CreateSnapshot(t.ctx, &ec2.CreateSnapshotInput{
			VolumeId:    aws.String(v.SourceVolumeID),
			Description: aws.String("Spinifex migration " + t.id + " " + v.Address),
			TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeSnapshot,
				Tags: []ec2types.Tag{{Key: aws.String(TagKey), Value: aws.String(t.rec.ConnectionID)},
					{Key: aws.String("spinifex-migration-id"), Value: aws.String(t.id)}}}},
		})
		if err != nil {
			return fmt.Errorf("create AWS snapshot: %w", err)
		}
		snapID = aws.ToString(snap.SnapshotId)
		if err := t.setVolDurable(i, func(v *VolumeCopy) { v.SourceSnapshotID = snapID }); err != nil {
			return err
		}
	}
	if err := ec2.NewSnapshotCompletedWaiter(t.src.EC2, fastPoll).Wait(t.ctx, &ec2.DescribeSnapshotsInput{SnapshotIds: []string{snapID}}, snapshotWait); err != nil {
		return fmt.Errorf("wait for AWS snapshot %s: %w", snapID, err)
	}
	return nil
}

func (t *task) snapshotExists(c SourceEC2, id string) (bool, error) {
	_, err := c.DescribeSnapshots(t.ctx, &ec2.DescribeSnapshotsInput{SnapshotIds: []string{id}})
	if err == nil {
		return true, nil
	}
	if ae, ok := errors.AsType[smithy.APIError](err); ok && strings.HasPrefix(ae.ErrorCode(), "InvalidSnapshot.NotFound") {
		return false, nil
	}
	return false, fmt.Errorf("check snapshot %s: %w", id, err)
}

func (t *task) volumeTags(v VolumeCopy) []ec2types.Tag {
	return []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String(v.Name)},
		{Key: aws.String(TagKey), Value: aws.String(t.id)},
		{Key: aws.String(TagVolumeKey), Value: aws.String(v.Address)},
		{Key: aws.String("source-volume"), Value: aws.String(v.SourceVolumeID)}}
}

// createTarget makes the Spinifex volume. The job's session, the caller's or
// the passed role's, must be allowed to create it and the quota must have
// room, which the dry run and the quota check prove before any volume exists.
func (t *task) createTarget(i int) error {
	v := t.vol(i)
	tags := t.volumeTags(v)
	if err := t.guard(); err != nil {
		return err
	}
	_, err := t.dst.EC2.CreateVolume(t.ctx, &ec2.CreateVolumeInput{DryRun: aws.Bool(true), AvailabilityZone: aws.String(v.AZ),
		Size: aws.Int32(v.SizeGiB), VolumeType: ec2types.VolumeTypeGp3,
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeVolume, Tags: tags}}})
	if ae, ok := errors.AsType[smithy.APIError](err); !ok || ae.ErrorCode() != "DryRunOperation" {
		if err == nil {
			err = errors.New("the dry run was not recognised")
		}
		return fmt.Errorf("the caller may not create the volume: %w", err)
	}
	if err := t.e.Quota.EnforceVolumeCreate(t.ctx, t.accountID, int(v.SizeGiB)); err != nil {
		return fmt.Errorf("volume quota: %w", err)
	}
	if err := t.guard(); err != nil {
		return err
	}
	v1tags := make([]*ec2v1.Tag, 0, len(tags))
	for _, tg := range tags {
		v1tags = append(v1tags, &ec2v1.Tag{Key: awsv1.String(aws.ToString(tg.Key)), Value: awsv1.String(aws.ToString(tg.Value))})
	}
	vol, err := t.e.Volumes.CreateVolumeForPreparation(t.ctx, &ec2v1.CreateVolumeInput{
		AvailabilityZone: awsv1.String(v.AZ), Size: awsv1.Int64(int64(v.SizeGiB)), VolumeType: awsv1.String("gp3"),
		TagSpecifications: []*ec2v1.TagSpecification{{ResourceType: awsv1.String("volume"), Tags: v1tags}},
	}, t.accountID)
	if err != nil {
		return fmt.Errorf("create Spinifex volume: %w", err)
	}
	volumeID := awsv1.StringValue(vol.VolumeId)
	if volumeID == "" {
		return errors.New("create Spinifex volume: no volume ID")
	}
	if state := awsv1.StringValue(vol.State); state != "creating" {
		_ = t.setVolDurable(i, func(v *VolumeCopy) { v.TargetVolumeID = volumeID })
		return t.retain(i, "new volume %s is %q, not creating; not writing it", volumeID, state)
	}
	return t.setVolDurable(i, func(v *VolumeCopy) { v.TargetVolumeID, v.Step = volumeID, StepWriting })
}

// writeVolume writes the volume from block 0 and releases it. A volume that an
// earlier holder began is checked first, and its old export is closed.
func (t *task) writeVolume(i int) error {
	v := t.vol(i)
	if v.TargetVolumeID == "" {
		return errors.New("the record has no target volume")
	}
	state, tagged, err := t.targetState(v)
	if err != nil {
		return err
	}
	switch {
	case state == "available" && tagged:
		// The release committed and the record write after it did not.
		return t.setVolDurable(i, func(v *VolumeCopy) { v.Step = StepReleased })
	case state != "creating":
		return t.retain(i, "target volume %s is %q, not creating", v.TargetVolumeID, state)
	case !tagged:
		return t.retain(i, "target volume %s does not carry both creator tags", v.TargetVolumeID)
	}
	ok, err := t.snapshotExists(t.src.EC2, v.SourceSnapshotID)
	if err != nil {
		return err
	}
	if !ok {
		return t.retain(i, "source snapshot %s is gone from AWS; the volume cannot be rewritten", v.SourceSnapshotID)
	}
	if v.ExportOpen && !v.PublishDone {
		return t.retainOpen(i, "node %s gave no answer to the publish of volume %s, so the export cannot be closed safely", v.ExportNode, v.TargetVolumeID)
	}
	// A close that the record shows is not asked for again: a node with no
	// export of the volume gives no proof of a close.
	if v.ExportOpen {
		if err := t.closeExport(v, v.ExportNode); err != nil {
			return t.retainOpen(i, "node %s did not confirm that it closed the export: %v", v.ExportNode, err)
		}
		if err := t.recordClose(i, v.ExportNode); err != nil {
			return err
		}
	}
	if err := t.roleFresh(); err != nil {
		return err
	}
	// The flag is durable before the publish, and clears only when a node confirms the close.
	if err := t.setVolDurable(i, func(v *VolumeCopy) { v.ExportNode, v.ExportOpen, v.PublishDone = t.node, true, false }); err != nil {
		// Nothing was published, so no export is open.
		t.setVol(i, func(v *VolumeCopy) { v.ExportNode, v.ExportOpen, v.PublishDone = "", false, false })
		return err
	}
	if err := t.writeBlocks(i, v); err != nil {
		return err
	}
	if err := t.guard(); err != nil {
		return err
	}
	if err := t.e.Volumes.CompleteVolumePreparation(t.ctx, t.accountID, v.TargetVolumeID); err != nil {
		return t.retain(i, "release of volume %s failed: %v", v.TargetVolumeID, err)
	}
	return t.setVolDurable(i, func(v *VolumeCopy) { v.Step = StepReleased })
}

// closeExport unpublishes the volume on node and waits for the answer. It
// ignores a cancelled copy, so a stop still closes what it opened.
func (t *task) closeExport(v VolumeCopy, node string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.ctx), 2*time.Minute)
	defer cancel()
	return t.e.Exports.Unpublish(ctx, t.accountID, v.TargetVolumeID, node)
}

// targetState reads the target volume and says whether it carries both creator tags.
func (t *task) targetState(v VolumeCopy) (state string, tagged bool, err error) {
	out, err := t.e.Volumes.DescribeVolumes(t.ctx, &ec2v1.DescribeVolumesInput{VolumeIds: []*string{awsv1.String(v.TargetVolumeID)}}, t.accountID)
	if err != nil {
		return "", false, fmt.Errorf("describe target volume %s: %w", v.TargetVolumeID, err)
	}
	if len(out.Volumes) != 1 {
		return "", false, fmt.Errorf("target volume %s not found", v.TargetVolumeID)
	}
	var mig, addr bool
	for _, tg := range out.Volumes[0].Tags {
		switch awsv1.StringValue(tg.Key) {
		case TagKey:
			mig = awsv1.StringValue(tg.Value) == t.id
		case TagVolumeKey:
			addr = awsv1.StringValue(tg.Value) == v.Address
		}
	}
	return awsv1.StringValue(out.Volumes[0].State), mig && addr, nil
}

// writeBlocks publishes the volume here, copies the blocks and closes the
// export. A volume whose export cannot be confirmed closed is retained.
func (t *task) writeBlocks(i int, v VolumeCopy) (err error) {
	uri, err := t.e.Exports.Publish(t.ctx, t.accountID, v.TargetVolumeID)
	if err != nil {
		if !errors.Is(err, ErrPublishUnusable) {
			// A failed or pending publish can still leave an export that opens after any close.
			return t.retainOpen(i, "node %s did not complete the publish, so the export may still open: %v", t.node, err)
		}
		t.setVol(i, func(v *VolumeCopy) { v.PublishDone = true })
		if uerr := t.closeExport(v, t.node); uerr != nil {
			return t.retainOpen(i, "the publish failed and the export is not confirmed closed: %v", err)
		}
		return errors.Join(fmt.Errorf("publish Spinifex volume %s: %w", v.TargetVolumeID, err), t.clearExportOpen(i))
	}
	closed := false
	defer func() {
		if closed {
			return
		}
		if uerr := t.closeExport(v, t.node); uerr != nil {
			err = errors.Join(err, t.retainOpen(i, "node %s did not confirm that it closed the export: %v", t.node, uerr))
			return
		}
		err = errors.Join(err, t.clearExportOpen(i))
	}()
	if err := t.setVolDurable(i, func(v *VolumeCopy) { v.PublishDone = true }); err != nil {
		return fmt.Errorf("record the publish of volume %s: %w", v.TargetVolumeID, err)
	}
	conn, err := t.e.Dial(t.ctx, uri)
	if err != nil {
		return fmt.Errorf("open Spinifex volume %s: %w", v.TargetVolumeID, err)
	}
	if g, ok := conn.(interface{ SetGate(func() error) }); ok {
		g.SetGate(t.guard)
	}
	start := time.Now()
	var pmu sync.Mutex
	last := time.Time{}
	st, err := datacopy.BlockCopy{Source: t.src.EBS, Target: &guardedBlocks{BlockTarget: conn, t: t}, Workers: copyWorkers, Attempts: 4,
		Progress: func(st datacopy.BlockStats) {
			pmu.Lock()
			defer pmu.Unlock()
			if time.Since(last) < 500*time.Millisecond && st.Done < st.Listed {
				return
			}
			last = time.Now()
			rate := float64(st.BytesDone) / (1 << 20) / max(time.Since(start).Seconds(), 0.001)
			t.setVol(i, func(v *VolumeCopy) {
				v.BlocksTotal, v.BlocksChecked, v.BlocksZero, v.BytesDone, v.MiBps = st.Listed, st.Done, st.ZeroSkipped, st.BytesDone, rate
			})
		}}.Run(t.ctx, v.SourceSnapshotID)
	t.setVol(i, func(v *VolumeCopy) {
		v.BlocksTotal, v.BlocksChecked, v.BlocksZero, v.BytesDone, v.MiBps = st.Listed, st.Done, st.ZeroSkipped, st.BytesDone, 0
	})
	if err != nil {
		err = fmt.Errorf("copy blocks: %w", err)
	}
	if ferr := conn.Close(); ferr != nil && err == nil {
		err = fmt.Errorf("close Spinifex volume %s: %w", v.TargetVolumeID, ferr)
	}
	if uerr := t.closeExport(v, t.node); uerr != nil {
		closed = true
		return errors.Join(err, t.retainOpen(i, "node %s did not confirm that it closed the export: %v", t.node, uerr))
	}
	closed = true
	return errors.Join(err, t.clearExportOpen(i))
}

// guardedBlocks stops a block write that the guard refuses.
type guardedBlocks struct {
	datacopy.BlockTarget

	t *task
	// mu makes the guard and the command one step, so no write starts after the guard refuses.
	mu sync.Mutex
}

func (g *guardedBlocks) WriteAt(p []byte, off int64) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.t.guard(); err != nil {
		return 0, err
	}
	return g.BlockTarget.WriteAt(p, off)
}

func (g *guardedBlocks) Flush() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.t.guard(); err != nil {
		return err
	}
	return g.BlockTarget.Flush()
}

// finishVolume makes the AMI of a root volume, or ends a data volume. It
// finds the root snapshot and the AMI of an earlier holder instead of
// making a second one.
func (t *task) finishVolume(i int) error {
	v := t.vol(i)
	if v.Root {
		if err := t.ensureImage(i, v); err != nil {
			return err
		}
	}
	return t.setVolDurable(i, func(v *VolumeCopy) { v.Step, v.Status = StepDone, StatusSucceeded })
}

func (t *task) ensureImage(i int, v VolumeCopy) error {
	tags := t.volumeTags(v)
	snapID := v.RootSnapshotID
	if snapID == "" {
		if err := t.guard(); err != nil {
			return err
		}
		sn, err := t.dst.EC2.CreateSnapshot(t.ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String(v.TargetVolumeID),
			Description:       aws.String("migrated root of " + v.InstanceName),
			TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeSnapshot, Tags: tags}}})
		if err != nil {
			return fmt.Errorf("snapshot Spinifex volume %s: %w", v.TargetVolumeID, err)
		}
		snapID = aws.ToString(sn.SnapshotId)
		if err := t.setVolDurable(i, func(v *VolumeCopy) { v.RootSnapshotID = snapID }); err != nil {
			return err
		}
	}
	if err := ec2.NewSnapshotCompletedWaiter(t.dst.EC2, fastPoll).Wait(t.ctx, &ec2.DescribeSnapshotsInput{SnapshotIds: []string{snapID}}, snapshotWait); err != nil {
		return fmt.Errorf("wait for Spinifex snapshot %s: %w", snapID, err)
	}
	name := imageName(v, t.id)
	imageID := v.ImageID
	if imageID == "" {
		found, err := t.findImage(name, snapID)
		if err != nil {
			return err
		}
		imageID = found
	}
	if imageID == "" {
		if err := t.guard(); err != nil {
			return err
		}
		device := v.Device
		if device == "" {
			device = "/dev/sda1"
		}
		arch := ec2types.ArchitectureValuesX8664
		if v.Architecture == "arm64" {
			arch = ec2types.ArchitectureValuesArm64
		}
		in := &ec2.RegisterImageInput{Name: aws.String(name), Architecture: arch,
			RootDeviceName: aws.String(device), VirtualizationType: aws.String("hvm"), EnaSupport: aws.Bool(true),
			Description: aws.String("Root volume of " + v.InstanceName + " copied from AWS"),
			BlockDeviceMappings: []ec2types.BlockDeviceMapping{{DeviceName: aws.String(device), Ebs: &ec2types.EbsBlockDevice{
				SnapshotId: aws.String(snapID), VolumeSize: aws.Int32(v.SizeGiB), VolumeType: ec2types.VolumeTypeGp3,
				DeleteOnTermination: aws.Bool(!v.KeepOnTermination)}}}}
		// A UEFI-only disk does not boot under BIOS, which is the default.
		if v.BootMode == string(ec2types.BootModeValuesUefi) {
			in.BootMode = ec2types.BootModeValuesUefi
		}
		im, err := t.dst.EC2.RegisterImage(t.ctx, in)
		if err != nil {
			return fmt.Errorf("register AMI from %s: %w", snapID, err)
		}
		imageID = aws.ToString(im.ImageId)
	}
	return t.setVolDurable(i, func(v *VolumeCopy) { v.ImageID, v.ImageName, v.Step = imageID, name, StepImaged })
}

// imageName names the image of a root volume from the source instance, so two
// instances with one display name get two names. It stays under the 128
// characters that RegisterImage allows.
func imageName(v VolumeCopy, migrationID string) string {
	who := v.InstanceID
	if who == "" {
		who = v.Address
	}
	name := sanitizeName(who) + "-root-" + migrationID
	if len(name) > 128 {
		name = name[len(name)-128:]
	}
	return name
}

// findImage returns the ID of the image of this account with name whose root
// disk is snapshot snapID, if any.
func (t *task) findImage(name, snapID string) (string, error) {
	out, err := t.dst.EC2.DescribeImages(t.ctx, &ec2.DescribeImagesInput{
		Owners:  []string{"self"},
		Filters: []ec2types.Filter{{Name: aws.String("name"), Values: []string{name}}}})
	if err != nil {
		return "", fmt.Errorf("look for AMI %s: %w", name, err)
	}
	for _, im := range out.Images {
		if aws.ToString(im.Name) != name {
			continue
		}
		for _, bd := range im.BlockDeviceMappings {
			if bd.Ebs != nil && aws.ToString(bd.DeviceName) == aws.ToString(im.RootDeviceName) && aws.ToString(bd.Ebs.SnapshotId) == snapID {
				return aws.ToString(im.ImageId), nil
			}
		}
	}
	return "", nil
}

// copyBucket creates the Spinifex bucket and copies every object into it. A
// bucket that an earlier holder began is failed at the claim and not replayed.
func (t *task) copyBucket(i int) (err error) {
	b := t.bucket(i)
	switch b.Status {
	case StatusSucceeded:
		return nil
	case StatusFailed:
		return fmt.Errorf("bucket %s: %s", b.SourceBucket, b.Error)
	}
	defer func() {
		if err != nil {
			t.setBucket(i, func(b *BucketCopy) { b.Status, b.Error = StatusFailed, err.Error() })
			err = fmt.Errorf("bucket %s: %w", b.SourceBucket, err)
		}
	}()
	t.setBucket(i, func(b *BucketCopy) { b.Status = StatusRunning })
	if err := t.flush(); err != nil {
		return err
	}
	if err := t.guard(); err != nil {
		return err
	}
	_, err = t.dst.S3.CreateBucket(t.ctx, &s3.CreateBucketInput{Bucket: aws.String(b.TargetBucket),
		CreateBucketConfiguration: &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraint(t.e.region())}})
	if err != nil {
		if ae, ok := errors.AsType[smithy.APIError](err); ok && (ae.ErrorCode() == "BucketAlreadyOwnedByYou" || ae.ErrorCode() == "BucketAlreadyExists") {
			return fmt.Errorf("the Spinifex bucket %s exists already; delete it or choose another account", b.TargetBucket)
		}
		return fmt.Errorf("create Spinifex bucket: %w", err)
	}
	if err := t.setBucketDurable(i, func(b *BucketCopy) { b.Created = true }); err != nil {
		return err
	}
	loc := t.bucketLocation(b.SourceBucket)
	var mu sync.Mutex
	last := time.Time{}
	st, err := datacopy.ObjectCopy{Source: t.src.S3(loc), Target: guardedObjects{ObjectTarget: t.dst.S3, t: t}, Workers: objectWorkers,
		Progress: func(st datacopy.ObjectStats) {
			mu.Lock()
			defer mu.Unlock()
			if time.Since(last) < 500*time.Millisecond && st.Done < st.Objects {
				return
			}
			last = time.Now()
			t.setBucket(i, func(b *BucketCopy) {
				b.ObjectsTotal, b.ObjectsCopied, b.BytesCopied = st.Objects, st.Done, st.BytesDone
			})
		}}.Run(t.ctx, b.SourceBucket, b.TargetBucket)
	t.setBucket(i, func(b *BucketCopy) {
		b.ObjectsTotal, b.ObjectsCopied, b.BytesCopied, b.TagsNotCopied = st.Objects, st.Done, st.BytesDone, st.TagsNotCopied
	})
	if err != nil {
		if errors.Is(err, datacopy.ErrConditionalUnsupported) {
			return fmt.Errorf("%w; the bucket keeps the objects copied so far", err)
		}
		return err
	}
	t.addDifferences(b.TargetBucket, st)
	t.setBucket(i, func(b *BucketCopy) { b.Status = StatusSucceeded })
	return nil
}

func (t *task) setBucketDurable(i int, fn func(*BucketCopy)) error {
	t.setBucket(i, fn)
	return t.flush()
}

// bucketLocation reads the AWS region of a source bucket from the assessment.
func (t *task) bucketLocation(bucket string) string {
	a, err := t.e.Store.GetAssessment(t.ctx, t.accountID, t.snapshot().AssessmentID)
	if err != nil || a.Map == nil {
		return ""
	}
	if r := a.Map.ByID()[bucket]; r != nil && r.Bucket != nil {
		return r.Bucket.Location
	}
	return ""
}

// addDifferences records what the object pass did not copy as it was.
func (t *task) addDifferences(bucket string, st datacopy.ObjectStats) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st.TagsNotCopied > 0 {
		t.m.Differences = append(t.m.Differences, fmt.Sprintf("s3_bucket %s: %d object tag sets not copied, Spinifex does not store object tags", bucket, st.TagsNotCopied))
	}
	for _, n := range st.Notes {
		t.m.Differences = append(t.m.Differences, fmt.Sprintf("s3_bucket %s: %s", bucket, n))
	}
	if st.Conflicts > 0 {
		t.m.Differences = append(t.m.Differences, fmt.Sprintf("s3_bucket %s: %d objects not copied because another writer made the key first", bucket, st.Conflicts))
	}
	if st.TooLarge > 0 {
		t.m.Differences = append(t.m.Differences, fmt.Sprintf("s3_bucket %s: %d objects above 5 GiB not copied; copy them with the customer-run copy", bucket, st.TooLarge))
	}
}

// guardedObjects stops an object write that the guard refuses.
type guardedObjects struct {
	datacopy.ObjectTarget

	t *task
}

func (g guardedObjects) PutObject(ctx context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if err := g.t.guard(); err != nil {
		return nil, err
	}
	return g.ObjectTarget.PutObject(ctx, in, optFns...)
}

func (g guardedObjects) PutObjectTagging(ctx context.Context, in *s3.PutObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error) {
	if err := g.t.guard(); err != nil {
		return nil, err
	}
	return g.ObjectTarget.PutObjectTagging(ctx, in, optFns...)
}
