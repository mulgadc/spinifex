package image

import (
	"context"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/bluebottle/pkg/safecast"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsencryption "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/encryption"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instance/uefistore"
	ec2platform "github.com/mulgadc/spinifex/spinifex/domains/ec2/platform"
	ec2snapshot "github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
)

// Ensure ImageServiceImpl implements ImageService.
var _ ImageService = (*ImageServiceImpl)(nil)

// CreateImageParams holds parameters for creating an AMI from an instance.
// Used by the daemon handler which extracts instance state before calling the service.
type CreateImageParams struct {
	Input         *ec2.CreateImageInput
	RootVolumeID  string
	SourceImageID string
	IsRunning     bool // logged only: the provider's CreateSnapshot drains a live volume itself
	// UEFI is set for an instance that boots through UEFI, whose variable
	// store the image carries.
	UEFI bool
}

// ImageServiceImpl handles AMI image operations with S3 storage.
type ImageServiceImpl struct {
	config     *config.Config
	store      objectstore.ObjectStore
	bucketName string
	natsConn   *nats.Conn
	metadata   *ebsmetadata.Store
	provider   ebsprovider.EBSProvider

	uefiRecords UEFIStoreRecords
	nodeID      string

	// snapshots takes an image's snapshot through the snapshot service, so the
	// claim and reference are the ones CreateSnapshot uses.
	snapshots ec2snapshot.ImageSnapshotCreator
	// imageClaims is the claim DeregisterImage shares with whatever settles a
	// pending AMI; nil excludes nothing.
	imageClaims ec2snapshot.ImageClaims
}

// SetSnapshotCreator wires the snapshot service CreateImage snapshots through.
func (s *ImageServiceImpl) SetSnapshotCreator(snapshots ec2snapshot.ImageSnapshotCreator) {
	s.snapshots = snapshots
}

// SetImageClaims wires the image claims of the snapshot service whose reaper
// settles this service's pending AMIs.
func (s *ImageServiceImpl) SetImageClaims(claims ec2snapshot.ImageClaims) {
	s.imageClaims = claims
}

// SetEBSProvider injects the provider boundary used by the control plane.
// Legacy AMI/snapshot paths remain in place until their metadata migration is complete.
func (s *ImageServiceImpl) SetEBSProvider(provider ebsprovider.EBSProvider) {
	s.provider = provider
}

// EBSProvider returns the injected provider boundary, or nil on the legacy
// embedded-engine path. Primarily for composition-root tests to observe wiring.
func (s *ImageServiceImpl) EBSProvider() ebsprovider.EBSProvider {
	return s.provider
}

// MetadataStore returns the control-plane metadata store. Primarily for
// composition-root tests to observe wiring.
func (s *ImageServiceImpl) MetadataStore() *ebsmetadata.Store {
	return s.metadata
}

// NewImageServiceImpl creates a new daemon-side image service.
func NewImageServiceImpl(cfg *config.Config, natsConn *nats.Conn) *ImageServiceImpl {
	store := objectstore.NewS3ObjectStoreFromConfig(
		cfg.Predastore.Host,
		cfg.Predastore.Region,
		cfg.Predastore.AccessKey,
		cfg.Predastore.SecretKey,
	)

	return &ImageServiceImpl{
		config:     cfg,
		store:      store,
		bucketName: cfg.Predastore.Bucket,
		natsConn:   natsConn,
		metadata:   ebsmetadata.NewStore(store, cfg.Predastore.Bucket),
	}
}

// NewImageServiceImplWithStore creates an image service with a custom object store (for testing).
func NewImageServiceImplWithStore(store objectstore.ObjectStore, bucketName string) *ImageServiceImpl {
	return &ImageServiceImpl{
		store:      store,
		bucketName: bucketName,
		metadata:   ebsmetadata.NewStore(store, bucketName),
	}
}

// NewImageServiceImplWithConfig creates an image service with an explicit
// config, object store and NATS connection (for testing).
func NewImageServiceImplWithConfig(cfg *config.Config, store objectstore.ObjectStore, natsConn *nats.Conn) *ImageServiceImpl {
	return &ImageServiceImpl{
		config:     cfg,
		store:      store,
		bucketName: cfg.Predastore.Bucket,
		natsConn:   natsConn,
		metadata:   ebsmetadata.NewStore(store, cfg.Predastore.Bucket),
	}
}

// describeImagesValidFilters defines the set of filter names accepted by DescribeImages.
var describeImagesValidFilters = map[string]bool{
	"name":                true,
	"state":               true,
	"architecture":        true,
	"image-id":            true,
	"is-public":           true,
	"owner-id":            true,
	"description":         true,
	"image-type":          true,
	"virtualization-type": true,
	"root-device-type":    true,
}

// DescribeImages lists available AMI images from their AMI metadata documents.
func (s *ImageServiceImpl) DescribeImages(ctx context.Context, input *ec2.DescribeImagesInput, accountID string) (*ec2.DescribeImagesOutput, error) {
	if input == nil {
		input = &ec2.DescribeImagesInput{}
	}

	slog.InfoContext(ctx, "Describing images", "filters", input.Filters, "imageIds", input.ImageIds)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeImagesValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeImages: invalid filter", "err", err)
		return nil, err
	}

	pageReq, err := describeImagesPaging.Parse("DescribeImages", input.MaxResults, input.NextToken, len(input.ImageIds))
	if err != nil {
		return nil, err
	}

	return s.describeImages(ctx, input, accountID, parsedFilters, pageReq)
}

var describeImagesPaging = paging.EC2{
	MaxResults: 1000,
	TooLarge:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value smaller than or equal to 1000.",
	TooSmall:   "Value ( %d ) for parameter MaxResults is invalid. Expecting a value greater than or equal to 5.",
	WithIDs:    "The parameter ImageIds cannot be used with the parameter MaxResults",
}

