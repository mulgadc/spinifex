package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/datacopy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

// TagKey marks every AWS snapshot and Spinifex resource a migration makes.
const TagKey = "spinifex-migration"

const (
	snapshotWait  = 2 * time.Hour
	volumeWait    = 10 * time.Minute
	copyWorkers   = 16
	objectWorkers = 8
	waitMaxDelay  = 15 * time.Second
	writeSlots    = 2
)

// fastPoll caps the backoff of an SDK waiter so a finished snapshot is seen soon.
func fastPoll[T any](o *T) {
	switch w := any(o).(type) {
	case *ec2.SnapshotCompletedWaiterOptions:
		w.MaxDelay = waitMaxDelay
	case *ec2.VolumeAvailableWaiterOptions:
		w.MinDelay, w.MaxDelay = 2*time.Second, waitMaxDelay
	}
}

func (s *Service) localEC2(lc localCredentials) *ec2.Client {
	return ec2.NewFromConfig(s.localConfig(lc), func(o *ec2.Options) { o.BaseEndpoint = aws.String(s.Config.Endpoints.EC2) })
}

func (s *Service) localS3(lc localCredentials) *s3.Client {
	return s3.NewFromConfig(s.localConfig(lc), func(o *s3.Options) {
		o.BaseEndpoint = aws.String(s.Config.Endpoints.S3)
		o.UsePathStyle = true
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
}

func (s *Service) localELB(lc localCredentials) *elbv2.Client {
	return elbv2.NewFromConfig(s.localConfig(lc), func(o *elbv2.Options) { o.BaseEndpoint = aws.String(s.Config.Endpoints.ELBv2) })
}

func (s *Service) localZones(ctx context.Context, lc localCredentials) ([]string, error) {
	out, err := s.localEC2(lc).DescribeAvailabilityZones(ctx, &ec2.DescribeAvailabilityZonesInput{})
	if err != nil {
		return nil, err
	}
	var azs []string
	for _, z := range out.AvailabilityZones {
		azs = append(azs, aws.ToString(z.ZoneName))
	}
	slices.Sort(azs)
	return azs, nil
}

// StartMigration generates the project, records the job and runs the copy
// and the apply in the background.
func (s *Service) StartMigration(ctx context.Context, p Principal, assessmentID, clientToken string) (string, error) {
	a, err := s.Store.GetAssessment(ctx, p.AccountID, assessmentID)
	if err != nil {
		return "", err
	}
	if a.Status != StatusSucceeded || a.Map == nil || a.Summary == nil {
		return "", refused("assessment %s is not complete", assessmentID)
	}
	if a.Summary.Verdict == discover.VerdictBlocked {
		return "", refused("assessment %s holds resources that Spinifex cannot create", assessmentID)
	}
	rec, err := s.activeConnection(ctx, p.AccountID, a.ConnectionID)
	if err != nil {
		return "", err
	}
	if rec.DataRoleARN == "" {
		return "", refused("the connection has no data-copy role; update the stack")
	}
	id, err := newID("mig")
	if err != nil {
		return "", err
	}
	if clientToken != "" {
		bound, err := s.Store.ClaimToken(ctx, p.AccountID, clientToken, id)
		if err != nil {
			return "", err
		}
		if bound != id {
			return bound, nil
		}
	}
	proj, err := s.generate(a, p.AccountID, id)
	if err != nil {
		return "", refused("%s", err.Error())
	}
	lc, err := s.mintLocal(p)
	if err != nil {
		return "", err
	}
	if err := s.Store.PutProject(ctx, p.AccountID, id, proj.Files); err != nil {
		return "", err
	}
	byID := a.Map.ByID()
	m := &Migration{MigrationID: id, AccountID: p.AccountID, AssessmentID: assessmentID, ConnectionID: rec.ConnectionID,
		Status: StatusRunning, Phase: PhaseCopy, StatusMessage: "Copying data from AWS", CreatedAt: s.now().UnixMilli(),
		Planned: len(proj.Resources), Differences: proj.Differences, Applied: []AppliedResource{}}
	for _, it := range proj.CopyPlan {
		if it.SourceBucket != "" {
			m.Buckets = append(m.Buckets, BucketCopy{Address: it.Address, SourceBucket: it.SourceBucket, TargetBucket: it.SourceBucket, Status: "pending"})
			continue
		}
		name := it.SourceVolumeID
		if r := byID[it.SourceVolumeID]; r != nil && r.Name != "" {
			name = r.Name
		}
		m.Volumes = append(m.Volumes, VolumeCopy{CopyItem: it, Name: name, Status: "pending"})
	}
	if err := s.Store.PutMigration(ctx, m); err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.live == nil {
		s.live = map[string]*Migration{}
	}
	s.live[p.AccountID+"/"+id] = m
	s.mu.Unlock()
	go s.runMigration(m, func(ctx context.Context) error { return s.migrate(ctx, m, a, rec, proj, lc) })
	return id, nil
}

func (s *Service) generate(a *Assessment, accountID, id string) (*generate.Project, error) {
	return generate.Generate(a.Map, generate.Options{MigrationID: id, AccountID: accountID, Region: s.Config.Region,
		Endpoints: s.Config.Endpoints, GuestS3Endpoint: s.Config.GuestS3Endpoint, CAPEM: s.Config.CAPEM, AZMap: a.Summary.AZMap})
}

// RetryMigration runs the plan and the apply of a failed migration again in its
// project directory and state, with the data it already copied.
func (s *Service) RetryMigration(ctx context.Context, p Principal, migrationID string) error {
	m, err := s.Store.GetMigration(ctx, p.AccountID, migrationID)
	if err != nil {
		return err
	}
	if m.Status != StatusFailed {
		return refused("migration %s has not failed", migrationID)
	}
	results, ok := copiedResults(m)
	if !ok {
		return refused("migration %s did not finish its copy; start a new migration", migrationID)
	}
	a, err := s.Store.GetAssessment(ctx, p.AccountID, m.AssessmentID)
	if err != nil {
		return err
	}
	if a.Map == nil || a.Summary == nil {
		return refused("assessment %s is not complete", m.AssessmentID)
	}
	proj, err := s.generate(a, p.AccountID, migrationID)
	if err != nil {
		return refused("%s", err.Error())
	}
	lc, err := s.mintLocal(p)
	if err != nil {
		return err
	}
	key := p.AccountID + "/" + migrationID
	s.mu.Lock()
	if s.live == nil {
		s.live = map[string]*Migration{}
	}
	if s.live[key] != nil {
		s.mu.Unlock()
		return refused("migration %s is running", migrationID)
	}
	m.Status, m.Phase, m.StatusMessage, m.FinishedAt = StatusRunning, PhasePlan, "Planning the generated project", 0
	s.live[key] = m
	s.mu.Unlock()
	if err := s.Store.PutMigration(ctx, m); err != nil {
		s.mu.Lock()
		delete(s.live, key)
		s.mu.Unlock()
		return err
	}
	go s.runMigration(m, func(ctx context.Context) error { return s.apply(ctx, m, proj, results, lc, a.Map) })
	return nil
}

// copiedResults returns the copy results of a migration whose every copy succeeded.
func copiedResults(m *Migration) (generate.CopyResults, bool) {
	r := generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
	for _, b := range m.Buckets {
		if b.Status != StatusSucceeded {
			return r, false
		}
	}
	for _, v := range m.Volumes {
		switch {
		case v.Status != StatusSucceeded:
			return r, false
		case v.Root && v.ImageID != "":
			r.RootAMI[v.Address] = v.ImageID
		case !v.Root && v.TargetVolumeID != "":
			r.Volumes[v.Address] = v.TargetVolumeID
		default:
			return r, false
		}
	}
	return r, true
}

func (s *Service) runMigration(m *Migration, work func(context.Context) error) {
	ctx, cancel := context.WithTimeout(s.background(), 12*time.Hour)
	defer cancel()
	defer func() {
		s.mu.Lock()
		delete(s.live, m.AccountID+"/"+m.MigrationID)
		s.mu.Unlock()
	}()
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.persist(ctx, m)
			}
		}
	}()
	err := work(ctx)
	close(stop)
	s.update(m, func(m *Migration) {
		m.FinishedAt = s.now().UnixMilli()
		if err != nil {
			m.Status, m.StatusMessage = StatusFailed, err.Error()
			return
		}
		m.Status, m.Phase, m.Progress, m.StatusMessage = StatusSucceeded, PhaseComplete, 100, "Migration complete"
	})
	if err != nil {
		slog.WarnContext(ctx, "migration failed", "migrationId", m.MigrationID, "err", err)
	}
	s.persist(ctx, m)
}

