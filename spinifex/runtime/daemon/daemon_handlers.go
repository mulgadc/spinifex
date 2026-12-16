package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/idempotency"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/mulgadc/spinifex/spinifex/runtime/formation"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const daemonTracerName = "github.com/mulgadc/spinifex/spinifex/runtime/daemon"

// startOpSpan opens a child span for a named instance operation under ctx.
func startOpSpan(ctx context.Context, op, instanceID string) (context.Context, trace.Span) {
	return otel.Tracer(daemonTracerName).Start(ctx, op,
		trace.WithAttributes(attribute.String("instance.id", instanceID)))
}

// endOpSpan records err (if any) on span and ends it.
func endOpSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// respondNATSMsg sends data as the reply to msg via RespondMsg rather than
// Respond, so the reply can carry the X-Node-ID header identifying which
// daemon answered. nodeID "" (an unconfigured caller) omits the header rather
// than sending an empty one, which downstream fan-outs already treat as absent.
func respondNATSMsg(nodeID string, msg *nats.Msg, data []byte) {
	respondNATSMsgWithHeader(nodeID, msg, data, nil)
}

func respondNATSMsgWithHeader(nodeID string, msg *nats.Msg, data []byte, extra nats.Header) {
	reply := nats.NewMsg("")
	reply.Data = data
	maps.Copy(reply.Header, extra)
	if nodeID != "" {
		reply.Header.Set(natsmsg.NodeIDHeader, nodeID)
	}
	if err := msg.RespondMsg(reply); err != nil {
		slog.Error("Failed to respond to NATS request", "err", err)
	}
}

// respondWithError sends an error payload for the given error code on the NATS message.
func respondWithError(nodeID string, msg *nats.Msg, errCode string) {
	respondNATSMsg(nodeID, msg, awserrors.GenerateErrorPayload(errCode))
}

// respondWithServiceError sends the sanitized error code AND the handler's
// message, so a caller sees the actionable reason rather than a bare code. Use
// it for any error originating in a service call: the code alone collapses a
// specific refusal ("only PRIVATE_CA certificates can be force-renewed") into
// an opaque ServerInternal, leaving the reason visible only in the daemon log.
// Mirrors natsmsg.ServeNATSRequestCtx, which has always preserved the message.
func respondWithServiceError(nodeID string, msg *nats.Msg, err error) {
	respondWithServiceErrorHeader(nodeID, msg, err, nil)
}

// respondWithServiceErrorHeader is respondWithServiceError with headers the
// caller wants on the reply in addition to the ones the error implies.
func respondWithServiceErrorHeader(nodeID string, msg *nats.Msg, err error, base nats.Header) {
	_, message, _ := awserrors.ResolveErrorDetail(err)
	payload := awserrors.GenerateErrorPayloadWithMessage(awserrors.ValidErrorCodeFromError(err), message)
	// The AWS body stays as it is; the header is how ec2.start tells its
	// forwarder this refusal must not be answered by starting elsewhere.
	extra := nats.Header{}
	maps.Copy(extra, base)
	if _, ok := errors.AsType[*ec2instance.UnsealedWritesError](err); ok {
		extra.Set(natsmsg.UnsealedWritesHeader, "true")
	}
	// A start caller cannot tell a held volume from any other IncorrectState.
	if errors.Is(err, ec2v1.ErrVolumeHeldElsewhere) {
		extra.Set(natsmsg.VolumeHeldElsewhereHeader, "true")
	}
	respondNATSMsgWithHeader(nodeID, msg, payload, extra)
}

// respondErrorOutcome answers with errCode and reports the outcome that code
// implies, so a handler classifies its failure by the code it already chose
// rather than by a second judgement that could disagree with it.
func respondErrorOutcome(nodeID string, msg *nats.Msg, errCode string) string {
	respondWithError(nodeID, msg, errCode)
	return outcomeForCode(errCode)
}

// respondServiceErrorOutcome is respondErrorOutcome for an error value.
func respondServiceErrorOutcome(nodeID string, msg *nats.Msg, err error) string {
	respondWithServiceError(nodeID, msg, err)
	return outcomeForError(err)
}

