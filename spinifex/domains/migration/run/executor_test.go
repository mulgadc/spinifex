package run

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/datacopy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

func (h *harness) volumeCopy(addr, src string, root bool, mutate ...func(*VolumeCopy)) VolumeCopy {
	v := VolumeCopy{CopyItem: generate.CopyItem{Address: addr, SourceVolumeID: src, SizeGiB: 1, Root: root, InstanceName: "web", AZ: testZone},
		Name: addr, Status: StatusRunning}
	for _, fn := range mutate {
		fn(&v)
	}
	return v
}

func ownerTags(addr string) map[string]string {
	return map[string]string{TagKey: testMigID, TagVolumeKey: addr}
}

func TestExecutorCopiesAWholeMigration(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	require.True(t, m.PlanStored)
	assert.Equal(t, 60, m.Progress)
	assert.Equal(t, StatusRunning, m.Status)
	require.Len(t, m.Volumes, 2)
	for _, v := range m.Volumes {
		assert.Equal(t, StepDone, v.Step)
		assert.Equal(t, "available", h.vols.state(v.TargetVolumeID))
		h.wantSourceContent(v.TargetVolumeID)
		assert.True(t, h.exp.logged("unpublish:"+v.TargetVolumeID+"@node-a"))
	}
	assert.NotEmpty(t, m.Volumes[0].ImageID)
	assert.Equal(t, 1, h.loc.registeredCount())
	require.NotNil(t, m.CopyResults)
	assert.Equal(t, int64(1), h.generated.Load())
}

func TestExecutorOnlyOneOfTwoClaims(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	var wg sync.WaitGroup
	for _, n := range []string{"node-a", "node-b"} {
		wg.Go(func() { h.executor(n).Scan(t.Context()) })
	}
	wg.Wait()
	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState)
	assert.Equal(t, int64(1), m.ClaimEpoch)
	assert.Equal(t, 2, h.vols.createdCount(), "one holder makes each volume once")
	assert.Len(t, m.Volumes, 2)
}

func TestTakeoverOfClaimedRecordWithNoPlanGeneratesIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request(func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch = CopyClaimed, "node-old", 1
		m.LeaseExpiresAt = h.clock.Now().UnixMilli()
	})
	h.expire()
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.True(t, m.PlanStored)
	assert.Equal(t, int64(2), m.ClaimEpoch)
	assert.Equal(t, int64(1), h.generated.Load())
}

func TestTakeoverOfCopyingRecordKeepsStoredPlan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.aws.snaps["snap-old"] = true
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.Equal(t, int64(0), h.generated.Load(), "a stored plan is not generated again")
	assert.Equal(t, int64(2), m.ClaimEpoch)
	assert.Len(t, m.Volumes, 1)
}

func TestResumeRewritesWritingVolumeFromBlockZero(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.aws.snaps["snap-old"] = true
	stale := h.exp.target("vol-old")
	for i := range stale.data {
		stale.data[i] = 0xEE
	}
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
		v.ExportOpen, v.PublishDone = true, true
	}))
	h.executor("node-b").Scan(t.Context())

	require.Equal(t, CopyCopied, h.record().CopyState)
	assert.True(t, h.exp.logged("unpublish:vol-old@node-old"), "the old export is closed on its node")
	assert.True(t, h.exp.logged("publish:vol-old@node-b"))
	assert.False(t, h.record().Volumes[0].ExportOpen, "the flag clears after the close is confirmed")
	assert.Equal(t, 0, h.aws.snapshotCalls(), "the first source snapshot is reused")
	assert.Equal(t, 0, h.vols.createdCount(), "the partial volume is reused")
	h.wantSourceContent("vol-old")
}

// A restart after the close was recorded and before the volume was completed
// does not ask the old node to close the export again: the old node has none.
func TestResumeAfterARecordedCloseDoesNotCloseAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.aws.snaps["snap-old"] = true
	h.exp.failNode["node-old"] = errors.New("node node-old reported no export of volume vol-old to close")
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.False(t, h.exp.logged("unpublish:vol-old@node-old"), "a recorded close is not asked for again")
	assert.False(t, m.Volumes[0].ExportOpen)
	assert.Equal(t, "available", h.vols.state("vol-old"))
	h.wantSourceContent("vol-old")
}