func (s *Service) migrate(ctx context.Context, m *Migration, a *Assessment, rec connect.Record, proj *generate.Project, lc localCredentials) error {
	results, err := s.copyAll(ctx, m, a, rec, lc)
	if err != nil {
		return err
	}
	return s.apply(ctx, m, proj, results, lc, a.Map)
}

// copyAll copies the buckets and the volumes, then returns the IDs the
// project imports.
func (s *Service) copyAll(ctx context.Context, m *Migration, a *Assessment, rec connect.Record, lc localCredentials) (generate.CopyResults, error) {
	results := generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	errs := make([]error, len(m.Volumes)+len(m.Buckets))
	sem := make(chan struct{}, writeSlots)
	byID := a.Map.ByID()
	for i := range m.Buckets {
		wg.Go(func() {
			loc := ""
			if r := byID[m.Buckets[i].SourceBucket]; r != nil && r.Bucket != nil {
				loc = r.Bucket.Location
			}
			errs[i] = s.copyBucket(ctx, m, i, rec, loc, lc)
		})
	}
	for i := range m.Volumes {
		wg.Go(func() {
			vid, ami, err := s.copyVolume(ctx, m, i, rec, lc, sem)
			errs[len(m.Buckets)+i] = err
			if err != nil {
				return
			}
			mu.Lock()
			if ami != "" {
				results.RootAMI[m.Volumes[i].Address] = ami
			} else {
				results.Volumes[m.Volumes[i].Address] = vid
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return results, fmt.Errorf("copy: %w", err)
	}
	s.update(m, func(m *Migration) { m.Progress = 60 })
	return results, nil
}

func (s *Service) setCopyProgress(m *Migration) {
	var parts []float64
	for _, v := range m.Volumes {
		f := 0.0
		if v.Status == StatusSucceeded {
			f = 1
		} else if v.BlocksTotal > 0 {
			f = 0.95 * float64(v.BlocksChecked) / float64(v.BlocksTotal)
		}
		parts = append(parts, f)
	}
	for _, b := range m.Buckets {
		f := 0.0
		if b.Status == StatusSucceeded {
			f = 1
		} else if b.ObjectsTotal > 0 {
			f = float64(b.ObjectsCopied) / float64(b.ObjectsTotal)
		}
		parts = append(parts, f)
	}
	if len(parts) == 0 {
		return
	}
	sum := 0.0
	for _, f := range parts {
		sum += f
	}
	m.Progress = int(60 * sum / float64(len(parts)))
}

// copyVolume snapshots the AWS volume, writes its blocks into a new Spinifex
// volume and, for a root, registers an AMI from it.
func (s *Service) copyVolume(ctx context.Context, m *Migration, i int, rec connect.Record, lc localCredentials, sem chan struct{}) (volumeID, imageID string, err error) {
	v := m.Volumes[i]
	set := func(fn func(*VolumeCopy)) {
		s.update(m, func(m *Migration) { fn(&m.Volumes[i]); s.setCopyProgress(m) })
	}
	defer func() {
		if err != nil {
			set(func(v *VolumeCopy) { v.Status, v.Error = StatusFailed, err.Error() })
			err = fmt.Errorf("volume %s: %w", v.SourceVolumeID, err)
		}
	}()
	set(func(v *VolumeCopy) { v.Status = StatusRunning })
	awsCfg := s.awsConfig(rec, rec.DataRoleARN, "")
	src := ec2.NewFromConfig(awsCfg)
	snap, err := src.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{
		VolumeId:    aws.String(v.SourceVolumeID),
		Description: aws.String("Spinifex migration " + m.MigrationID + " " + v.Address),
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeSnapshot,
			Tags: []ec2types.Tag{{Key: aws.String(TagKey), Value: aws.String(rec.ConnectionID)},
				{Key: aws.String("spinifex-migration-id"), Value: aws.String(m.MigrationID)}}}},
	})
	if err != nil {
		return "", "", fmt.Errorf("create AWS snapshot: %w", err)
	}
	snapID := aws.ToString(snap.SnapshotId)
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, derr := src.DeleteSnapshot(dctx, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(snapID)}); derr != nil {
			slog.WarnContext(ctx, "delete AWS migration snapshot", "snapshotId", snapID, "err", derr)
		}
	}()
	set(func(v *VolumeCopy) { v.SourceSnapshotID = snapID })
	if err := ec2.NewSnapshotCompletedWaiter(src, fastPoll).Wait(ctx, &ec2.DescribeSnapshotsInput{SnapshotIds: []string{snapID}}, snapshotWait); err != nil {
		return "", "", fmt.Errorf("wait for AWS snapshot %s: %w", snapID, err)
	}
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	defer func() { <-sem }()

	dst := s.localEC2(lc)
	tags := []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String(v.Name)},
		{Key: aws.String(TagKey), Value: aws.String(m.MigrationID)},
		{Key: aws.String("source-volume"), Value: aws.String(v.SourceVolumeID)}}
	vol, err := dst.CreateVolume(ctx, &ec2.CreateVolumeInput{AvailabilityZone: aws.String(v.AZ), Size: aws.Int32(v.SizeGiB),
		VolumeType: ec2types.VolumeTypeGp3, TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeVolume, Tags: tags}}})
	if err != nil {
		return "", "", fmt.Errorf("create Spinifex volume: %w", err)
	}
	volumeID = aws.ToString(vol.VolumeId)
	set(func(v *VolumeCopy) { v.TargetVolumeID = volumeID })
	if err := ec2.NewVolumeAvailableWaiter(dst, fastPoll).Wait(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{volumeID}}, volumeWait); err != nil {
		return volumeID, "", fmt.Errorf("wait for Spinifex volume %s: %w", volumeID, err)
	}
	if err := s.writeBlocks(ctx, m.AccountID, volumeID, snapID, ebs.NewFromConfig(awsCfg), set); err != nil {
		return volumeID, "", err
	}
	if !v.Root {
		set(func(v *VolumeCopy) { v.Status = StatusSucceeded })
		return volumeID, "", nil
	}
	imageID, name, err := s.registerRoot(ctx, dst, m, v, volumeID, tags)
	if err != nil {
		return volumeID, "", err
	}
	set(func(v *VolumeCopy) { v.ImageID, v.ImageName, v.Status = imageID, name, StatusSucceeded })
	return volumeID, imageID, nil
}