// respondWithJSON marshals data to JSON and sends it as a NATS response.
// On marshal failure it responds with an internal server error.
func respondWithJSON(nodeID string, msg *nats.Msg, data any) {
	jsonResponse, err := json.Marshal(data)
	if err != nil {
		slog.Error("Failed to marshal response", "err", err)
		respondWithError(nodeID, msg, awserrors.ErrorServerInternal)
		return
	}
	respondNATSMsg(nodeID, msg, jsonResponse)
}

// handleNATSRequest returns the nats.MsgHandler for the common unmarshal → service →
// marshal → respond pattern. Per message the handler opens a consumer span joining the
// producer's trace, extracts the account ID from the NATS message header, and passes
// both to the service function. nodeID is stamped on every reply path — including the
// unmarshal-failure branch — so a fan-out can attribute this daemon's frame by identity.
func handleNATSRequest[I any, O any](nodeID string, serviceFn func(context.Context, *I, string) (*O, error)) natsHandler {
	return func(msg *nats.Msg) string {
		ctx, span := natsmsg.StartConsumerSpan(msg)
		defer span.End()

		accountID := natsmsg.AccountIDFromMsg(msg)
		// Carried in ctx rather than the service signature so only the handlers
		// that must deduplicate a retry have to look for it.
		ctx = idempotency.WithKey(ctx, idempotency.KeyFromMsg(msg))
		ctx = natsmsg.WithStrictProjection(ctx, msg)
		input := new(I)
		if errResp := awserrors.UnmarshalJsonPayload(input, msg.Data); errResp != nil {
			natsmsg.MarkSpanError(span, errors.New(awserrors.ErrorInvalidParameterValue))
			respondNATSMsg(nodeID, msg, errResp)
			// A payload the daemon cannot parse is the caller's mistake, not a
			// fault of its own.
			return outcomeClientError
		}
		output, err := serviceFn(ctx, input, accountID)
		if err != nil {
			// The error was otherwise only recorded on the OTel span, invisible
			// without a trace backend, so it is logged here too — at a level
			// that says whether the daemon or its caller was at fault.
			logHandlerError(ctx, "handleNATSRequest: service call failed", msg.Subject, err)
			natsmsg.MarkSpanError(span, err)
			respondWithServiceError(nodeID, msg, err)
			return outcomeForError(err)
		}
		respondWithJSON(nodeID, msg, output)
		return outcomeSuccess
	}
}

// handleNATSRequestWithPrincipal is handleNATSRequest for service methods that
// also need the caller's IAM principal ARN (X-Principal-ARN header) — e.g. EKS
// CreateCluster, which mints the bootstrap-creator-admin AccessEntry for the
// caller.
func handleNATSRequestWithPrincipal[I any, O any](nodeID string, serviceFn func(context.Context, *I, string, string) (*O, error)) natsHandler {
	return func(msg *nats.Msg) string {
		ctx, span := natsmsg.StartConsumerSpan(msg)
		defer span.End()

		accountID := natsmsg.AccountIDFromMsg(msg)
		principalARN := natsmsg.PrincipalARNFromMsg(msg)
		input := new(I)
		if errResp := awserrors.UnmarshalJsonPayload(input, msg.Data); errResp != nil {
			natsmsg.MarkSpanError(span, errors.New(awserrors.ErrorInvalidParameterValue))
			respondNATSMsg(nodeID, msg, errResp)
			return outcomeClientError
		}
		output, err := serviceFn(ctx, input, accountID, principalARN)
		if err != nil {
			logHandlerError(ctx, "handleNATSRequestWithPrincipal: service call failed", msg.Subject, err)
			natsmsg.MarkSpanError(span, err)
			respondWithServiceError(nodeID, msg, err)
			return outcomeForError(err)
		}
		respondWithJSON(nodeID, msg, output)
		return outcomeSuccess
	}
}

// handleEC2Events processes incoming EC2 instance events (start, stop, terminate, attach-volume).
// It reports its own action and outcome rather than returning them, because one
// subject carries a dozen different commands and the wrapper cannot name which
// one ran.
func (d *Daemon) handleEC2Events(msg *nats.Msg) {
	start := time.Now()
	action, outcome := d.dispatchEC2Command(msg)
	otelsetup.RecordRequest(context.Background(), ec2CmdAction(action), outcome, time.Since(start))
}

