package volume

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// errNoChange ends an update whose mutate found nothing to do. It never
// reaches a caller.
var errNoChange = errors.New("volume document needs no change")

func toVMAttachment(v ebsmetadata.Volume) vm.VolumeAttachment {
	return vm.VolumeAttachment{InstanceID: v.AttachedInstance, AttachedAt: v.AttachedAt, Device: v.DeviceName}
}

func fromVMAttachment(a vm.VolumeAttachment) ebsmetadata.Attachment {
	return ebsmetadata.Attachment{InstanceID: a.InstanceID, AttachedAt: a.AttachedAt}
}

// volumeWriteError keeps an AWS refusal from a mutate, maps an absent
// document to InvalidVolume.NotFound, and answers any other failure, an
// ambiguous write included, as ServerInternal.
func volumeWriteError(ctx context.Context, op, volumeID string, err error) error {
	if _, ok := awserrors.ResolveErrorCode(err); ok {
		return err
	}
	if objectstore.IsNoSuchKeyError(err) {
		return errors.New(awserrors.ErrorInvalidVolumeNotFound)
	}
	slog.ErrorContext(ctx, op+": volume metadata write failed", "volumeId", volumeID, "err", err)
	return awserrors.Errorf(awserrors.ErrorServerInternal, "%s: write volume metadata %s: %v", op, volumeID, err)
}

// attachRefusal is the error the daemon's attach pre-check gives for the
// state the volume was found in.
func attachRefusal(v ebsmetadata.Volume) error {
	if v.EffectiveState() == ebsmetadata.VolumeStateInUse {
		return awserrors.Errorf(awserrors.ErrorVolumeInUse, "%s is already attached to an instance", v.VolumeID)
	}
	return awserrors.Errorf(awserrors.ErrorVolumeInUse, "volume %s is %s", v.VolumeID, v.EffectiveState())
}

// MarkVolumeAttached records attachment on an available volume. A volume the
// same instance already holds keeps its attachment, which is returned and
// confirmed by a rewrite so the success is durable.
func (s *VolumeServiceImpl) MarkVolumeAttached(accountID, volumeID, device string, attachment vm.VolumeAttachment) (vm.VolumeAttachment, error) {
	ctx := context.Background()
	if attachment.InstanceID == "" || attachment.AttachedAt.IsZero() {
		return vm.VolumeAttachment{}, errors.New("an attachment needs an instance and a time")
	}
	written, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		if v.TenantID != accountID {
			return errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		switch {
		case v.EffectiveState() == ebsmetadata.VolumeStateInUse && v.AttachedInstance == attachment.InstanceID:
			if device != "" && v.DeviceName != "" && device != v.DeviceName {
				return attachRefusal(*v)
			}
		case v.EffectiveState() == ebsmetadata.VolumeStateAvailable && v.AttachedInstance == "":
			v.State = ebsmetadata.VolumeStateInUse
			v.AttachedInstance = attachment.InstanceID
			v.AttachedAt = attachment.AttachedAt
			v.DeviceName = device
		default:
			return attachRefusal(*v)
		}
		return nil
	})
	if err != nil {
		return vm.VolumeAttachment{}, volumeWriteError(ctx, "MarkVolumeAttached", volumeID, err)
	}
	slog.Info("Volume attachment recorded", "volumeId", volumeID, "instanceId", written.AttachedInstance, "device", written.DeviceName)
	return toVMAttachment(written), nil
}

// ConfirmVolumeAttached rewrites, unchanged, an attachment instanceID already
// holds at device, so a repeated attach answers success only once it is
// durable. It never makes an attachment; a mismatch is VolumeInUse.
func (s *VolumeServiceImpl) ConfirmVolumeAttached(accountID, volumeID, instanceID, device string) error {
	ctx := context.Background()
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		if v.TenantID != accountID {
			return errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		if v.EffectiveState() != ebsmetadata.VolumeStateInUse || v.AttachedInstance != instanceID || v.DeviceName != device {
			return attachRefusal(*v)
		}
		return nil
	})
	if err != nil {
		return volumeWriteError(ctx, "ConfirmVolumeAttached", volumeID, err)
	}
	return nil
}

// MarkVolumeDetached clears exactly attachment. An attachment already gone,
// or a volume with no document, is nil: there is nothing of it to clear.
func (s *VolumeServiceImpl) MarkVolumeDetached(accountID, volumeID string, attachment vm.VolumeAttachment) error {
	ctx := context.Background()
	want := fromVMAttachment(attachment)
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		if v.TenantID != accountID || want.IsZero() || !v.Attachment().Same(want) {
			return errNoChange
		}
		clearAttachment(v)
		return nil
	})
	if errors.Is(err, errNoChange) || objectstore.IsNoSuchKeyError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record detach of volume %s: %w", volumeID, err)
	}
	slog.Info("Volume detach recorded", "volumeId", volumeID, "instanceId", want.InstanceID)
	return nil
}

// VolumeAttachment reads the attachment the volume's document records. A
// volume with no document records none.
func (s *VolumeServiceImpl) VolumeAttachment(accountID, volumeID string) (vm.VolumeAttachment, error) {
	meta, err := s.metadata.GetVolume(context.Background(), accountID, volumeID)
	if objectstore.IsNoSuchKeyError(err) {
		return vm.VolumeAttachment{}, nil
	}
	if err != nil {
		return vm.VolumeAttachment{}, fmt.Errorf("get volume metadata: %w", err)
	}
	return toVMAttachment(meta), nil
}

// clearAttachment makes v an unattached available volume.
func clearAttachment(v *ebsmetadata.Volume) {
	v.State = ebsmetadata.VolumeStateAvailable
	v.AttachedInstance = ""
	v.DeviceName = ""
	v.AttachedAt = time.Time{}
}

// detachForTerminate clears instanceID's attachment. A terminated instance is
// never attached again, so its ID names its last attachment. It reports
// whether the volume is now unattached and not deleting.
func (s *VolumeServiceImpl) detachForTerminate(ctx context.Context, accountID, volumeID, instanceID string) (bool, error) {
	if instanceID == "" {
		return false, errors.New("a terminate detach needs the instance ID")
	}
	free := false
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(v *ebsmetadata.Volume) error {
		switch {
		case v.EffectiveState() == ebsmetadata.VolumeStateDeleting:
			return errNoChange
		case v.AttachedInstance == "":
			free = v.EffectiveState() == ebsmetadata.VolumeStateAvailable
			return nil
		case v.AttachedInstance != instanceID:
			return errNoChange
		}
		clearAttachment(v)
		free = true
		return nil
	})
	if errors.Is(err, errNoChange) {
		return false, nil
	}
	return free, err
}
