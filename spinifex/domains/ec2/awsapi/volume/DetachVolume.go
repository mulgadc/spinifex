package volume

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2volume "github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// detachRequestTimeout must outlast the daemon's own detach budget, which is
// the 180s ebs.unmount seal followed by the 180s QMP unplug chain. At 30s the
// gateway returned ServerInternal on every detach whose seal replayed a WAL,
// while that detach went on to succeed.
const detachRequestTimeout = 7 * time.Minute

// ValidateDetachVolumeInput validates the input parameters for DetachVolume.
func ValidateDetachVolumeInput(input *ec2.DetachVolumeInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if input.VolumeId == nil || *input.VolumeId == "" {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}

	return nil
}

// DetachVolume sends a detach-volume command to the daemon owning the instance.
func DetachVolume(ctx context.Context, input *ec2.DetachVolumeInput, natsConn *nats.Conn, accountID string) (ec2.VolumeAttachment, error) {
	var output ec2.VolumeAttachment

	if err := ValidateDetachVolumeInput(input); err != nil {
		return output, err
	}

	volumeID := *input.VolumeId

	var instanceID string
	if input.InstanceId != nil && *input.InstanceId != "" {
		instanceID = *input.InstanceId
	} else {
		volSvc := ec2volume.NewNATSVolumeService(natsConn)
		descOutput, err := volSvc.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []*string{&volumeID},
		}, accountID)
		if err != nil {
			slog.ErrorContext(ctx, "DetachVolume: failed to describe volume", "volumeId", volumeID, "err", err)
			if _, ok := awserrors.ResolveErrorCode(err); ok {
				return output, err
			}
			return output, errors.New(awserrors.ErrorServerInternal)
		}
		if len(descOutput.Volumes) == 0 {
			return output, errors.New(awserrors.ErrorInvalidVolumeNotFound)
		}
		vol := descOutput.Volumes[0]
		if len(vol.Attachments) == 0 || vol.Attachments[0].InstanceId == nil {
			return output, awserrors.Errorf(awserrors.ErrorIncorrectState, "Volume '%s' is in the '%s' state.", volumeID, aws.StringValue(vol.State))
		}
		instanceID = *vol.Attachments[0].InstanceId
	}

	device := ""
	if input.Device != nil {
		device = *input.Device
	}

	force := input.Force != nil && *input.Force

	// The shared record decides: a stopped instance has no QMP to unplug from,
	// so its record is edited first and the volume released after.
	stopped, err := isStoppedInstance(ctx, instanceID, natsConn, accountID)
	if err != nil {
		return output, err
	}
	if stopped {
		return detachFromStopped(ctx, natsConn, accountID, volumeID, instanceID, device)
	}

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			DetachVolume: true,
		},
		DetachVolumeData: &ec2v1.DetachVolumeData{
			VolumeID: volumeID,
			Device:   device,
			Force:    force,
		},
	}

	jsonData, err := json.Marshal(command)
	if err != nil {
		slog.ErrorContext(ctx, "DetachVolume: Failed to marshal command", "err", err)
		return output, errors.New(awserrors.ErrorServerInternal)
	}

	subject := ec2v1.InstanceCommandSubject(instanceID)
	reqMsg := nats.NewMsg(subject)
	reqMsg.Data = jsonData
	reqMsg.Header.Set(natsmsg.AccountIDHeader, accountID)
	natsmsg.InjectTraceContext(ctx, reqMsg.Header)
	msg, err := natsConn.RequestMsg(reqMsg, detachRequestTimeout)
	if err != nil {
		slog.ErrorContext(ctx, "DetachVolume: NATS request failed", "instanceId", instanceID, "volumeId", volumeID, "err", err)
		if errors.Is(err, nats.ErrNoResponders) {
			if force {
				return forceDetach(ctx, natsConn, accountID, volumeID, instanceID)
			}
			return output, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", instanceID)
		}
		return output, errors.New(awserrors.ErrorServerInternal)
	}

	responseError, err := awserrors.ValidateErrorPayload(msg.Data)
	if err != nil {
		if responseError.Code != nil {
			return output, awserrors.ResponseErrorToError(responseError)
		}
		return output, errors.New(awserrors.ErrorServerInternal)
	}

	if err := json.Unmarshal(msg.Data, &output); err != nil {
		slog.ErrorContext(ctx, "DetachVolume: Failed to unmarshal response", "err", err)
		return output, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "DetachVolume completed", "instanceId", instanceID, "volumeId", volumeID)
	return output, nil
}

// forceDetachSubject clears a volume's attachment in the control plane only and
// is answered by any node, unlike the ordinary detach, which routes to the host
// running the instance and so cannot help when that host is the problem.
const forceDetachSubject = "ec2.ForceDetachVolume"

// detachFromStoppedSubject is answered by any node and edits the stopped
// instance record in the shared bucket.
const detachFromStoppedSubject = "ec2.DetachVolumeFromStopped"

// forceDetach releases a volume whose instance has no responder.
//
// A volume outlives the instance it was attached to whenever teardown failed
// part-way, and the ordinary detach then has nowhere to go: there is no guest
// to unplug it from and no host to ask. Without this the volume is attached
// forever, which also makes it undeletable. Reaching here needs Force, which is
// the caller stating that no clean guest unmount is expected.
func forceDetach(ctx context.Context, natsConn *nats.Conn, accountID, volumeID, instanceID string) (ec2.VolumeAttachment, error) {
	attachment, err := natsmsg.NATSRequest[ec2.VolumeAttachment](ctx, natsConn, forceDetachSubject,
		&ec2.DetachVolumeInput{VolumeId: &volumeID, InstanceId: &instanceID, Force: aws.Bool(true)}, 30*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "DetachVolume: force detach failed", "volumeId", volumeID, "instanceId", instanceID, "err", err)
		return ec2.VolumeAttachment{}, err
	}

	slog.WarnContext(ctx, "DetachVolume: forced, the instance had no responder",
		"volumeId", volumeID, "instanceId", instanceID)
	if attachment == nil {
		return ec2.VolumeAttachment{}, nil
	}
	return *attachment, nil
}

// detachFromStopped removes the volume from the stopped instance's record and
// then releases the volume, in that order, so a failed release leaves the
// record clean and the volume still held rather than the reverse.
func detachFromStopped(ctx context.Context, natsConn *nats.Conn, accountID, volumeID, instanceID, device string) (ec2.VolumeAttachment, error) {
	in := &ec2.DetachVolumeInput{VolumeId: &volumeID, InstanceId: &instanceID}
	if device != "" {
		in.Device = &device
	}
	if _, err := natsmsg.NATSRequest[ec2.VolumeAttachment](ctx, natsConn, detachFromStoppedSubject, in, 30*time.Second, accountID); err != nil {
		slog.ErrorContext(ctx, "DetachVolume: stopped-instance record edit failed", "volumeId", volumeID, "instanceId", instanceID, "err", err)
		return ec2.VolumeAttachment{}, err
	}
	attachment, err := natsmsg.NATSRequest[ec2.VolumeAttachment](ctx, natsConn, forceDetachSubject,
		&ec2.DetachVolumeInput{VolumeId: &volumeID, InstanceId: &instanceID, Force: aws.Bool(true)}, 30*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "DetachVolume: release after record edit failed", "volumeId", volumeID, "instanceId", instanceID, "err", err)
		return ec2.VolumeAttachment{}, err
	}
	if attachment == nil {
		return ec2.VolumeAttachment{}, nil
	}
	return *attachment, nil
}