func (s *Service) writeBlocks(ctx context.Context, accountID, volumeID, snapID string, reader datacopy.SnapshotReader, set func(func(*VolumeCopy))) (err error) {
	uri, err := s.Volumes.Publish(ctx, accountID, volumeID)
	if err != nil {
		return fmt.Errorf("publish Spinifex volume %s: %w", volumeID, err)
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if uerr := s.Volumes.Unpublish(uctx, accountID, volumeID); uerr != nil {
			err = errors.Join(err, fmt.Errorf("unpublish Spinifex volume %s: %w", volumeID, uerr))
		}
	}()
	nbd, err := datacopy.DialNBD(ctx, uri)
	if err != nil {
		return fmt.Errorf("open Spinifex volume %s: %w", volumeID, err)
	}
	defer func() { _ = nbd.Close() }()
	start := time.Now()
	var mu sync.Mutex
	last := time.Time{}
	st, err := datacopy.BlockCopy{Source: reader, Target: nbd, Workers: copyWorkers, Attempts: 4,
		Progress: func(st datacopy.BlockStats) {
			mu.Lock()
			defer mu.Unlock()
			if time.Since(last) < 500*time.Millisecond && st.Done < st.Listed {
				return
			}
			last = time.Now()
			rate := float64(st.BytesDone) / (1 << 20) / max(time.Since(start).Seconds(), 0.001)
			set(func(v *VolumeCopy) {
				v.BlocksTotal, v.BlocksChecked, v.BlocksZero, v.BytesDone, v.MiBps = st.Listed, st.Done, st.ZeroSkipped, st.BytesDone, rate
			})
		}}.Run(ctx, snapID)
	set(func(v *VolumeCopy) {
		v.BlocksTotal, v.BlocksChecked, v.BlocksZero, v.BytesDone, v.MiBps = st.Listed, st.Done, st.ZeroSkipped, st.BytesDone, 0
	})
	if err != nil {
		return fmt.Errorf("copy blocks: %w", err)
	}
	if err := nbd.Flush(); err != nil {
		return fmt.Errorf("flush Spinifex volume %s: %w", volumeID, err)
	}
	return nil
}

