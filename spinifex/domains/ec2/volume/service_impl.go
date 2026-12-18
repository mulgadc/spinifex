package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"strconv"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/bluebottle/pkg/safecast"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsencryption "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/encryption"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ebsobligation "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/obligation"
	ebspolicy "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/policy"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	ec2tags "github.com/mulgadc/spinifex/spinifex/domains/ec2/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// volumeStateDeleting is the state a delete records as its durable obligation.
// The record carries it until the teardown is complete, which is what makes a
// delete survive a restart and what prevents a second one repeating the work.
const volumeStateDeleting = string(ebsprovider.VolumeStateDeleting)

// Ensure VolumeServiceImpl implements VolumeService.
var _ VolumeService = (*VolumeServiceImpl)(nil)

// Ensure VolumeServiceImpl satisfies vm.VolumeStateUpdater so the manager
// records attachments directly without a daemon-side adapter.
var _ vm.VolumeStateUpdater = (*VolumeServiceImpl)(nil)

// Ensure VolumeServiceImpl satisfies domains/ec2/instance's VolumeDeleter so
// InstanceServiceImpl can call DeleteVolume/DeleteVolumeOnTerminate through
// the dependency wired via SetTerminationDeps.
var _ ec2instance.VolumeDeleter = (*VolumeServiceImpl)(nil)

// DescribeTags reads volume tags from the volume record.
var _ ec2tags.VolumeTagReader = (*VolumeServiceImpl)(nil)

// VolumeServiceImpl handles EBS volume operations with S3 storage.
type VolumeServiceImpl struct {
	config     *config.Config
	store      objectstore.ObjectStore
	bucketName string
	natsConn   *nats.Conn
	snapshotKV jetstream.KeyValue
	provider   ebsprovider.EBSProvider
	metadata   *ebsmetadata.Store

	// The unpublish obligations a cleared attachment records, and what names
	// the node holding the publish. Unset, a detach that leaves one fails.
	obligations   *ebsobligation.Store
	instanceNodes InstanceNodeLocator
	members       func() []string
}

// SetEBSProvider injects the provider boundary used by the control plane. It
// is set once by the composition root; a service without it can serve reads
// from ebsmetadata but cannot allocate, expand or destroy storage.
func (s *VolumeServiceImpl) SetEBSProvider(provider ebsprovider.EBSProvider) {
	s.provider = provider
}

// EBSProvider returns the injected provider boundary. Primarily for
// composition-root tests to observe wiring.
func (s *VolumeServiceImpl) EBSProvider() ebsprovider.EBSProvider {
	return s.provider
}

// MetadataStore returns the control-plane metadata store. Primarily for
// composition-root tests to observe wiring.
func (s *VolumeServiceImpl) MetadataStore() *ebsmetadata.Store {
	return s.metadata
}

// NewVolumeServiceImpl creates a new daemon-side volume service.
// snapshotKV is optional — when non-nil, DeleteVolume uses O(1) KV lookup
// instead of scanning all snapshots in S3.
func NewVolumeServiceImpl(cfg *config.Config, natsConn *nats.Conn, snapshotKV jetstream.KeyValue) *VolumeServiceImpl {
	store := objectstore.NewS3ObjectStoreFromConfig(
		cfg.Predastore.Host,
		cfg.Predastore.Region,
		cfg.Predastore.AccessKey,
		cfg.Predastore.SecretKey,
	)

	return &VolumeServiceImpl{
		config:     cfg,
		store:      store,
		bucketName: cfg.Predastore.Bucket,
		natsConn:   natsConn,
		snapshotKV: snapshotKV,
		metadata:   ebsmetadata.NewStore(store, cfg.Predastore.Bucket),
	}
}

// NewVolumeServiceImplWithStore creates a volume service with a custom ObjectStore (for testing).
func NewVolumeServiceImplWithStore(cfg *config.Config, store objectstore.ObjectStore, natsConn *nats.Conn, snapshotKV ...jetstream.KeyValue) *VolumeServiceImpl {
	bucketName := ""
	if cfg != nil {
		bucketName = cfg.Predastore.Bucket
	}
	svc := &VolumeServiceImpl{
		config:     cfg,
		store:      store,
		bucketName: bucketName,
		natsConn:   natsConn,
		metadata:   ebsmetadata.NewStore(store, bucketName),
	}
	if len(snapshotKV) > 0 {
		svc.snapshotKV = snapshotKV[0]
	}
	return svc
}

// CreateVolume allocates a new EBS volume through the EBS provider and records
// its control-plane metadata document.
func (s *VolumeServiceImpl) CreateVolume(ctx context.Context, input *ec2.CreateVolumeInput, accountID string) (*ec2.Volume, error) {
	return s.createVolume(ctx, input, accountID, ebsprovider.VolumeStateAvailable)
}

// CreateVolumeForPreparation is CreateVolume for an internal caller that must
// write the volume's first contents before anyone else can use it. The record
// is born "creating", which attach, delete, modify, force-detach and snapshot
// all refuse, until CompleteVolumePreparation makes it available.
func (s *VolumeServiceImpl) CreateVolumeForPreparation(ctx context.Context, input *ec2.CreateVolumeInput, accountID string) (*ec2.Volume, error) {
	return s.createVolume(ctx, input, accountID, ebsprovider.VolumeStateCreating)
}

// CompleteVolumePreparation moves a volume made by CreateVolumeForPreparation
// to available. Anything other than an unattached "creating" volume is
// refused, so it cannot release a volume some other path is using.
func (s *VolumeServiceImpl) CompleteVolumePreparation(ctx context.Context, accountID, volumeID string) error {
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(meta *ebsmetadata.Volume) error {
		if meta.TenantID != accountID {
			return errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		if meta.State != string(ebsprovider.VolumeStateCreating) || meta.AttachedInstance != "" {
			return awserrors.Errorf(awserrors.ErrorIncorrectState, "volume %s is %q, not an unattached creating volume", volumeID, meta.State)
		}
		meta.State = string(ebsprovider.VolumeStateAvailable)
		return nil
	})
	if err != nil {
		return volumeWriteError(ctx, "CompleteVolumePreparation", volumeID, err)
	}
	slog.InfoContext(ctx, "Volume preparation completed", "volumeId", volumeID)
	return nil
}

// DiscardVolumePreparation deletes a volume whose preparation failed. Only an
// unattached "creating" volume in the caller's account qualifies; the caller
// must already know no export of it can still be live.
func (s *VolumeServiceImpl) DiscardVolumePreparation(ctx context.Context, accountID, volumeID string) error {
	if err := s.requireProvider(ctx, "DiscardVolumePreparation"); err != nil {
		return err
	}
	meta, err := s.getVolumeMetadata(ctx, accountID, volumeID)
	if err != nil {
		return err
	}
	if meta.TenantID != accountID {
		return errors.New(awserrors.ErrorInvalidVolumeNotFound)
	}
	if meta.State != string(ebsprovider.VolumeStateCreating) || meta.AttachedInstance != "" {
		return awserrors.Errorf(awserrors.ErrorIncorrectState, "volume %s is %q, not an unattached creating volume", volumeID, meta.State)
	}
	// Snapshots refuse a creating volume, so none can depend on this one.
	if err := s.provider.DeleteVolume(ctx, ebsprovider.DeleteVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, Handle: meta.ProviderHandle,
	}); err != nil {
		return awserrors.Errorf(awserrors.ErrorServerInternal, "delete volume %s: %v", volumeID, err)
	}
	if err := s.metadata.DeleteVolume(ctx, accountID, volumeID); err != nil && !objectstore.IsNoSuchKeyError(err) {
		return awserrors.Errorf(awserrors.ErrorServerInternal, "delete volume metadata %s: %v", volumeID, err)
	}
	slog.InfoContext(ctx, "Volume preparation discarded", "volumeId", volumeID)
	return nil
}

// volumeCreatePlan is a validated create request with its chosen volume ID.
type volumeCreatePlan struct {
	volumeID         string
	az               string
	size             int64
	volumeType       string
	iops             int
	throughput       int
	snapshotID       string
	sourceVolumeName string
	tags             map[string]string
	params           json.RawMessage
}