// describeImages renders the AWS SDK image shape for every AMI the caller may
// see. Named IDs read their own documents; an unnamed request enumerates the
// whole catalog via Store.ListAMIs, which is proportional to its own answer.
func (s *ImageServiceImpl) describeImages(ctx context.Context, input *ec2.DescribeImagesInput, accountID string,
	parsedFilters map[string][]string, pageReq paging.Request) (*ec2.DescribeImagesOutput, error) {
	encryptedAtRest := s.clusterEncryptionEnabled()

	if len(input.ImageIds) > 0 {
		return s.describeImagesByIDs(ctx, input, accountID, parsedFilters, encryptedAtRest)
	}

	amis, err := s.metadata.ListAMIs(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeImages: failed to list AMIs", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var images []*ec2.Image
	metaByID := make(map[string]ebsmetadata.AMI)
	for _, amiMeta := range amis {
		if amiMeta.ImageID == "" {
			continue
		}
		if image := renderVisibleImage(amiMeta, input, accountID, parsedFilters, encryptedAtRest); image != nil {
			images = append(images, image)
			metaByID[amiMeta.ImageID] = amiMeta
		}
	}

	// Page before the snapshot reads, so a page costs reads for its own images only.
	images, nextToken := paging.EC2Page(images, func(image *ec2.Image) string { return *image.ImageId }, pageReq)
	metas := make([]ebsmetadata.AMI, len(images))
	for i, image := range images {
		metas[i] = metaByID[*image.ImageId]
	}
	s.applySnapshotEncryption(ctx, metas, images, encryptedAtRest)

	slog.InfoContext(ctx, "DescribeImages completed", "count", len(images))
	return &ec2.DescribeImagesOutput{Images: images, NextToken: nextToken}, nil
}

// describeImagesByIDs reads each named AMI's document directly. Enumerating
// instead would scale with the unpartitioned AMI prefix, so with every other
// tenant's image count.
//
// The key carries no tenant scoping, so every visibility rule is applied after
// the fetch, in the order the enumerating path applies them.
func (s *ImageServiceImpl) describeImagesByIDs(ctx context.Context, input *ec2.DescribeImagesInput, accountID string,
	parsedFilters map[string][]string, encryptedAtRest bool) (*ec2.DescribeImagesOutput, error) {
	// Only nil entries names nothing, which the enumerating path answers with an
	// empty result rather than a missing ID.
	imageIDs := awsidentifiers.Distinct(input.ImageIds)
	if len(imageIDs) == 0 {
		return &ec2.DescribeImagesOutput{}, nil
	}

	for _, imageID := range imageIDs {
		// An ID no key can be built for names no document, which is also what
		// the enumerating path reports for it.
		if _, err := ebsmetadata.AMIKey(imageID); err != nil {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}
	}

	results := ebsmetadata.FetchByIDs(ctx, imageIDs, s.metadata.GetAMI)

	// A read that failed once the deadline passed is not evidence the AMI is
	// absent, which is the only other thing this path reports.
	if err := ctx.Err(); err != nil {
		slog.WarnContext(ctx, "DescribeImages gave up reading AMI documents", "requested", len(imageIDs), "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// A failed read outranks a missing one however the request ordered them, so
	// a broken store is never reported as a deregistered image, and every
	// failure is logged rather than only the one that happens to come first.
	var readErr error
	for i, result := range results {
		if result.Err != nil && !objectstore.IsNoSuchKeyError(result.Err) {
			slog.ErrorContext(ctx, "DescribeImages: failed to read AMI document", "imageId", imageIDs[i], "err", result.Err)
			readErr = result.Err
		}
	}
	if readErr != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	images := make([]*ec2.Image, 0, len(imageIDs))
	metas := make([]ebsmetadata.AMI, 0, len(imageIDs))
	for i, result := range results {
		// Every other store error was classified above, so this is a missing key.
		if result.Err != nil {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}

		// The document is keyed by its own ID, and the enumerating path matches
		// on this field. The comparison stays as an assertion.
		if result.Document.ImageID != imageIDs[i] {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}

		// A named ID no rule lets through is not-found, never an empty success.
		image := renderVisibleImage(result.Document, input, accountID, parsedFilters, encryptedAtRest)
		if image == nil {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}
		images = append(images, image)
		metas = append(metas, result.Document)
	}
	s.applySnapshotEncryption(ctx, metas, images, encryptedAtRest)

	slog.InfoContext(ctx, "DescribeImages completed", "count", len(images))
	return &ec2.DescribeImagesOutput{Images: images}, nil
}

// renderVisibleImage applies the DescribeImages visibility rules to one AMI
// document and renders the SDK shape, or reports nil for a document the caller
// must not see, an owner that does not match, or a filter that excludes it.
func renderVisibleImage(amiMeta ebsmetadata.AMI, input *ec2.DescribeImagesInput, accountID string,
	parsedFilters map[string][]string, encryptedAtRest bool) *ec2.Image {
	amiOwner := amiMeta.ImageOwnerAlias
	isSystemAMI := amiOwner != "" && !awsidentifiers.IsAccountID(amiOwner)

	// Resolved up front so the owner filter below compares against the same
	// value the OwnerId field reports, rather than the raw alias string a
	// system AMI carries instead of a numeric account ID.
	ownerID := amiOwner
	if isSystemAMI {
		ownerID = awsidentifiers.GlobalAccountID
	}

	if !callerCanReadAMI(amiMeta, accountID) {
		return nil
	}

	if len(input.Owners) > 0 {
		found := false
		for _, owner := range input.Owners {
			if owner == nil {
				continue
			}
			switch *owner {
			case "self":
				if ownerID == accountID {
					found = true
				}
			case "amazon", "system", "aws-marketplace":
				if isSystemAMI {
					found = true
				}
			default:
				if ownerID == *owner {
					found = true
				}
			}
			if found {
				break
			}
		}
		if !found {
			return nil
		}
	}

	image := &ec2.Image{
		ImageId:            aws.String(amiMeta.ImageID),
		Name:               aws.String(amiMeta.Name),
		Description:        nonEmptyString(amiMeta.Description),
		Architecture:       aws.String(amiMeta.Architecture),
		PlatformDetails:    aws.String(amiMeta.PlatformDetails),
		Platform:           ec2platform.PlatformFromDetails(amiMeta.PlatformDetails),
		UsageOperation:     ec2platform.UsageOperationFromDetails(amiMeta.PlatformDetails),
		CreationDate:       aws.String(amiMeta.CreationDate.UTC().Format("2006-01-02T15:04:05.000Z")),
		RootDeviceType:     aws.String(amiMeta.RootDeviceType),
		VirtualizationType: aws.String(amiMeta.Virtualization),
		OwnerId:            aws.String(ownerID),
		Public:             aws.Bool(false),
		State:              aws.String(amiImageState(amiMeta.State)),
		ImageType:          aws.String("machine"),
		Hypervisor:         aws.String("xen"),
		SriovNetSupport:    aws.String("simple"),
		SourceInstanceId:   nonEmptyString(amiMeta.SourceInstanceID),
		ImdsSupport:        nonEmptyString(amiMeta.ImdsSupport),
	}
	if amiMeta.DeprecationTime != nil {
		image.DeprecationTime = aws.String(amiMeta.DeprecationTime.UTC().Format("2006-01-02T15:04:05.000Z"))
	}

	// A system image stands where AWS's public, Amazon-owned images do. Only the
	// rendered values change: the stored alias still identifies it as system.
	// AWS gives a customer's own image no alias, so the stored account ID stays unrendered.
	if isSystemAMI {
		image.Public = aws.Bool(true)
		image.ImageOwnerAlias = aws.String("amazon")
		image.ImageLocation = aws.String("amazon/" + amiMeta.Name)
	} else {
		image.ImageLocation = aws.String(ownerID + "/" + amiMeta.Name)
		image.DeregistrationProtection = aws.String(amiMeta.DeregistrationProtectionState())
	}

	// RegisterImage takes BootMode as an optional input, so an AMI can
	// record none. The enum has no empty member: omit it, don't emit "".
	if amiMeta.BootMode != "" {
		image.BootMode = aws.String(amiMeta.BootMode)
	}

	// EnaSupport is optional on RegisterImage; AWS omits it when never set.
	if amiMeta.EnaSupport != nil {
		image.EnaSupport = aws.Bool(*amiMeta.EnaSupport)
	}

	if bdms := synthesizeRootBlockDeviceMapping(amiMeta, encryptedAtRest); bdms != nil {
		image.RootDeviceName = aws.String("/dev/sda1")
		image.BlockDeviceMappings = bdms
		// A CreateImage image records its root volume's performance.
		if amiMeta.RootIOPS > 0 {
			bdms[0].Ebs.Iops = aws.Int64(int64(amiMeta.RootIOPS))
			bdms[0].Ebs.Throughput = aws.Int64(int64(amiMeta.RootThroughput))
		}
	}

	image.Tags = awstags.MapToEC2(amiMeta.Tags)

	if len(parsedFilters) > 0 && !imageMatchesFilters(image, parsedFilters, amiMeta.Tags) {
		return nil
	}

	return image
}

// amiImageState maps AMIMetadata.State to the ec2.Image state string. An
// empty State means the AMI was registered before the field existed, and
// MUST report as "available" — those images are already complete and
// launchable, so treating empty as anything else would hide them.
func amiImageState(state string) string {
	if state == "" {
		return "available"
	}
	return state
}

// imageMatchesFilters checks whether an ec2.Image satisfies all parsed awsfilters.
func imageMatchesFilters(image *ec2.Image, filters map[string][]string, tags map[string]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			continue
		}

		var field string
		switch name {
		case "name":
			if image.Name != nil {
				field = *image.Name
			}
		case "state":
			if image.State != nil {
				field = *image.State
			}
		case "architecture":
			if image.Architecture != nil {
				field = *image.Architecture
			}
		case "image-id":
			if image.ImageId != nil {
				field = *image.ImageId
			}
		case "is-public":
			if image.Public != nil {
				field = strconv.FormatBool(*image.Public)
			}
		case "owner-id":
			if image.OwnerId != nil {
				field = *image.OwnerId
			}
		case "description":
			if image.Description != nil {
				field = *image.Description
			}
		case "image-type":
			if image.ImageType != nil {
				field = *image.ImageType
			}
		case "virtualization-type":
			if image.VirtualizationType != nil {
				field = *image.VirtualizationType
			}
		case "root-device-type":
			if image.RootDeviceType != nil {
				field = *image.RootDeviceType
			}
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	return awsfilters.MatchesTags(filters, tags)
}

// CreateImage is the generic interface method — on the daemon side, the handler
// calls CreateImageFromInstance directly with the extra instance context.
func (s *ImageServiceImpl) CreateImage(ctx context.Context, input *ec2.CreateImageInput, accountID string) (*ec2.CreateImageOutput, error) {
	return nil, errors.New("CreateImage requires instance context; use CreateImageFromInstance on daemon side")
}

// CreateImageFromInstance creates an AMI from an instance by snapshotting the root
// volume and storing a new AMI config in S3.
func (s *ImageServiceImpl) CreateImageFromInstance(params CreateImageParams, accountID string) (*ec2.CreateImageOutput, error) {
	input := params.Input
	if input == nil || input.InstanceId == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// Check for duplicate AMI name before doing any expensive work
	name := aws.StringValue(input.Name)
	if name != "" {
		if existing, exists, err := s.amiNameExists(context.Background(), name); err != nil {
			slog.Error("CreateImageFromInstance: failed to check AMI name uniqueness", "name", name, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		} else if exists {
			return nil, duplicateAMINameError(name, existing, accountID)
		}
	}

	amiID := awsidentifiers.GenerateResourceID("ami")
	snapshotID := awsidentifiers.GenerateResourceID("snap")

	slog.Info("CreateImageFromInstance", "instanceId", *input.InstanceId,
		"rootVolumeId", params.RootVolumeID, "amiId", amiID, "snapshotId", snapshotID,
		"isRunning", params.IsRunning)

	// Step 1: Copy the instance's UEFI variable store to the image's own key,
	// before the snapshot, so a refusal here leaves no snapshot behind.
	var uefiData *ebsmetadata.UEFIDataRef
	if params.UEFI {
		var err error
		uefiData, err = s.copyInstanceUEFIStore(context.Background(), *input.InstanceId, amiID)
		if err != nil {
			return nil, err
		}
	}

	// Step 2: Read source volume config for size
	if s.config == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if s.snapshots == nil || s.imageClaims == nil {
		slog.Error("CreateImageFromInstance: no snapshot service wired", "amiId", amiID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	volMeta, err := s.getVolumeMetadata(context.Background(), accountID, params.RootVolumeID)
	if err != nil {
		slog.Error("CreateImageFromInstance: failed to read volume metadata", "volumeId", params.RootVolumeID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	volumeSizeGiB := volMeta.CapacityGiB

	// Step 3: Read source AMI config for architecture, platform, etc.
	sourceAMI := ebsmetadata.AMI{
		Architecture:    "x86_64",
		PlatformDetails: "Linux/UNIX",
		Virtualization:  "hvm",
	}
	if params.SourceImageID != "" {
		srcCfg, err := s.GetAMIConfig(context.Background(), params.SourceImageID)
		if err != nil {
			slog.Error("CreateImageFromInstance: failed to read source AMI config", "sourceImageId", params.SourceImageID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		sourceAMI = srcCfg
	}

	meta := ebsmetadata.AMI{
		ImageID:         amiID,
		Name:            name,
		Description:     aws.StringValue(input.Description),
		SnapshotID:      snapshotID,
		Architecture:    sourceAMI.Architecture,
		PlatformDetails: sourceAMI.PlatformDetails,
		Virtualization:  sourceAMI.Virtualization,
		VolumeSizeGiB:   volumeSizeGiB,
		CreationDate:    time.Now().UTC(),
		RootDeviceType:  ec2.DeviceTypeEbs,
		ImageOwnerAlias: accountID,
		BootMode:        sourceAMI.BootMode,
		ImdsSupport:     sourceAMI.ImdsSupport,
		// The instance ID is validated non-nil above.
		SourceInstanceID: *input.InstanceId,
		RootIOPS:         volMeta.IOPS,
		RootThroughput:   volMeta.Throughput,
		// Every instance reports ENA support, and AWS takes the image's from the instance.
		EnaSupport:   aws.Bool(true),
		Distro:       sourceAMI.Distro,
		DistroFamily: sourceAMI.DistroFamily,
		// Pending until its snapshot completes, here or in the snapshot reaper.
		State:    ebsmetadata.AMIStatePending,
		UEFIData: uefiData,
		Tags:     awstags.Extract(input.TagSpecifications, "image"),
	}

	// Step 4: Snapshot the root volume. Its document and reference, then the
	// AMI's document, are written pending before the provider is called, so an
	// accepted snapshot whose answer is lost is still settled by the reaper.
	ctx := context.Background()
	snap, err := s.snapshots.CreateImageSnapshot(ctx, volMeta, snapshotID, accountID, "Created by CreateImage("+aws.StringValue(input.InstanceId)+") for "+amiID,
		awstags.Extract(input.TagSpecifications, "snapshot"),
		ec2snapshot.ImageSnapshotHooks{
			Recorded:  func(ctx context.Context) error { return s.putAMIConfig(ctx, amiID, meta) },
			Refused:   func(ctx context.Context) { s.removePendingAMI(ctx, amiID) },
			Completed: func(ctx context.Context) { s.imageClaims.SettlePendingAMI(ctx, amiID, ebsmetadata.AMIStateAvailable) },
		})
	if err != nil {
		// A UEFI object left under the image's prefix is in the orphan report.
		slog.Error("CreateImageFromInstance: snapshot failed", "amiId", amiID, "snapshotId", snapshotID, "err", err)
		return nil, err
	}

	slog.Info("CreateImageFromInstance completed", "amiId", amiID, "snapshotId", snapshotID, "snapshotState", aws.StringValue(snap.State))

	return &ec2.CreateImageOutput{
		ImageId: aws.String(amiID),
	}, nil
}

// removePendingAMI deletes the AMI document of a CreateImage whose snapshot
// the provider refused, before the snapshot's own document goes.
func (s *ImageServiceImpl) removePendingAMI(ctx context.Context, amiID string) {
	if err := s.metadata.DeleteAMI(ctx, amiID); err != nil && !objectstore.IsNoSuchKeyError(err) {
		slog.ErrorContext(ctx, "CreateImageFromInstance: failed to remove a refused image's AMI document; the reaper marks it failed",
			"amiId", amiID, "err", err)
	}
}

// getVolumeMetadata reads a volume's control-plane document, remapping a
// missing document to InvalidVolume.NotFound.
func (s *ImageServiceImpl) getVolumeMetadata(ctx context.Context, accountID, volumeID string) (ebsmetadata.Volume, error) {
	meta, err := s.metadata.GetVolume(ctx, accountID, volumeID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return ebsmetadata.Volume{}, errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		return ebsmetadata.Volume{}, fmt.Errorf("get volume metadata: %w", err)
	}
	return meta, nil
}

// amiNameExists checks if any existing AMI already uses the given name. It
// lists strictly: an AMI this cannot read is a name it cannot rule out, and
// answering false would let a duplicate through and mask the corruption.
func (s *ImageServiceImpl) amiNameExists(ctx context.Context, name string) (ebsmetadata.AMI, bool, error) {
	amis, err := s.metadata.ListAMIsStrict(ctx)
	if err != nil {
		return ebsmetadata.AMI{}, false, fmt.Errorf("amiNameExists: failed to list AMIs: %w", err)
	}
	for _, ami := range amis {
		if ami.Name == name {
			return ami, true, nil
		}
	}
	return ebsmetadata.AMI{}, false, nil
}

// duplicateAMINameError refuses name, which existing already uses. It names the
// AMI only when the caller owns it, because the name check spans every account.
func duplicateAMINameError(name string, existing ebsmetadata.AMI, accountID string) error {
	if existing.ImageOwnerAlias != accountID {
		return errors.New(awserrors.ErrorInvalidAMINameDuplicate)
	}
	return awserrors.Errorf(awserrors.ErrorInvalidAMINameDuplicate, "AMI name %s is already in use by AMI %s", name, existing.ImageID)
}

// GetAMIConfig reads an AMI's control-plane document. Errors come from the
// metadata store.
func (s *ImageServiceImpl) GetAMIConfig(ctx context.Context, imageID string) (ebsmetadata.AMI, error) {
	return s.metadata.GetAMI(ctx, imageID)
}

// snapshotAccountForAMI derives the account an AMI's snapshot document is keyed
// under: an account-ID alias keys under itself, a system alias under the global
// account. derived reports which, so the bundled-AMI fallback below cannot
// drift from this predicate. An empty alias is a corrupt document rather than a
// system image, so it derives nothing and the fallback cannot answer for it.
func snapshotAccountForAMI(meta ebsmetadata.AMI) (accountID string, derived bool) {
	if awsidentifiers.IsAccountID(meta.ImageOwnerAlias) {
		return meta.ImageOwnerAlias, false
	}
	return awsidentifiers.GlobalAccountID, meta.ImageOwnerAlias != ""
}

// GetAMISourceVolumeID returns the volume whose blocks imageID's snapshot
// references, read from the snapshot's document. Bundled system AMIs have no
// standalone snapshot metadata; their snapshot is named after the AMI.
func (s *ImageServiceImpl) GetAMISourceVolumeID(ctx context.Context, imageID string) (string, error) {
	meta, err := s.GetAMIConfig(ctx, imageID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) || errors.Is(err, ebsmetadata.ErrCorruptDocument) {
			return "", errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}
		slog.ErrorContext(ctx, "GetAMISourceVolumeID: failed to read AMI config", "imageId", imageID, "err", err)
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	if meta.SnapshotID == "" {
		return "", errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}

	// The snapshot is keyed under its own owner, which for a system AMI is the
	// global account rather than the alias and rather than the caller. Falling
	// back on the caller's miss would silently return an image ID where a
	// volume ID belongs for an imported system AMI.
	snapAccount, derived := snapshotAccountForAMI(meta)
	snapCfg, err := s.metadata.GetSnapshot(ctx, snapAccount, meta.SnapshotID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) && derived {
			slog.WarnContext(ctx, "GetAMISourceVolumeID: system AMI has no snapshot metadata document, falling back to imageID as volume ID",
				"imageId", imageID, "snapshotId", meta.SnapshotID, "imageOwnerAlias", meta.ImageOwnerAlias)
			return imageID, nil
		}
		if objectstore.IsNoSuchKeyError(err) || errors.Is(err, ebsmetadata.ErrCorruptDocument) {
			return "", errors.New(awserrors.ErrorInvalidSnapshotNotFound)
		}
		slog.ErrorContext(ctx, "GetAMISourceVolumeID: failed to read snapshot metadata",
			"imageId", imageID, "snapshotId", meta.SnapshotID, "err", err)
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	if snapCfg.Hidden() {
		return "", errors.New(awserrors.ErrorInvalidSnapshotNotFound)
	}
	if snapCfg.VolumeID == "" {
		slog.ErrorContext(ctx, "GetAMISourceVolumeID: snapshot metadata has no source volume",
			"imageId", imageID, "snapshotId", meta.SnapshotID)
		return "", errors.New(awserrors.ErrorInvalidSnapshotNotFound)
	}
	return snapCfg.VolumeID, nil
}

// putAMIConfig writes AMI metadata to the ebsmetadata document store.
func (s *ImageServiceImpl) putAMIConfig(ctx context.Context, _ string, meta ebsmetadata.AMI) error {
	return s.metadata.PutAMI(ctx, meta)
}

// ApplyRecordTags mirrors CreateTags into the owning AMI config so
// DescribeImages observes tags added after registration. Non-ami ids, AMIs
// absent from this store, and AMIs the caller does not own are skipped; the
// generic tag store stays their record of truth.
func (s *ImageServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	merge := tagmirror.MergeTagsMut(input)
	for _, res := range input.Resources {
		if res == nil || !strings.HasPrefix(*res, "ami-") {
			continue
		}
		if err := s.updateAMITags(context.Background(), *res, accountID, merge); err != nil {
			return err
		}
	}
	return nil
}

// RemoveRecordTags mirrors DeleteTags into the owning AMI config. Empty
// input.Tags clears all tags; a tag with a value deletes only on a value match
// (AWS-faithful), a nil value deletes unconditionally.
func (s *ImageServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	remove := tagmirror.RemoveTagsMut(input)
	for _, res := range input.Resources {
		if res == nil || !strings.HasPrefix(*res, "ami-") {
			continue
		}
		if err := s.updateAMITags(context.Background(), *res, accountID, remove); err != nil {
			return err
		}
	}
	return nil
}

// updateAMITags read-modify-writes the tag map of the AMI config identified by
// imageID. An AMI absent from this store or owned by another account is skipped
// (its tags are not this service's to mutate); a corrupt config propagates.
func (s *ImageServiceImpl) updateAMITags(ctx context.Context, imageID, accountID string, mut func(map[string]string)) error {
	meta, err := s.GetAMIConfig(ctx, imageID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return nil
		}
		return err
	}
	if err := s.checkAMIOwnership(meta, accountID); err != nil {
		if err.Error() == awserrors.ErrorUnauthorizedOperation {
			slog.Debug("updateAMITags: skipping AMI not owned by caller", "imageId", imageID)
			return nil
		}
		return err
	}
	if meta.Tags == nil {
		meta.Tags = map[string]string{}
	}
	mut(meta.Tags)
	return s.putAMIConfig(ctx, imageID, meta)
}

// checkAMIOwnership rejects cross-account and system-AMI mutations. Empty
// owner is ServerInternal (corrupt config) rather than a misleading 403.
func (s *ImageServiceImpl) checkAMIOwnership(meta ebsmetadata.AMI, accountID string) error {
	owner := meta.ImageOwnerAlias
	if owner == "" {
		slog.Error("checkAMIOwnership: AMI config has empty ImageOwnerAlias", "imageId", meta.ImageID)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if !awsidentifiers.IsAccountID(owner) || owner != accountID {
		return errors.New(awserrors.ErrorUnauthorizedOperation)
	}
	return nil
}

// callerCanReadAMI: empty owner is invisible (corrupt); non-account owner is
// a system AMI visible to all; account owner is private to that account.
func callerCanReadAMI(meta ebsmetadata.AMI, accountID string) bool {
	owner := meta.ImageOwnerAlias
	if owner == "" {
		return false
	}
	if !awsidentifiers.IsAccountID(owner) {
		return true
	}
	return owner == accountID
}

// loadAMIForMutation fetches the AMI and enforces ownership. Cross-account
// callers see UnauthorizedOperation, not NotFound (they already know the ID).
// No CAS: concurrent writers last-write-wins on the full struct.
func (s *ImageServiceImpl) loadAMIForMutation(ctx context.Context, imageID, accountID string) (ebsmetadata.AMI, error) {
	if !strings.HasPrefix(imageID, "ami-") {
		return ebsmetadata.AMI{}, errors.New(awserrors.ErrorInvalidAMIIDMalformed)
	}

	meta, err := s.GetAMIConfig(ctx, imageID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return ebsmetadata.AMI{}, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}
		slog.Error("loadAMIForMutation: failed to read AMI config", "imageId", imageID, "err", err)
		return ebsmetadata.AMI{}, errors.New(awserrors.ErrorServerInternal)
	}

	if err := s.checkAMIOwnership(meta, accountID); err != nil {
		return ebsmetadata.AMI{}, err
	}
	return meta, nil
}

// putSnapshotMetadata stores the snapshot's control-plane document under the
// account that owns it.
func (s *ImageServiceImpl) putSnapshotMetadata(ctx context.Context, snapshotID, volumeID string, volumeSizeGiB uint64, encrypted bool, accountID string) error {
	return s.metadata.PutSnapshot(ctx, ebsmetadata.Snapshot{
		SnapshotID: snapshotID,
		VolumeID:   volumeID,
		VolumeSize: safecast.Uint64ToInt64(volumeSizeGiB),
		Encrypted:  encrypted,
		State:      "completed",
		Progress:   "100%",
		StartTime:  time.Now(),
		OwnerID:    accountID,
	})
}

// CopyImage clones an AMI same-region, metadata-only: the new snapshot shares the
// source's VolumeID and a fresh config.json points at it. Source visibility is checked
// before the name-uniqueness scan so cross-account sources fast-fail.
func (s *ImageServiceImpl) CopyImage(ctx context.Context, input *ec2.CopyImageInput, accountID string) (*ec2.CopyImageOutput, error) {
	if input == nil || input.Name == nil || *input.Name == "" ||
		input.SourceImageId == nil || *input.SourceImageId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	name := *input.Name
	sourceImageID := *input.SourceImageId

	srcMeta, err := s.GetAMIConfig(ctx, sourceImageID)
	if err != nil {
		// Corrupt source is treated as NotFound so callers can't tell which
		// half of the AMI/snapshot pair is broken.
		if objectstore.IsNoSuchKeyError(err) || errors.Is(err, ebsmetadata.ErrCorruptDocument) {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}
		slog.ErrorContext(ctx, "CopyImage: failed to read source AMI config", "sourceImageId", sourceImageID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if !callerCanReadAMI(srcMeta, accountID) {
		return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}
	// The copy shares the source's snapshot, so it is no readier than it.
	if !srcMeta.Available() {
		return nil, srcMeta.UnavailableError(sourceImageID)
	}

	// Orphaned source (missing SnapshotID, or snapshot gone/corrupt) is
	// reported as NotFound — don't leak the half-broken state.
	if srcMeta.SnapshotID == "" {
		return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}
	// Read the source snapshot under its own owner, not the caller's: a system
	// AMI's snapshot is keyed under the global account.
	srcSnapAccount, srcSnapDerived := snapshotAccountForAMI(srcMeta)
	srcSnap, err := s.metadata.GetSnapshot(ctx, srcSnapAccount, srcMeta.SnapshotID)
	if err != nil {
		// Bundled system AMIs have no standalone snapshot document; synthesize a
		// minimal view using VolumeID = sourceImageID so CopyImage succeeds.
		if objectstore.IsNoSuchKeyError(err) && srcSnapDerived {
			srcSnap = ebsmetadata.Snapshot{
				SnapshotID: srcMeta.SnapshotID,
				VolumeID:   sourceImageID,
				VolumeSize: safecast.Uint64ToInt64(srcMeta.VolumeSizeGiB),
				Encrypted:  s.clusterEncryptionEnabled(),
			}
		} else if objectstore.IsNoSuchKeyError(err) || errors.Is(err, ebsmetadata.ErrCorruptDocument) {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		} else {
			slog.ErrorContext(ctx, "CopyImage: failed to read source snapshot metadata",
				"sourceImageId", sourceImageID, "snapshotId", srcMeta.SnapshotID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}
	if srcSnap.Hidden() {
		return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}

	if existing, exists, err := s.amiNameExists(ctx, name); err != nil {
		slog.ErrorContext(ctx, "CopyImage: failed to check AMI name uniqueness", "name", name, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	} else if exists {
		return nil, duplicateAMINameError(name, existing, accountID)
	}

	newSnapshotID := awsidentifiers.GenerateResourceID("snap")
	newImageID := awsidentifiers.GenerateResourceID("ami")

	// New snap shares source VolumeID — no block copy. It reads that volume's
	// blocks, so it joins the volume's snapshot index before it is visible.
	if s.snapshots == nil {
		slog.ErrorContext(ctx, "CopyImage: no snapshot service wired", "sourceImageId", sourceImageID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.snapshots.AddCopiedImageRef(ctx, srcSnap.VolumeID, newSnapshotID); err != nil {
		return nil, err
	}
	snapSizeGiB := uint64(0)
	if srcSnap.VolumeSize > 0 {
		snapSizeGiB = uint64(srcSnap.VolumeSize)
	}
	if err := s.putSnapshotMetadata(ctx, newSnapshotID, srcSnap.VolumeID, snapSizeGiB, srcSnap.Encrypted, accountID); err != nil {
		slog.ErrorContext(ctx, "CopyImage: failed to write snapshot metadata", "snapshotId", newSnapshotID, "err", err)
		s.removeCopiedImageRef(ctx, srcSnap.VolumeID, newSnapshotID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	description := srcMeta.Description
	if input.Description != nil {
		description = *input.Description
	}

	rootDeviceType := srcMeta.RootDeviceType
	if rootDeviceType == "" {
		rootDeviceType = "ebs"
	}

	tags := mergeCopyImageTags(srcMeta.Tags, input.TagSpecifications, aws.BoolValue(input.CopyImageTags))

	uefiData, err := s.copyImageUEFIStore(ctx, srcMeta, newImageID)
	if err != nil {
		slog.ErrorContext(ctx, "CopyImage: failed to copy the UEFI variable store",
			"sourceImageId", sourceImageID, "amiId", newImageID, "orphanSnapshotId", newSnapshotID, "err", err)
		if delErr := s.metadata.DeleteSnapshot(ctx, accountID, newSnapshotID); delErr != nil {
			slog.ErrorContext(ctx, "CopyImage: failed to roll back orphaned snapshot metadata",
				"snapshotId", newSnapshotID, "err", delErr)
		} else {
			s.removeCopiedImageRef(ctx, srcSnap.VolumeID, newSnapshotID)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	meta := ebsmetadata.AMI{
		ImageID:         newImageID,
		Name:            name,
		Description:     description,
		SnapshotID:      newSnapshotID,
		Architecture:    srcMeta.Architecture,
		PlatformDetails: srcMeta.PlatformDetails,
		Virtualization:  srcMeta.Virtualization,
		VolumeSizeGiB:   srcMeta.VolumeSizeGiB,
		RootDeviceType:  rootDeviceType,
		ImageOwnerAlias: accountID,
		CreationDate:    time.Now().UTC(),
		BootMode:        srcMeta.BootMode,
		EnaSupport:      copyBoolPtr(srcMeta.EnaSupport),
		Distro:          srcMeta.Distro,
		DistroFamily:    srcMeta.DistroFamily,
		Tags:            tags,
		SourceDigest:    srcMeta.SourceDigest,
		// Zero-copy: the new config shares the source's already-durable
		// snapshot, so the image is complete as soon as this is written.
		State:    "available",
		UEFIData: uefiData,
	}

	if err := s.putAMIConfig(ctx, newImageID, meta); err != nil {
		var orphanUEFIKey string
		if uefiData != nil {
			orphanUEFIKey = uefiData.Key
		}
		// The copied UEFI object stays under the new image's prefix; the log names it.
		slog.ErrorContext(ctx, "CopyImage: failed to write AMI config",
			"amiId", newImageID, "orphanSnapshotId", newSnapshotID, "orphanUEFIKey", orphanUEFIKey, "err", err)
		// Best-effort rollback of the orphaned snapshot metadata.
		if delErr := s.metadata.DeleteSnapshot(ctx, accountID, newSnapshotID); delErr != nil {
			slog.ErrorContext(ctx, "CopyImage: failed to roll back orphaned snapshot metadata",
				"snapshotId", newSnapshotID, "err", delErr)
		} else {
			s.removeCopiedImageRef(ctx, srcSnap.VolumeID, newSnapshotID)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CopyImage completed",
		"sourceImageId", sourceImageID, "newImageId", newImageID,
		"sourceSnapshotId", srcMeta.SnapshotID, "newSnapshotId", newSnapshotID,
		"accountId", accountID)

	return &ec2.CopyImageOutput{ImageId: aws.String(newImageID)}, nil
}

// removeCopiedImageRef rolls back a failed copy's snapshot reference. A
// reference it cannot remove only keeps the source volume's blocks.
func (s *ImageServiceImpl) removeCopiedImageRef(ctx context.Context, volumeID, snapshotID string) {
	if err := s.snapshots.RemoveCopiedImageRef(ctx, volumeID, snapshotID); err != nil {
		slog.ErrorContext(ctx, "CopyImage: failed to roll back snapshot ref", "snapshotId", snapshotID, "volumeId", volumeID, "err", err)
	}
}

// mergeCopyImageTags seeds with source tags but the platform key when
// copyImageTags is true, then lets image-resource TagSpecifications override
// colliding keys. Non-image tag specs are ignored.
func mergeCopyImageTags(srcTags map[string]string, specs []*ec2.TagSpecification, copyImageTags bool) map[string]string {
	merged := make(map[string]string)
	if copyImageTags {
		maps.Copy(merged, srcTags)
		delete(merged, awstags.ManagedByKey)
	}
	maps.Copy(merged, awstags.Extract(specs, "image"))
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// DescribeImageAttribute leaves Value nil for an attribute the AMI never records,
// as AWS does for an unset one. Cross-account reads return NotFound so the
// caller can't learn the ID exists in another account.
func (s *ImageServiceImpl) DescribeImageAttribute(ctx context.Context, input *ec2.DescribeImageAttributeInput, accountID string) (*ec2.DescribeImageAttributeOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" ||
		input.Attribute == nil || *input.Attribute == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	imageID := *input.ImageId
	attribute := *input.Attribute

	meta, err := s.GetAMIConfig(ctx, imageID)
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
		}
		slog.ErrorContext(ctx, "DescribeImageAttribute: failed to read AMI config", "imageId", imageID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if !callerCanReadAMI(meta, accountID) {
		return nil, errors.New(awserrors.ErrorInvalidAMIIDNotFound)
	}

	output := &ec2.DescribeImageAttributeOutput{
		ImageId: aws.String(imageID),
	}

	switch attribute {
	case ec2.ImageAttributeNameDescription:
		output.Description = &ec2.AttributeValue{Value: nonEmptyString(meta.Description)}
	case ec2.ImageAttributeNameLaunchPermission:
		output.LaunchPermissions = []*ec2.LaunchPermission{}
	case ec2.ImageAttributeNameBootMode:
		output.BootMode = &ec2.AttributeValue{Value: nonEmptyString(meta.BootMode)}
	case ec2.ImageAttributeNameImdsSupport:
		output.ImdsSupport = &ec2.AttributeValue{}
	case ec2.ImageAttributeNameLastLaunchedTime:
		output.LastLaunchedTime = &ec2.AttributeValue{}
	case ec2.ImageAttributeNameDeregistrationProtection:
		output.DeregistrationProtection = &ec2.AttributeValue{Value: aws.String(meta.DeregistrationProtectionState())}
	case ec2.ImageAttributeNameBlockDeviceMapping:
		output.BlockDeviceMappings = synthesizeRootBlockDeviceMapping(meta, s.snapshotEncrypted(ctx, meta, s.clusterEncryptionEnabled()))
		if output.BlockDeviceMappings == nil {
			output.BlockDeviceMappings = []*ec2.BlockDeviceMapping{}
		}
	default:
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	slog.InfoContext(ctx, "DescribeImageAttribute completed", "imageId", imageID, "attribute", attribute, "accountId", accountID)
	return output, nil
}

// nonEmptyString returns nil for "", so an unset attribute renders as {}.
func nonEmptyString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// clusterEncryptionEnabled reports whether the daemon has a viperblock master
// key configured. AMI metadata carries no per-image encryption flag, so block
// device synthesis falls back to this cluster-level posture.
func (s *ImageServiceImpl) clusterEncryptionEnabled() bool {
	if s.config == nil {
		return false
	}
	encrypted, err := ebsencryption.Enabled(s.config.Viperblock.EncryptionKeyFile)
	if err != nil {
		slog.Warn("clusterEncryptionEnabled: failed to load master key, reporting false", "err", err)
		return false
	}
	return encrypted
}

// snapshotEncrypted reports the Encrypted flag of meta's snapshot document, or
// fallback for an image with no snapshot document to read.
func (s *ImageServiceImpl) snapshotEncrypted(ctx context.Context, meta ebsmetadata.AMI, fallback bool) bool {
	if meta.SnapshotID == "" || meta.RootDeviceType != ec2.DeviceTypeEbs {
		return fallback
	}
	owner, _ := snapshotAccountForAMI(meta)
	snap, err := s.metadata.GetSnapshot(ctx, owner, meta.SnapshotID)
	if err != nil {
		if !objectstore.IsNoSuchKeyError(err) {
			slog.WarnContext(ctx, "failed to read an image's snapshot, reporting the cluster encryption posture",
				"imageId", meta.ImageID, "snapshotId", meta.SnapshotID, "err", err)
		}
		return fallback
	}
	return snap.Encrypted
}

// applySnapshotEncryption sets each rendered image's root mapping Encrypted
// from its snapshot document, reading the documents concurrently.
func (s *ImageServiceImpl) applySnapshotEncryption(ctx context.Context, metas []ebsmetadata.AMI, images []*ec2.Image, fallback bool) {
	ids := make([]string, len(metas))
	byID := make(map[string]ebsmetadata.AMI, len(metas))
	for i, meta := range metas {
		ids[i] = meta.ImageID
		byID[meta.ImageID] = meta
	}
	results := ebsmetadata.FetchByIDs(ctx, ids, func(ctx context.Context, id string) (bool, error) {
		return s.snapshotEncrypted(ctx, byID[id], fallback), nil
	})
	for i, image := range images {
		for _, bdm := range image.BlockDeviceMappings {
			if bdm.Ebs != nil {
				bdm.Ebs.Encrypted = aws.Bool(results[i].Document)
			}
		}
	}
}

// synthesizeRootBlockDeviceMapping returns /dev/sda1 with size+snapshot from AMIMetadata,
// or nil for non-EBS AMIs. encrypted is the caller's answer for the mapping,
// normally the image snapshot's flag.
func synthesizeRootBlockDeviceMapping(meta ebsmetadata.AMI, encrypted bool) []*ec2.BlockDeviceMapping {
	if meta.RootDeviceType != "ebs" {
		return nil
	}
	ebs := &ec2.EbsBlockDevice{
		VolumeSize:          aws.Int64(safecast.Uint64ToInt64(meta.VolumeSizeGiB)),
		VolumeType:          aws.String("gp3"),
		DeleteOnTermination: aws.Bool(true),
		Encrypted:           aws.Bool(encrypted),
	}
	if meta.SnapshotID != "" {
		ebs.SnapshotId = aws.String(meta.SnapshotID)
	}
	return []*ec2.BlockDeviceMapping{{
		DeviceName: aws.String("/dev/sda1"),
		Ebs:        ebs,
	}}
}

// RegisterImage writes AMI metadata pointing at an existing snapshot. Never
// touches block data. The snapshot read runs before the O(n) name-uniqueness
// scan so a missing snapshot fast-fails.
func (s *ImageServiceImpl) RegisterImage(ctx context.Context, input *ec2.RegisterImageInput, accountID string) (*ec2.RegisterImageOutput, error) {
	if input == nil || input.Name == nil || *input.Name == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// The snapshot is read under the caller's account, so an untenanted caller
	// has no prefix to read from. Refuse at the boundary rather than in the key
	// builder, where the rejection would surface as an internal error.
	if accountID == "" {
		return nil, errors.New(awserrors.ErrorAuthFailure)
	}

	name := *input.Name

	rootBDM := pickRootSnapshotBDM(input.BlockDeviceMappings, input.RootDeviceName)
	if rootBDM == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	snapshotID := *rootBDM.Ebs.SnapshotId

	// The snapshot arrives through a caller-supplied BlockDeviceMapping, not
	// through an AMI, so there is no owner alias to derive from: it is read
	// under the caller's own account and the key is the ownership check.
	snapCfg, err := s.metadata.GetSnapshot(ctx, accountID, snapshotID)
	if err != nil {
		// Corrupt snapshot is surfaced as NotFound, same as CopyImage.
		if objectstore.IsNoSuchKeyError(err) || errors.Is(err, ebsmetadata.ErrCorruptDocument) {
			return nil, errors.New(awserrors.ErrorInvalidSnapshotNotFound)
		}
		slog.ErrorContext(ctx, "RegisterImage: failed to read snapshot metadata", "snapshotId", snapshotID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if snapCfg.Hidden() {
		return nil, errors.New(awserrors.ErrorInvalidSnapshotNotFound)
	}
	// An image registered on a snapshot that is not completed could never be
	// launched from, and none is written pending outside CreateImage.
	if !snapCfg.Ready() {
		return nil, snapCfg.NotReadyError()
	}

	snapSizeGiB := uint64(0)
	if snapCfg.VolumeSize > 0 {
		snapSizeGiB = uint64(snapCfg.VolumeSize)
	}

	volumeSizeGiB := snapSizeGiB
	if rootBDM.Ebs.VolumeSize != nil && *rootBDM.Ebs.VolumeSize > 0 {
		requested := uint64(*rootBDM.Ebs.VolumeSize)
		if requested < snapSizeGiB {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		volumeSizeGiB = requested
	}

	if existing, exists, err := s.amiNameExists(ctx, name); err != nil {
		slog.ErrorContext(ctx, "RegisterImage: failed to check AMI name uniqueness", "name", name, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	} else if exists {
		return nil, duplicateAMINameError(name, existing, accountID)
	}

	architecture := "x86_64"
	if input.Architecture != nil && *input.Architecture != "" {
		architecture = *input.Architecture
	}
	virtualization := "hvm"
	if input.VirtualizationType != nil && *input.VirtualizationType != "" {
		virtualization = *input.VirtualizationType
	}
	description := ""
	if input.Description != nil {
		description = *input.Description
	}

	tags := awstags.Extract(input.TagSpecifications, "image")

	amiID := awsidentifiers.GenerateResourceID("ami")
	meta := ebsmetadata.AMI{
		ImageID:         amiID,
		Name:            name,
		Description:     description,
		SnapshotID:      snapshotID,
		Architecture:    architecture,
		PlatformDetails: "Linux/UNIX",
		Virtualization:  virtualization,
		VolumeSizeGiB:   volumeSizeGiB,
		RootDeviceType:  "ebs",
		ImageOwnerAlias: accountID,
		CreationDate:    time.Now().UTC(),
		Tags:            tags,
		BootMode:        aws.StringValue(input.BootMode),
		EnaSupport:      copyBoolPtr(input.EnaSupport),
		// The referenced snapshot already exists (checked above), so the
		// image is complete as soon as this config is written.
		State: "available",
	}

	if err := s.putAMIConfig(ctx, amiID, meta); err != nil {
		slog.ErrorContext(ctx, "RegisterImage: failed to write AMI config", "amiId", amiID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "RegisterImage completed", "amiId", amiID, "snapshotId", snapshotID, "accountId", accountID)
	return &ec2.RegisterImageOutput{ImageId: aws.String(amiID)}, nil
}

// copyBoolPtr returns a pointer to a copy of *b, or nil, so two AMI records
// never share one flag.
func copyBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	return aws.Bool(*b)
}

// pickRootSnapshotBDM returns the BDM matching RootDeviceName (if set) that
// carries a non-empty EBS snapshot reference, else the first such BDM.
func pickRootSnapshotBDM(mappings []*ec2.BlockDeviceMapping, rootDeviceName *string) *ec2.BlockDeviceMapping {
	wantName := ""
	if rootDeviceName != nil {
		wantName = *rootDeviceName
	}

	for _, bdm := range mappings {
		if bdm == nil || bdm.Ebs == nil || bdm.Ebs.SnapshotId == nil || *bdm.Ebs.SnapshotId == "" {
			continue
		}
		if wantName != "" {
			if bdm.DeviceName == nil || *bdm.DeviceName != wantName {
				continue
			}
		}
		return bdm
	}
	return nil
}

// DeregisterImage hard-deletes the image's UEFI store prefix, then the AMI
// document, so a retry after a failed delete finishes the job. The backing
// snapshot is untouched, as on AWS.
func (s *ImageServiceImpl) DeregisterImage(ctx context.Context, input *ec2.DeregisterImageInput, accountID string) (*ec2.DeregisterImageOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	imageID := *input.ImageId

	// Load before the claim, so an ID no AMI has never reaches the claim's key.
	if _, err := s.loadAMIForMutation(ctx, imageID, accountID); err != nil {
		return nil, err
	}

	// Held across the protection check and both deletes, so neither the reaper
	// nor an Enable can write the AMI between them.
	unlock, err := s.lockImage(ctx, imageID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	meta, err := s.loadAMIForMutation(ctx, imageID, accountID)
	if err != nil {
		return nil, err
	}
	if meta.DeregistrationProtection != "" {
		return nil, awserrors.Errorf(awserrors.ErrorOperationNotPermitted,
			"%s can't be deregistered because deregistration protection is %s. Please disable protection and try again.",
			imageID, meta.DeregistrationProtectionState())
	}

	// Only the image's own prefix: a copy or a source instance has its own.
	if n, err := uefistore.DeleteObjects(ctx, s.store, s.bucketName, imageID); err != nil {
		slog.ErrorContext(ctx, "DeregisterImage: failed to delete the UEFI variable store", "imageId", imageID, "deleted", n, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if err := s.metadata.DeleteAMI(ctx, imageID); err != nil && !objectstore.IsNoSuchKeyError(err) {
		slog.ErrorContext(ctx, "DeregisterImage: failed to delete AMI document", "imageId", imageID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "DeregisterImage completed", "imageId", imageID, "accountId", accountID)
	return &ec2.DeregisterImageOutput{}, nil
}

// lockImage takes imageID's claim, or nothing when no claims are wired.
func (s *ImageServiceImpl) lockImage(ctx context.Context, imageID string) (func(), error) {
	if s.imageClaims == nil {
		return func() {}, nil
	}
	return s.imageClaims.LockImage(ctx, imageID)
}

// EnableImageDeregistrationProtection protects an image the caller owns from
// DeregisterImage. The gateway refuses WithCooldown, which is not modelled.
func (s *ImageServiceImpl) EnableImageDeregistrationProtection(ctx context.Context, input *ec2.EnableImageDeregistrationProtectionInput, accountID string) (*ec2.EnableImageDeregistrationProtectionOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	state, err := s.setDeregistrationProtection(ctx, *input.ImageId, accountID, ebsmetadata.DeregistrationProtectionEnabledWithoutCooldown)
	if err != nil {
		return nil, err
	}
	return &ec2.EnableImageDeregistrationProtectionOutput{Return: aws.String(state)}, nil
}

// DisableImageDeregistrationProtection clears an owned image's protection.
func (s *ImageServiceImpl) DisableImageDeregistrationProtection(ctx context.Context, input *ec2.DisableImageDeregistrationProtectionInput, accountID string) (*ec2.DisableImageDeregistrationProtectionOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	state, err := s.setDeregistrationProtection(ctx, *input.ImageId, accountID, "")
	if err != nil {
		return nil, err
	}
	return &ec2.DisableImageDeregistrationProtectionOutput{Return: aws.String(state)}, nil
}

// setDeregistrationProtection writes protection under the claim DeregisterImage
// takes and returns the rendered state. An image the caller does not own, a
// system image included, is NotFound to it, as on AWS.
func (s *ImageServiceImpl) setDeregistrationProtection(ctx context.Context, imageID, accountID, protection string) (string, error) {
	unlock, err := s.lockImage(ctx, imageID)
	if err != nil {
		return "", err
	}
	defer unlock()

	meta, err := s.loadAMIForMutation(ctx, imageID, accountID)
	if err != nil {
		if code := err.Error(); code == awserrors.ErrorInvalidAMIIDNotFound || code == awserrors.ErrorUnauthorizedOperation {
			return "", awserrors.Errorf(awserrors.ErrorInvalidAMIIDNotFound, "Invalid ImageId: %s", imageID)
		}
		return "", err
	}
	meta.DeregistrationProtection = protection
	if err := s.putAMIConfig(ctx, imageID, meta); err != nil {
		slog.ErrorContext(ctx, "setDeregistrationProtection: failed to write AMI config", "imageId", imageID, "err", err)
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	slog.InfoContext(ctx, "Image deregistration protection set", "imageId", imageID, "state", meta.DeregistrationProtectionState(), "accountId", accountID)
	return meta.DeregistrationProtectionState(), nil
}

// ModifyImageAttribute writes a modifiable AMI attribute; only description is writable.
// Ownership is checked first so cross-account callers always see UnauthorizedOperation.
func (s *ImageServiceImpl) ModifyImageAttribute(ctx context.Context, input *ec2.ModifyImageAttributeInput, accountID string) (*ec2.ModifyImageAttributeOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" ||
		input.Attribute == nil || *input.Attribute == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	imageID := *input.ImageId
	attribute := *input.Attribute

	meta, err := s.loadAMIForMutation(ctx, imageID, accountID)
	if err != nil {
		return nil, err
	}

	if attribute != ec2.ImageAttributeNameDescription {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	newValue := ""
	if input.Value != nil {
		newValue = *input.Value
	}
	// No-op guard: Terraform aws_ami refresh otherwise churns out no-op writes.
	if meta.Description == newValue {
		slog.InfoContext(ctx, "ModifyImageAttribute no-op", "imageId", imageID, "attribute", attribute, "accountId", accountID)
		return &ec2.ModifyImageAttributeOutput{}, nil
	}
	meta.Description = newValue

	if err := s.putAMIConfig(ctx, imageID, meta); err != nil {
		slog.ErrorContext(ctx, "ModifyImageAttribute: failed to write AMI config", "imageId", imageID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifyImageAttribute completed", "imageId", imageID, "attribute", attribute, "accountId", accountID)
	return &ec2.ModifyImageAttributeOutput{}, nil
}

// ResetImageAttribute clears the description (the only supported attribute).
// launchPermission — AWS's default reset target — is out of scope.
func (s *ImageServiceImpl) ResetImageAttribute(ctx context.Context, input *ec2.ResetImageAttributeInput, accountID string) (*ec2.ResetImageAttributeOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" ||
		input.Attribute == nil || *input.Attribute == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	imageID := *input.ImageId
	attribute := *input.Attribute

	meta, err := s.loadAMIForMutation(ctx, imageID, accountID)
	if err != nil {
		return nil, err
	}

	if attribute != ec2.ImageAttributeNameDescription {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if meta.Description == "" {
		slog.InfoContext(ctx, "ResetImageAttribute no-op", "imageId", imageID, "attribute", attribute, "accountId", accountID)
		return &ec2.ResetImageAttributeOutput{}, nil
	}
	meta.Description = ""

	if err := s.putAMIConfig(ctx, imageID, meta); err != nil {
		slog.ErrorContext(ctx, "ResetImageAttribute: failed to write AMI config", "imageId", imageID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ResetImageAttribute completed", "imageId", imageID, "attribute", attribute, "accountId", accountID)
	return &ec2.ResetImageAttributeOutput{}, nil
}

// maxDeprecationYears is how far ahead AWS lets a deprecation time be set.
const maxDeprecationYears = 10

// EnableImageDeprecation stores DeprecateAt, rounded to the nearest minute as
// AWS stores it, replacing any time already set.
func (s *ImageServiceImpl) EnableImageDeprecation(ctx context.Context, input *ec2.EnableImageDeprecationInput, accountID string) (*ec2.EnableImageDeprecationOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" || input.DeprecateAt == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	now := time.Now()
	at := *input.DeprecateAt
	if !at.After(now) {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "EnableImageDeprecation failed. Caused by specified deprecation time in the past")
	}
	if at.After(now.AddDate(maxDeprecationYears, 0, 0)) {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "EnableImageDeprecation failed. Caused by specified deprecation time that is above ten-year limit")
	}
	rounded := at.UTC().Round(time.Minute)
	if err := s.setImageDeprecation(ctx, *input.ImageId, accountID, &rounded); err != nil {
		return nil, err
	}
	return &ec2.EnableImageDeprecationOutput{Return: aws.Bool(true)}, nil
}

// DisableImageDeprecation clears the deprecation time; an image with none
// still answers true, as on AWS.
func (s *ImageServiceImpl) DisableImageDeprecation(ctx context.Context, input *ec2.DisableImageDeprecationInput, accountID string) (*ec2.DisableImageDeprecationOutput, error) {
	if input == nil || input.ImageId == nil || *input.ImageId == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if err := s.setImageDeprecation(ctx, *input.ImageId, accountID, nil); err != nil {
		return nil, err
	}
	return &ec2.DisableImageDeprecationOutput{Return: aws.Bool(true)}, nil
}

// setImageDeprecation writes at as imageID's deprecation time under the claim
// DeregisterImage takes. An image the caller does not own is NotFound, as AWS
// answers for an image it cannot see.
func (s *ImageServiceImpl) setImageDeprecation(ctx context.Context, imageID, accountID string, at *time.Time) error {
	load := func() (ebsmetadata.AMI, error) {
		meta, err := s.loadAMIForMutation(ctx, imageID, accountID)
		if err != nil && (err.Error() == awserrors.ErrorUnauthorizedOperation || err.Error() == awserrors.ErrorInvalidAMIIDNotFound) {
			return meta, awserrors.Errorf(awserrors.ErrorInvalidAMIIDNotFound, "Invalid ImageId: %s", imageID)
		}
		return meta, err
	}
	if _, err := load(); err != nil {
		return err
	}

	if s.imageClaims != nil {
		unlock, err := s.imageClaims.LockImage(ctx, imageID)
		if err != nil {
			return err
		}
		defer unlock()
	}

	// Reread under the claim so a write that landed since the check survives.
	meta, err := load()
	if err != nil {
		return err
	}
	if meta.DeprecationTime == nil && at == nil {
		return nil
	}
	meta.DeprecationTime = at
	if err := s.putAMIConfig(ctx, imageID, meta); err != nil {
		slog.ErrorContext(ctx, "setImageDeprecation: failed to write AMI config", "imageId", imageID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	slog.InfoContext(ctx, "image deprecation set", "imageId", imageID, "accountId", accountID, "deprecated", at != nil)
	return nil
}