func (s *Service) registerRoot(ctx context.Context, dst *ec2.Client, m *Migration, v VolumeCopy, volumeID string, tags []ec2types.Tag) (string, string, error) {
	sn, err := dst.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String(volumeID),
		Description:       aws.String("migrated root of " + v.InstanceName),
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeSnapshot, Tags: tags}}})
	if err != nil {
		return "", "", fmt.Errorf("snapshot Spinifex volume %s: %w", volumeID, err)
	}
	snapID := aws.ToString(sn.SnapshotId)
	if err := ec2.NewSnapshotCompletedWaiter(dst, fastPoll).Wait(ctx, &ec2.DescribeSnapshotsInput{SnapshotIds: []string{snapID}}, snapshotWait); err != nil {
		return "", "", fmt.Errorf("wait for Spinifex snapshot %s: %w", snapID, err)
	}
	device := v.Device
	if device == "" {
		device = "/dev/sda1"
	}
	arch := ec2types.ArchitectureValuesX8664
	if v.Architecture == "arm64" {
		arch = ec2types.ArchitectureValuesArm64
	}
	name := sanitizeName(v.InstanceName) + "-root-" + m.MigrationID
	im, err := dst.RegisterImage(ctx, &ec2.RegisterImageInput{Name: aws.String(name), Architecture: arch,
		RootDeviceName: aws.String(device), VirtualizationType: aws.String("hvm"), EnaSupport: aws.Bool(true),
		Description: aws.String("Root volume of " + v.InstanceName + " copied from AWS"),
		BlockDeviceMappings: []ec2types.BlockDeviceMapping{{DeviceName: aws.String(device), Ebs: &ec2types.EbsBlockDevice{
			SnapshotId: aws.String(snapID), VolumeSize: aws.Int32(v.SizeGiB), VolumeType: ec2types.VolumeTypeGp3, DeleteOnTermination: aws.Bool(true)}}}})
	if err != nil {
		return "", "", fmt.Errorf("register AMI from %s: %w", snapID, err)
	}
	return aws.ToString(im.ImageId), name, nil
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "instance"
	}
	return b.String()
}

