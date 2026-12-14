package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/guestmetadata"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
)

// handleAttachNetworkInterface updates KV first (crash-safe attaching state),
// then runs the QMP hot-plug pipeline. On QMP failure the KV record rolls
// back to available with the error persisted in LastAttachError.
func (d *Daemon) handleAttachNetworkInterface(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	slog.InfoContext(ctx, "Attaching ENI to instance", "instanceId", command.ID)

	if command.AttachENIData == nil || command.AttachENIData.NetworkInterfaceID == "" {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidParameterValue)
	}

	eniID := command.AttachENIData.NetworkInterfaceID
	deviceIndex := command.AttachENIData.DeviceIndex
	accountID := natsmsg.AccountIDFromMsg(msg)

	if status := d.vmMgr.Status(instance); status != vm.StateRunning {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorIncorrectInstanceState)
	}

	// AWS refuses an occupied index before checking the interface's own state.
	// Index 0 is the primary interface; hot-plugged ENIs report their slot.
	if !command.AttachENIData.AssignFreeIndex && (deviceIndex == 0 || instance.ENIRequests.SlotHeld(deviceIndex)) {
		return respondServiceErrorOutcome(d.node, msg, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"Instance '%s' already has an interface attached at device index '%d'.", instance.ID, deviceIndex))
	}

	record, err := d.vpcService.GetENIRecord(accountID, eniID)
	if err != nil {
		return respondServiceErrorOutcome(d.node, msg, err)
	}
	if record.Status == "in-use" && record.InstanceId != instance.ID {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidNetworkInterfaceInUse)
	}

	attachmentID, err := d.vpcService.AttachNetworkInterface(accountID, eniID, instance.ID, deviceIndex)
	if err != nil {
		return respondServiceErrorOutcome(d.node, msg, err)
	}
	holds := ec2vpc.HoldsAttachment(attachmentID)

	want := int(deviceIndex)
	if command.AttachENIData.AssignFreeIndex {
		want = 0
	}
	res, hotPlugErr := d.vmMgr.HotPlugENIAt(ctx, instance, eniID, record.MacAddress, record.SubnetId, want)
	if hotPlugErr == nil {
		// The slot map is on disk before the record says attached, so a crash
		// cannot leave an attached ENI whose slot a later launch treats as free.
		if saveErr := d.WriteState(); saveErr != nil {
			if unplugErr := d.vmMgr.HotUnplugENI(ctx, instance, eniID, true); unplugErr != nil {
				slog.ErrorContext(ctx, "AttachNetworkInterface: unplug after a failed state save failed",
					"eniId", eniID, "instanceId", instance.ID, "err", unplugErr)
			}
			hotPlugErr = fmt.Errorf("persist slot map: %w", saveErr)
		} else if bindErr := d.bindENIListeners(ctx, accountID, eniID); bindErr != nil {
			// A task dispatched now could not resolve names, so the attach fails.
			if unplugErr := d.vmMgr.HotUnplugENI(ctx, instance, eniID, true); unplugErr != nil {
				slog.ErrorContext(ctx, "AttachNetworkInterface: unplug after a failed listener bind failed",
					"eniId", eniID, "instanceId", instance.ID, "err", unplugErr)
			} else if saveErr := d.WriteState(); saveErr != nil {
				slog.ErrorContext(ctx, "AttachNetworkInterface: state save after the unplug failed",
					"eniId", eniID, "instanceId", instance.ID, "err", saveErr)
			}
			hotPlugErr = fmt.Errorf("bind ENI listeners: %w", bindErr)
		}
	}
	if hotPlugErr != nil {
		slog.ErrorContext(ctx, "AttachNetworkInterface: hot-plug pipeline failed, rolling back KV",
			"eniId", eniID, "instanceId", instance.ID, "err", hotPlugErr)
		if _, rollbackErr := d.vpcService.UpdateENIIf(ctx, accountID, eniID, holds, func(r *ec2vpc.ENIRecord) {
			r.ClearAttachment()
			r.LastAttachError = hotPlugErr.Error()
		}); rollbackErr != nil {
			slog.ErrorContext(ctx, "AttachNetworkInterface: KV rollback failed",
				"eniId", eniID, "err", rollbackErr)
		}
		return respondErrorOutcome(d.node, msg, eniHotplugErrorCode(hotPlugErr))
	}

	applied, err := d.vpcService.UpdateENIIf(ctx, accountID, eniID, holds, func(r *ec2vpc.ENIRecord) {
		r.AttachmentStatus = "attached"
		r.HotPlugSlot = res.Slot
		// A container guest takes the requested index; a VM takes the first free
		// slot, so the slot is the index the record reports.
		r.DeviceIndex = int64(res.Slot)
		r.AttachmentStateAt = time.Now()
	})
	if err != nil {
		slog.WarnContext(ctx, "AttachNetworkInterface: failed to mark attached state",
			"eniId", eniID, "err", err)
	} else if !applied {
		// The reconciler rolled the attach back; it also removes the unclaimed device.
		slog.WarnContext(ctx, "AttachNetworkInterface: attachment ended before the hot-plug finished",
			"eniId", eniID, "instanceId", instance.ID, "attachmentId", attachmentID)
		return respondErrorOutcome(d.node, msg, awserrors.ErrorServerInternal)
	}

	publishENIHotplugEvent(d.natsConn, "vpc.eni-hotplug.attached", instance.ID, map[string]any{
		"eniId":        eniID,
		"mac":          record.MacAddress,
		"attachmentId": attachmentID,
		"hotPlugSlot":  res.Slot,
		"deviceIndex":  res.Slot,
	})

	respondWithJSON(d.node, msg, ec2.AttachNetworkInterfaceOutput{
		AttachmentId:     aws.String(attachmentID),
		NetworkCardIndex: aws.Int64(0),
	})
	return outcomeSuccess
}