// A daemon stop during the close of the previous holder's export does not
// lose the close: the record shows it, so a later resume does not ask again.
func TestResumeRecordsThePreviousHoldersCloseAfterAStop(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.aws.snaps["snap-old"] = true
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
		v.ExportOpen, v.PublishDone = true, true
	}))
	ex := h.executor("node-b")
	px := pauseExports{nodeExports: nodeExports{f: h.exp, node: "node-b"}, entered: make(chan struct{}), release: make(chan struct{}),
		once: &sync.Once{}}
	ex.Exports = px
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(ctx) }()
	select {
	case <-px.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the resume did not reach the close")
	}
	stop()
	close(px.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the resume did not end after the stop")
	}

	require.True(t, h.exp.logged("unpublish:vol-old@node-old"))
	v := h.record().Volumes[0]
	assert.False(t, v.ExportOpen, "the close that node-old confirmed is recorded")
	assert.Equal(t, 0, h.exp.publishes(), "nothing is published after the stop")
}

func TestResumeRetainsWritingVolumeWhenSourceSnapshotIsGone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-gone", "vol-old", "node-old"
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StepRetained, m.Volumes[0].Step)
	assert.Equal(t, 0, h.exp.publishes())
	assert.Equal(t, "creating", h.vols.state("vol-old"))
	assert.Equal(t, 0, h.exp.target("vol-old").writeCount())
}

func TestResumeRetainsVolumeWhenOldNodeDoesNotConfirmClose(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.aws.snaps["snap-old"] = true
	h.exp.failNode["node-old"] = errors.New("node unreachable")
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
		v.ExportOpen, v.PublishDone = true, true
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StepRetained, m.Volumes[0].Step)
	assert.Contains(t, m.Volumes[0].Reason, "node-old")
	assert.Equal(t, "creating", h.vols.state("vol-old"))
	assert.Equal(t, 0, h.exp.publishes(), "nothing is published on the new node")
}

// A copy that fails publishes its results, so GetMigrationResults names the
// retained volume and the copy error.
func TestAFailedCopyPublishesTheRetainedVolumeAndItsError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", ownerTags("aws_ebs_volume.data"))
	h.aws.snaps["snap-old"] = true
	h.exp.failNode["node-old"] = errors.New("node unreachable")
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
		v.ExportOpen, v.PublishDone = true, true
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	rev, _ := h.revisions()
	require.Eventually(t, func() bool {
		st, err := h.store.GetMigrationStatus(t.Context(), testAccount, testMigID)
		return err == nil && st.ResultsRevision == rev
	}, 5*time.Second, 5*time.Millisecond, "the failed record is published")
	page, err := h.store.GetResultsPage(t.Context(), testAccount, testMigID, "")
	require.NoError(t, err)
	require.Len(t, page.Volumes, 1)
	v := page.Volumes[0]
	assert.Equal(t, "vol-old", v.TargetVolumeID)
	assert.Equal(t, StatusFailed, v.Status)
	assert.Equal(t, StepRetained, v.Step)
	assert.Contains(t, v.Error, "did not confirm that it closed the export")
}

func TestResumeRetainsVolumeWithoutCreatorTags(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "creating", map[string]string{TagKey: testMigID})
	h.aws.snaps["snap-old"] = true
	h.resumed(h.volumeCopy("aws_ebs_volume.data", "vol-src2", false, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID = StepWriting, "snap-old", "vol-old"
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StepRetained, m.Volumes[0].Step)
	assert.Equal(t, 0, h.exp.publishes())
}

func TestCrashAfterReleaseGoesOnToImageWithNoSecondWrite(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "available", ownerTags("aws_instance.web"))
	h.aws.snaps["snap-old"] = true
	h.resumed(h.volumeCopy("aws_instance.web", "vol-src1", true, func(v *VolumeCopy) {
		v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
	}))
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.Equal(t, 0, h.exp.publishes())
	assert.Equal(t, 0, h.exp.target("vol-old").writeCount())
	assert.NotEmpty(t, m.Volumes[0].ImageID)
	assert.Equal(t, 1, h.loc.registeredCount())
}