// dispatchEC2Command runs one per-instance command and returns the command's
// name and how it answered. A command that reaches no case is named rather than
// dropped, so an attribute nothing handles is visible in the metric.
func (d *Daemon) dispatchEC2Command(msg *nats.Msg) (string, string) {
	ctx, span := natsmsg.StartConsumerSpan(msg)
	defer span.End()

	var command ec2v1.EC2InstanceCommand

	if err := json.Unmarshal(msg.Data, &command); err != nil {
		slog.ErrorContext(ctx, "Error unmarshaling EC2 instance command", "err", err)
		natsmsg.MarkSpanError(span, err)
		respondWithError(d.node, msg, awserrors.ErrorServerInternal)
		return "unknown", outcomeError
	}

	slog.DebugContext(ctx, "Received message", "subject", msg.Subject, "data", string(msg.Data))

	name := ec2CommandName(command)

	instance, ok := d.vmMgr.Get(command.ID)
	if !ok {
		slog.WarnContext(ctx, "Instance is not running on this node", "id", command.ID)
		return name, respondErrorOutcome(d.node, msg, awserrors.ErrorInvalidInstanceIDNotFound)
	}

	// Verify the caller owns this instance
	if !checkInstanceOwnership(d.node, msg, command.ID, instance.AccountID) {
		return name, outcomeClientError
	}

	switch {
	case command.Attributes.AttachVolume:
		return name, d.handleAttachVolume(ctx, msg, command, instance)
	case command.Attributes.DetachVolume:
		return name, d.handleDetachVolume(ctx, msg, command, instance)
	case command.Attributes.AttachENI:
		return name, d.handleAttachNetworkInterface(ctx, msg, command, instance)
	case command.Attributes.DetachENI:
		return name, d.handleDetachNetworkInterface(ctx, msg, command, instance)
	case command.Attributes.AssociateIamInstanceProfile:
		return name, d.handleAssociateIamInstanceProfile(ctx, msg, command, instance)
	case command.Attributes.SetSpotLineage:
		return name, d.handleSetSpotLineage(ctx, msg, command)
	case command.Attributes.SetInstanceTags, command.Attributes.RemoveInstanceTags:
		return name, d.handleSetInstanceTags(ctx, msg, command, instance)
	case command.Attributes.SetInstanceMonitoring:
		return name, d.handleSetInstanceMonitoring(ctx, msg, command, instance)
	case command.Attributes.ModifyInstanceMetadataOptions:
		return name, d.handleModifyInstanceMetadataOptions(ctx, msg, command, instance)
	case command.Attributes.SetDisableApiTermination:
		return name, d.handleSetDisableApiTermination(ctx, msg, command, instance)
	case command.Attributes.SetSecurityGroups:
		return name, d.handleSetSecurityGroups(ctx, msg, command, instance)
	case command.Attributes.SetSourceDestCheck:
		return name, d.handleSetSourceDestCheck(ctx, msg, command, instance)
	case command.Attributes.StartInstance:
		opCtx, opSpan := startOpSpan(ctx, "ec2.StartInstance", instance.ID)
		err := d.instanceService.StartInstance(opCtx, instance, command)
		if errors.Is(err, ec2instance.ErrInstanceAlreadyRunning) {
			endOpSpan(opSpan, nil)
			if err := msg.Respond(fmt.Appendf(nil, `{"status":"running","previousStatus":"running","instanceId":"%s"}`, instance.ID)); err != nil {
				slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
			}
			return name, outcomeSuccess
		}
		endOpSpan(opSpan, err)
		if err != nil {
			natsmsg.MarkSpanError(span, err)
			return name, respondServiceErrorOutcome(d.node, msg, err)
		}
		if err := msg.Respond(fmt.Appendf(nil, `{"status":"running","instanceId":"%s"}`, instance.ID)); err != nil {
			slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
		}
		return name, outcomeSuccess
	case command.Attributes.RebootInstance:
		opCtx, opSpan := startOpSpan(ctx, "ec2.RebootInstance", instance.ID)
		err := d.instanceService.RebootInstance(opCtx, instance, command)
		endOpSpan(opSpan, err)
		if err != nil {
			natsmsg.MarkSpanError(span, err)
			return name, respondServiceErrorOutcome(d.node, msg, err)
		}
		if err := msg.Respond([]byte(`{}`)); err != nil {
			slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
		}
		return name, outcomeSuccess
	case command.Attributes.StopInstance, command.Attributes.TerminateInstance:
		opName := "ec2.StopInstance"
		if command.Attributes.TerminateInstance {
			opName = "ec2.TerminateInstance"
		}
		opCtx, opSpan := startOpSpan(ctx, opName, instance.ID)
		err := d.instanceService.StopOrTerminateInstance(opCtx, instance, command)
		if errors.Is(err, ec2instance.ErrInstanceAlreadyStopped) {
			endOpSpan(opSpan, nil)
			if err := msg.Respond(fmt.Appendf(nil, `{"status":"stopped","previousStatus":"stopped","instanceId":"%s"}`, instance.ID)); err != nil {
				slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
			}
			return name, outcomeSuccess
		}
		endOpSpan(opSpan, err)
		if err != nil {
			natsmsg.MarkSpanError(span, err)
			return name, respondServiceErrorOutcome(d.node, msg, err)
		}
		if err := msg.Respond([]byte(`{}`)); err != nil {
			slog.ErrorContext(ctx, "Failed to respond to NATS request", "err", err)
		}
		return name, outcomeSuccess
	default:
		slog.WarnContext(ctx, "Unhandled EC2 instance command", "id", command.ID, "attributes", command.Attributes)
		return name, respondErrorOutcome(d.node, msg, awserrors.ErrorServerInternal)
	}
}