// handleDetachNetworkInterface marks the KV record as detaching first
// (crash-safe), runs the QMP hot-unplug pipeline, then returns the
// record to available on success.
func (d *Daemon) handleDetachNetworkInterface(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	slog.InfoContext(ctx, "Detaching ENI from instance", "instanceId", command.ID)

	if command.DetachENIData == nil || command.DetachENIData.AttachmentID == "" {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidParameterValue)
	}

	attachmentID := command.DetachENIData.AttachmentID
	force := command.DetachENIData.Force
	accountID := natsmsg.AccountIDFromMsg(msg)

	record, err := d.vpcService.FindENIByAttachment(accountID, attachmentID)
	if err != nil {
		return respondServiceErrorOutcome(d.node, msg, err)
	}
	if record.InstanceId != instance.ID {
		return respondServiceErrorOutcome(d.node, msg, ec2vpc.AttachmentNotFoundError(attachmentID))
	}

	if status := d.vmMgr.Status(instance); status != vm.StateRunning {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorIncorrectInstanceState)
	}

	holds := ec2vpc.HoldsAttachment(attachmentID)
	applied, err := d.vpcService.UpdateENIIf(ctx, accountID, record.NetworkInterfaceId, holds, func(r *ec2vpc.ENIRecord) {
		r.AttachmentStatus = "detaching"
		r.AttachmentStateAt = time.Now()
		r.DetachForce = force
	})
	if err != nil {
		// Without the guard the unplug could remove a later attachment's device.
		slog.ErrorContext(ctx, "DetachNetworkInterface: failed to mark detaching state",
			"eniId", record.NetworkInterfaceId, "err", err)
		return respondServiceErrorOutcome(d.node, msg, err)
	}
	if !applied {
		return respondServiceErrorOutcome(d.node, msg, ec2vpc.AttachmentNotFoundError(attachmentID))
	}

	// A failure leaves the record detaching; the reconciler finishes the detach once it is stale.
	if err := d.vmMgr.HotUnplugENI(ctx, instance, record.NetworkInterfaceId, force); err != nil {
		slog.ErrorContext(ctx, "DetachNetworkInterface: hot-unplug pipeline failed",
			"eniId", record.NetworkInterfaceId, "instanceId", instance.ID, "err", err)
		return respondErrorOutcome(d.node, msg, eniHotplugErrorCode(err))
	}

	applied, err = d.vpcService.DetachENIIf(ctx, accountID, record.NetworkInterfaceId, holds)
	if err != nil {
		slog.WarnContext(ctx, "DetachNetworkInterface: KV detach failed after QMP success",
			"eniId", record.NetworkInterfaceId, "err", err)
	} else if !applied {
		slog.InfoContext(ctx, "DetachNetworkInterface: the reconciler already ended the attachment",
			"eniId", record.NetworkInterfaceId, "attachmentId", attachmentID)
	}

	publishENIHotplugEvent(d.natsConn, "vpc.eni-hotplug.detached", instance.ID, map[string]any{
		"eniId":        record.NetworkInterfaceId,
		"mac":          record.MacAddress,
		"attachmentId": attachmentID,
	})

	respondWithJSON(d.node, msg, ec2.DetachNetworkInterfaceOutput{})
	return outcomeSuccess
}