func TestImageKeepsTheSourceBootModeAndRootRetention(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		bootMode string
		keep     bool
		want     ec2types.BootModeValues
	}{
		{"uefi", true, ec2types.BootModeValuesUefi},
		{"legacy-bios", false, ""},
	} {
		h := newHarness(t)
		h.vols.add("vol-old", "available", ownerTags("aws_instance.web"))
		h.aws.snaps["snap-old"] = true
		h.resumed(h.volumeCopy("aws_instance.web", "vol-src1", true, func(v *VolumeCopy) {
			v.Step, v.SourceSnapshotID, v.TargetVolumeID, v.ExportNode = StepWriting, "snap-old", "vol-old", "node-old"
			v.BootMode, v.KeepOnTermination = c.bootMode, c.keep
		}))
		h.executor("node-b").Scan(t.Context())

		require.Equal(t, CopyCopied, h.record().CopyState, h.record().StatusMessage)
		in := h.loc.lastImage
		require.NotNil(t, in)
		assert.Equal(t, c.want, in.BootMode, c.bootMode)
		assert.Equal(t, !c.keep, aws.ToBool(in.BlockDeviceMappings[0].Ebs.DeleteOnTermination), c.bootMode)
	}
}

func TestImagedVolumeFindsItsAMIInsteadOfRegisteringAnother(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.vols.add("vol-old", "available", ownerTags("aws_instance.web"))
	v := h.volumeCopy("aws_instance.web", "vol-src1", true, func(v *VolumeCopy) {
		v.Step, v.TargetVolumeID, v.RootSnapshotID, v.InstanceID = StepReleased, "vol-old", "snap-loc9", "i-aaa"
	})
	h.loc.images[imageName(v, testMigID)] = fakeImage{id: "ami-existing", snapshot: "snap-loc9", owner: "self"}
	h.resumed(v)
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.Equal(t, "ami-existing", m.Volumes[0].ImageID)
	assert.Equal(t, 0, h.loc.registeredCount())
	assert.Equal(t, 0, h.loc.snapCount)
}

func TestImageReuseNeedsOwnerAndRootSnapshot(t *testing.T) {
	t.Parallel()
	v := func(inst string) VolumeCopy {
		return VolumeCopy{CopyItem: generate.CopyItem{Address: "aws_instance." + inst, InstanceID: inst, InstanceName: "web", Root: true}}
	}
	t.Run("two instances with one display name get two names", func(t *testing.T) {
		t.Parallel()
		assert.NotEqual(t, imageName(v("i-aaa"), testMigID), imageName(v("i-bbb"), testMigID))
	})
	t.Run("the name stays within the registration limit", func(t *testing.T) {
		t.Parallel()
		long := v("i-aaa")
		long.InstanceName = strings.Repeat("n", 200)
		long.InstanceID = "i-" + strings.Repeat("a", 150)
		assert.LessOrEqual(t, len(imageName(long, testMigID)), 128)
	})
	for name, tc := range map[string]struct {
		img  fakeImage
		want string
	}{
		"the root snapshot on a data device": {fakeImage{id: "ami-data", snapshot: "snap-1", owner: "self", device: "/dev/sdf"}, ""},
		"same root snapshot":                 {fakeImage{id: "ami-ok", snapshot: "snap-1", owner: "self"}, "ami-ok"},
		"another root snapshot":              {fakeImage{id: "ami-other", snapshot: "snap-2", owner: "self"}, ""},
		"an image of another owner":          {fakeImage{id: "ami-foreign", snapshot: "snap-1", owner: "999999999999"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.loc.images[imageName(v("i-aaa"), testMigID)] = tc.img
			tk := &task{e: h.executor("node-a"), id: testMigID, dst: LocalClients{EC2: h.loc, S3: h.loc}}
			tk.ctx = t.Context()

			got, err := tk.findImage(imageName(v("i-aaa"), testMigID), "snap-1")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCopyDeniedCallerAllocatesNoVolume(t *testing.T) {
	t.Parallel()
	t.Run("iam", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.loc.dryRunErr = &smithy.GenericAPIError{Code: "UnauthorizedOperation"}
		h.request()
		h.executor("node-a").Scan(t.Context())

		require.Equal(t, CopyFailed, h.record().CopyState)
		assert.Equal(t, 0, h.vols.createdCount())
	})
	t.Run("quota", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.quota = fakeQuota{err: errors.New("VolumeLimitExceeded")}
		h.request()
		h.executor("node-a").Scan(t.Context())

		m := h.record()
		require.Equal(t, CopyFailed, m.CopyState)
		assert.Contains(t, m.StatusMessage, "VolumeLimitExceeded")
		assert.Equal(t, 0, h.vols.createdCount())
	})
}

func TestBucketRunningAtTakeoverFailsWithoutNewWrites(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.resumed()
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.Buckets = []BucketCopy{{Address: "aws_s3_bucket.b", SourceBucket: "b", TargetBucket: "b", Status: StatusRunning, Created: true}}
		return nil
	})
	require.NoError(t, err)
	h.aws.buckets["b"] = map[string][]byte{"k": []byte("v")}
	h.executor("node-b").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StatusFailed, m.Buckets[0].Status)
	assert.Contains(t, m.Buckets[0].Error, "copy interrupted")
	assert.Equal(t, 0, h.loc.objectCount())
}