// ec2CommandName names the command an EC2InstanceCommand carries, for the
// metric action. Order matches the dispatch switch.
func ec2CommandName(command ec2v1.EC2InstanceCommand) string {
	switch {
	case command.Attributes.AttachVolume:
		return "AttachVolume"
	case command.Attributes.DetachVolume:
		return "DetachVolume"
	case command.Attributes.AttachENI:
		return "AttachNetworkInterface"
	case command.Attributes.DetachENI:
		return "DetachNetworkInterface"
	case command.Attributes.AssociateIamInstanceProfile:
		return "AssociateIamInstanceProfile"
	case command.Attributes.SetSpotLineage:
		return "SetSpotLineage"
	case command.Attributes.SetInstanceTags:
		return "SetInstanceTags"
	case command.Attributes.RemoveInstanceTags:
		return "RemoveInstanceTags"
	case command.Attributes.SetInstanceMonitoring:
		return "SetInstanceMonitoring"
	case command.Attributes.ModifyInstanceMetadataOptions:
		return "ModifyInstanceMetadataOptions"
	case command.Attributes.SetDisableApiTermination:
		return "SetDisableApiTermination"
	case command.Attributes.SetSecurityGroups:
		return "SetSecurityGroups"
	case command.Attributes.SetSourceDestCheck:
		return "SetSourceDestCheck"
	case command.Attributes.StartInstance:
		return "StartInstance"
	case command.Attributes.RebootInstance:
		return "RebootInstance"
	case command.Attributes.TerminateInstance:
		return "TerminateInstance"
	case command.Attributes.StopInstance:
		return "StopInstance"
	default:
		return "unknown"
	}
}

// --- Admin / node management handlers ---

// handleHealthCheck processes NATS health check requests.
func (d *Daemon) handleHealthCheck(msg *nats.Msg) string {
	configHash, err := d.computeConfigHash()
	if err != nil {
		slog.Error("Failed to compute config hash for health check", "error", err)
		configHash = "error"
	}

	status := "running"
	if !d.ready.Load() {
		status = "starting"
	}

	response := clusterv1.NodeHealthResponse{
		Node:       d.node,
		Status:     status,
		ConfigHash: configHash,
		Epoch:      d.clusterConfig.Epoch,
		Uptime:     int64(time.Since(d.startTime).Seconds()),
	}

	respondWithJSON(d.node, msg, response)
	slog.Debug("Health check responded", "node", d.node, "epoch", d.clusterConfig.Epoch)
	return outcomeSuccess
}

