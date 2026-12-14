package daemon

import (
	"context"
	"errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
)

// handleAttachVolume validates the volume request against the volume
// service (existence, ownership, availability, AZ) and dispatches the
// QMP/state-machine pipeline to vm.Manager.AttachVolume. The manager owns
// every QMP and persistence side-effect; the daemon only emits the AWS API
// response.
func (d *Daemon) handleAttachVolume(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	slog.InfoContext(ctx, "Attaching volume to instance", "instanceId", command.ID)

	if command.AttachVolumeData == nil || command.AttachVolumeData.VolumeID == "" {
		slog.ErrorContext(ctx, "AttachVolume: missing attach volume data")
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidParameterValue)
	}

	volumeID := command.AttachVolumeData.VolumeID

	// Surface IncorrectInstanceState before any volume-side lookups so the
	// caller sees the instance-state error first when both apply.
	status := d.vmMgr.Status(instance)
	if status != vm.StateRunning {
		slog.ErrorContext(ctx, "AttachVolume: instance not running",
			"instanceId", command.ID, "status", status)
		return respondErrorOutcome(d.node, msg, awserrors.ErrorIncorrectInstanceState)
	}

	// The caller's account is a key segment, so it is needed before the read
	// rather than after it.
	callerAccountID := natsmsg.AccountIDFromMsg(msg)

	volMeta, err := d.volumeService.GetVolumeMetadata(callerAccountID, volumeID)
	if err != nil {
		slog.ErrorContext(ctx, "AttachVolume: failed to get volume metadata", "volumeId", volumeID, "err", err)
		if err.Error() == awserrors.ErrorInvalidVolumeNotFound {
			return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidVolumeNotFound)
		}
		return respondErrorOutcome(d.node, msg, awserrors.ErrorServerInternal)
	}

	// The read was keyed on the caller's account, so the document is theirs by
	// construction and an empty caller never got this far. The comparison stays
	// as an assertion.
	if volMeta.TenantID != callerAccountID {
		slog.WarnContext(ctx, "AttachVolume: account does not own volume",
			"volumeId", volumeID,
			"callerAccount", callerAccountID,
			"ownerAccount", volMeta.TenantID)
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidVolumeNotFound)
	}

	if volMeta.EffectiveState() != ebsmetadata.VolumeStateAvailable {
		if volMeta.AttachedInstance == command.ID {
			if command.AttachVolumeData.Device != "" &&
				command.AttachVolumeData.Device != volMeta.DeviceName {
				slog.ErrorContext(ctx, "AttachVolume: requested device conflicts with existing attachment",
					"volumeId", volumeID, "instanceId", command.ID,
					"requestedDevice", command.AttachVolumeData.Device,
					"attachedDevice", volMeta.DeviceName)
				// AWS returns VolumeInUse (not InvalidParameterValue) when a
				// re-attach targets a device other than the one already in use.
				return respondServiceErrorOutcome(d.node, msg, volumeAttachedError(volumeID))
			}

			// Volume is already attached to this instance (e.g. a CSI
			// ControllerPublishVolume retry after a slow first attach). It is
			// an idempotent success only while the guest holds the disk and a
			// rewrite of the attachment proves the read was durable.
			held, err := d.vmMgr.ConfirmHeldVolume(command.ID, volumeID, volMeta.DeviceName, func() error {
				return d.volumeService.ConfirmVolumeAttached(callerAccountID, volumeID, command.ID, volMeta.DeviceName)
			})
			if !held {
				slog.ErrorContext(ctx, "AttachVolume: the document names this instance, but it holds no such disk",
					"volumeId", volumeID, "instanceId", command.ID)
				return respondServiceErrorOutcome(d.node, msg, volumeAttachedError(volumeID))
			}
			if err != nil {
				slog.ErrorContext(ctx, "AttachVolume: could not confirm the existing attachment",
					"volumeId", volumeID, "instanceId", command.ID, "err", err)
				return respondServiceErrorOutcome(d.node, msg, err)
			}
			slog.InfoContext(ctx, "AttachVolume: volume already attached to requesting instance, returning idempotent success",
				"volumeId", volumeID, "instanceId", command.ID, "device", volMeta.DeviceName)
			d.respondWithVolumeAttachment(msg, volumeID, command.ID, volMeta.DeviceName, "attached")
			return outcomeSuccess
		}

		slog.ErrorContext(ctx, "AttachVolume: volume not available",
			"volumeId", volumeID, "state", volMeta.State)
		if volMeta.State != "in-use" {
			return respondErrorOutcome(d.node, msg, awserrors.ErrorVolumeInUse)
		}
		return respondServiceErrorOutcome(d.node, msg, volumeAttachedError(volumeID))
	}

	if volMeta.AvailabilityZone != "" && d.config.AZ != "" &&
		volMeta.AvailabilityZone != d.config.AZ {
		slog.ErrorContext(ctx, "AttachVolume: volume and instance are in different AZs",
			"volumeId", volumeID,
			"volumeAZ", volMeta.AvailabilityZone,
			"instanceAZ", d.config.AZ)
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidVolumeZoneMismatch)
	}

	device, err := d.vmMgr.AttachVolume(ctx, instance.ID, volumeID, command.AttachVolumeData.Device)
	if err != nil {
		// A refusal from the attachment write carries the code the pre-check
		// above gives for the state the volume was found in.
		if code, ok := awserrors.ResolveErrorCode(err); ok && code != awserrors.ErrorServerInternal {
			return respondServiceErrorOutcome(d.node, msg, err)
		}
		return respondErrorOutcome(d.node, msg, attachDetachErrorCode(err))
	}

	// AttachVolume returns the API-form device name (/dev/sd[f-p]), not
	// the in-guest path. Callers (including the Terraform AWS provider)
	// round-trip this through DescribeVolumes' attachment.device filter,
	// which only matches the API-form name persisted in volume metadata.
	// A guest-form name here breaks the immediate post-attach wait loop.
	// This diverges intentionally from BlockDeviceMappings, which retain
	// the guest path for in-guest device discovery. Like AWS, the reply says
	// "attaching"; DescribeVolumes reports "attached".
	d.respondWithVolumeAttachment(msg, volumeID, command.ID, device, ec2.VolumeAttachmentStateAttaching)
	return outcomeSuccess
}