func (s *VolumeServiceImpl) createVolume(ctx context.Context, input *ec2.CreateVolumeInput, accountID string, initialState ebsprovider.VolumeState) (*ec2.Volume, error) {
	p, err := s.planVolumeCreate(ctx, input, accountID)
	if err != nil {
		return nil, err
	}
	volumeID, size, volumeType := p.volumeID, p.size, p.volumeType
	now := time.Now()

	// SourceVolumeName must travel with the snapshot ID: a clone resolves its
	// base blocks against the source volume's prefix, and the provider rejects
	// a snapshot source without it.
	created, err := s.provider.CreateVolume(ctx, p.providerRequest())
	if err != nil {
		slog.ErrorContext(ctx, "CreateVolume: provider allocation failed", "volumeId", volumeID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if created == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// The control plane cannot see how a provider encrypts its volumes, but this
	// shared config knob is the one the provider resolves the same way.
	encrypted, err := ebsencryption.Enabled(s.config.Viperblock.EncryptionKeyFile)
	if err != nil {
		slog.ErrorContext(ctx, "CreateVolume: failed to load encryption key", "volumeId", volumeID, "err", err)
		_ = s.provider.DeleteVolume(ctx, ebsprovider.DeleteVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, Handle: created.Handle})
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.metadata.CreateVolume(ctx, p.document(accountID, initialState, now, created.Handle, encrypted)); err != nil {
		slog.ErrorContext(ctx, "CreateVolume: failed to persist provider metadata", "volumeId", volumeID, "err", err)
		// A failed write may still land later, so the provider volume stays; the
		// orphan listing shows it if no document ever names it.
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CreateVolume completed", "volumeId", volumeID, "size", size, "type", volumeType)
	return p.output(initialState, now, encrypted), nil
}

func (p volumeCreatePlan) providerRequest() ebsprovider.CreateVolumeRequest {
	return ebsprovider.CreateVolumeRequest{
		Versioned:              ebsprovider.NewVersioned(),
		VolumeID:               p.volumeID,
		CapacityRange:          ebsprovider.CapacityRange{RequiredBytes: p.size * 1024 * 1024 * 1024},
		AvailabilityZone:       p.az,
		SourceSnapshotID:       p.snapshotID,
		SourceSnapshotVolumeID: p.sourceVolumeName,
		Parameters:             p.params,
	}
}

func (p volumeCreatePlan) document(accountID string, state ebsprovider.VolumeState, now time.Time, handle string, encrypted bool) ebsmetadata.Volume {
	return ebsmetadata.Volume{
		VolumeID: p.volumeID, TenantID: accountID, CapacityGiB: safecast.Int64ToUint64(p.size), State: string(state),
		CreatedAt: now, AvailabilityZone: p.az, VolumeType: p.volumeType,
		IOPS: p.iops, Throughput: p.throughput, SnapshotID: p.snapshotID, Tags: p.tags, ProviderHandle: handle,
		Encrypted: encrypted,
	}
}

func (p volumeCreatePlan) output(state ebsprovider.VolumeState, now time.Time, encrypted bool) *ec2.Volume {
	return &ec2.Volume{VolumeId: aws.String(p.volumeID), Size: aws.Int64(p.size), VolumeType: aws.String(p.volumeType),
		State: aws.String(string(state)), AvailabilityZone: aws.String(p.az), CreateTime: aws.Time(now),
		Iops: aws.Int64(int64(p.iops)), Throughput: aws.Int64(int64(p.throughput)), Encrypted: aws.Bool(encrypted),
		SnapshotId: aws.String(p.snapshotID), MultiAttachEnabled: aws.Bool(false), Tags: awstags.MapToEC2(p.tags)}
}

// planVolumeCreate validates a create request and chooses its volume ID. It
// makes no provider call and writes nothing.
func (s *VolumeServiceImpl) planVolumeCreate(ctx context.Context, input *ec2.CreateVolumeInput, accountID string) (volumeCreatePlan, error) {
	if input == nil {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// The owning account is a key segment, so an untenanted volume has nowhere
	// to be written. Refuse at the boundary rather than in the key builder.
	if accountID == "" {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorAuthFailure)
	}

	if input.VolumeType != nil {
		if err := ebspolicy.ValidateVolumeType(*input.VolumeType); err != nil {
			return volumeCreatePlan{}, err
		}
	}
	volumeType := ebspolicy.VolumeTypeGP3

	// Validate availability zone matches this node's AZ
	if input.AvailabilityZone == nil || *input.AvailabilityZone == "" {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if *input.AvailabilityZone != s.config.AZ {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidAvailabilityZone)
	}

	// If creating from snapshot, read snapshot metadata to get defaults
	var snapshotID string
	var sourceVolumeName string
	var snapshotSizeGiB int64

	if input.SnapshotId != nil && *input.SnapshotId != "" {
		snapshotID = *input.SnapshotId
		// The ownership check is the key: a snapshot outside the caller's prefix
		// is not found, so the endpoint never confirms another account's IDs.
		snapMeta, err := s.metadata.GetSnapshot(ctx, accountID, snapshotID)
		if err != nil && !ebsmetadata.IsAbsent(err) {
			slog.ErrorContext(ctx, "CreateVolume: snapshot read failed", "snapshotId", snapshotID, "err", err)
			return volumeCreatePlan{}, errors.New(awserrors.ErrorServerInternal)
		}
		if err != nil || snapMeta.Hidden() {
			slog.ErrorContext(ctx, "CreateVolume: snapshot not found", "snapshotId", snapshotID, "err", err)
			return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidSnapshotNotFound)
		}
		// A pending snapshot's contents are not readable yet, and an errored
		// one's never are.
		if !snapMeta.Ready() {
			return volumeCreatePlan{}, snapMeta.NotReadyError()
		}
		sourceVolumeName = snapMeta.VolumeID
		snapshotSizeGiB = snapMeta.VolumeSize
	}

	// Validate size (1-16384 GiB). When creating from snapshot, size can be
	// omitted (defaults to snapshot size) or must be >= snapshot size.
	var size int64
	if input.Size != nil {
		if *input.Size < 1 || *input.Size > 16384 {
			return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		if snapshotSizeGiB > 0 && *input.Size < snapshotSizeGiB {
			slog.ErrorContext(ctx, "CreateVolume: requested size smaller than snapshot", "size", *input.Size, "snapshotSize", snapshotSizeGiB)
			return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		size = *input.Size
	} else if snapshotSizeGiB > 0 {
		size = snapshotSizeGiB
	} else {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	volumeID := awsidentifiers.GenerateResourceID("vol")

	// Honor caller-supplied Iops for gp3, else the 3000 baseline. The ceiling is
	// min(16000, 500*size) but never below the free baseline, so small volumes
	// still get 3000.
	iops := ebspolicy.DefaultGP3IOPS
	if input.Iops != nil {
		iops = int(*input.Iops)
	}
	maxIOPS := min(max(int(size)*ebspolicy.GP3IOPSPerGiB, ebspolicy.DefaultGP3IOPS), ebspolicy.MaxGP3IOPS)
	if iops < ebspolicy.DefaultGP3IOPS || iops > maxIOPS {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// Honor caller-supplied Throughput for gp3, else the 125 MiB/s baseline.
	// Range is flat (125-1000), unlike Iops it does not scale with size.
	throughput := ebspolicy.DefaultGP3Throughput
	if input.Throughput != nil {
		throughput = int(*input.Throughput)
	}
	if throughput < ebspolicy.DefaultGP3Throughput || throughput > ebspolicy.MaxGP3Throughput {
		return volumeCreatePlan{}, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	slog.InfoContext(ctx, "CreateVolume", "volumeId", volumeID, "size", size, "type", volumeType,
		"az", *input.AvailabilityZone, "snapshotId", snapshotID)

	tags := awstags.Extract(input.TagSpecifications, "volume")

	if err := s.requireProvider(ctx, "CreateVolume"); err != nil {
		return volumeCreatePlan{}, err
	}

	params, err := ebsprovider.NewVolumeParameters(volumeType)
	if err != nil {
		slog.ErrorContext(ctx, "CreateVolume: encode provider parameters failed", "volumeId", volumeID, "err", err)
		return volumeCreatePlan{}, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.metadata.CheckVolumeCreate(accountID, volumeID); err != nil {
		slog.ErrorContext(ctx, "CreateVolume: the volume document cannot be written", "volumeId", volumeID, "err", err)
		return volumeCreatePlan{}, errors.New(awserrors.ErrorServerInternal)
	}

	return volumeCreatePlan{
		volumeID: volumeID, az: *input.AvailabilityZone, size: size, volumeType: volumeType,
		iops: iops, throughput: throughput, snapshotID: snapshotID, sourceVolumeName: sourceVolumeName,
		tags: tags, params: params,
	}, nil
}

// requireProvider fails the call when no EBS provider is wired. Every write
// path delegates allocation to the provider, so a nil one is a wiring fault
// rather than a mode the control plane can serve.
func (s *VolumeServiceImpl) requireProvider(ctx context.Context, op string) error {
	if s.provider == nil {
		slog.ErrorContext(ctx, "no EBS provider configured", "op", op)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// describeVolumesValidFilters defines the set of filter names accepted by DescribeVolumes.
var describeVolumesValidFilters = map[string]bool{
	"volume-id":              true,
	"status":                 true,
	"size":                   true,
	"volume-type":            true,
	"attachment.instance-id": true,
	"attachment.status":      true,
	"attachment.device":      true,
	"availability-zone":      true,
	"snapshot-id":            true,
	"tag-key":                true,
	"tag-value":              true,
}

// The ranges are 5 to 500 for DescribeVolumes and DescribeVolumesModifications
// and 5 to 1000 for DescribeVolumeStatus. DescribeVolumes caps a larger value at
// 500, because the AWS CLI sends 1000 by default.
var describeVolumesPaging = paging.EC2{
	MaxResults: 500,
	Clamp:      true,
	TooSmall:   "Value ( %d ) for parameter maxResults is invalid. Expecting a value greater than 5.",
	WithIDs:    "The parameter volumeIdSet cannot be used with the parameter maxResults",
}

var describeVolumeStatusPaging = paging.EC2{
	MaxResults: 1000,
	TooLarge:   "Value ( %d ) for parameter maxResults is invalid. Expecting a value less than or equal to 1000.",
	TooSmall:   "Value ( %d ) for parameter maxResults is invalid. Expecting a value greater than 5.",
	WithIDs:    "The parameter volumeIdSet cannot be used with the parameter maxResults",
}

var describeVolumesModificationsPaging = paging.EC2{
	MaxResults: 500,
	TooLarge:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value less than or equal to 500.",
	TooSmall:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value greater than or equal to 5.",
}

// DescribeVolumes lists EBS volumes from their volume metadata documents.
func (s *VolumeServiceImpl) DescribeVolumes(ctx context.Context, input *ec2.DescribeVolumesInput, accountID string) (*ec2.DescribeVolumesOutput, error) {
	if input == nil {
		input = &ec2.DescribeVolumesInput{}
	}

	slog.InfoContext(ctx, "Describing volumes", "volumeIds", input.VolumeIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeVolumesValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeVolumes: invalid filter", "err", err)
		return nil, err
	}
	pageReq, err := describeVolumesPaging.Parse("DescribeVolumes", input.MaxResults, input.NextToken, len(input.VolumeIds))
	if err != nil {
		return nil, err
	}

	// Fast path: specific volume IDs requested. Fetch each document
	// directly instead of enumerating every volume in the bucket.
	if len(input.VolumeIds) > 0 {
		results := s.fetchVolumesByIDs(ctx, input.VolumeIds, accountID)
		volumes := make([]*ec2.Volume, 0, len(results))
		for _, r := range results {
			if r.err != nil {
				return nil, r.err
			}
			if r.volume == nil {
				continue // nil VolumeIds entry
			}
			if len(parsedFilters) == 0 || volumeMatchesFilters(r.volume, parsedFilters) {
				volumes = append(volumes, r.volume)
			}
		}
		return pageVolumes(ctx, volumes, pageReq), nil
	}

	// Slow path: no specific IDs requested, list the caller's prefix. No other
	// account's document is read, so none has to be filtered out here.
	metadata, err := s.metadata.ListVolumes(ctx, accountID)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	volumes := make([]*ec2.Volume, 0, len(metadata))
	for _, meta := range metadata {
		volume := metadataVolumeToEC2(meta)
		if len(parsedFilters) == 0 || volumeMatchesFilters(volume, parsedFilters) {
			volumes = append(volumes, volume)
		}
	}
	return pageVolumes(ctx, volumes, pageReq), nil
}

func pageVolumes(ctx context.Context, volumes []*ec2.Volume, req paging.Request) *ec2.DescribeVolumesOutput {
	page, next := paging.EC2Page(volumes, func(v *ec2.Volume) string { return *v.VolumeId }, req)
	slog.InfoContext(ctx, "DescribeVolumes completed", "count", len(page))
	return &ec2.DescribeVolumesOutput{Volumes: page, NextToken: next}
}

// volumeMatchesFilters checks whether an ec2.Volume satisfies all parsed awsfilters.
func volumeMatchesFilters(vol *ec2.Volume, filters map[string][]string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}

		var field string
		switch name {
		case "volume-id":
			if vol.VolumeId != nil {
				field = *vol.VolumeId
			}
		case "status":
			if vol.State != nil {
				field = *vol.State
			}
		case "size":
			if vol.Size != nil {
				field = strconv.FormatInt(*vol.Size, 10)
			}
		case "volume-type":
			if vol.VolumeType != nil {
				field = *vol.VolumeType
			}
		case "attachment.instance-id":
			if !volumeAttachmentMatchesAny(vol.Attachments, func(a *ec2.VolumeAttachment) string {
				if a.InstanceId != nil {
					return *a.InstanceId
				}
				return ""
			}, values) {
				return false
			}
			continue
		case "attachment.status":
			if !volumeAttachmentMatchesAny(vol.Attachments, func(a *ec2.VolumeAttachment) string {
				if a.State != nil {
					return *a.State
				}
				return ""
			}, values) {
				return false
			}
			continue
		case "attachment.device":
			if !volumeAttachmentMatchesAny(vol.Attachments, func(a *ec2.VolumeAttachment) string {
				if a.Device != nil {
					return *a.Device
				}
				return ""
			}, values) {
				return false
			}
			continue
		case "availability-zone":
			if vol.AvailabilityZone != nil {
				field = *vol.AvailabilityZone
			}
		case "snapshot-id":
			if vol.SnapshotId != nil {
				field = *vol.SnapshotId
			}
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	tags := awsfilters.EC2TagsToMap(vol.Tags)
	return awsfilters.MatchesTags(filters, tags)
}

// volumeAttachmentMatchesAny checks if any attachment's field matches any filter value.
func volumeAttachmentMatchesAny(attachments []*ec2.VolumeAttachment, fieldFn func(*ec2.VolumeAttachment) string, values []string) bool {
	if len(attachments) == 0 {
		return false
	}
	return slices.ContainsFunc(attachments, func(a *ec2.VolumeAttachment) bool {
		return awsfilters.MatchesAny(values, fieldFn(a))
	})
}

// DescribeVolumeStatus returns the status of one or more EBS volumes
// describeVolumeStatusValidFilters defines the set of filter names accepted by DescribeVolumeStatus.
var describeVolumeStatusValidFilters = map[string]bool{
	"volume-id":            true,
	"volume-status.status": true,
	"availability-zone":    true,
}

func (s *VolumeServiceImpl) DescribeVolumeStatus(ctx context.Context, input *ec2.DescribeVolumeStatusInput, accountID string) (*ec2.DescribeVolumeStatusOutput, error) {
	if input == nil {
		input = &ec2.DescribeVolumeStatusInput{}
	}

	slog.InfoContext(ctx, "DescribeVolumeStatus", "volumeIds", input.VolumeIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeVolumeStatusValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeVolumeStatus: invalid filter", "err", err)
		return nil, err
	}
	pageReq, err := describeVolumeStatusPaging.Parse("DescribeVolumeStatus", input.MaxResults, input.NextToken, len(input.VolumeIds))
	if err != nil {
		return nil, err
	}

	statusItems, err := s.describeVolumeStatus(ctx, input, accountID, parsedFilters)
	if err != nil {
		return nil, err
	}
	page, next := paging.EC2Page(statusItems, func(i *ec2.VolumeStatusItem) string { return *i.VolumeId }, pageReq)
	slog.InfoContext(ctx, "DescribeVolumeStatus completed", "count", len(page))
	return &ec2.DescribeVolumeStatusOutput{VolumeStatuses: page, NextToken: next}, nil
}

// volumeStatusMatchesFilters checks whether a VolumeStatusItem satisfies all parsed awsfilters.
func volumeStatusMatchesFilters(item *ec2.VolumeStatusItem, filters map[string][]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			// VolumeStatusItems don't have tags; any tag filter means no match.
			return false
		}

		var field string
		switch name {
		case "volume-id":
			if item.VolumeId != nil {
				field = *item.VolumeId
			}
		case "volume-status.status":
			if item.VolumeStatus != nil && item.VolumeStatus.Status != nil {
				field = *item.VolumeStatus.Status
			}
		case "availability-zone":
			if item.AvailabilityZone != nil {
				field = *item.AvailabilityZone
			}
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}
	return true
}

// describeVolumeStatus answers from the ebsmetadata index. Volume health is
// static: the control plane has no per-volume health signal to report, so
// every known volume reports ok.
func (s *VolumeServiceImpl) describeVolumeStatus(ctx context.Context, input *ec2.DescribeVolumeStatusInput, accountID string, parsedFilters map[string][]string) ([]*ec2.VolumeStatusItem, error) {
	var statusItems []*ec2.VolumeStatusItem

	// Fast path: specific volume IDs requested. Fetch each document directly
	// rather than listing the prefix to answer for a handful of volumes.
	if len(input.VolumeIds) > 0 {
		for _, r := range s.fetchVolumeMetasByIDs(ctx, input.VolumeIds, accountID) {
			if r.err != nil {
				return nil, r.err
			}
			if r.absent {
				continue // nil VolumeIds entry
			}
			item := metadataVolumeStatusItem(r.meta)
			if len(parsedFilters) > 0 && !volumeStatusMatchesFilters(item, parsedFilters) {
				continue
			}
			statusItems = append(statusItems, item)
		}
		return statusItems, nil
	}

	metas, err := s.metadata.ListVolumes(ctx, accountID)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	for _, meta := range metas {
		item := metadataVolumeStatusItem(meta)
		if len(parsedFilters) > 0 && !volumeStatusMatchesFilters(item, parsedFilters) {
			continue
		}
		statusItems = append(statusItems, item)
	}
	return statusItems, nil
}

// metadataVolumeStatusItem builds a static-health VolumeStatusItem from an
// ebsmetadata document.
func metadataVolumeStatusItem(meta ebsmetadata.Volume) *ec2.VolumeStatusItem {
	return &ec2.VolumeStatusItem{
		VolumeId:         aws.String(meta.VolumeID),
		AvailabilityZone: aws.String(meta.AvailabilityZone),
		VolumeStatus: &ec2.VolumeStatusInfo{
			Status: aws.String("ok"),
			Details: []*ec2.VolumeStatusDetails{
				{Name: aws.String("io-enabled"), Status: aws.String("passed")},
				{Name: aws.String("io-performance"), Status: aws.String("not-applicable")},
			},
		},
		Actions: []*ec2.VolumeStatusAction{},
		Events:  []*ec2.VolumeStatusEvent{},
	}
}

// volumeModificationTimeFormat is the AWS-CLI compatible RFC3339-ish format
// used both for response serialisation and for filter equality on time fields.
// Round-tripping a value through this format and back into a filter must match.
const volumeModificationTimeFormat = "2006-01-02T15:04:05.000Z"

// describeVolumesModificationsValidFilters defines the set of filter names
// accepted by DescribeVolumesModifications.
var describeVolumesModificationsValidFilters = map[string]bool{
	"modification-state":   true,
	"original-iops":        true,
	"original-size":        true,
	"original-volume-type": true,
	"start-time":           true,
	"target-iops":          true,
	"target-size":          true,
	"target-volume-type":   true,
	"volume-id":            true,
}

// ebsModificationToEC2 converts a persisted ebsmetadata.VolumeModification
// into the AWS SDK shape returned by ModifyVolume /
// DescribeVolumesModifications. volumeID comes from the owning
// ebsmetadata.Volume, since VolumeModification does not duplicate it.
func ebsModificationToEC2(volumeID string, m *ebsmetadata.VolumeModification) *ec2.VolumeModification {
	if m == nil {
		return nil
	}
	out := &ec2.VolumeModification{
		VolumeId:           aws.String(volumeID),
		ModificationState:  aws.String(m.ModificationState),
		Progress:           aws.Int64(m.Progress),
		OriginalSize:       aws.Int64(m.OriginalSize),
		OriginalIops:       aws.Int64(m.OriginalIOPS),
		OriginalVolumeType: aws.String(m.OriginalVolumeType),
		TargetSize:         aws.Int64(m.TargetSize),
		TargetIops:         aws.Int64(m.TargetIOPS),
		TargetVolumeType:   aws.String(m.TargetVolumeType),
		StartTime:          aws.Time(m.StartTime),
	}
	if !m.EndTime.IsZero() {
		out.EndTime = aws.Time(m.EndTime)
	}
	if m.StatusMessage != "" {
		out.StatusMessage = aws.String(m.StatusMessage)
	}
	return out
}

// volumeModificationMatchesFilters checks whether an ec2.VolumeModification
// satisfies all parsed awsfilters.
func volumeModificationMatchesFilters(m *ec2.VolumeModification, filters map[string][]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			// Modifications don't carry tags; any tag filter means no match.
			return false
		}

		var field string
		switch name {
		case "volume-id":
			if m.VolumeId != nil {
				field = *m.VolumeId
			}
		case "modification-state":
			if m.ModificationState != nil {
				field = *m.ModificationState
			}
		case "original-iops":
			if m.OriginalIops != nil {
				field = strconv.FormatInt(*m.OriginalIops, 10)
			}
		case "original-size":
			if m.OriginalSize != nil {
				field = strconv.FormatInt(*m.OriginalSize, 10)
			}
		case "original-volume-type":
			if m.OriginalVolumeType != nil {
				field = *m.OriginalVolumeType
			}
		case "target-iops":
			if m.TargetIops != nil {
				field = strconv.FormatInt(*m.TargetIops, 10)
			}
		case "target-size":
			if m.TargetSize != nil {
				field = strconv.FormatInt(*m.TargetSize, 10)
			}
		case "target-volume-type":
			if m.TargetVolumeType != nil {
				field = *m.TargetVolumeType
			}
		case "start-time":
			if m.StartTime != nil {
				field = m.StartTime.UTC().Format(volumeModificationTimeFormat)
			}
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}
	return true
}

// DescribeVolumesModifications returns the most recent modification record
// for one or more EBS volumes. Volumes that have never been modified are
// silently omitted from both fast and slow paths.
func (s *VolumeServiceImpl) DescribeVolumesModifications(ctx context.Context, input *ec2.DescribeVolumesModificationsInput, accountID string) (*ec2.DescribeVolumesModificationsOutput, error) {
	if input == nil {
		input = &ec2.DescribeVolumesModificationsInput{}
	}

	slog.InfoContext(ctx, "DescribeVolumesModifications", "volumeIds", input.VolumeIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeVolumesModificationsValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeVolumesModifications: invalid filter", "err", err)
		return nil, err
	}
	// AWS documents no rule against MaxResults with VolumeIds here, so the IDs are paged too.
	pageReq, err := describeVolumesModificationsPaging.Parse("DescribeVolumesModifications", input.MaxResults, input.NextToken, 0)
	if err != nil {
		return nil, err
	}

	var modifications []*ec2.VolumeModification

	if len(input.VolumeIds) > 0 {
		results := s.fetchVolumeModificationsByIDs(ctx, input.VolumeIds, accountID)
		for i, vid := range input.VolumeIds {
			if vid == nil {
				continue
			}
			if results[i].err != nil {
				slog.ErrorContext(ctx, "DescribeVolumesModifications volume read failed", "volumeId", *vid, "err", results[i].err)
				return nil, results[i].err
			}
		}
		seen := make(map[string]bool, len(results))
		for _, r := range results {
			// A repeated ID would stop the page token from moving forward.
			if r.modification == nil || seen[*r.modification.VolumeId] {
				continue
			}
			seen[*r.modification.VolumeId] = true
			if len(parsedFilters) > 0 && !volumeModificationMatchesFilters(r.modification, parsedFilters) {
				continue
			}
			modifications = append(modifications, r.modification)
		}
		return pageVolumeModifications(ctx, modifications, pageReq), nil
	}

	metas, err := s.metadata.ListVolumes(ctx, accountID)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var volumeIDFilterValues []string
	if parsedFilters != nil {
		volumeIDFilterValues = parsedFilters["volume-id"]
	}

	for _, meta := range metas {
		if len(volumeIDFilterValues) > 0 && !awsfilters.MatchesAny(volumeIDFilterValues, meta.VolumeID) {
			continue
		}
		if meta.Modification == nil {
			continue
		}
		mod := ebsModificationToEC2(meta.VolumeID, meta.Modification)
		if len(parsedFilters) > 0 && !volumeModificationMatchesFilters(mod, parsedFilters) {
			continue
		}
		modifications = append(modifications, mod)
	}
	return pageVolumeModifications(ctx, modifications, pageReq), nil
}

func pageVolumeModifications(ctx context.Context, mods []*ec2.VolumeModification, req paging.Request) *ec2.DescribeVolumesModificationsOutput {
	page, next := paging.EC2Page(mods, func(m *ec2.VolumeModification) string { return *m.VolumeId }, req)
	slog.InfoContext(ctx, "DescribeVolumesModifications completed", "count", len(page))
	return &ec2.DescribeVolumesModificationsOutput{VolumesModifications: page, NextToken: next}
}

// volumeModificationResult bundles a per-ID lookup result so the fast path
// can preserve input ordering and surface errors after the bounded fan-out.
type volumeModificationResult struct {
	modification *ec2.VolumeModification
	err          error
}

// fetchVolumeModificationsByIDs reads each requested volume's document through
// fetchVolumeMetasByIDs, returning results positionally aligned with volumeIDs.
// Each per-ID error is the one fetchVolumeMetasByIDs gave.
func (s *VolumeServiceImpl) fetchVolumeModificationsByIDs(ctx context.Context, volumeIDs []*string, accountID string) []volumeModificationResult {
	metas := s.fetchVolumeMetasByIDs(ctx, volumeIDs, accountID)
	results := make([]volumeModificationResult, len(metas))
	for i, r := range metas {
		switch {
		case r.err != nil:
			results[i] = volumeModificationResult{err: r.err}
		case r.absent:
		default:
			results[i] = volumeModificationResult{modification: ebsModificationToEC2(r.meta.VolumeID, r.meta.Modification)}
		}
	}
	return results
}

// volumeFetchResult bundles a single volume-ID lookup result so the fast path
// can preserve input ordering and surface per-ID errors after the parallel
// fan-out, matching fetchVolumeModificationsByIDs.
type volumeFetchResult struct {
	volume *ec2.Volume
	err    error
}

// fetchVolumesByIDs fetches each requested volume's ebsmetadata document
// directly via GetVolume, instead of listing the account's prefix.
func (s *VolumeServiceImpl) fetchVolumesByIDs(ctx context.Context, volumeIDs []*string, accountID string) []volumeFetchResult {
	metas := s.fetchVolumeMetasByIDs(ctx, volumeIDs, accountID)
	results := make([]volumeFetchResult, len(metas))
	for i, r := range metas {
		switch {
		case r.err != nil:
			results[i] = volumeFetchResult{err: r.err}
		case r.absent:
		default:
			results[i] = volumeFetchResult{volume: metadataVolumeToEC2(r.meta)}
		}
	}
	return results
}

// volumeMetaResult bundles a per-ID document lookup. absent marks a nil entry
// in the requested IDs, which is neither a document nor an error.
type volumeMetaResult struct {
	meta   ebsmetadata.Volume
	absent bool
	err    error
}

// describeByIDsBudget bounds the reads of one explicit-ID describe. It ends
// inside the gateway's 30-second reply timeout, so a request that cannot finish
// fails here and stops loading the store instead of reading on for no one.
const describeByIDsBudget = 25 * time.Second

// fetchVolumeMetasByIDs reads each requested volume's document, at most
// FetchConcurrency at once, returning results positionally aligned with
// volumeIDs. A missing document or a cross-tenant volume both surface as
// InvalidVolume.NotFound; any other store error, and every ID left unread when
// the deadline passes, surfaces as ErrorServerInternal.
func (s *VolumeServiceImpl) fetchVolumeMetasByIDs(ctx context.Context, volumeIDs []*string, accountID string) []volumeMetaResult {
	ctx, cancel := context.WithTimeout(ctx, describeByIDsBudget)
	defer cancel()

	results := make([]volumeMetaResult, len(volumeIDs))
	slots := make(chan struct{}, ebsmetadata.FetchConcurrency)
	var wg sync.WaitGroup

	for i, id := range volumeIDs {
		if id == nil {
			results[i] = volumeMetaResult{absent: true}
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		// select picks either ready case, so the deadline is checked again.
		if ctx.Err() != nil {
			results[i] = volumeMetaResult{err: errors.New(awserrors.ErrorServerInternal)}
			continue
		}
		wg.Add(1)
		go func(idx int, volID string) {
			defer wg.Done()
			defer func() { <-slots }()
			// The worker can start after the deadline the dispatcher checked.
			if ctx.Err() != nil {
				results[idx] = volumeMetaResult{err: errors.New(awserrors.ErrorServerInternal)}
				return
			}
			meta, err := s.metadata.GetVolume(ctx, accountID, volID)
			if err != nil {
				switch {
				case objectstore.IsNoSuchKeyError(err):
					results[idx] = volumeMetaResult{err: errors.New(awserrors.ErrorInvalidVolumeNotFound)}
				default:
					results[idx] = volumeMetaResult{err: errors.New(awserrors.ErrorServerInternal)}
				}
				return
			}
			// The read was scoped to the caller's prefix, so the document is
			// theirs by construction. The comparison stays as an assertion.
			if meta.TenantID != accountID {
				results[idx] = volumeMetaResult{err: errors.New(awserrors.ErrorInvalidVolumeNotFound)}
				return
			}
			results[idx] = volumeMetaResult{meta: meta}
		}(i, *id)
	}

	wg.Wait()
	return results
}

// metadataVolumeToEC2 renders an ebsmetadata document as the AWS SDK volume
// shape. Fields that are zero because they were never set are omitted rather
// than surfaced as a misleading 0 or empty string.
func metadataVolumeToEC2(meta ebsmetadata.Volume) *ec2.Volume {
	// An empty State is internal drift, not a valid AWS state. Derive the
	// effective state from ground truth (the attachment) rather than blindly
	// rendering "available", which would hide an empty-but-attached volume.
	state := meta.State
	if state == "" {
		if meta.AttachedInstance != "" {
			state = "in-use"
		} else {
			state = "available"
		}
	}
	volumeType := meta.VolumeType
	if volumeType == "" {
		volumeType = "gp3"
	}
	volume := &ec2.Volume{
		VolumeId: aws.String(meta.VolumeID), Size: aws.Int64(safecast.Uint64ToInt64(meta.CapacityGiB)),
		State: aws.String(state), AvailabilityZone: aws.String(meta.AvailabilityZone), CreateTime: aws.Time(meta.CreatedAt),
		VolumeType: aws.String(volumeType), Encrypted: aws.Bool(meta.Encrypted), Tags: awstags.MapToEC2(meta.Tags),
		// AWS reports SnapshotId as "" for a volume not made from a snapshot.
		SnapshotId: aws.String(meta.SnapshotID), MultiAttachEnabled: aws.Bool(false),
		// DescribeVolumes renders an unattached volume's attachmentSet empty.
		Attachments: []*ec2.VolumeAttachment{},
	}
	if meta.IOPS > 0 {
		volume.Iops = aws.Int64(int64(meta.IOPS))
	}
	if meta.Throughput > 0 {
		volume.Throughput = aws.Int64(int64(meta.Throughput))
	}
	if meta.AttachedInstance != "" {
		// A recorded attachment on a volume that is not in-use is drift, so the
		// attachment reports detached rather than claiming a live attach.
		attachState := "attached"
		if meta.State != "in-use" {
			attachState = "detached"
		}
		volume.Attachments = []*ec2.VolumeAttachment{{VolumeId: aws.String(meta.VolumeID), InstanceId: aws.String(meta.AttachedInstance), Device: aws.String(meta.DeviceName), State: aws.String(attachState), DeleteOnTermination: aws.Bool(meta.DeleteOnTermination), AttachTime: aws.Time(meta.AttachedAt)}}
	}
	return volume
}

// VolumeTags returns the tags on the account's volume records, keyed by volume
// ID. A nil volumeIDs lists every volume, as DescribeVolumes does; an ID with
// no record is left out.
func (s *VolumeServiceImpl) VolumeTags(ctx context.Context, accountID string, volumeIDs []string) (map[string]map[string]string, error) {
	out := make(map[string]map[string]string)
	if volumeIDs == nil {
		metas, err := s.metadata.ListVolumes(ctx, accountID)
		if err != nil {
			return nil, fmt.Errorf("list volumes: %w", err)
		}
		for _, meta := range metas {
			if len(meta.Tags) > 0 {
				out[meta.VolumeID] = meta.Tags
			}
		}
		return out, nil
	}
	results := ebsmetadata.FetchByIDs(ctx, volumeIDs, func(ctx context.Context, id string) (ebsmetadata.Volume, error) {
		return s.metadata.GetVolume(ctx, accountID, id)
	})
	for i, r := range results {
		if objectstore.IsNoSuchKeyError(r.Err) {
			continue
		}
		if r.Err != nil {
			return nil, fmt.Errorf("get volume %s: %w", volumeIDs[i], r.Err)
		}
		if len(r.Document.Tags) > 0 {
			out[r.Document.VolumeID] = r.Document.Tags
		}
	}
	return out, nil
}

// VolumeIDs returns the IDs of the account's volume records from the key
// listing alone, so a paged reader can then read only the records it returns.
func (s *VolumeServiceImpl) VolumeIDs(ctx context.Context, accountID string) ([]string, error) {
	ids, err := s.metadata.ListVolumeIDs(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("list volume ids: %w", err)
	}
	return ids, nil
}

// GetVolumeMetadata reads the control-plane document for a volume. It is the
// ownership and attachment record the daemon validates attach/detach against.
func (s *VolumeServiceImpl) GetVolumeMetadata(accountID, volumeID string) (ebsmetadata.Volume, error) {
	return s.getVolumeMetadata(context.Background(), accountID, volumeID)
}

// getVolumeMetadata is GetVolumeMetadata carrying the caller's context. A
// missing document is remapped to InvalidVolume.NotFound so callers surface the
// AWS error rather than a store error.
func (s *VolumeServiceImpl) getVolumeMetadata(ctx context.Context, accountID, volumeID string) (ebsmetadata.Volume, error) {
	meta, err := s.metadata.GetVolume(ctx, accountID, volumeID)
	if err != nil {
		if ebsmetadata.IsAbsent(err) {
			slog.WarnContext(ctx, "volume metadata not found", "volumeId", volumeID)
			return ebsmetadata.Volume{}, errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		return ebsmetadata.Volume{}, fmt.Errorf("get volume metadata: %w", err)
	}
	return meta, nil
}

// ModifyVolume modifies an EBS volume (grow-only, refused while attached).
func (s *VolumeServiceImpl) ModifyVolume(ctx context.Context, input *ec2.ModifyVolumeInput, accountID string) (*ec2.ModifyVolumeOutput, error) {
	return s.modifyVolume(ctx, input, accountID, "")
}

// ExpandAttachedToStopped grows a volume still attached to instanceID, which the
// caller has stopped and holds exclusively. Not reachable from the AWS API.
func (s *VolumeServiceImpl) ExpandAttachedToStopped(ctx context.Context, accountID, volumeID, instanceID string, sizeGiB int64) (*ec2.ModifyVolumeOutput, error) {
	if instanceID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return s.modifyVolume(ctx, &ec2.ModifyVolumeInput{VolumeId: aws.String(volumeID), Size: aws.Int64(sizeGiB)}, accountID, instanceID)
}

// modifyVolume grows a volume. An empty stoppedOwner refuses any attached
// volume; otherwise only a volume attached to that instance is accepted.
func (s *VolumeServiceImpl) modifyVolume(ctx context.Context, input *ec2.ModifyVolumeInput, accountID, stoppedOwner string) (*ec2.ModifyVolumeOutput, error) {
	if input == nil || input.VolumeId == nil || *input.VolumeId == "" {
		return nil, errors.New(awserrors.ErrorInvalidVolumeIDMalformed)
	}

	volumeID := *input.VolumeId
	slog.InfoContext(ctx, "ModifyVolume request", "volumeId", volumeID)

	if err := s.requireProvider(ctx, "ModifyVolume"); err != nil {
		return nil, err
	}

	meta, err := s.metadata.GetVolume(ctx, accountID, volumeID)
	if err != nil && !ebsmetadata.IsAbsent(err) {
		slog.ErrorContext(ctx, "ModifyVolume: volume read failed", "volumeId", volumeID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err != nil || meta.TenantID != accountID {
		return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
	}
	originalSize := safecast.Uint64ToInt64(meta.CapacityGiB)
	if input.Size == nil || *input.Size <= originalSize {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	attached := meta.AttachedInstance != "" && meta.State == "in-use"
	if meta.State == string(ebsprovider.VolumeStateCreating) || meta.State == volumeStateDeleting || attached != (stoppedOwner != "") ||
		(attached && meta.AttachedInstance != stoppedOwner) {
		return nil, errors.New(awserrors.ErrorIncorrectState)
	}
	originalType := meta.VolumeType
	if originalType == "" {
		originalType = "gp3"
	}
	originalIOPS := int64(meta.IOPS)

	expanded, err := s.provider.ExpandVolume(ctx, ebsprovider.ExpandVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, Handle: meta.ProviderHandle,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: *input.Size * 1024 * 1024 * 1024},
	})
	if err != nil || expanded == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Persist the modification record on the volume document so a subsequent
	// DescribeVolumesModifications can read it back. Modifications are
	// synchronous, so state is always completed/100.
	now := time.Now()
	meta, err = s.metadata.UpdateVolume(ctx, accountID, volumeID, func(meta *ebsmetadata.Volume) error {
		// The checks above may be stale. A larger expansion that finished first
		// is kept, as the provider only grows.
		nowAttached := meta.AttachedInstance != "" && meta.State == "in-use"
		if meta.State == string(ebsprovider.VolumeStateCreating) || meta.State == volumeStateDeleting ||
			nowAttached != attached || (nowAttached && meta.AttachedInstance != stoppedOwner) {
			return errors.New(awserrors.ErrorIncorrectState)
		}
		meta.CapacityGiB = max(meta.CapacityGiB, safecast.Int64ToUint64(*input.Size))
		if input.VolumeType != nil {
			meta.VolumeType = *input.VolumeType
		}
		if input.Iops != nil {
			meta.IOPS = int(*input.Iops)
		}
		targetType := meta.VolumeType
		if targetType == "" {
			targetType = "gp3"
		}
		meta.Modification = &ebsmetadata.VolumeModification{
			ModificationState:  "completed",
			Progress:           100,
			OriginalSize:       originalSize,
			OriginalIOPS:       originalIOPS,
			OriginalVolumeType: originalType,
			TargetSize:         safecast.Uint64ToInt64(meta.CapacityGiB),
			TargetIOPS:         int64(meta.IOPS),
			TargetVolumeType:   targetType,
			StartTime:          now,
			EndTime:            now,
		}
		return nil
	})
	if awserrors.IsErrorCode(err, awserrors.ErrorIncorrectState) {
		return nil, err
	}
	if err != nil {
		slog.ErrorContext(ctx, "ModifyVolume: failed to record the modification", "volumeId", volumeID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifyVolume completed", "volumeId", volumeID,
		"originalSize", originalSize, "targetSize", meta.Modification.TargetSize)

	return &ec2.ModifyVolumeOutput{VolumeModification: ebsModificationToEC2(volumeID, meta.Modification)}, nil
}

// DeleteVolumeOnTerminate deletes a DeleteOnTermination volume as part of
// instanceID's terminate. Terminate implies detach, so it first clears that
// instance's attachment, which Stop leaves on a Boot volume, then deletes. It
// is metadata-only: there is no live QEMU to hot-unplug on either terminate
// path. A volume already deleting, or attached to another instance, is left
// alone: the reclaimer or the other instance owns it.
func (s *VolumeServiceImpl) DeleteVolumeOnTerminate(ctx context.Context, volumeID, accountID, instanceID string, owed ec2instance.OwedUnpublish) error {
	if err := s.recordTerminateObligation(ctx, accountID, volumeID, owed); err != nil {
		return err
	}
	free, err := s.detachForTerminate(ctx, accountID, volumeID, instanceID)
	if objectstore.IsNoSuchKeyError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("clear attachment before terminate delete: %w", err)
	}
	if !free {
		return nil
	}
	_, err = s.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: &volumeID}, accountID)
	return err
}

// DetachVolumeOnTerminate clears instanceID's attachment on terminate without
// deleting the volume, matching AWS for a DeleteOnTermination=false volume.
// Metadata-only, as DeleteVolumeOnTerminate. A volume deleting, or attached
// to another instance, is not changed.
func (s *VolumeServiceImpl) DetachVolumeOnTerminate(ctx context.Context, volumeID, accountID, instanceID string, owed ec2instance.OwedUnpublish) error {
	if err := s.recordTerminateObligation(ctx, accountID, volumeID, owed); err != nil {
		return err
	}
	if _, err := s.detachForTerminate(ctx, accountID, volumeID, instanceID); err != nil && !objectstore.IsNoSuchKeyError(err) {
		return err
	}
	return nil
}

// ForceDetachVolume clears a volume's attachment in the control plane without
// touching the guest, and is answered by any node rather than the one hosting
// the instance.
//
// The ordinary DetachVolume routes to ec2.cmd.{instanceID} for the QMP unplug,
// so a volume attached to an instance whose host stopped answering can never be
// detached and therefore never deleted. This exists for that deadlock and for
// nothing else.
//
// That host still exports the volume, and the unpublish has to go to it, so
// it cannot be made here. The request records an unpublish obligation naming
// the publish before it clears the attachment, and returns; the node settles
// it once it answers. A failed record clears nothing.
func (s *VolumeServiceImpl) ForceDetachVolume(ctx context.Context, input *ec2.DetachVolumeInput, accountID string) (*ec2.VolumeAttachment, error) {
	if input == nil || input.VolumeId == nil || *input.VolumeId == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	volumeID := *input.VolumeId

	meta, err := s.metadata.GetVolume(ctx, accountID, volumeID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		return nil, awserrors.Errorf(awserrors.ErrorServerInternal, "get volume metadata %s: %v", volumeID, err)
	}
	if meta.TenantID != accountID {
		return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
	}

	// AWS refuses a detach of a volume that is not attached. Clearing would
	// also make a creating volume available, or cancel a recorded delete.
	switch {
	case meta.State == string(ebsprovider.VolumeStateCreating), meta.State == volumeStateDeleting, meta.AttachedInstance == "":
		return nil, awserrors.Errorf(awserrors.ErrorIncorrectState, "Volume '%s' is in the '%s' state.", volumeID, meta.EffectiveState())
	case aws.StringValue(input.InstanceId) != "" && aws.StringValue(input.InstanceId) != meta.AttachedInstance:
		return nil, awserrors.Errorf(awserrors.ErrorInvalidAttachmentNotFound,
			"Volume '%s' is not attached to instance '%s'.", volumeID, aws.StringValue(input.InstanceId))
	}

	previous := meta.AttachedInstance
	nodes, err := s.publishingNodes(previous)
	if err != nil {
		slog.ErrorContext(ctx, "ForceDetachVolume: cannot name the node holding the publish, clearing nothing",
			"volumeId", volumeID, "instanceId", previous, "err", err)
		return nil, errors.New(awserrors.ErrorInternalError)
	}
	if err := s.recordObligations(ctx, meta, nodes); err != nil {
		slog.ErrorContext(ctx, "ForceDetachVolume: failed to record the unpublish obligation, clearing nothing",
			"volumeId", volumeID, "instanceId", previous, "err", err)
		return nil, errors.New(awserrors.ErrorInternalError)
	}

	// The clear names the attachment the obligation was recorded for, so an
	// attachment made since is never cleared.
	observed := meta.Attachment()
	if _, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		if !v.Attachment().Same(observed) {
			return awserrors.Errorf(awserrors.ErrorIncorrectState, "Volume '%s' changed attachment during the detach.", volumeID)
		}
		clearAttachment(v)
		return nil
	}); err != nil {
		return nil, volumeWriteError(ctx, "ForceDetachVolume", volumeID, err)
	}
	slog.WarnContext(ctx, "ForceDetachVolume: attachment cleared, unpublish left to the node holding it",
		"volumeId", volumeID, "previousInstance", previous, "accountId", accountID)

	// AWS answers a detach with the attachment it is tearing down, in state
	// detaching; the export here goes when the node settles the obligation.
	attachment := &ec2.VolumeAttachment{
		VolumeId:   aws.String(volumeID),
		InstanceId: aws.String(previous),
		State:      aws.String("detaching"),
	}
	if meta.DeviceName != "" {
		attachment.Device = aws.String(meta.DeviceName)
	}
	if !meta.AttachedAt.IsZero() {
		attachment.AttachTime = aws.Time(meta.AttachedAt)
	}
	return attachment, nil
}

// DeleteVolume records a durable obligation to destroy an EBS volume and
// returns, matching AWS: DeleteVolume's output is an empty shape and the
// documented state machine has the volume "remain in the deleting state for
// several minutes". It validates, decides every AWS-returnable error, moves the
// volume to "deleting", and leaves the object teardown to VolumeReclaimReaper.
//
// The caller never waits on data. Object deletion costs one round trip per
// object, so the old synchronous form made this call's latency a function of
// the volume's size: no timeout can be both short enough for a control-plane
// request and long enough for a large volume, and the overrun contributed no
// error a caller could act on.
func (s *VolumeServiceImpl) DeleteVolume(ctx context.Context, input *ec2.DeleteVolumeInput, accountID string) (*ec2.DeleteVolumeOutput, error) {
	if input == nil || input.VolumeId == nil || *input.VolumeId == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	volumeID := *input.VolumeId
	slog.InfoContext(ctx, "DeleteVolume request", "volumeId", volumeID)

	if err := s.requireProvider(ctx, "DeleteVolume"); err != nil {
		return nil, err
	}

	// AWS-faithful: an absent volume returns InvalidVolume.NotFound. Any other
	// read failure means the document's state is unknown, so it must not be
	// reported or treated as already deleted.
	meta, err := s.metadata.GetVolume(ctx, accountID, volumeID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		return nil, awserrors.Errorf(awserrors.ErrorServerInternal, "get volume metadata %s: %v", volumeID, err)
	}
	if meta.TenantID != accountID {
		return nil, errors.New(awserrors.ErrorInvalidVolumeNotFound)
	}

	// Snapshot-backed clones read chunk files from the source volume's S3
	// prefix, so a volume a snapshot names is refused before anything is written.
	if meta.State != volumeStateDeleting {
		if err := deleteRefusal(meta); err != nil {
			slog.ErrorContext(ctx, "DeleteVolume: volume is in use", "volumeId", volumeID, "state", meta.State, "attachedInstance", meta.AttachedInstance)
			return nil, err
		}
		if err := s.refuseIfSnapshotted(ctx, accountID, volumeID); err != nil {
			return nil, err
		}
	}

	// The record is the obligation, and the check and the write are one
	// compare-and-set. A volume already deleting is rewritten unchanged, which
	// makes an earlier write whose outcome was unknown durable before success.
	if _, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		if v.State == volumeStateDeleting {
			return nil
		}
		if err := deleteRefusal(*v); err != nil {
			return err
		}
		v.State = volumeStateDeleting
		return nil
	}); err != nil {
		slog.ErrorContext(ctx, "DeleteVolume: failed to record the deletion", "volumeId", volumeID, "err", err)
		return nil, volumeWriteError(ctx, "DeleteVolume", volumeID, err)
	}

	// The fence stops any snapshot recorded after this point. Deleting is
	// final, so a snapshot recorded since the check only makes the reclaim
	// reaper wait until it is deleted.
	if err := s.fenceVolumeForDelete(ctx, accountID, volumeID); err != nil {
		if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorVolumeInUse {
			return nil, err
		}
		slog.WarnContext(ctx, "DeleteVolume: a snapshot was recorded after the check, reclaim waits for it", "volumeId", volumeID)
	}

	slog.InfoContext(ctx, "DeleteVolume accepted", "volumeId", volumeID)

	return &ec2.DeleteVolumeOutput{}, nil
}

// deleteRefusal is VolumeInUse for a volume that is not unattached and
// available. An empty State with no attachment reads as available.
func deleteRefusal(v ebsmetadata.Volume) error {
	if v.AttachedInstance != "" {
		return awserrors.Errorf(awserrors.ErrorVolumeInUse, "Volume %s is currently attached to {%s}", v.VolumeID, v.AttachedInstance)
	}
	if v.EffectiveState() != ebsmetadata.VolumeStateAvailable {
		return awserrors.Errorf(awserrors.ErrorVolumeInUse, "Volume %s is %s", v.VolumeID, v.EffectiveState())
	}
	return nil
}

// refuseIfSnapshotted answers VolumeInUse when volumeID's index names a snapshot.
func (s *VolumeServiceImpl) refuseIfSnapshotted(ctx context.Context, accountID, volumeID string) error {
	_, list, err := s.readSnapshotIndex(ctx, volumeID)
	if err != nil {
		return err
	}
	if first, ok := firstSnapshotID(list); ok {
		return s.snapshotInUseError(ctx, accountID, volumeID, first)
	}
	return nil
}

// readSnapshotIndex reads volumeID's snapshot-index entry. A missing key is a
// nil entry and an empty list.
func (s *VolumeServiceImpl) readSnapshotIndex(ctx context.Context, volumeID string) (jetstream.KeyValueEntry, []string, error) {
	if s.snapshotKV == nil {
		slog.ErrorContext(ctx, "snapshot index: snapshotKV is nil", "volumeId", volumeID)
		return nil, nil, errors.New(awserrors.ErrorServerInternal)
	}
	entry, err := s.snapshotKV.Get(ctx, volumeID)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return nil, nil, nil
	case err != nil:
		slog.ErrorContext(ctx, "snapshot index: KV lookup failed", "volumeId", volumeID, "err", err)
		return nil, nil, errors.New(awserrors.ErrorServerInternal)
	}
	var list []string
	if err := json.Unmarshal(entry.Value(), &list); err != nil {
		slog.ErrorContext(ctx, "snapshot index: KV value unreadable", "volumeId", volumeID, "err", err)
		return nil, nil, errors.New(awserrors.ErrorServerInternal)
	}
	return entry, list, nil
}

// firstSnapshotID returns the first snapshot ID in a volume's index list,
// without copying it; the delete decision needs only one.
func firstSnapshotID(list []string) (string, bool) {
	for _, id := range list {
		if id != ebsmetadata.SnapshotIndexDeleteFence {
			return id, true
		}
	}
	return "", false
}

// fenceAttempts bounds the compare-and-set retries of fenceVolumeForDelete.
const fenceAttempts = 8

// fenceVolumeForDelete writes the delete fence into volumeID's snapshot-index
// key by compare-and-set, refusing with VolumeInUse if the key names a
// snapshot. A stale read fails the compare and is read again.
func (s *VolumeServiceImpl) fenceVolumeForDelete(ctx context.Context, accountID, volumeID string) error {
	for range fenceAttempts {
		entry, list, err := s.readSnapshotIndex(ctx, volumeID)
		if err != nil {
			return err
		}
		if first, ok := firstSnapshotID(list); ok {
			return s.snapshotInUseError(ctx, accountID, volumeID, first)
		}
		if ebsmetadata.HasDeleteFence(list) {
			return nil
		}
		value, err := json.Marshal(append(list, ebsmetadata.SnapshotIndexDeleteFence))
		if err != nil {
			return errors.New(awserrors.ErrorServerInternal)
		}
		if entry == nil {
			_, err = s.snapshotKV.Create(ctx, volumeID, value)
		} else {
			_, err = s.snapshotKV.Update(ctx, volumeID, value, entry.Revision())
		}
		if err == nil {
			return nil
		}
		if !kvstore.IsRevisionConflict(err) {
			slog.ErrorContext(ctx, "fenceVolumeForDelete: KV write failed", "volumeId", volumeID, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
	}
	slog.ErrorContext(ctx, "fenceVolumeForDelete: index key kept changing", "volumeId", volumeID)
	return errors.New(awserrors.ErrorServerInternal)
}

// unfenceDeletedVolume drops volumeID's index key once the volume is gone, if
// it holds only the delete fence.
func (s *VolumeServiceImpl) unfenceDeletedVolume(ctx context.Context, volumeID string) {
	if s.snapshotKV == nil {
		return
	}
	entry, err := s.snapshotKV.Get(ctx, volumeID)
	if err != nil {
		return
	}
	var list []string
	if json.Unmarshal(entry.Value(), &list) != nil {
		return
	}
	if ids, fenced := ebsmetadata.SnapshotIDsOf(list); fenced && len(ids) == 0 {
		if err := s.snapshotKV.Delete(ctx, volumeID, jetstream.LastRevision(entry.Revision())); err != nil {
			slog.WarnContext(ctx, "volume-reclaim: delete fence not removed", "volumeId", volumeID, "err", err)
		}
	}
}

// snapshotInUseError is the VolumeInUse refusal for a volume that has
// snapshots, naming one only when the caller owns it.
func (s *VolumeServiceImpl) snapshotInUseError(ctx context.Context, accountID, volumeID string, first string) error {
	slog.ErrorContext(ctx, "DeleteVolume blocked: volume has snapshots", "volumeId", volumeID, "snapshot", first)
	// The metadata read sees only the caller's prefix, so a snapshot is named
	// only when the caller owns it and DescribeSnapshots would show it.
	if snap, err := s.metadata.GetSnapshot(ctx, accountID, first); err == nil && !snap.Hidden() {
		return awserrors.Errorf(awserrors.ErrorVolumeInUse, "The volume '%s' cannot be deleted because snapshot '%s' depends on it", volumeID, first)
	}
	return awserrors.Errorf(awserrors.ErrorVolumeInUse, "The volume '%s' cannot be deleted because a snapshot depends on it", volumeID)
}

// ApplyRecordTags mirrors CreateTags into the owning volume's tags.json so
// DescribeVolumes observes tags added after create. Non-vol ids, volumes absent
// from this store, and volumes the caller does not own are skipped.
func (s *VolumeServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return s.mirrorVolumeTags(context.Background(), input.Resources, accountID, tagmirror.MergeTagsMut(input))
}

// RemoveRecordTags mirrors DeleteTags into the owning volume's tags.json with
// AWS-faithful delete semantics.
func (s *VolumeServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return s.mirrorVolumeTags(context.Background(), input.Resources, accountID, tagmirror.RemoveTagsMut(input))
}

// mirrorVolumeTags read-modify-writes the ebsmetadata document for each vol-
// id. The document supplies the ownership gate. Mismatch or absence is a no-op.
func (s *VolumeServiceImpl) mirrorVolumeTags(ctx context.Context, resources []*string, accountID string, mut func(map[string]string)) error {
	for _, res := range resources {
		if res == nil || !strings.HasPrefix(*res, "vol-") {
			continue
		}
		if err := s.mirrorVolumeTagsOne(ctx, *res, accountID, mut); err != nil {
			return err
		}
	}
	return nil
}

// mirrorVolumeTagsOne read-modify-writes one ebsmetadata.Volume's Tags field.
func (s *VolumeServiceImpl) mirrorVolumeTagsOne(ctx context.Context, volumeID, accountID string, mut func(map[string]string)) error {
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(meta *ebsmetadata.Volume) error {
		if meta.TenantID != accountID {
			slog.Debug("mirrorVolumeTags: skipping volume not owned by caller", "volumeId", volumeID)
			return errNoChange
		}
		if meta.Tags == nil {
			meta.Tags = map[string]string{}
		}
		mut(meta.Tags)
		return nil
	})
	if errors.Is(err, errNoChange) || objectstore.IsNoSuchKeyError(err) {
		return nil
	}
	return err
}
