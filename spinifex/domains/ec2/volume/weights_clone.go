package volume

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/bluebottle/pkg/safecast"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsencryption "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/encryption"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
)

// ErrWeightsCloneUncertain marks a weights clone whose provider outcome or
// available document is not confirmed. Its clone intent and the parent's
// acknowledged ID both stay.
var ErrWeightsCloneUncertain = errors.New("weights clone outcome unknown")

// CreateWeightsCloneAcknowledged clones a platform weights volume from a
// completed snapshot. ack must record the chosen ID on its parent, and the
// accepted request is stored as a clone intent, before any provider work.
func (s *VolumeServiceImpl) CreateWeightsCloneAcknowledged(ctx context.Context, input *ec2.CreateVolumeInput, accountID, parent string, ack func(ctx context.Context, volumeID string) error) (*ec2.Volume, error) {
	if ack == nil || parent == "" {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if accountID != awsidentifiers.GlobalAccountID {
		return nil, errors.New(awserrors.ErrorUnauthorizedOperation)
	}
	if input == nil || aws.StringValue(input.SnapshotId) == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	p, err := s.planVolumeCreate(ctx, input, accountID)
	if err != nil {
		return nil, err
	}
	if p.sourceVolumeName == "" {
		slog.ErrorContext(ctx, "CreateWeightsClone: snapshot names no source volume", "snapshotId", p.snapshotID)
		return nil, errors.New(awserrors.ErrorInvalidSnapshotNotFound)
	}
	binding := s.config.EBS.ResolvedProvider()
	if !config.SupportedEBSProvider(binding) {
		slog.ErrorContext(ctx, "CreateWeightsClone: unsupported provider binding", "provider", binding)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// Read before the provider call, so a key read failure cannot follow an allocation.
	encrypted, err := ebsencryption.Enabled(s.config.Viperblock.EncryptionKeyFile)
	if err != nil {
		slog.ErrorContext(ctx, "CreateWeightsClone: failed to load encryption key", "volumeId", p.volumeID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if err := ack(ctx, p.volumeID); err != nil {
		return nil, fmt.Errorf("acknowledge weights clone %s: %w", p.volumeID, err)
	}
	now := time.Now()
	intent := ebsmetadata.CloneIntent{
		AccountID: accountID, VolumeID: p.volumeID, AvailabilityZone: p.az,
		SnapshotID: p.snapshotID, SourceVolumeID: p.sourceVolumeName,
		CapacityGiB: safecast.Int64ToUint64(p.size), VolumeType: p.volumeType, IOPS: p.iops, Throughput: p.throughput,
		Parameters: p.params, Encrypted: encrypted, ProviderBinding: binding, Tags: p.tags,
		Parent: parent, AcceptedAt: now.UTC(),
	}
	if err := s.metadata.CreateCloneIntent(ctx, intent); err != nil {
		slog.ErrorContext(ctx, "CreateWeightsClone: clone intent write failed; no provider request sent",
			"volumeId", p.volumeID, "parent", parent, "err", err)
		return nil, fmt.Errorf("record weights clone intent %s: %w", p.volumeID, err)
	}

	created, err := s.provider.CreateVolume(ctx, p.providerRequest())
	switch {
	case err != nil:
		return nil, s.uncertainClone(ctx, p, parent, "provider request failed", err)
	case !cloneResultMatches(created, p):
		return nil, s.uncertainClone(ctx, p, parent, "provider result does not match the request", cloneResultMismatch(created))
	}
	if err := s.metadata.CreateVolume(ctx, p.document(accountID, ebsprovider.VolumeStateAvailable, now, created.Handle, encrypted)); err != nil {
		return nil, s.uncertainClone(ctx, p, parent, "available document write not confirmed", err)
	}
	// A left intent only keeps the source snapshot in use; reclaim removes it.
	if err := s.metadata.DeleteCloneIntent(ctx, accountID, p.volumeID); err != nil {
		slog.WarnContext(ctx, "CreateWeightsClone: clone intent not removed; its source snapshot stays in use",
			"volumeId", p.volumeID, "snapshotId", p.snapshotID, "parent", parent, "err", err)
	}
	slog.InfoContext(ctx, "CreateWeightsClone completed", "volumeId", p.volumeID, "snapshotId", p.snapshotID, "parent", parent)
	return p.output(ebsprovider.VolumeStateAvailable, now, encrypted), nil
}

func (s *VolumeServiceImpl) uncertainClone(ctx context.Context, p volumeCreatePlan, parent, reason string, err error) error {
	slog.ErrorContext(ctx, "CreateWeightsClone: "+reason+"; keeping the clone intent",
		"volumeId", p.volumeID, "snapshotId", p.snapshotID, "parent", parent, "err", err)
	return fmt.Errorf("%w: %s %s: %w", ErrWeightsCloneUncertain, p.volumeID, reason, err)
}

// cloneResultMismatch names only public result fields; the handle and
// provider data stay out of errors and logs.
func cloneResultMismatch(created *ebsprovider.Volume) error {
	if created == nil {
		return errors.New("no result")
	}
	return fmt.Errorf("result id=%s state=%s capacityBytes=%d az=%s handlePresent=%t",
		created.ID, created.State, created.CapacityBytes, created.AvailabilityZone, created.Handle != "")
}

// cloneResultMatches accepts only an available volume of the planned ID and
// size with a handle. An omitted AZ is allowed; a different one is not.
func cloneResultMatches(created *ebsprovider.Volume, p volumeCreatePlan) bool {
	return created != nil && created.ID == p.volumeID && created.CapacityBytes == p.size*1024*1024*1024 &&
		created.State == ebsprovider.VolumeStateAvailable && created.Handle != "" &&
		(created.AvailabilityZone == "" || created.AvailabilityZone == p.az)
}