// copyBucket creates the Spinifex bucket and copies every object into it.
func (s *Service) copyBucket(ctx context.Context, m *Migration, i int, rec connect.Record, location string, lc localCredentials) (err error) {
	b := m.Buckets[i]
	set := func(fn func(*BucketCopy)) {
		s.update(m, func(m *Migration) { fn(&m.Buckets[i]); s.setCopyProgress(m) })
	}
	defer func() {
		if err != nil {
			set(func(b *BucketCopy) { b.Status, b.Error = StatusFailed, err.Error() })
			err = fmt.Errorf("bucket %s: %w", b.SourceBucket, err)
		}
	}()
	set(func(b *BucketCopy) { b.Status = StatusRunning })
	dst := s.localS3(lc)
	_, err = dst.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b.TargetBucket),
		CreateBucketConfiguration: &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraint(s.Config.Region)}})
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && (ae.ErrorCode() == "BucketAlreadyOwnedByYou" || ae.ErrorCode() == "BucketAlreadyExists") {
			return fmt.Errorf("the Spinifex bucket %s exists already; delete it or choose another account", b.TargetBucket)
		}
		return fmt.Errorf("create Spinifex bucket: %w", err)
	}
	src := s3.NewFromConfig(s.awsConfig(rec, rec.DataRoleARN, location))
	var mu sync.Mutex
	last := time.Time{}
	st, err := datacopy.ObjectCopy{Source: src, Target: dst, Workers: objectWorkers, Progress: func(st datacopy.ObjectStats) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(last) < 500*time.Millisecond && st.Done < st.Objects {
			return
		}
		last = time.Now()
		set(func(b *BucketCopy) {
			b.ObjectsTotal, b.ObjectsCopied, b.BytesCopied = st.Objects, st.Done, st.BytesDone
		})
	}}.Run(ctx, b.SourceBucket, b.TargetBucket)
	set(func(b *BucketCopy) {
		b.ObjectsTotal, b.ObjectsCopied, b.BytesCopied, b.TagsNotCopied = st.Objects, st.Done, st.BytesDone, st.TagsNotCopied
	})
	if err != nil {
		return err
	}
	if st.TagsNotCopied > 0 {
		s.update(m, func(m *Migration) {
			m.Differences = append(m.Differences, fmt.Sprintf("s3_bucket %s: %d object tag sets not copied, Spinifex does not store object tags", b.TargetBucket, st.TagsNotCopied))
		})
	}
	set(func(b *BucketCopy) { b.Status = StatusSucceeded })
	return nil
}