// handleNodeDiscover responds to node discovery requests with this node's ID
// Used by the gateway to dynamically discover active spinifex nodes in the cluster.
func (d *Daemon) handleNodeDiscover(msg *nats.Msg) string {
	response := clusterv1.NodeDiscoverResponse{
		Node: d.node,
	}

	respondWithJSON(d.node, msg, response)
	slog.Debug("Node discovery responded", "node", d.node)
	return outcomeSuccess
}

// daemonIP extracts the IP portion from the daemon host (host:port format).
// Returns 127.0.0.1 when the host is 0.0.0.0 since that bind address is not
// a valid connect address and is excluded from cert SANs.
func (d *Daemon) daemonIP() string {
	host := d.config.Daemon.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "0.0.0.0" {
		return "127.0.0.1"
	}
	return host
}

// handleNodeStatus responds with this node's status and resource stats.
// Used by the CLI: spx get nodes, spx top nodes.
func (d *Daemon) handleNodeStatus(msg *nats.Msg) string {
	totalVCPU, totalMemGB, reservedVCPU, reservedMemGB, allocVCPU, allocMemGB, caps := d.resourceMgr.GetResourceStats()

	vmCount := 0
	d.vmMgr.ForEach(func(v *vm.VM) {
		if v.Status == vm.StateRunning {
			vmCount++
		}
	})

	totalGPUs, allocGPUs := 0, 0
	if d.gpuManager != nil {
		totalGPUs = d.gpuManager.TotalCount()
		allocGPUs = d.gpuManager.AllocatedCount()
	}

	var gpuModelNames []string
	for _, dev := range d.gpuProbe.Devices {
		gpuModelNames = append(gpuModelNames, dev.Model)
	}

	var gpuInventory []clusterv1.GPUInfo
	if d.gpuManager != nil {
		gpuInventory = buildGPUInventory(d.gpuManager.Snapshot())
	}

	resp := clusterv1.NodeStatusResponse{
		Node:           d.node,
		Status:         "Ready",
		Host:           d.daemonIP(),
		Region:         d.config.Region,
		AZ:             d.config.AZ,
		Uptime:         int64(time.Since(d.startTime).Seconds()),
		Services:       d.config.GetServices(),
		TotalVCPU:      totalVCPU,
		TotalMemGB:     totalMemGB,
		ReservedVCPU:   reservedVCPU,
		ReservedMemGB:  reservedMemGB,
		AllocVCPU:      allocVCPU,
		AllocMemGB:     allocMemGB,
		TotalGPUs:      totalGPUs,
		AllocGPUs:      allocGPUs,
		GPUCapable:     d.gpuProbe.Capable,
		GPUPassthrough: d.gpuManager != nil,
		GPUModels:      gpuModelNames,
		GPUs:           gpuInventory,
		VMCount:        vmCount,
		InstanceTypes:  caps,
	}

	// Query service roles concurrently to keep worst-case latency bounded.
	// OVN roles are probed only on DB quorum members; compute-only nodes skip
	// the shell-out entirely.
	var wg sync.WaitGroup
	wg.Go(func() { resp.NATSRole = d.queryNATSRole() })
	if d.isOVNDBQuorumMember() {
		wg.Go(func() { resp.OVNNBRole = host.OVNDBRole(host.OVNNBTarget, host.OVNNBSchema) })
		wg.Go(func() { resp.OVNSBRole = host.OVNDBRole(host.OVNSBTarget, host.OVNSBSchema) })
	}
	wg.Wait()

	respondWithJSON(d.node, msg, resp)
	return outcomeSuccess
}

const (
	roleLeader   = "leader"
	roleFollower = "follower"

	natsMonitorPort = 8222
)

// queryNATSRole queries the local NATS monitoring endpoint to determine this
// node's JetStream meta-leader status. Returns "leader", "follower", or "".
func (d *Daemon) queryNATSRole() string {
	if !d.config.HasService("nats") {
		return ""
	}
	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(natsMonitorPort)) + "/varz"
	return fetchNATSRole(url, roleHTTPClient)
}

