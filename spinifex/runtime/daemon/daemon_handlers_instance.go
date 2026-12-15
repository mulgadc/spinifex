package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"maps"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// startStoppedForwardTimeout bounds the wait for ec2.start.{nodeId} to respond.
// StartStoppedInstance does volume rehydrate + QEMU launch + QMP handshake,
// which can take 10-20s on a cold start. Match the awsgw upstream 30s budget.
// A var (not const) so tests can shrink it instead of sleeping real seconds.
var startStoppedForwardTimeout = 30 * time.Second

// handleSetInstanceTags applies a create-tags/delete-tags mutation to a running
// instance: central store first, then the record under the manager lock, so a
// failed S3 write leaves both stores untouched, matching the stopped path.
// Ownership is checked by checkInstanceOwnership before dispatch.
func (d *Daemon) handleSetInstanceTags(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	remove := command.Attributes.RemoveInstanceTags
	data := command.InstanceTagsData
	if data == nil || (!remove && len(data.Tags) == 0) {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorMissingParameter)
	}

	var newTags []*ec2.Tag
	missingRecord := false
	d.vmMgr.Inspect(instance, func(v *vm.VM) {
		if v.Instance == nil {
			missingRecord = true
			return
		}
		newTags = ec2instance.ApplyInstanceTagMutation(v.Instance.Tags, data, remove)
	})
	if missingRecord {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorServerInternal)
	}

	accountID := natsmsg.AccountIDFromMsg(msg)
	if err := d.tagsService.PutResourceTags(ctx, accountID, instance.ID, ec2instance.TagsToMap(newTags)); err != nil {
		slog.ErrorContext(ctx, "SetInstanceTags: central tag store write failed",
			"instanceId", instance.ID, "err", err)
		return respondErrorOutcome(d.node, msg, awserrors.ErrorServerInternal)
	}

	found, err := d.vmMgr.UpdateAndPersist(instance.ID, func(v *vm.VM) bool {
		if v.Instance == nil {
			return false
		}
		v.Instance.Tags = ec2instance.ApplyInstanceTagMutation(v.Instance.Tags, data, remove)
		return true
	})
	if err != nil {
		return respondServiceErrorOutcome(d.node, msg, err)
	}
	if !found {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidInstanceIDNotFound)
	}

	if err := msg.Respond([]byte(`{}`)); err != nil {
		slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
	}
	return outcomeSuccess
}

// handleSetInstanceMonitoring flips a running instance's EC2 monitoring tier
// and rewrites its collector discovery file, so the poller resets its interval
// without a restart. Ownership is checked by checkInstanceOwnership before
// dispatch.
func (d *Daemon) handleSetInstanceMonitoring(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	data := command.InstanceMonitoringData
	if data == nil {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorMissingParameter)
	}

	found, err := d.vmMgr.UpdateAndPersist(instance.ID, func(v *vm.VM) bool {
		if v.RunInstancesInput == nil {
			return false
		}
		if v.RunInstancesInput.Monitoring == nil {
			v.RunInstancesInput.Monitoring = &ec2.RunInstancesMonitoringEnabled{}
		}
		v.RunInstancesInput.Monitoring.Enabled = aws.Bool(data.Enabled)
		return true
	})
	if err != nil {
		return respondServiceErrorOutcome(d.node, msg, err)
	}
	if !found {
		return respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidInstanceIDNotFound)
	}

	// Off the manager lock: the refresh takes the VM's own ENI lock.
	instance.RefreshTelemetryMeta()
	slog.InfoContext(ctx, "SetInstanceMonitoring: tier applied", "instanceId", instance.ID, "enabled", data.Enabled)

	if err := msg.Respond([]byte(`{}`)); err != nil {
		slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
	}
	return outcomeSuccess
}