func TestBucketAlreadyOwnedFailsTheBucket(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.plan.CopyPlan = []generate.CopyItem{{Address: "aws_s3_bucket.b", SourceBucket: "b"}}
	h.aws.buckets["b"] = map[string][]byte{"k": []byte("v")}
	h.loc.bucketErr = &smithy.GenericAPIError{Code: "BucketAlreadyOwnedByYou"}
	h.request()
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Contains(t, m.Buckets[0].Error, "exists already")
	assert.Equal(t, 0, h.loc.objectCount())
}

func TestBucketCopySucceeds(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.plan.CopyPlan = []generate.CopyItem{{Address: "aws_s3_bucket.b", SourceBucket: "b"}}
	h.aws.buckets["b"] = map[string][]byte{"k": []byte("hello"), "j": []byte("world")}
	h.request()
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.Equal(t, StatusSucceeded, m.Buckets[0].Status)
	assert.Equal(t, 2, h.loc.objectCount())
}

func TestADR0003S7_CopyNeverDeletesTargets(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	gate := &blockGate{pass: 1, blocked: make(chan struct{}, 1)}
	h.aws.gate = gate
	ex := h.executor("node-a")

	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(context.Background()) }()
	select {
	case <-gate.blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not reach the block gate")
	}
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.DeleteRequested = true
		return nil
	})
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not stop after the delete request")
	}

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, "Stopped: delete requested", m.StatusMessage)
	assert.Empty(t, m.ClaimNode)
	for _, v := range m.Volumes {
		if v.TargetVolumeID != "" {
			assert.Equal(t, "creating", h.vols.state(v.TargetVolumeID), "a stopped copy leaves the volume creating")
		}
	}
	for _, e := range h.exp.log {
		if rest, ok := strings.CutPrefix(e, "publish:"); ok {
			vol := strings.TrimSuffix(rest, "@node-a")
			assert.True(t, h.exp.logged("unpublish:"+vol+"@node-a"), "export of %s is closed", vol)
		}
	}
}

func TestGuardRefusesWriteAfterFence(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ex := h.executor("node-a")
	tk := &task{e: ex, node: "node-a", epoch: 1}
	tk.ctx, tk.cancel = context.WithCancelCause(t.Context())
	tk.lastOK.Store(ms(h.clock.Now()))

	require.NoError(t, tk.check())
	h.clock.Advance(leaseDuration - fenceMargin)
	require.NoError(t, tk.check())
	h.clock.Advance(time.Second)
	require.ErrorIs(t, tk.check(), errFenced)
	tk.lastOK.Store(ms(h.clock.Now()))
	require.NoError(t, tk.check(), "a renew lifts the fence")
}

func TestGuardStopsHolderWhoseEpochChanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	tk := &task{e: h.executor("node-a"), node: "node-a", epoch: 1}
	tk.ctx, tk.cancel = context.WithCancelCause(t.Context())
	tk.lastOK.Store(ms(h.clock.Now()))
	tk.latest.Store(&Migration{CopyState: CopyCopying, ClaimNode: "node-b", ClaimEpoch: 2})

	require.ErrorIs(t, tk.check(), errLostClaim)
	require.ErrorIs(t, context.Cause(tk.ctx), errLostClaim)
}

func TestHolderThatLostTheClaimWritesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request(func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch, m.PlanStored = CopyCopying, "node-b", 2, true
		m.LeaseExpiresAt = h.clock.Now().Add(time.Hour).UnixMilli()
	})
	tk := &task{e: h.executor("node-a"), base: t.Context(), accountID: testAccount, id: testMigID, node: "node-a", epoch: 1, m: &Migration{Progress: 99}}
	tk.ctx, tk.cancel = context.WithCancelCause(t.Context())

	require.ErrorIs(t, tk.flush(), errLostClaim)
	assert.Equal(t, 0, h.record().Progress)
}

