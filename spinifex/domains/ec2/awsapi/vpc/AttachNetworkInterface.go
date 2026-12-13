package vpc

import (
	"context"
	"errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// ValidateAttachNetworkInterfaceInput validates AttachNetworkInterface input.
func ValidateAttachNetworkInterfaceInput(input *ec2.AttachNetworkInterfaceInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.NetworkInterfaceId == nil || *input.NetworkInterfaceId == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if input.InstanceId == nil || *input.InstanceId == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if input.DeviceIndex == nil {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if *input.DeviceIndex < 0 {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return nil
}

// AttachNetworkInterface dispatches to the owning daemon via ec2.cmd.{instanceID};
// the daemon handles both KV-side AttachENI and QMP hot-plug.
func AttachNetworkInterface(ctx context.Context, input *ec2.AttachNetworkInterfaceInput, natsConn *nats.Conn, accountID string) (ec2.AttachNetworkInterfaceOutput, error) {
	var output ec2.AttachNetworkInterfaceOutput

	if err := ValidateAttachNetworkInterfaceInput(input); err != nil {
		return output, err
	}

	instanceID := *input.InstanceId
	eniID := *input.NetworkInterfaceId
	deviceIndex := *input.DeviceIndex

	command := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{AttachENI: true},
		AttachENIData: &ec2v1.AttachENIData{
			NetworkInterfaceID: eniID,
			DeviceIndex:        deviceIndex,
		},
	}

	resp, err := natsmsg.NATSRequest[ec2.AttachNetworkInterfaceOutput](ctx, natsConn, ec2v1.InstanceCommandSubject(instanceID), command, 30*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "AttachNetworkInterface: NATS request failed",
			"instanceId", instanceID, "eniId", eniID, "err", err)
		if errors.Is(err, nats.ErrNoResponders) {
			return output, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", instanceID)
		}
		if _, ok := awserrors.ResolveErrorCode(err); ok {
			return output, err
		}
		return output, errors.New(awserrors.ErrorServerInternal)
	}
	output = *resp

	slog.InfoContext(ctx, "AttachNetworkInterface completed",
		"instanceId", instanceID, "eniId", eniID,
		"attachmentId", aws.StringValue(output.AttachmentId))
	return output, nil
}