// handleEC2RunInstances orchestrates the RunInstances flow across
// InstanceService.PrepareRunInstances (validation + ENI creation),
// daemon-local Insert/WriteState/per-instance subscribe, and
// InstanceService.LaunchRunInstances (volumes + GPU + vmMgr.Run). The split
// preserves the original respond-then-launch timing — AWS gets a reservation
// before the launch loop starts.
func (d *Daemon) handleEC2RunInstances(msg *nats.Msg) string {
	ctx, span := natsmsg.StartConsumerSpan(msg)
	defer span.End()
	slog.DebugContext(ctx, "Received message on subject", "subject", msg.Subject)

	accountID := natsmsg.AccountIDFromMsg(msg)
	if accountID == "" {
		slog.Error("handleEC2RunInstances: missing account ID in NATS header")
		respondWithError(d.node, msg, awserrors.ErrorServerInternal)
		return outcomeError
	}

	input := &ec2.RunInstancesInput{}
	if errResp := awserrors.UnmarshalJsonPayload(input, msg.Data); errResp != nil {
		if err := msg.Respond(errResp); err != nil {
			slog.Error("Failed to respond to NATS request", "err", err)
		}
		slog.Error("Request does not match RunInstancesInput")
		return outcomeError
	}

	// Targeted launch: the gateway routes only when an explicit reservation id is
	// present, but the id rides in the input either way. Validate semantics
	// up-front (the per-instance atomic re-check under rm.mu covers the race);
	// the count gate in PrepareRunInstances handles a full reservation.
	reservationID := capacityReservationTargetID(input)
	if reservationID != "" {
		if it, ok := d.resourceMgr.instanceTypes[aws.StringValue(input.InstanceType)]; ok {
			if vErr := d.resourceMgr.ValidateReservationTarget(reservationID, accountID, it); vErr != nil {
				respondWithServiceError(d.node, msg, vErr)
				return outcomeError
			}
		}
	}

	_, prepSpan := otel.Tracer(daemonTracerName).Start(ctx, "ec2.PrepareRunInstances")
	reservation, instances, instanceType, err := d.instanceService.PrepareRunInstances(ctx, input, accountID, reservationID)
	endOpSpan(prepSpan, err)
	if err != nil {
		respondWithServiceError(d.node, msg, err)
		return outcomeError
	}

	// A multi-node spread carries the reservation ID the gateway minted once
	// for the whole call. reservation is the same pointer every instance
	// holds, so this override reaches all of them.
	if gatewayReservationID := natsmsg.ReservationIDFromMsg(msg); gatewayReservationID != "" {
		reservation.SetReservationId(gatewayReservationID)
	}

	// PlacementGroupNode is daemon-local identity, set after prepare.
	for _, instance := range instances {
		if instance.PlacementGroupName != "" {
			instance.PlacementGroupNode = d.node
		}
	}

	jsonResponse, err := json.Marshal(reservation)
	if err != nil {
		slog.Error("handleEC2RunInstances failed to marshal reservation", "err", err)
		respondWithError(d.node, msg, awserrors.ErrorServerInternal)
		for range instances {
			if reservationID == "" {
				d.resourceMgr.deallocate(instanceType)
			} else {
				d.resourceMgr.ReleaseToReservation(reservationID, instanceType)
			}
		}
		return outcomeError
	}
	// Record before responding: a caller that holds an instance ID must be
	// able to find it. IMDS reads this node's on-disk state, so a guest can
	// query it the moment the reservation reaches the customer.
	_, recordSpan := otel.Tracer(daemonTracerName).Start(ctx, "ec2.RecordRunInstances",
		trace.WithAttributes(attribute.Int("instance.count", len(instances))))
	for _, instance := range instances {
		d.vmMgr.Insert(instance)
	}
	writeErr := d.WriteState()
	endOpSpan(recordSpan, writeErr)
	if writeErr != nil {
		// The local file is the source of truth this node restores from, so a
		// launch it does not record is a launch nothing can recover. Fail the
		// request and undo, rather than run instances the caller was told
		// failed.
		slog.Error("handleEC2RunInstances failed to write initial state", "err", writeErr)
		for _, instance := range instances {
			// DeleteIf, so a slot another path has already reclaimed is left
			// alone. The failed write means the file never gained these
			// entries, so removing them returns memory and disk to agreement.
			d.vmMgr.DeleteIf(instance.ID, instance)
			if reservationID == "" {
				d.resourceMgr.deallocate(instanceType)
			} else {
				d.resourceMgr.ReleaseToReservation(reservationID, instanceType)
			}
		}
		respondWithError(d.node, msg, awserrors.ErrorServerInternal)
		return outcomeError
	}
	slog.Info("Instances added to state with pending status", "count", len(instances))

	// Project launch tags into the central tag store so describe-tags agrees
	// with the record from birth. Best-effort: a failed write is logged rather
	// than failing the launch.
	for _, instance := range instances {
		if instance.Instance == nil || len(instance.Instance.Tags) == 0 {
			continue
		}
		if err := d.tagsService.PutResourceTags(ctx, accountID, instance.ID,
			ec2instance.TagsToMap(instance.Instance.Tags)); err != nil {
			slog.Error("handleEC2RunInstances: launch tag central store write failed",
				"instanceId", instance.ID, "err", err)
		}
	}

	// Subscribe per-instance NATS topics before responding, so a terminate or
	// stop issued the instant the caller has the ID reaches this daemon rather
	// than finding no responder. LaunchInstance replaces these on success.
	d.mu.Lock()
	for _, instance := range instances {
		sub, subErr := d.natsConn.Subscribe(ec2v1.InstanceCommandSubject(instance.ID), d.handleEC2Events)
		if subErr != nil {
			slog.Error("Failed to early-subscribe to per-instance topic", "instanceId", instance.ID, "err", subErr)
		} else {
			d.natsSubscriptions[instance.ID] = sub
		}
	}
	d.mu.Unlock()

	if err := msg.Respond(jsonResponse); err != nil {
		slog.Error("Failed to respond to NATS request", "err", err)
	}

	_, launchSpan := otel.Tracer(daemonTracerName).Start(ctx, "ec2.LaunchRunInstances",
		trace.WithAttributes(attribute.Int("instance.count", len(instances))))
	d.instanceService.LaunchRunInstances(ctx, instances, input, instanceType)
	launchSpan.End()
	return outcomeSuccess
}

