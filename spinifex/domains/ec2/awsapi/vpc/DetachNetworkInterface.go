package vpc

import (
	"context"
	"errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// ValidateDetachNetworkInterfaceInput validates DetachNetworkInterface input.
func ValidateDetachNetworkInterfaceInput(input *ec2.DetachNetworkInterfaceInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.AttachmentId == nil || *input.AttachmentId == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	return nil
}

// DetachNetworkInterface resolves the owning instance via DescribeNetworkInterfaces,
// then dispatches the detach command to that daemon.
func DetachNetworkInterface(ctx context.Context, input *ec2.DetachNetworkInterfaceInput, natsConn *nats.Conn, accountID string) (ec2.DetachNetworkInterfaceOutput, error) {
	var output ec2.DetachNetworkInterfaceOutput

	if err := ValidateDetachNetworkInterfaceInput(input); err != nil {
		return output, err
	}

	attachmentID := *input.AttachmentId
	force := false
	if input.Force != nil {
		force = *input.Force
	}

	instanceID, err := resolveAttachmentInstance(ctx, natsConn, accountID, attachmentID)
	if err != nil {
		return output, err
	}

	command := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{DetachENI: true},
		DetachENIData: &ec2v1.DetachENIData{
			AttachmentID: attachmentID,
			Force:        force,
		},
	}

	resp, err := natsmsg.NATSRequest[ec2.DetachNetworkInterfaceOutput](ctx, natsConn, ec2v1.InstanceCommandSubject(instanceID), command, 30*time.Second, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "DetachNetworkInterface: NATS request failed",
			"instanceId", instanceID, "attachmentId", attachmentID, "err", err)
		if errors.Is(err, nats.ErrNoResponders) {
			return output, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", instanceID)
		}
		if _, ok := awserrors.ResolveErrorCode(err); ok {
			return output, err
		}
		return output, errors.New(awserrors.ErrorServerInternal)
	}
	output = *resp

	slog.InfoContext(ctx, "DetachNetworkInterface completed",
		"instanceId", instanceID, "attachmentId", attachmentID)
	return output, nil
}

// resolveAttachmentInstance fans out DescribeNetworkInterfaces to find the instance
// owning attachmentID; returns InvalidAttachmentID.NotFound when no match.
func resolveAttachmentInstance(ctx context.Context, natsConn *nats.Conn, accountID, attachmentID string) (string, error) {
	desc, err := natsmsg.NATSRequest[ec2.DescribeNetworkInterfacesOutput](ctx, natsConn, "ec2.DescribeNetworkInterfaces", &ec2.DescribeNetworkInterfacesInput{}, 10*time.Second, accountID)
	if err != nil {
		// A failed scan says nothing about the attachment, so keep its code.
		if _, ok := awserrors.ResolveErrorCode(err); ok {
			return "", err
		}
		return "", errors.New(awserrors.ErrorServerInternal)
	}
	for _, ni := range desc.NetworkInterfaces {
		if ni.Attachment == nil || ni.Attachment.AttachmentId == nil {
			continue
		}
		if *ni.Attachment.AttachmentId != attachmentID {
			continue
		}
		if ni.Attachment.InstanceId == nil || *ni.Attachment.InstanceId == "" {
			return "", ec2vpc.AttachmentNotFoundError(attachmentID)
		}
		return *ni.Attachment.InstanceId, nil
	}
	return "", ec2vpc.AttachmentNotFoundError(attachmentID)
}