// handleDetachVolume dispatches the QMP/state-machine pipeline to
// vm.Manager.DetachVolume and emits the AWS API response.
func (d *Daemon) handleDetachVolume(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	slog.InfoContext(ctx, "Detaching volume from instance", "instanceId", command.ID)

	if command.DetachVolumeData == nil || command.DetachVolumeData.VolumeID == "" {
		slog.ErrorContext(ctx, "DetachVolume: missing detach volume data")
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidParameterValue)
	}

	if code := d.fencedDetachRefusal(ctx, instance); code != "" {
		return respondErrorOutcome(d.node, msg, code)
	}

	deviceName, err := d.vmMgr.DetachVolume(
		ctx,
		instance.ID,
		command.DetachVolumeData.VolumeID,
		command.DetachVolumeData.Device,
		command.DetachVolumeData.Force,
	)
	if err != nil {
		if errors.Is(err, vm.ErrVolumeNotAttached) {
			volumeID := command.DetachVolumeData.VolumeID
			meta, metaErr := d.volumeService.GetVolumeMetadata(natsmsg.AccountIDFromMsg(msg), volumeID)
			if metaErr == nil && meta.State == "available" {
				return respondServiceErrorOutcome(d.node, msg, awserrors.Errorf(awserrors.ErrorIncorrectState,
					"Volume '%s' is in the '%s' state.", volumeID, meta.State))
			}
		}
		return respondErrorOutcome(d.node, msg, attachDetachErrorCode(err))
	}

	d.respondWithVolumeAttachment(msg, command.DetachVolumeData.VolumeID, command.ID, deviceName, "detaching")
	return outcomeSuccess
}