// capacityReservationTargetID returns the explicit targeted-launch reservation id
// from the input, or "" when the launch is untargeted (general path).
func capacityReservationTargetID(input *ec2.RunInstancesInput) string {
	spec := input.CapacityReservationSpecification
	if spec == nil || spec.CapacityReservationTarget == nil {
		return ""
	}
	return aws.StringValue(spec.CapacityReservationTarget.CapacityReservationId)
}

// handleEC2StartStoppedInstance handles the generic ec2.start queue-group topic.
// It reads the stopped instance's LastNode from shared KV and forwards the
// request to ec2.start.{lastNode} to keep instances on their original node.
// Local fallback fires on any forward failure — no responders, capacity, or
// timeout — because StartStoppedInstance's ClaimStoppedInstance call is the
// single cluster-wide serialization point, so a losing racer bails out
// cleanly instead of double-starting.
func (d *Daemon) handleEC2StartStoppedInstance(msg *nats.Msg) string {
	// Peek at the instance ID without full unmarshal — we only need it for the
	// LastNode lookup. The full unmarshal happens inside StartStoppedInstance.
	var peek struct {
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(msg.Data, &peek); err != nil || peek.InstanceID == "" {
		// Can't determine target node — fall through to local start which will
		// return the appropriate error (missing parameter / unmarshal failure).
		return handleNATSRequest(d.node, d.instanceService.StartStoppedInstance)(msg)
	}

	lastNode := d.instanceService.StoppedInstanceNode(peek.InstanceID)
	if lastNode != "" && lastNode != d.node {
		targetTopic := fmt.Sprintf("ec2.start.%s", lastNode)
		forwardMsg := nats.NewMsg(targetTopic)
		forwardMsg.Data = msg.Data
		forwardMsg.Header.Set(natsmsg.AccountIDHeader, natsmsg.AccountIDFromMsg(msg))

		slog.Info("ec2.start: forwarding to original node",
			"instanceId", peek.InstanceID, "lastNode", lastNode)
		resp, err := d.natsConn.RequestMsg(forwardMsg, startStoppedForwardTimeout)
		if err == nil {
			// ValidateErrorPayload returns a non-nil error when the payload IS an
			// AWS error response; nil means it is a success payload.
			errPayload, isErrPayload := awserrors.ValidateErrorPayload(resp.Data)
			isCapacity := isErrPayload != nil &&
				errPayload.Code != nil &&
				*errPayload.Code == awserrors.ErrorInsufficientInstanceCapacity

			if isCapacity && resp.Header.Get(natsmsg.UnsealedWritesHeader) == "true" {
				// Starting elsewhere would open the volumes from the backend
				// checkpoint and lose what this node has not sealed.
				slog.Warn("ec2.start: owner at capacity holds unsealed writes; not starting elsewhere",
					"instanceId", peek.InstanceID, "lastNode", lastNode)
				if relayErr := relayStartReply(msg, resp); relayErr != nil {
					slog.Error("ec2.start: failed to relay response from original node",
						"instanceId", peek.InstanceID, "lastNode", lastNode, "err", relayErr)
					return outcomeError
				}
				return outcomeFor(false)
			}
			if !isCapacity {
				// Relay success or any non-capacity error as-is.
				if relayErr := relayStartReply(msg, resp); relayErr != nil {
					slog.Error("ec2.start: failed to relay response from original node",
						"instanceId", peek.InstanceID, "lastNode", lastNode, "err", relayErr)
					return outcomeError
				}
				// The relayed payload carries the owning node's verdict, so the
				// outcome recorded here is that node's, not ours.
				return outcomeFor(isErrPayload == nil)
			}
			slog.Warn("ec2.start: original node at capacity, starting locally",
				"instanceId", peek.InstanceID, "lastNode", lastNode)
		} else if errors.Is(err, nats.ErrNoResponders) {
			// Target node has no active subscription — down or restarting. Fall
			// back to local start so the instance can resume somewhere.
			slog.Warn("ec2.start: original node has no subscriber, starting locally",
				"instanceId", peek.InstanceID, "lastNode", lastNode, "err", err)
		} else {
			// Timeout or other transport error — e.g. lastNode crashed without
			// a clean NATS disconnect, so no ErrNoResponders fires. The atomic
			// claim in StartStoppedInstance makes a local retry safe either way.
			slog.Warn("ec2.start: forward to original node failed, attempting local start",
				"instanceId", peek.InstanceID, "lastNode", lastNode, "err", err)
		}
	}

	return handleNATSRequest(d.node, d.instanceService.StartStoppedInstance)(msg)
}

// relayStartReply answers msg with the owner's reply, body and every header,
// since the headers carry what the AWS body cannot, such as why it refused.
func relayStartReply(msg, resp *nats.Msg) error {
	reply := nats.NewMsg("")
	reply.Data = resp.Data
	maps.Copy(reply.Header, resp.Header)
	return msg.RespondMsg(reply)
}

// handledHeader marks a reply as sent by the instance's owner, so the
// forwarder can tell an owner's answer from a stale or missing responder.
func handledHeader() nats.Header {
	h := nats.Header{}
	h.Set(ec2v1.HandledHeader, "1")
	return h
}

// respondHandledError answers with err and the handled marker.
func respondHandledError(nodeID string, msg *nats.Msg, err error) string {
	respondWithServiceErrorHeader(nodeID, msg, err, handledHeader())
	return outcomeForError(err)
}

// respondHandledJSON answers with a JSON body and the handled marker.
func respondHandledJSON(nodeID string, msg *nats.Msg, out any) string {
	body, err := json.Marshal(out)
	if err != nil {
		return respondHandledError(nodeID, msg, errors.New(awserrors.ErrorServerInternal))
	}
	respondNATSMsgWithHeader(nodeID, msg, body, handledHeader())
	return outcomeSuccess
}

// handleModifyInstanceMetadataOptions applies a metadata-options change on the
// node that runs the instance, through the same service method as the
// gateway-local path.
func (d *Daemon) handleModifyInstanceMetadataOptions(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	data := command.InstanceMetadataOptionsData
	if data == nil {
		return respondHandledError(d.node, msg, errors.New(awserrors.ErrorMissingParameter))
	}
	input := &ec2.ModifyInstanceMetadataOptionsInput{
		InstanceId:              aws.String(instance.ID),
		HttpPutResponseHopLimit: data.HttpPutResponseHopLimit,
	}
	if data.HttpTokens != "" {
		input.HttpTokens = aws.String(data.HttpTokens)
	}
	if data.HttpEndpoint != "" {
		input.HttpEndpoint = aws.String(data.HttpEndpoint)
	}
	if data.HttpProtocolIpv6 != "" {
		input.HttpProtocolIpv6 = aws.String(data.HttpProtocolIpv6)
	}
	if data.InstanceMetadataTags != "" {
		input.InstanceMetadataTags = aws.String(data.InstanceMetadataTags)
	}
	out, err := d.instanceService.ModifyInstanceMetadataOptions(ctx, input, natsmsg.AccountIDFromMsg(msg))
	if err != nil {
		return respondHandledError(d.node, msg, err)
	}
	return respondHandledJSON(d.node, msg, out)
}

// handleSetDisableApiTermination sets termination protection on the node that
// runs the instance. Absent data is a validation error, never "false".
func (d *Daemon) handleSetDisableApiTermination(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	data := command.DisableApiTerminationData
	if data == nil {
		return respondHandledError(d.node, msg, errors.New(awserrors.ErrorMissingParameter))
	}
	input := &ec2.ModifyInstanceAttributeInput{
		InstanceId:            aws.String(instance.ID),
		DisableApiTermination: &ec2.AttributeBooleanValue{Value: aws.Bool(data.Value)},
	}
	out, err := d.instanceService.ModifyInstanceAttribute(ctx, input, natsmsg.AccountIDFromMsg(msg))
	if err != nil {
		return respondHandledError(d.node, msg, err)
	}
	return respondHandledJSON(d.node, msg, out)
}

// handleSetSecurityGroups replaces the security groups of an instance on the
// node that runs it. Absent data is a validation error, never an empty set.
func (d *Daemon) handleSetSecurityGroups(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	data := command.SecurityGroupsData
	if data == nil || len(data.GroupIDs) == 0 {
		return respondHandledError(d.node, msg, errors.New(awserrors.ErrorMissingParameter))
	}
	input := &ec2.ModifyInstanceAttributeInput{
		InstanceId: aws.String(instance.ID),
		Groups:     aws.StringSlice(data.GroupIDs),
	}
	out, err := d.instanceService.ModifyInstanceAttribute(ctx, input, natsmsg.AccountIDFromMsg(msg))
	if err != nil {
		return respondHandledError(d.node, msg, err)
	}
	return respondHandledJSON(d.node, msg, out)
}

// handleSetSourceDestCheck sets or resets the source/destination check of an
// instance on the node that runs it. Absent data is a validation error.
func (d *Daemon) handleSetSourceDestCheck(ctx context.Context, msg *nats.Msg, command ec2v1.EC2InstanceCommand, instance *vm.VM) string {
	data := command.SourceDestCheckData
	if data == nil {
		return respondHandledError(d.node, msg, errors.New(awserrors.ErrorMissingParameter))
	}
	accountID := natsmsg.AccountIDFromMsg(msg)
	if data.Reset {
		out, err := d.instanceService.ResetInstanceAttribute(ctx, &ec2.ResetInstanceAttributeInput{
			InstanceId: aws.String(instance.ID),
			Attribute:  aws.String(ec2.InstanceAttributeNameSourceDestCheck),
		}, accountID)
		if err != nil {
			return respondHandledError(d.node, msg, err)
		}
		return respondHandledJSON(d.node, msg, out)
	}
	out, err := d.instanceService.ModifyInstanceAttribute(ctx, &ec2.ModifyInstanceAttributeInput{
		InstanceId:      aws.String(instance.ID),
		SourceDestCheck: &ec2.AttributeBooleanValue{Value: aws.Bool(data.Value)},
	}, accountID)
	if err != nil {
		return respondHandledError(d.node, msg, err)
	}
	return respondHandledJSON(d.node, msg, out)
}