func TestRunClaimsARecordThatArrivesWhileItWatches(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ex := h.executor("node-a")
	ex.ScanEvery = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); ex.Run(ctx) }()

	h.request()
	waitFor(t, h, "the copy ends", func(m *Migration) bool { return m.CopyState == CopyCopied })

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
}

func TestFirstClaimWaitsForAnExecutorOfTheVolumeZone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	foreign := h.executor("node-x")
	foreign.Zone = "az9"
	foreign.Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyRequested, m.CopyState, "a node of another zone leaves the request alone")
	assert.Equal(t, int64(0), m.ClaimEpoch)
	assert.Equal(t, StatusRunning, m.Status)

	h.executor("node-a").Scan(t.Context())
	assert.Equal(t, CopyCopied, h.record().CopyState)
}

func TestWorkloadAcrossZonesFailsInsteadOfWaiting(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.plan.CopyPlan[1].AZ = "az2"
	h.request()
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Contains(t, m.StatusMessage, "more than one availability zone")
	assert.Equal(t, 0, h.vols.createdCount())
}

func TestForeignZoneNodeMakesThePlanOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	foreign := h.executor("node-x")
	foreign.Zone = "az9"
	foreign.Scan(t.Context())
	foreign.Scan(t.Context())

	assert.Equal(t, int64(0), h.generated.Load(), "a node of another zone does not render the project")
	assert.Equal(t, int64(1), h.placed.Load(), "a node that does not serve the zone does not repeat the check")
}

func TestStaleFlushNeverErasesTheStoredPlan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request(func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch = CopyClaimed, "node-a", 1
		m.LeaseExpiresAt = h.clock.Now().Add(time.Hour).UnixMilli()
	})
	tk := &task{e: h.executor("node-a"), base: t.Context(), accountID: testAccount, id: testMigID, node: "node-a", epoch: 1,
		m: h.record().clone()}
	tk.ctx, tk.cancel = context.WithCancelCause(t.Context())
	tk.lastOK.Store(ms(h.clock.Now()))
	plan := &copyPlan{Planned: 2, Volumes: []VolumeCopy{h.volumeCopy("aws_ebs_volume.data", "vol-src2", false)}}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				_ = tk.flush()
			}
		})
	}
	require.NoError(t, tk.transition(func(cur *Migration) error { return cur.startCopying(plan) }))
	wg.Wait()

	m := h.record()
	require.True(t, m.PlanStored)
	assert.Len(t, m.Volumes, 1, "a flush that began before the plan landed does not overwrite it")
}

// slowBlocks holds the first write until it is released and counts the writes that reach it.
type slowBlocks struct {
	datacopy.BlockTarget

	mu      sync.Mutex
	writes  int
	entered chan struct{}
	release chan struct{}
}

func (s *slowBlocks) WriteAt(p []byte, _ int64) (int, error) {
	s.mu.Lock()
	s.writes++
	first := s.writes == 1
	s.mu.Unlock()
	if first {
		close(s.entered)
		<-s.release
	}
	return len(p), nil
}

func TestQueuedBlockWriteIsRefusedAfterTheGuardStops(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	tk := &task{e: h.executor("node-a"), node: "node-a", epoch: 1}
	tk.ctx, tk.cancel = context.WithCancelCause(t.Context())
	tk.lastOK.Store(ms(h.clock.Now()))
	under := &slowBlocks{entered: make(chan struct{}), release: make(chan struct{})}
	g := &guardedBlocks{BlockTarget: under, t: tk}

	firstDone := make(chan error, 1)
	go func() { _, err := g.WriteAt([]byte{1}, 0); firstDone <- err }()
	<-under.entered
	queuedDone := make(chan error, 1)
	go func() { _, err := g.WriteAt([]byte{2}, 1); queuedDone <- err }()

	tk.latest.Store(&Migration{CopyState: CopyCopying, ClaimNode: "node-a", ClaimEpoch: 1, DeleteRequested: true})
	close(under.release)

	require.NoError(t, <-firstDone, "the write that began before the stop finishes")
	require.ErrorIs(t, <-queuedDone, errDeleteStop)
	under.mu.Lock()
	defer under.mu.Unlock()
	assert.Equal(t, 1, under.writes, "no queued write reaches the target after the stop")
}