// writeProject writes the files under dir, with their subdirectories.
func writeProject(dir string, files map[string][]byte) error {
	for name, body := range files {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("project file %q is outside the project", name)
		}
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// apply writes the project with the copy results and runs OpenTofu as the
// account that started the migration.
func (s *Service) apply(ctx context.Context, m *Migration, proj *generate.Project, results generate.CopyResults, lc localCredentials, src *discover.Map) error {
	s.update(m, func(m *Migration) {
		m.Phase, m.StatusMessage, m.Progress = PhasePlan, "Planning the generated project", 60
	})
	dir := filepath.Join(s.Config.WorkDir, m.AccountID, m.MigrationID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("project directory: %w", err)
	}
	proj.Files["copy-results.auto.tfvars.json"] = generate.CopyResultsFile(results)
	if err := writeProject(dir, proj.Files); err != nil {
		return err
	}
	if err := s.Store.PutProject(ctx, m.AccountID, m.MigrationID, proj.Files); err != nil {
		return err
	}
	plugins := filepath.Join(s.Config.WorkDir, "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		return fmt.Errorf("plugin cache: %w", err)
	}
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + dir, "TF_IN_AUTOMATION=1", "TF_INPUT=0",
		"CHECKPOINT_DISABLE=1", "TF_PLUGIN_CACHE_DIR=" + plugins, "AWS_EC2_METADATA_DISABLED=true",
		"AWS_REGION=" + s.Config.Region, "AWS_ACCESS_KEY_ID=" + lc.cred.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY=" + lc.cred.SecretAccessKey, "AWS_SESSION_TOKEN=" + lc.cred.SessionToken}
	if s.Config.CAPath != "" {
		env = append(env, "AWS_CA_BUNDLE="+s.Config.CAPath)
	}
	kinds := map[string]generate.Planned{}
	for _, r := range proj.Resources {
		kinds[r.Address] = r
	}
	actions := map[string]string{}
	handle := func(line string) {
		e, ok := parseEvent(line)
		if !ok {
			return
		}
		s.update(m, func(m *Migration) { s.onEvent(m, e, kinds, actions) })
	}
	if err := s.Tofu.Run(ctx, dir, env, handle, "init", "-input=false", "-no-color", "-json"); err != nil {
		return err
	}
	if err := s.Tofu.Run(ctx, dir, env, handle, "plan", "-input=false", "-no-color", "-json", "-out=tfplan"); err != nil {
		return err
	}
	s.update(m, func(m *Migration) {
		m.Phase, m.StatusMessage, m.Progress = PhaseApply, "Creating resources on Spinifex", 65
	})
	if err := s.Tofu.Run(ctx, dir, env, handle, "apply", "-input=false", "-no-color", "-json", "tfplan"); err != nil {
		return err
	}
	if ep := s.endpoint(ctx, lc, src); ep != "" {
		s.update(m, func(m *Migration) { m.Endpoint = ep })
	}
	return nil
}

func (s *Service) onEvent(m *Migration, e event, kinds map[string]generate.Planned, actions map[string]string) {
	if e.Diagnostic != nil && e.Diagnostic.Severity == "error" {
		m.logLine("error: " + e.Diagnostic.Summary + ": " + e.Diagnostic.Detail)
		return
	}
	switch e.Type {
	case "planned_change":
		if e.Change == nil {
			return
		}
		act := e.Change.Action
		if e.Change.Importing != nil || act == "import" {
			act = "import"
		}
		actions[e.Change.Resource.Addr] = act
	case "change_summary":
		if e.Changes != nil && e.Changes.Operation == "plan" {
			m.Plan = &PlanCounts{Add: e.Changes.Add, Import: e.Changes.Import, Change: e.Changes.Change, Destroy: e.Changes.Remove}
			m.Planned = e.Changes.Add + e.Changes.Import
		}
	case "apply_complete":
		if e.Hook == nil {
			return
		}
		addr := e.Hook.Resource.Addr
		p := kinds[addr]
		act := actions[addr]
		if act != "import" {
			act = "create"
		}
		name := p.Name
		if name == "" {
			name = e.Hook.Resource.ResourceName
		}
		kind := p.Kind
		if kind == "" {
			kind = e.Hook.Resource.ResourceType
		}
		state := stateOf(e.Hook.Resource.ResourceType)
		if act == "import" {
			state = "adopted"
		}
		m.Applied = append(m.Applied, AppliedResource{Address: addr, Kind: kind, Name: name, Action: act, State: state})
		if m.Planned > 0 {
			m.Progress = 65 + 35*min(len(m.Applied), m.Planned)/m.Planned
		}
	}
	if e.Message != "" && (e.Level == "error" || e.Type == "apply_complete" || e.Type == "apply_errored" || e.Type == "change_summary") {
		m.logLine(e.Message)
	}
}

// endpoint is the DNS name of the first migrated load balancer.
func (s *Service) endpoint(ctx context.Context, lc localCredentials, src *discover.Map) string {
	var names []string
	for _, r := range src.OfKind(discover.KindLoadBalancer) {
		names = append(names, r.LoadBalancer.LBName)
	}
	if len(names) == 0 {
		return ""
	}
	out, err := s.localELB(lc).DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{Names: names})
	if err != nil || len(out.LoadBalancers) == 0 {
		return ""
	}
	return aws.ToString(out.LoadBalancers[0].DNSName)
}