// isOVNDBQuorumMember reports whether this node hosts the clustered OVN NB/SB
// databases. Compute-only nodes short-circuit OVN role probes to "" without
// shelling out to ovn-appctl.
func (d *Daemon) isOVNDBQuorumMember() bool {
	if d.clusterConfig == nil {
		return false
	}
	names := slices.Collect(maps.Keys(d.clusterConfig.Nodes))
	return slices.Contains(formation.OVNDBQuorumNames(names), d.node)
}

var roleHTTPClient = &http.Client{Timeout: 500 * time.Millisecond}

// fetchNATSRole queries a NATS /varz endpoint and returns "leader", "follower", or "".
func fetchNATSRole(url string, client *http.Client) string {
	resp, err := client.Get(url)
	if err != nil {
		slog.Debug("Failed to query NATS monitoring", "err", err)
		return ""
	}
	defer resp.Body.Close()

	var varz struct {
		ServerName string `json:"server_name"`
		JetStream  struct {
			Meta struct {
				Leader      string `json:"leader"`
				ClusterSize int    `json:"cluster_size"`
			} `json:"meta"`
		} `json:"jetstream"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&varz); err != nil {
		slog.Debug("Failed to decode NATS varz", "err", err)
		return ""
	}

	// Single node or no meta cluster — this node is the leader by default
	if varz.JetStream.Meta.ClusterSize <= 1 {
		return roleLeader
	}
	if varz.JetStream.Meta.Leader == varz.ServerName {
		return roleLeader
	}
	return roleFollower
}

// buildGPUInventory converts a pool snapshot into per-physical-GPU GPUInfo
// records suitable for the NodeStatusResponse. Entries are ordered by first
// appearance of each PCI address in the snapshot.
func buildGPUInventory(snapshot []gpu.PoolEntry) []clusterv1.GPUInfo {
	byPCI := make(map[string]*clusterv1.GPUInfo, len(snapshot))
	var order []string

	for _, e := range snapshot {
		pci := e.Device.PCIAddress
		if _, ok := byPCI[pci]; !ok {
			byPCI[pci] = &clusterv1.GPUInfo{
				PCIAddress: pci,
				Model:      e.Device.Model,
				VRAMMiB:    e.Device.MemoryMiB,
			}
			order = append(order, pci)
		}
		g := byPCI[pci]
		if e.MIGInstance != nil {
			g.MIGEnabled = true
			g.MIGProfile = e.MIGInstance.Profile.Name
			g.Slices = append(g.Slices, clusterv1.GPUSliceInfo{
				GIID:       e.MIGInstance.GIID,
				Profile:    e.MIGInstance.Profile.Name,
				VRAMMiB:    e.MIGInstance.Profile.MemoryMiB,
				MdevPath:   e.MIGInstance.MdevPath,
				InstanceID: e.InstanceID,
			})
		} else if g.InstanceID == "" {
			g.InstanceID = e.InstanceID
		}
	}

	gpus := make([]clusterv1.GPUInfo, 0, len(order))
	for _, pci := range order {
		gpus = append(gpus, *byPCI[pci])
	}
	return gpus
}

// buildPoolLookup snapshots the GPU manager and returns two lookup maps:
// mdev path → PoolEntry (for MIG slices) and PCI address → PoolEntry (for
// whole-GPU entries). Both maps are nil when manager is nil.
func buildPoolLookup(mgr *gpu.Manager) (byMdev, byPCI map[string]gpu.PoolEntry) {
	if mgr == nil {
		return nil, nil
	}
	snap := mgr.Snapshot()
	byMdev = make(map[string]gpu.PoolEntry, len(snap))
	byPCI = make(map[string]gpu.PoolEntry, len(snap))
	for _, e := range snap {
		if e.MIGInstance != nil {
			byMdev[e.MIGInstance.MdevPath] = e
		} else {
			byPCI[e.Device.PCIAddress] = e
		}
	}
	return byMdev, byPCI
}

// resolveVMGPU maps a single GPUAttachment to a VMGPUInfo using the pool
// lookup tables built by buildPoolLookup. Returns nil if the attachment cannot
// be matched (e.g. daemon restart before pool is fully restored).
func resolveVMGPU(att gpu.GPUAttachment, byMdev, byPCI map[string]gpu.PoolEntry) *clusterv1.VMGPUInfo {
	if att.MdevPath != "" {
		if e, ok := byMdev[att.MdevPath]; ok && e.MIGInstance != nil {
			return &clusterv1.VMGPUInfo{
				Model:    e.Device.Model,
				VRAMMiB:  e.MIGInstance.Profile.MemoryMiB,
				Profile:  e.MIGInstance.Profile.Name,
				MdevPath: att.MdevPath,
			}
		}
		return nil
	}
	if att.PCIAddress != "" {
		if e, ok := byPCI[att.PCIAddress]; ok {
			return &clusterv1.VMGPUInfo{
				Model:      e.Device.Model,
				VRAMMiB:    e.Device.MemoryMiB,
				PCIAddress: att.PCIAddress,
			}
		}
	}
	return nil
}

// resolveVMGPUs resolves every attachment it can, reporting a short list rather
// than passing it off as complete. One unresolved attachment used to read as no
// GPU at all; eight make a shortened list a plausible wrong answer.
func resolveVMGPUs(instanceID string, attachments []gpu.GPUAttachment, byMdev, byPCI map[string]gpu.PoolEntry) []clusterv1.VMGPUInfo {
	gpus := make([]clusterv1.VMGPUInfo, 0, len(attachments))
	for _, attachment := range attachments {
		if info := resolveVMGPU(attachment, byMdev, byPCI); info != nil {
			gpus = append(gpus, *info)
			continue
		}
		slog.Warn("VM GPU attachment has no pool entry",
			"instanceId", instanceID, "pci", attachment.PCIAddress, "mdev", attachment.MdevPath)
	}
	if len(gpus) != len(attachments) {
		slog.Warn("VM holds GPU attachments that did not resolve",
			"instanceId", instanceID, "attached", len(attachments), "resolved", len(gpus))
	}
	return gpus
}

// handleNodeVMs responds with the list of VMs running on this node.
// Used by the CLI: spx get vms.
func (d *Daemon) handleNodeVMs(msg *nats.Msg) string {
	poolByMdev, poolByPCI := buildPoolLookup(d.gpuManager)

	vms := make([]clusterv1.VMInfo, 0, d.vmMgr.Count())
	d.vmMgr.ForEach(func(v *vm.VM) {
		info := clusterv1.VMInfo{
			InstanceID:   v.ID,
			Status:       string(v.Status),
			InstanceType: v.InstanceType,
			ManagedBy:    v.ManagedBy,
			Health:       vmHealthLabel(v),
			CrashCount:   v.Health.CrashCount,
		}
		if it, ok := d.resourceMgr.instanceTypes[v.InstanceType]; ok {
			info.VCPU = int(instanceTypeVCPUs(it))
			info.MemoryGB = float64(instanceTypeMemoryMiB(it)) / 1024.0
		}
		if v.Instance != nil && v.Instance.LaunchTime != nil {
			info.LaunchTime = v.Instance.LaunchTime.Unix()
		}
		info.GPUs = resolveVMGPUs(v.ID, v.GPUAttachments, poolByMdev, poolByPCI)
		vms = append(vms, info)
	})

	resp := clusterv1.NodeVMsResponse{
		Node: d.node,
		Host: d.daemonIP(),
		VMs:  vms,
	}

	respondWithJSON(d.node, msg, resp)
	return outcomeSuccess
}

// vmHealthLabel derives the display health for spx get vms. Only running VMs
// carry health: QMP-unresponsive past the failure gate is impaired, a VM that
// has crashed before but is running again is recovering, otherwise ok.
func vmHealthLabel(v *vm.VM) string {
	if v.Status != vm.StateRunning {
		return "-"
	}
	if v.Health.QMPConsecutiveFailures >= vm.QMPMaxConsecutiveFailures {
		return "impaired"
	}
	if v.Health.CrashCount > 0 {
		return "recovering"
	}
	return "ok"
}