func TestDeleteStopWithAnUnconfirmedExportIsNotDrained(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	h.exp.failNode["node-a"] = errors.New("node unreachable")
	gate := &blockGate{pass: 1, blocked: make(chan struct{}, 1)}
	h.aws.gate = gate
	ex := h.executor("node-a")

	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(context.Background()) }()
	select {
	case <-gate.blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not reach the block gate")
	}
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.DeleteRequested = true
		return nil
	})
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not stop after the delete request")
	}

	m := h.record()
	assert.Contains(t, []string{CopyClaimed, CopyCopying}, m.CopyState, "an unconfirmed export is not a drained stop")
	assert.Contains(t, m.StatusMessage, "not confirmed closed")
	assert.Equal(t, "node-a", m.ClaimNode, "the claim stays while an export may be open")
	for _, v := range m.Volumes {
		if v.TargetVolumeID != "" {
			assert.Equal(t, "creating", h.vols.state(v.TargetVolumeID))
		}
	}
}

func TestDeleteDuringNegotiationStillClosesTheExport(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	entered := make(chan struct{}, 1)
	ex := h.executor("node-a")
	ex.Dial = func(ctx context.Context, _ string) (BlockConn, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not reach the dial")
	}
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.DeleteRequested = true
		return nil
	})
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stop did not end the stalled negotiation")
	}

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, "Stopped: delete requested", m.StatusMessage)
	require.Positive(t, h.exp.publishes(), "the copy published an export before it dialled")
	for _, e := range h.exp.log {
		if rest, ok := strings.CutPrefix(e, "publish:"); ok {
			vol := strings.TrimSuffix(rest, "@node-a")
			assert.True(t, h.exp.logged("unpublish:"+vol+"@node-a"), "the export of %s is closed", vol)
		}
	}
}

func TestUnreadablePlacementLeavesTheClaimToTheNextScan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	require.NoError(t, h.store.KV.Delete(t.Context(), assessmentKey(testAccount, "asmt-1")))
	ex := h.executor("node-x")
	ex.Zone, ex.Placement = "az9", nil
	ex.Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyRequested, m.CopyState, "a node that cannot read the placement does not claim")
	assert.Equal(t, int64(0), m.ClaimEpoch)
	assert.Equal(t, StatusRunning, m.Status)
}

func TestWrongZoneAfterTheClaimReleasesTheClaim(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	foreign := h.executor("node-x")
	foreign.Zone = "az9"
	foreign.Placement = func(*Assessment) []string { return []string{"az9", testZone} }
	foreign.Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyRequested, m.CopyState, "a wrong zone is not a failure of the migration")
	assert.Empty(t, m.ClaimNode)
	assert.Equal(t, StatusRunning, m.Status)

	h.executor("node-a").Scan(t.Context())
	assert.Equal(t, CopyCopied, h.record().CopyState)
}

func TestDeleteStopOnlyWaitsForAnExportThatMayBeOpen(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		step       string
		open       bool
		wantFailed bool
	}{
		"retained for another reason":              {StepRetained, false, true},
		"export not confirmed closed":              {StepRetained, true, false},
		"stopped after a takeover, export flagged": {StepWriting, true, false},
		"writing, export closed":                   {StepWriting, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.request(func(m *Migration) {
				m.CopyState, m.ClaimNode, m.ClaimEpoch, m.DeleteRequested = CopyCopying, "node-a", 1, true
				m.LeaseExpiresAt = h.clock.Now().Add(time.Hour).UnixMilli()
				m.Volumes = []VolumeCopy{{Step: tc.step, Status: StatusFailed, ExportOpen: tc.open, Reason: "r",
					CopyItem: generate.CopyItem{SourceVolumeID: "vol-src1"}}}
			})
			tk := &task{e: h.executor("node-a"), base: t.Context(), accountID: testAccount, id: testMigID, node: "node-a", epoch: 1,
				m: h.record().clone()}
			tk.ctx, tk.cancel = context.WithCancelCause(t.Context())
			tk.lastOK.Store(ms(h.clock.Now()))
			tk.finishStopped()

			m := h.record()
			if tc.wantFailed {
				assert.Equal(t, CopyFailed, m.CopyState)
				assert.Empty(t, m.ClaimNode)
			} else {
				assert.Equal(t, CopyCopying, m.CopyState)
				assert.Equal(t, "node-a", m.ClaimNode)
			}
		})
	}
}