// fencedDetachRefusal returns the error code that refuses a detach from a
// fenced instance this node no longer owns, or "" to go on. A fenced record can
// outlive a takeover, and its detach would clear the new owner's attachment.
func (d *Daemon) fencedDetachRefusal(ctx context.Context, instance *vm.VM) string {
	fenced := false
	d.vmMgr.Inspect(instance, func(v *vm.VM) { fenced = vm.VolumeFenced(v.Instance) })
	if !fenced || d.jsManager == nil {
		return ""
	}
	owner, found, err := d.jsManager.InstanceLastNode(instance.ID)
	if err != nil {
		slog.ErrorContext(ctx, "DetachVolume: cannot read the owner of a fenced instance, refusing",
			"instanceId", instance.ID, "err", err)
		return awserrors.ErrorInternalError
	}
	if !found || owner != d.node {
		slog.WarnContext(ctx, "DetachVolume: fenced instance is owned by another node, refusing",
			"instanceId", instance.ID, "owner", owner, "node", d.node)
		return awserrors.ErrorIncorrectInstanceState
	}
	return ""
}

// volumeAttachedError is AWS's VolumeInUse refusal to attach a volume that is
// already attached.
func volumeAttachedError(volumeID string) error {
	return awserrors.Errorf(awserrors.ErrorVolumeInUse, "%s is already attached to an instance", volumeID)
}

// attachDetachErrorCode maps a vm.Manager error returned by AttachVolume
// or DetachVolume to the AWS API error code that the SDK expects.
func attachDetachErrorCode(err error) string {
	switch {
	case errors.Is(err, vm.ErrInstanceNotFound):
		return awserrors.ErrorInvalidInstanceIDNotFound
	case errors.Is(err, vm.ErrInvalidTransition):
		return awserrors.ErrorIncorrectInstanceState
	case errors.Is(err, vm.ErrHotAttachUnsupported):
		return awserrors.ErrorUnsupportedOperation
	case errors.Is(err, vm.ErrAttachmentLimitExceeded):
		return awserrors.ErrorAttachmentLimitExceeded
	case errors.Is(err, vm.ErrVolumeInUse):
		return awserrors.ErrorVolumeInUse
	case errors.Is(err, vm.ErrVolumeNotAttached), errors.Is(err, vm.ErrVolumeSettling):
		return awserrors.ErrorIncorrectState
	case errors.Is(err, vm.ErrVolumeNotDetachable):
		return awserrors.ErrorOperationNotPermitted
	case errors.Is(err, vm.ErrVolumeDeviceMismatch):
		return awserrors.ErrorInvalidParameterValue
	default:
		return awserrors.ErrorServerInternal
	}
}

// handleEC2ModifyVolume processes incoming EC2 ModifyVolume requests.
func (d *Daemon) handleEC2ModifyVolume(msg *nats.Msg) string {
	ctx, span := natsmsg.StartConsumerSpan(msg)
	defer span.End()

	slog.DebugContext(ctx, "Received message", "subject", msg.Subject)
	slog.DebugContext(ctx, "Message data", "data", string(msg.Data))

	accountID := natsmsg.AccountIDFromMsg(msg)

	modifyVolumeInput := &ec2.ModifyVolumeInput{}
	errResp := awserrors.UnmarshalJsonPayload(modifyVolumeInput, msg.Data)

	if errResp != nil {
		natsmsg.MarkSpanError(span, errors.New(awserrors.ErrorInvalidParameterValue))
		if err := msg.Respond(errResp); err != nil {
			slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
		}
		slog.ErrorContext(ctx, "Request does not match ModifyVolumeInput")
		return outcomeError
	}

	slog.InfoContext(ctx, "Processing ModifyVolume request", "volumeId", modifyVolumeInput.VolumeId, "accountID", accountID)

	output, err := d.volumeService.ModifyVolume(ctx, modifyVolumeInput, accountID)

	if err != nil {
		slog.ErrorContext(ctx, "handleEC2ModifyVolume service.ModifyVolume failed", "err", err)
		natsmsg.MarkSpanError(span, err)
		respondWithServiceError(d.node, msg, err)
		return outcomeError
	}

	respondWithJSON(d.node, msg, output)

	slog.InfoContext(ctx, "handleEC2ModifyVolume completed", "volumeId", modifyVolumeInput.VolumeId)
	return outcomeSuccess
}
