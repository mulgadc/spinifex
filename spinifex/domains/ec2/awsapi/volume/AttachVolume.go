package volume

import (
	"context"
	"errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// ValidateAttachVolumeInput validates the input parameters for AttachVolume.
func ValidateAttachVolumeInput(input *ec2.AttachVolumeInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if input.VolumeId == nil || *input.VolumeId == "" {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if input.InstanceId == nil || *input.InstanceId == "" {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}

	return nil
}

// AttachVolume sends an attach-volume command to the daemon owning the instance.
func AttachVolume(ctx context.Context, input *ec2.AttachVolumeInput, natsConn *nats.Conn, accountID string) (ec2.VolumeAttachment, error) {
	var output ec2.VolumeAttachment

	if err := ValidateAttachVolumeInput(input); err != nil {
		return output, err
	}

	instanceID := *input.InstanceId
	volumeID := *input.VolumeId

	device := ""
	if input.Device != nil {
		device = *input.Device
	}

	// The shared record decides: a stopped instance has no QMP to plug into, so
	// its record is edited and the volume claimed there instead.
	stopped, err := isStoppedInstance(ctx, instanceID, natsConn, accountID)
	if err != nil {
		return output, err
	}
	if stopped {
		return attachToStopped(ctx, natsConn, accountID, input)
	}

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			AttachVolume: true,
		},
		AttachVolumeData: &ec2v1.AttachVolumeData{
			VolumeID: volumeID,
			Device:   device,
		},
	}

	resp, err := natsmsg.NATSRequest[ec2.VolumeAttachment](ctx, natsConn, ec2v1.InstanceCommandSubject(instanceID), command, 30*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "AttachVolume: NATS request failed", "instanceId", instanceID, "volumeId", volumeID, "err", err)
		if errors.Is(err, nats.ErrNoResponders) {
			stopped, lookupErr := isStoppedInstance(ctx, instanceID, natsConn, accountID)
			if lookupErr != nil {
				return output, lookupErr
			}
			if stopped {
				return output, errors.New(awserrors.ErrorIncorrectInstanceState)
			}
			return output, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", instanceID)
		}
		if _, ok := awserrors.ResolveErrorCode(err); ok {
			return output, err
		}
		return output, errors.New(awserrors.ErrorServerInternal)
	}
	output = *resp

	slog.InfoContext(ctx, "AttachVolume completed", "instanceId", instanceID, "volumeId", volumeID)
	return output, nil
}

// attachToStoppedSubject is answered by any node and edits the stopped
// instance record in the shared bucket.
const attachToStoppedSubject = "ec2.AttachVolumeToStopped"

// attachToStopped asks the instance service to add the volume to the stopped
// instance's record; the volume is claimed in-use by the same call.
func attachToStopped(ctx context.Context, natsConn *nats.Conn, accountID string, input *ec2.AttachVolumeInput) (ec2.VolumeAttachment, error) {
	attachment, err := natsmsg.NATSRequest[ec2.VolumeAttachment](ctx, natsConn, attachToStoppedSubject, input, 30*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "AttachVolume: stopped-instance attach failed", "volumeId", aws.StringValue(input.VolumeId), "instanceId", aws.StringValue(input.InstanceId), "err", err)
		return ec2.VolumeAttachment{}, err
	}
	if attachment == nil {
		return ec2.VolumeAttachment{}, nil
	}
	return *attachment, nil
}

// isStoppedInstance checks the shared KV (via ec2.DescribeStoppedInstances) to
// determine whether instanceID exists as a stopped instance. A lookup that
// fails says nothing about the instance, so it is ServerInternal.
func isStoppedInstance(ctx context.Context, instanceID string, natsConn *nats.Conn, accountID string) (bool, error) {
	input := &ec2.DescribeInstancesInput{
		InstanceIds: []*string{aws.String(instanceID)},
	}
	output, err := natsmsg.NATSRequest[ec2.DescribeInstancesOutput](ctx, natsConn, "ec2.DescribeStoppedInstances", input, 3*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "stopped-instance lookup failed", "instanceId", instanceID, "err", err)
		if _, ok := awserrors.ResolveErrorCode(err); ok {
			return false, err
		}
		return false, errors.New(awserrors.ErrorServerInternal)
	}

	return slices.ContainsFunc(output.Reservations, func(res *ec2.Reservation) bool {
		return len(res.Instances) > 0
	}), nil
}