// eniHotplugErrorCode maps a vm.Manager hot-plug error to the AWS API
// error code that the AWS SDK surfaces.
func eniHotplugErrorCode(err error) string {
	switch {
	case errors.Is(err, vm.ErrInstanceNotFound):
		return awserrors.ErrorInvalidInstanceIDNotFound
	case errors.Is(err, vm.ErrInvalidTransition):
		return awserrors.ErrorIncorrectInstanceState
	case errors.Is(err, vm.ErrAttachmentLimitExceeded):
		return awserrors.ErrorAttachmentLimitExceeded
	case errors.Is(err, vm.ErrENINotAttached):
		return awserrors.ErrorInvalidAttachmentIDNotFound
	case errors.Is(err, vm.ErrQMPUnavailable),
		errors.Is(err, vm.ErrENIPipelineTimeout):
		return awserrors.ErrorServerInternal
	default:
		return awserrors.ErrorServerInternal
	}
}

// publishENIHotplugEvent emits the per-instance NATS event on best-effort
// basis — observers such as the ecs-agent and future vpcd subscribers read it
// for fanout. A publish failure does not roll back the pipeline.
// eniBindWait bounds how long an attach waits for vpcd to bind the new tap's DNS
// and IMDS listeners.
const eniBindWait = 2 * time.Second

// bindENIListeners asks this node's vpcd to bind the listeners of a new ENI's tap,
// so a task that starts on the ENI at once can resolve names.
func (d *Daemon) bindENIListeners(ctx context.Context, accountID, eniID string) error {
	if d.natsConn == nil {
		return nil
	}
	body, err := json.Marshal(guestmetadata.BindRequest{AccountID: accountID, ENIID: eniID})
	if err != nil {
		return fmt.Errorf("marshal bind request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, eniBindWait)
	defer cancel()
	reply, err := d.natsConn.RequestWithContext(ctx, guestmetadata.BindSubject(d.node), body)
	if err != nil {
		return fmt.Errorf("vpcd bind request: %w", err)
	}
	if len(reply.Data) > 0 {
		return fmt.Errorf("vpcd bind: %s", reply.Data)
	}
	return nil
}

func publishENIHotplugEvent(nc *nats.Conn, subject, instanceID string, payload map[string]any) {
	if nc == nil {
		return
	}
	fullSubject := subject + "." + instanceID
	data, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("ENI hot-plug event marshal failed",
			"subject", fullSubject, "err", err)
		return
	}
	if err := nc.Publish(fullSubject, data); err != nil {
		slog.Warn("ENI hot-plug event publish failed",
			"subject", fullSubject, "err", err)
	}
}
