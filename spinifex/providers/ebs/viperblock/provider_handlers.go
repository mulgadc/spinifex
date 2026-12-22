package viperblock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"log/slog"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go/aws"
	awss3 "github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/bluebottle/pkg/safecast"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
	vbtypes "github.com/mulgadc/viperblock/types"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// bytesPerGiB converts between the GiB units viperblock.VolumeMetadata
// persists and the byte units the ebsprovider wire contract uses.
const bytesPerGiB = 1024 * 1024 * 1024

// pluginSealGrace bounds the wait for an nbdkit that is already sealing to
// finish and exit. The plugin bounds its own drain at 20s, so this only has to
// cover that plus writing the receipt.
const pluginSealGrace = 25 * time.Second

// providerObjectStoreFactory builds the objectstore.ObjectStore DeleteVolume
// and DeleteSnapshot use to remove S3 object prefixes. Tests override this to
// inject objectstore.NewMemoryObjectStore(), keeping the unit tests free of
// any network dependency.
var providerObjectStoreFactory = func(cfg *Config) objectstore.ObjectStore {
	return objectstore.NewS3ObjectStoreFromConfig(netaddr.DialTarget(cfg.S3Host), cfg.Region, cfg.AccessKey, cfg.SecretKey)
}

// RegisterProviderSubjects subscribes the ebs.provider.v1.* handlers that
// serve the ebsprovider.EBSProvider NATS contract from this daemon, moving
// viperblock engine construction out of the EC2 control-plane handlers and
// into the storage daemon that owns BaseDir and the mounted-volume registry.
//
// It refuses a cfg.NodeName that cannot address the node-addressed subjects.
// Exported so harnesses can put a real provider behind the control plane.
func RegisterProviderSubjects(cfg *Config, nc *nats.Conn) error {
	if err := cfg.validateNodeName(); err != nil {
		return err
	}
	// The lease store has to exist before any subject is served: a handler
	// that reaches an engine open without one refuses, and refusing every
	// publish is a worse failure than not starting.
	if cfg.leases == nil {
		leases, err := newVolumeLeasesWaiting(context.Background(), nc, cfg.leaseOwner())
		if err != nil {
			return fmt.Errorf("volume leases: %w", err)
		}
		cfg.leases = cfg.bindLeaseFence(leases)
	}
	cfg.nc = nc

	// Same reasoning as the lease store: a mount that cannot consult the dirty
	// marker cannot tell a stale cross-node start from a routine one.
	if cfg.dirty == nil {
		dirty, err := newVolumeDirtyWaiting(context.Background(), nc, cfg.leaseOwner())
		if err != nil {
			return fmt.Errorf("volume dirty markers: %w", err)
		}
		cfg.dirty = dirty
	}

	// Read-only view of the daemon's heartbeats, opened lazily so a viperblockd
	// that starts before the daemon still serves; a takeover asks for it.
	if cfg.liveness == nil {
		cfg.liveness = newHeartbeatLiveness(nc)
	}

	subs := []struct {
		subject string
		handler providerMsgHandler
	}{
		{ebsprovider.CapabilitiesSubject, handleProviderCapabilities},
		{ebsprovider.CreateVolumeSubject, func(ctx context.Context, msg *nats.Msg) { handleCreateVolume(ctx, cfg, msg) }},
		{ebsprovider.GetVolumeSubject, func(ctx context.Context, msg *nats.Msg) { handleGetVolume(ctx, cfg, msg) }},
		{ebsprovider.ListVolumesSubject, func(ctx context.Context, msg *nats.Msg) { handleListVolumes(ctx, cfg, msg) }},
		{ebsprovider.ExpandVolumeSubject, func(ctx context.Context, msg *nats.Msg) { handleExpandVolume(ctx, cfg, msg) }},
		{ebsprovider.DeleteVolumeSubject, func(ctx context.Context, msg *nats.Msg) { handleDeleteVolume(ctx, cfg, nc, msg) }},
		{ebsprovider.DeleteSnapshotSubject, func(ctx context.Context, msg *nats.Msg) { handleDeleteSnapshot(ctx, cfg, msg) }},
		{ebsprovider.CopySnapshotSubject, func(ctx context.Context, msg *nats.Msg) { handleCopySnapshot(ctx, cfg, msg) }},
		{ebsprovider.ListSnapshotsSubject, func(ctx context.Context, msg *nats.Msg) { handleListSnapshots(ctx, cfg, msg) }},
	}
	for _, s := range subs {
		if _, err := nc.QueueSubscribe(s.subject, "spinifex-workers", tracedProviderHandler(s.handler)); err != nil {
			return fmt.Errorf("subscribe to %s: %w", s.subject, err)
		}
	}

	snapshotCreateWildcard := ebsprovider.SnapshotCreateSubjectPrefix + "*"
	if _, err := nc.QueueSubscribe(snapshotCreateWildcard, "spinifex-workers", tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
		handleCreateSnapshot(ctx, cfg, nc, msg)
	})); err != nil {
		return fmt.Errorf("subscribe to %s: %w", snapshotCreateWildcard, err)
	}

	publishSubject, err := ebsprovider.PublishSubject(cfg.NodeName)
	if err != nil {
		return fmt.Errorf("build publish subject: %w", err)
	}
	if _, err := nc.Subscribe(publishSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
		handlePublishVolume(ctx, cfg, nc, msg)
	})); err != nil {
		return fmt.Errorf("subscribe to %s: %w", publishSubject, err)
	}

	unpublishSubject, err := ebsprovider.UnpublishSubject(cfg.NodeName)
	if err != nil {
		return fmt.Errorf("build unpublish subject: %w", err)
	}
	if _, err := nc.Subscribe(unpublishSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
		handleUnpublishVolume(ctx, cfg, msg)
	})); err != nil {
		return fmt.Errorf("subscribe to %s: %w", unpublishSubject, err)
	}

	unsealedSubject, err := ebsprovider.UnsealedWritesSubject(cfg.NodeName)
	if err != nil {
		return fmt.Errorf("build unsealed-writes subject: %w", err)
	}
	if _, err := nc.Subscribe(unsealedSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
		handleHoldsUnsealedWrites(ctx, cfg, msg)
	})); err != nil {
		return fmt.Errorf("subscribe to %s: %w", unsealedSubject, err)
	}

	return nil
}

// providerMsgHandler takes the per-message context so the server span opened
// for the message reaches the object-store and engine work the handler does.
type providerMsgHandler func(ctx context.Context, msg *nats.Msg)

// tracedProviderHandler opens a server span per message, joining the caller's
// trace from its headers, and ends it when the handler returns.
func tracedProviderHandler(handler providerMsgHandler) nats.MsgHandler {
	return func(msg *nats.Msg) {
		ctx, span := ebsprovider.StartServerSpan(context.Background(), msg)
		defer span.End()
		handler(ctx, msg)
	}
}

// respondProvider marshals a wire response, marks this message's span with
// any error it carries, and sends it. A failed verb must not look like a
// successful round trip in the trace.
func respondProvider(ctx context.Context, msg *nats.Msg, data any) {
	response, err := json.Marshal(data)
	if err != nil {
		slog.Error("Failed to marshal response", "type", fmt.Sprintf("%T", data), "err", err)
		_ = msg.Respond([]byte(`{"Error":"internal marshal failure"}`))
		return
	}
	ebsprovider.RecordResponseError(trace.SpanFromContext(ctx), response)
	if err := msg.Respond(response); err != nil {
		slog.Error("Failed to respond to NATS request", "err", err)
	}
}

// badRequestError maps a JSON decode failure to the wire error shape.
func badRequestError(err error) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeInvalidArgument, Message: fmt.Sprintf("bad request: %v", err)}
}

func unsupportedVersionError(got uint16) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeUnsupportedVersion, Message: fmt.Sprintf("unsupported schema version %d; %s", got, ebsprovider.SupportedVersionsText())}
}

// respondPublishedVolume selects the exact publish response a caller asked
// for. Schema v1 has no safe block-export representation, so it is never sent
// an empty legacy NBD URI that it might try to attach.
func respondPublishedVolume(ctx context.Context, msg *nats.Msg, schemaVersion uint16, published *ebsprovider.PublishedVolume) {
	if schemaVersion == ebsprovider.LegacySchemaVersion {
		legacy, err := published.AsV1()
		if err != nil {
			respondProvider(ctx, msg, ebsprovider.PublishVolumeResponseV1{
				Versioned: ebsprovider.ReplyVersioned(schemaVersion),
				Error:     &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeUnsupportedVersion, Message: err.Error()},
			})
			return
		}
		respondProvider(ctx, msg, ebsprovider.PublishVolumeResponseV1{
			Versioned: ebsprovider.ReplyVersioned(schemaVersion),
			Published: legacy,
		})
		return
	}
	respondProvider(ctx, msg, ebsprovider.PublishVolumeResponse{
		Versioned: ebsprovider.ReplyVersioned(schemaVersion),
		Published: published,
	})
}

func invalidArgumentError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeInvalidArgument, Message: fmt.Sprintf(format, args...)}
}

func notFoundError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeNotFound, Message: fmt.Sprintf(format, args...)}
}

func alreadyExistsError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeAlreadyExists, Message: fmt.Sprintf(format, args...)}
}

func volumeInUseError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeVolumeInUse, Message: fmt.Sprintf(format, args...)}
}

func heldElsewhereError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeVolumeHeldElsewhere, Message: fmt.Sprintf(format, args...)}
}

// errReadOnlyMismatch is a remount asking for the other access mode than the
// running export's, which is fixed when nbdkit starts.
var errReadOnlyMismatch = errors.New("already mounted with the other access mode")

func internalError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeInternal, Message: fmt.Sprintf(format, args...)}
}

// unavailableError reports that the request could not be answered now and may
// succeed later. Reserved for conditions that genuinely pass: a peer that did
// not reply, not a request this provider will always refuse.
func unavailableError(format string, args ...any) *ebsprovider.ProviderError {
	return &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeUnavailable, Message: fmt.Sprintf(format, args...)}
}

// errSnapshotDestinationExists lets handleCopySnapshot map a pre-existing
// destination to ErrorCodeAlreadyExists without string-matching
// viperblock.CopySnapshotMeta's error text, which carries no sentinel of
// its own.
var errSnapshotDestinationExists = errors.New("snapshot destination already exists")

// errSnapshotExistsElsewhere marks a snapshot ID already taken against a
// different volume. That is a conflicting recreate, not the idempotent repeat
// a matching source volume would make it.
var errSnapshotExistsElsewhere = errors.New("snapshot already exists on another volume")

// volumeHandle and snapshotHandle produce the opaque handle strings this
// provider returns, mirroring memory.go's "memory://..." convention so
// callers never need a provider-specific branch to interpret them.
func volumeHandle(volumeID string) string     { return "viperblock://volume/" + volumeID }
func snapshotHandle(snapshotID string) string { return "viperblock://snapshot/" + snapshotID }

// findMountedVolume returns volumeID's MountedVolume entry if this node has
// it mounted, so handlers can prefer the live engine over opening a second
// one on the same volume (the double-writer bug this decouple removes).
func findMountedVolume(cfg *Config, volumeID string) (MountedVolume, bool) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	for _, volume := range cfg.MountedVolumes {
		if volume.Name == volumeID {
			return volume, true
		}
	}
	return MountedVolume{}, false
}

func handleProviderCapabilities(ctx context.Context, msg *nats.Msg) {
	var req ebsprovider.GetCapabilitiesRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.capabilities: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.GetCapabilitiesResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		slog.Error("ebs.provider.capabilities: unsupported schema version", "version", req.SchemaVersion)
		respondProvider(ctx, msg, ebsprovider.GetCapabilitiesResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	respondProvider(ctx, msg, ebsprovider.GetCapabilitiesResponse{
		Versioned:        v,
		ContractVersions: ebsprovider.SupportedSchemaVersions(),
		Capabilities: ebsprovider.Capabilities{
			// A snapshot freezes a map of the source volume's chunks; it copies none.
			SnapshotDependsOnSource: true,
			// Every snapshot freezes the live checkpoint rather than
			// depending on a guest-coordinated quiesce.
			CrashConsistentSnapshot: true,
			// CreateVolume can write a caller-supplied seed at offset 0 in the
			// engine it already builds, which is how an EFI variable store gets
			// its firmware VARS template without a control-plane engine.
			VolumeSeeding: true,
			// ExpandVolume refuses a volume that is mounted with a live VB
			// (see handleExpandVolume). The nbdkit Go binding exposes no
			// extents callback, so the export cannot report base:allocation.
			OnlineExpansion:       false,
			SparseExtentReporting: false,
			// A read-only publish starts nbdkit with -r, which sets the NBD
			// read-only transmission flag and makes the plugin refuse writes.
			ReadOnlyPublish: true,
			// mountVolume registers ebs.provider.v1.owner.{volumeID}.* for
			// every mounted volume (see subscribeOwnerSubjects).
			OwnerRouting: true,
			// Volumes and snapshots are both top-level prefixes in the
			// bucket, so the object store can be walked for what exists
			// without any control-plane metadata to consult.
			VolumeEnumeration:   true,
			SnapshotEnumeration: true,
			// A copy writes its own snapshot config over the source's frozen
			// blocks (see handleCopySnapshot).
			SnapshotCopy: true,
			// Every engine open takes a JetStream KV lease keyed by volume and
			// the KV create is the compare-and-swap, so a second opener on any
			// node is refused rather than racing. Losing the lease is logged
			// and not enforced: until the object store can refuse a stale
			// writer's PUT, a partitioned node keeps writing.
			Exclusion: ebsprovider.ExclusionSemantics{
				Scope:           ebsprovider.ExclusionScopeCluster,
				ClaimTTLSeconds: int(volumeLeaseTTL / time.Second),
				FencesLostClaim: false,
			},
		},
	})
}

// reservedListPrefixes are top-level prefixes in the bucket that are not
// volumes: the control plane's own metadata, and the cluster key store.
var reservedListPrefixes = map[string]bool{"spinifex": true, "keys": true}

// snapshotIDPrefix marks a snapshot's objects. A snapshot sits at the bucket's
// top level beside volumes and has a config of its own, so the name is the
// only thing separating the two; SnapPrefix builds it and the AMI removal path
// already reads it back the same way.
const snapshotIDPrefix = "snap-"

// listVolumePrefixes returns every top-level prefix in the bucket that names a
// volume, sorted. It reports what storage actually holds, which is the point:
// a volume whose control-plane document is gone still appears here.
func listVolumePrefixes(ctx context.Context, store objectstore.ObjectStore, bucket string) ([]string, error) {
	return listTopLevelPrefixes(ctx, store, bucket, func(id string) bool {
		return !strings.HasPrefix(id, snapshotIDPrefix)
	})
}

// listSnapshotPrefixes is the snapshot half of the same walk. A snapshot whose
// control-plane document is gone still appears here, which is what makes the
// index reconcilable against storage rather than against itself.
func listSnapshotPrefixes(ctx context.Context, store objectstore.ObjectStore, bucket string) ([]string, error) {
	return listTopLevelPrefixes(ctx, store, bucket, func(id string) bool {
		return strings.HasPrefix(id, snapshotIDPrefix)
	})
}

// listTopLevelPrefixes walks the bucket's top level and returns the sorted IDs
// keep accepts. Reserved prefixes and names that are not safe as a path
// component are dropped before keep ever sees them.
func listTopLevelPrefixes(ctx context.Context, store objectstore.ObjectStore, bucket string, keep func(string) bool) ([]string, error) {
	var ids []string
	var continuationToken *string
	for {
		listOutput, err := store.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
			Bucket:            awssdk.String(bucket),
			Delimiter:         awssdk.String("/"),
			ContinuationToken: continuationToken,
		})
		if err != nil {
			return nil, fmt.Errorf("list bucket prefixes: %w", err)
		}
		for _, commonPrefix := range listOutput.CommonPrefixes {
			id := strings.TrimSuffix(awssdk.StringValue(commonPrefix.Prefix), "/")
			if !validVolumeName(id) || reservedListPrefixes[id] || !keep(id) {
				continue
			}
			ids = append(ids, id)
		}
		if !awssdk.BoolValue(listOutput.IsTruncated) {
			break
		}
		continuationToken = listOutput.NextContinuationToken
	}
	sort.Strings(ids)
	return ids, nil
}

func handleListVolumes(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.ListVolumesRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.list: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.ListVolumesResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.ListVolumesResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}

	ids, err := listVolumePrefixes(ctx, providerObjectStoreFactory(cfg), cfg.Bucket)
	if err != nil {
		slog.Error("ebs.provider.volume.list: failed to enumerate volumes", "err", err)
		respondProvider(ctx, msg, ebsprovider.ListVolumesResponse{Versioned: v, Error: internalError("enumerate volumes: %v", err)})
		return
	}

	response := ebsprovider.ListVolumesResponse{Versioned: v}
	response.Volumes, response.NextToken = ebsprovider.Page(ids, req.StartingToken, int(req.PageSize()),
		func(id string) ebsprovider.VolumeRef {
			return ebsprovider.VolumeRef{ID: id, Handle: volumeHandle(id)}
		})
	respondProvider(ctx, msg, response)
}

// handleListSnapshots answers with the snapshot prefixes storage holds.
// SourceVolumeID is left empty: the link lives inside the snapshot's own
// encrypted state, and reading it would mean a fetch per snapshot listed.
func handleListSnapshots(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.ListSnapshotsRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.snapshot.list: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.ListSnapshotsResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.ListSnapshotsResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if err := ebsprovider.CheckListSnapshotsVersion(req); err != nil {
		respondProvider(ctx, msg, ebsprovider.ListSnapshotsResponse{Versioned: v, Error: &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeUnsupportedVersion, Message: err.Error()}})
		return
	}
	if req.SnapshotID != "" {
		respondFilteredSnapshot(ctx, cfg, msg, req)
		return
	}

	ids, err := listSnapshotPrefixes(ctx, providerObjectStoreFactory(cfg), cfg.Bucket)
	if err != nil {
		slog.Error("ebs.provider.snapshot.list: failed to enumerate snapshots", "err", err)
		respondProvider(ctx, msg, ebsprovider.ListSnapshotsResponse{Versioned: v, Error: internalError("enumerate snapshots: %v", err)})
		return
	}

	response := ebsprovider.ListSnapshotsResponse{Versioned: v}
	response.Snapshots, response.NextToken = ebsprovider.Page(ids, req.StartingToken, int(req.PageSize()),
		func(id string) ebsprovider.SnapshotRef {
			return snapshotRef(req.SchemaVersion, id)
		})
	respondProvider(ctx, msg, response)
}

// respondFilteredSnapshot answers a ListSnapshots filtered on one ID. Only a
// snapshot whose config is written is held: CreateSnapshot writes it last, so
// a snapshot that failed part way is not reported.
func respondFilteredSnapshot(ctx context.Context, cfg *Config, msg *nats.Msg, req ebsprovider.ListSnapshotsRequest) {
	if !validVolumeName(req.SnapshotID) || !strings.HasPrefix(req.SnapshotID, snapshotIDPrefix) {
		respondProvider(ctx, msg, ebsprovider.FilteredSnapshots(req, nil))
		return
	}
	held, err := snapshotConfigStored(ctx, providerObjectStoreFactory(cfg), cfg.Bucket, req.SnapshotID)
	if err != nil {
		slog.Error("ebs.provider.snapshot.list: failed to look up snapshot", "snapshot", req.SnapshotID, "err", err)
		respondProvider(ctx, msg, ebsprovider.ListSnapshotsResponse{Versioned: ebsprovider.ReplyVersioned(req.SchemaVersion), Error: internalError("look up snapshot: %v", err)})
		return
	}
	if !held {
		respondProvider(ctx, msg, ebsprovider.FilteredSnapshots(req, nil))
		return
	}
	ref := snapshotRef(req.SchemaVersion, req.SnapshotID)
	respondProvider(ctx, msg, ebsprovider.FilteredSnapshots(req, &ref))
}

// snapshotConfigStored reports whether bucket holds snapshotID's config. It
// lists rather than heads the key, so absence is an empty page, not an error
// whose code differs between object stores.
func snapshotConfigStored(ctx context.Context, store objectstore.ObjectStore, bucket, snapshotID string) (bool, error) {
	key := snapshotID + "/config.json"
	out, err := store.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
		Bucket:  awssdk.String(bucket),
		Prefix:  awssdk.String(key),
		MaxKeys: awssdk.Int64(1),
	})
	if err != nil {
		return false, fmt.Errorf("list snapshot %s config: %w", snapshotID, err)
	}
	return len(out.Contents) > 0 && awssdk.StringValue(out.Contents[0].Key) == key, nil
}

// snapshotRef is snapshotID as a ref in a reply at version. SourceVolumeID is
// left empty, and every snapshot is completed, because CreateSnapshot writes
// it before the completion is published.
func snapshotRef(version uint16, snapshotID string) ebsprovider.SnapshotRef {
	return ebsprovider.SnapshotRef{
		ID:     snapshotID,
		Handle: snapshotHandle(snapshotID),
		State:  ebsprovider.RefState(version, ebsprovider.SnapshotStateCompleted),
	}
}

// buildProviderVBConfig assembles the viperblock.VB config CreateVolume hands
// to viperblock.New. Only storage-owned facts go into VolumeMetadata here:
// TenantID, Tags, VolumeType, IOPS, Throughput and AvailabilityZone are
// control-plane facts owned by ebsmetadata now, not viperblock's own state.
func buildProviderVBConfig(cfg *Config, volumeID string, volumeSizeBytes uint64, sourceSnapshotID, sourceVolumeID string) *viperblock.VB {
	vbconfig := &viperblock.VB{
		VolumeName: volumeID,
		VolumeSize: volumeSizeBytes,
		BaseDir:    cfg.BaseDir,
		Cache:      viperblock.Cache{Config: viperblock.CacheConfig{Size: 0}},
		VolumeConfig: viperblock.VolumeConfig{
			VolumeMetadata: viperblock.VolumeMetadata{
				VolumeID:  volumeID,
				SizeGiB:   volumeSizeBytes / bytesPerGiB,
				State:     "available",
				CreatedAt: time.Now().UTC(),
			},
		},
		MasterKey:         cfg.masterKey,
		EncryptionEnabled: cfg.masterKey != nil,
		GCEnabled:         cfg.GCEnabled,
		WALBaseDir:        cfg.WALBaseDir,
	}
	if sourceSnapshotID != "" {
		vbconfig.SnapshotID = sourceSnapshotID
		vbconfig.SourceVolumeName = sourceVolumeID
	}
	return vbconfig
}

func handleCreateVolume(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.CreateVolumeRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.create: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		slog.Error("ebs.provider.volume.create: unsupported schema version", "version", req.SchemaVersion)
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.VolumeID) {
		slog.Error("ebs.provider.volume.create: invalid volume id", "volume", req.VolumeID)
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", req.VolumeID)})
		return
	}
	if req.CapacityRange.RequiredBytes <= 0 || (req.CapacityRange.LimitBytes > 0 && req.CapacityRange.RequiredBytes > req.CapacityRange.LimitBytes) {
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid capacity range")})
		return
	}
	if req.SourceSnapshotID != "" && req.SourceSnapshotVolumeID == "" {
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: invalidArgumentError("source_snapshot_volume_id is required with source_snapshot_id")})
		return
	}
	if err := ebsprovider.ValidateSeedData(req.SeedData); err != nil {
		slog.Error("ebs.provider.volume.create: seed data rejected", "volume", req.VolumeID, "err", err)
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: invalidArgumentError("%v", err)})
		return
	}
	if int64(len(req.SeedData)) > req.CapacityRange.RequiredBytes {
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: invalidArgumentError("seed data is larger than the requested capacity")})
		return
	}
	if len(req.SeedData) > 0 && req.SourceSnapshotID != "" {
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: invalidArgumentError("seed data cannot be combined with a source snapshot")})
		return
	}

	existing, err := describeVolumeEngine(ctx, cfg, req.VolumeID)
	switch {
	case err == nil:
		if existing.CapacityBytes != req.CapacityRange.RequiredBytes {
			slog.Error("ebs.provider.volume.create: volume exists with different capacity", "volume", req.VolumeID)
			respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: alreadyExistsError("volume %s already exists with a different capacity", req.VolumeID)})
			return
		}
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Volume: existing})
		return
	case errors.Is(err, viperblock.ErrStateNotFound):
		// Volume does not exist yet: fall through and create it.
	default:
		slog.Error("ebs.provider.volume.create: existence check failed", "volume", req.VolumeID, "err", err)
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("check existing volume: %v", err)})
		return
	}

	vbconfig := buildProviderVBConfig(cfg, req.VolumeID, safecast.Int64ToUint64(req.CapacityRange.RequiredBytes), req.SourceSnapshotID, req.SourceSnapshotVolumeID)
	// Every create is format 2: it holds the new volume's lease and takes a
	// creation epoch from it, so no two attempts share a map key.
	if cfg.afterCreateCheck != nil {
		cfg.afterCreateCheck(req.VolumeID)
	}
	lease, epoch, lerr := cfg.creationEpoch(ctx, req.VolumeID)
	if lerr != nil {
		slog.Error("ebs.provider.volume.create: creation epoch failed", "volume", req.VolumeID, "err", lerr)
		respondProvider(ctx, msg, ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("creation epoch: %v", lerr)})
		return
	}
	// The lease is released before the reply, so a caller acting on the new
	// volume as soon as it is told it exists never finds it still held.
	released := false
	reply := func(r ebsprovider.CreateVolumeResponse) {
		if !released {
			released = true
			cfg.leases.release(ctx, lease)
		}
		if cfg.onCreateReply != nil {
			cfg.onCreateReply(req.VolumeID)
		}
		respondProvider(ctx, msg, r)
	}
	defer func() {
		if !released {
			cfg.leases.release(ctx, lease)
		}
	}()
	// Checked again under the lease: another node may have finished this
	// creation between the first check and the claim, and a second map
	// published over it would supersede that volume and its writes.
	if existing, eerr := describeVolumeEngine(ctx, cfg, req.VolumeID); eerr == nil {
		if existing.CapacityBytes != req.CapacityRange.RequiredBytes {
			reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: alreadyExistsError("volume %s already exists with a different capacity", req.VolumeID)})
			return
		}
		reply(ebsprovider.CreateVolumeResponse{Versioned: v, Volume: existing})
		return
	} else if !errors.Is(eerr, viperblock.ErrStateNotFound) {
		slog.Error("ebs.provider.volume.create: existence recheck failed", "volume", req.VolumeID, "err", eerr)
		reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("check existing volume: %v", eerr)})
		return
	}
	vbconfig.LeaseEpoch = epoch
	s3cfg := cfg.volumeS3Config(req.VolumeID)
	vb, err := viperblock.New(vbconfig, "s3", s3cfg)
	if err != nil {
		slog.Error("ebs.provider.volume.create: new viperblock failed", "volume", req.VolumeID, "err", err)
		reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("new viperblock: %v", err)})
		return
	}
	defer vb.Detach()
	vb.SetDebug(false)

	if err := vb.Backend.InitCtx(ctx); err != nil {
		slog.Error("ebs.provider.volume.create: backend init failed", "volume", req.VolumeID, "err", err)
		reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("backend init: %v", err)})
		return
	}
	if req.SourceSnapshotID != "" {
		if perr := verifySourceSnapshot(vb, req.SourceSnapshotID, req.SourceSnapshotVolumeID); perr != nil {
			slog.Error("ebs.provider.volume.create: source snapshot rejected", "volume", req.VolumeID, "snapshot", req.SourceSnapshotID, "err", perr.Message)
			reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: perr})
			return
		}
	}
	// The fence stubs, base and first head are durable before VBState, whose
	// presence is what describe and a repeated create treat as created.
	// A seeded volume publishes its first head only once the seed is in.
	if err := vb.InitMapDeltaCtx(ctx, len(req.SeedData) == 0); err != nil {
		slog.Error("ebs.provider.volume.create: map init failed", "volume", req.VolumeID, "err", err)
		reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("map init: %v", err)})
		return
	}
	if len(req.SeedData) > 0 {
		if err := seedVolume(ctx, vb, req.SeedData); err != nil {
			slog.Error("ebs.provider.volume.create: seed failed", "volume", req.VolumeID, "bytes", len(req.SeedData), "err", err)
			reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("seed volume: %v", err)})
			return
		}
	} else {
		if err := vb.SaveStateCtx(ctx); err != nil {
			slog.Error("ebs.provider.volume.create: save state failed", "volume", req.VolumeID, "err", err)
			reply(ebsprovider.CreateVolumeResponse{Versioned: v, Error: internalError("save state: %v", err)})
			return
		}
		// A state read prefers a local copy over the backend, so state left on
		// whichever node served the create answers describe even after another
		// node deletes the volume. The seeded path removes it for this reason.
		if err := vb.RemoveLocalFiles(); err != nil {
			slog.Warn("ebs.provider.volume.create: could not remove local files", "volume", req.VolumeID, "err", err)
		}
	}

	slog.Info("ebs.provider.volume.create: created", "volume", req.VolumeID, "capacityBytes", req.CapacityRange.RequiredBytes, "seedBytes", len(req.SeedData))
	reply(ebsprovider.CreateVolumeResponse{
		Versioned: v,
		Volume: &ebsprovider.Volume{
			ID:            req.VolumeID,
			CapacityBytes: req.CapacityRange.RequiredBytes,
			State:         ebsprovider.VolumeStateAvailable,
			Handle:        volumeHandle(req.VolumeID),
		},
	})
}

// verifySourceSnapshot reads the snapshot a new volume is being cloned from,
// before the volume is written. Without this a missing snapshot yields a
// blank volume and a wrong source volume is discovered only at mount.
// Snapshot metadata authenticates under its own recorded identity, so any VB
// sharing the backend and master key can read it.
func verifySourceSnapshot(vb *viperblock.VB, snapshotID, sourceVolumeID string) *ebsprovider.ProviderError {
	exists, err := snapshotConfigExists(vb, snapshotID)
	if err != nil {
		return internalError("probe source snapshot %s: %v", snapshotID, err)
	}
	if !exists {
		return notFoundError("source snapshot %s not found", snapshotID)
	}
	_, ident, err := vb.LoadSnapshotBlockMap(snapshotID)
	if err != nil {
		return internalError("read source snapshot %s: %v", snapshotID, err)
	}
	if ident.SourceVolumeName != sourceVolumeID {
		return invalidArgumentError("source snapshot %s was taken from volume %q, not %q", snapshotID, ident.SourceVolumeName, sourceVolumeID)
	}
	return nil
}

// seedVolume writes seed at offset 0 of a freshly created volume. Only
// CreateVolume calls it, and only when the existence check above found no
// volume, so it can never overwrite bytes a guest has already written.
func seedVolume(ctx context.Context, vb *viperblock.VB, seed []byte) error {
	var err error
	if vb.UseShardedWAL {
		err = vb.OpenShardedWAL()
	} else {
		err = vb.OpenWAL(&vb.WAL, fmt.Sprintf("%s/%s", vb.WAL.BaseDir, vbtypes.GetFilePath(vbtypes.FileTypeWALChunk, vb.WAL.WallNum.Load(), vb.GetVolume())))
	}
	if err != nil {
		return fmt.Errorf("open WAL: %w", err)
	}
	if err := vb.OpenWAL(&vb.BlockToObjectWAL, fmt.Sprintf("%s/%s", vb.WAL.BaseDir, vbtypes.GetFilePath(vbtypes.FileTypeWALBlock, vb.BlockToObjectWAL.WallNum.Load(), vb.GetVolume()))); err != nil {
		return fmt.Errorf("open block WAL: %w", err)
	}
	if err := vb.WriteAt(0, seed); err != nil {
		return fmt.Errorf("write seed: %w", err)
	}

	// Close is the durability boundary, not Flush: a partially persisted seed
	// leaves the caller believing bytes it never got are on the volume.
	if err := vb.CloseCtx(ctx); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := vb.RemoveLocalFiles(); err != nil {
		slog.Warn("ebs.provider.volume.create: could not remove local files after seeding", "volume", vb.GetVolume(), "err", err)
	}
	return nil
}

// describeVolumeEngine resolves volumeID to a provider-neutral Volume,
// preferring a live mounted VB and otherwise reading persisted state rather
// than opening a second engine on the same volume. The returned error
// satisfies errors.Is(err, viperblock.ErrStateNotFound) when the volume does
// not exist.
func describeVolumeEngine(ctx context.Context, cfg *Config, volumeID string) (*ebsprovider.Volume, error) {
	if mv, ok := findMountedVolume(cfg, volumeID); ok && mv.VB != nil {
		return &ebsprovider.Volume{
			ID:            volumeID,
			CapacityBytes: safecast.Uint64ToInt64(mv.VB.GetVolumeSize()),
			State:         ebsprovider.VolumeStateInUse,
			Handle:        volumeHandle(volumeID),
		}, nil
	}

	state, err := readVolumeState(ctx, cfg, volumeID)
	if err != nil {
		return nil, err
	}
	// An encrypted volume persists VBState when it reserves sequence numbers,
	// before its seed commits, so a format-2 volume exists only once VBState
	// records a committed head; a create retry then recreates it.
	if state.MapFormat == viperblock.MapFormatDelta && !state.MapCommitted {
		return nil, fmt.Errorf("volume %s creation incomplete: %w", volumeID, viperblock.ErrStateNotFound)
	}
	return &ebsprovider.Volume{
		ID:            volumeID,
		CapacityBytes: safecast.Uint64ToInt64(state.VolumeSize),
		State:         ebsprovider.VolumeStateAvailable,
		Handle:        volumeHandle(volumeID),
	}, nil
}

func handleGetVolume(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.GetVolumeRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.describe: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.GetVolumeResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.GetVolumeResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.VolumeID) {
		respondProvider(ctx, msg, ebsprovider.GetVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", req.VolumeID)})
		return
	}

	volume, err := describeVolumeEngine(ctx, cfg, req.VolumeID)
	if err != nil {
		if errors.Is(err, viperblock.ErrStateNotFound) {
			respondProvider(ctx, msg, ebsprovider.GetVolumeResponse{Versioned: v, Error: notFoundError("volume %s not found", req.VolumeID)})
			return
		}
		slog.Error("ebs.provider.volume.describe: failed", "volume", req.VolumeID, "err", err)
		respondProvider(ctx, msg, ebsprovider.GetVolumeResponse{Versioned: v, Error: internalError("describe volume: %v", err)})
		return
	}
	respondProvider(ctx, msg, ebsprovider.GetVolumeResponse{Versioned: v, Volume: volume})
}

func handleExpandVolume(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.ExpandVolumeRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.expand: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.VolumeID) {
		respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", req.VolumeID)})
		return
	}
	if req.CapacityRange.RequiredBytes <= 0 {
		respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid capacity range")})
		return
	}

	if mv, ok := findMountedVolume(cfg, req.VolumeID); ok && mv.VB != nil {
		slog.Error("ebs.provider.volume.expand: volume is mounted", "volume", req.VolumeID)
		respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: volumeInUseError("volume %s is mounted; detach before expanding", req.VolumeID)})
		return
	}

	vb, lease, err := openDetachedVolumeVB(ctx, cfg, req.VolumeID)
	if err != nil {
		if errors.Is(err, viperblock.ErrStateNotFound) {
			respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: notFoundError("volume %s not found", req.VolumeID)})
			return
		}
		if errors.Is(err, errVolumeLeaseHeld) {
			slog.Error("ebs.provider.volume.expand: volume is leased elsewhere", "volume", req.VolumeID, "err", err)
			respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: volumeInUseError("volume %s is open elsewhere: %v", req.VolumeID, err)})
			return
		}
		slog.Error("ebs.provider.volume.expand: open volume failed", "volume", req.VolumeID, "err", err)
		respondProvider(ctx, msg, ebsprovider.ExpandVolumeResponse{Versioned: v, Error: internalError("open volume: %v", err)})
		return
	}
	// The engine closes and the lease is released before the reply, so an
	// attach sent on the reply does not meet this expand's lease.
	resp := expandOpenVolume(ctx, cfg, vb, lease, req.VolumeID, req.CapacityRange.RequiredBytes)
	resp.Versioned = v
	respondProvider(ctx, msg, resp)
}

// expandOpenVolume grows the detached volume vb to requiredBytes, then closes
// vb and releases lease before it returns the reply.
func expandOpenVolume(ctx context.Context, cfg *Config, vb *viperblock.VB, lease *volumeLease, volumeID string, requiredBytes int64) ebsprovider.ExpandVolumeResponse {
	defer func() {
		vb.Detach()
		cfg.releaseVolumeLease(ctx, lease)
	}()

	currentBytes := safecast.Uint64ToInt64(vb.GetVolumeSize())
	if requiredBytes < currentBytes {
		return ebsprovider.ExpandVolumeResponse{Error: invalidArgumentError("volume expansion is grow-only")}
	}

	vc := vb.VolumeConfig
	vc.VolumeMetadata.SizeGiB = safecast.Int64ToUint64(requiredBytes) / bytesPerGiB
	rawConfig, err := json.Marshal(vc)
	if err != nil {
		slog.Error("ebs.provider.volume.expand: marshal volume config failed", "volume", volumeID, "err", err)
		return ebsprovider.ExpandVolumeResponse{Error: internalError("marshal volume config: %v", err)}
	}
	if err := applyConfigUpdate(ctx, vb, rawConfig); err != nil {
		slog.Error("ebs.provider.volume.expand: apply config update failed", "volume", volumeID, "err", err)
		return ebsprovider.ExpandVolumeResponse{Error: internalError("apply config update: %v", err)}
	}
	if cfg.expandOpen != nil {
		cfg.expandOpen(volumeID)
	}

	slog.Info("ebs.provider.volume.expand: expanded", "volume", volumeID, "capacityBytes", requiredBytes)
	return ebsprovider.ExpandVolumeResponse{
		Volume: &ebsprovider.Volume{
			ID:            volumeID,
			CapacityBytes: safecast.Uint64ToInt64(vb.GetVolumeSize()),
			State:         ebsprovider.VolumeStateAvailable,
			Handle:        volumeHandle(volumeID),
		},
	}
}

// ownerProbeTimeout bounds the wait for a volume's owner subject to answer.
// A mounted volume's owner is on the same NATS as the deleting node, so a
// reply is a round trip away; no reply within this means nobody holds it. A
// var so tests can shorten it; nothing in production writes it.
var ownerProbeTimeout = 2 * time.Second

// volumeOwnership is what probing a volume's owner subject established.
// ownershipUnknown is the zero value so a path that forgets to set it refuses
// rather than proceeds.
type volumeOwnership int

const (
	ownershipUnknown volumeOwnership = iota
	ownershipUnmounted
	ownershipMounted
)

// probeVolumeOwner asks volumeID's owner subject whether anyone answers for
// it. Only a node with the volume mounted subscribes that subject, so a reply
// means a live mount on some node, not necessarily this one.
//
// No responders and no answer are different facts and are reported as such.
// NATS says the first explicitly; the second is a timeout, which a busy or
// partitioned owner is indistinguishable from. Reading a timeout as
// "unmounted" is what lets a delete run against a volume a guest is writing.
func probeVolumeOwner(nc *nats.Conn, volumeID string) volumeOwnership {
	if nc == nil {
		return ownershipUnknown
	}
	subject, err := ebsprovider.GetVolumeOwnerSubject(volumeID)
	if err != nil {
		return ownershipUnknown
	}
	payload, err := json.Marshal(ebsprovider.GetVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID})
	if err != nil {
		return ownershipUnknown
	}

	_, err = nc.Request(subject, payload, ownerProbeTimeout)
	switch {
	case err == nil:
		return ownershipMounted
	case errors.Is(err, nats.ErrNoResponders):
		return ownershipUnmounted
	default:
		return ownershipUnknown
	}
}

// deleteObjectPrefix deletes every object under prefix in bucket, paginating
// through ListObjectsV2. Mirrors domains/ec2/volume's deleteS3Prefix so
// DeleteVolume and DeleteSnapshot get the same idempotent-when-absent
// behaviour without a second copy of the pagination loop.
func deleteObjectPrefix(ctx context.Context, store objectstore.ObjectStore, bucket, prefix string) error {
	var continuationToken *string
	for {
		listOutput, err := store.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
			Bucket:            awssdk.String(bucket),
			Prefix:            awssdk.String(prefix),
			ContinuationToken: continuationToken,
		})
		if err != nil {
			return fmt.Errorf("list objects under %s: %w", prefix, err)
		}
		if len(listOutput.Contents) == 0 {
			break
		}
		for _, obj := range listOutput.Contents {
			// A concurrent sweep may have deleted the object between the list
			// and here. It is gone either way, which is what this asked for.
			if _, err := store.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: awssdk.String(bucket), Key: obj.Key}); err != nil && !objectstore.IsNoSuchKeyError(err) {
				return fmt.Errorf("delete object %s: %w", awssdk.StringValue(obj.Key), err)
			}
		}
		if !awssdk.BoolValue(listOutput.IsTruncated) {
			break
		}
		continuationToken = listOutput.NextContinuationToken
	}
	return nil
}

func handleDeleteVolume(ctx context.Context, cfg *Config, nc *nats.Conn, msg *nats.Msg) {
	var req ebsprovider.DeleteVolumeRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.delete: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.VolumeID) {
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", req.VolumeID)})
		return
	}

	// A published volume must outlive a delete: the nbdkit export and the
	// guest writing through it survive the metadata going away, so deleting
	// under them turns a refusable API call into later corruption.
	_, mountedHere := findMountedVolume(cfg, req.VolumeID)
	ownership := ownershipUnmounted
	if !mountedHere {
		ownership = probeVolumeOwner(nc, req.VolumeID)
	}
	if mountedHere || ownership == ownershipMounted {
		slog.Error("ebs.provider.volume.delete: volume is published", "volume", req.VolumeID)
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: volumeInUseError("volume %s is published; unpublish it before deleting", req.VolumeID)})
		return
	}
	// Ownership could not be established. Deleting is irreversible, so an
	// unanswered probe is refused rather than assumed safe; the caller may
	// retry once the owner is reachable.
	if ownership == ownershipUnknown {
		slog.Error("ebs.provider.volume.delete: could not establish whether the volume is published", "volume", req.VolumeID)
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: unavailableError("volume %s: could not establish whether it is published; retry when its owner is reachable", req.VolumeID)})
		return
	}

	// Local teardown runs first because its cost is fixed while the object
	// deletion below scales with the volume. Behind it, a timeout on a large
	// volume leaves this node's WAL and dirty marker behind for good.
	if localPath, err := localVolumeDir(cfg.BaseDir, req.VolumeID); err == nil {
		if err := os.RemoveAll(localPath); err != nil {
			slog.Error("ebs.provider.volume.delete: failed to remove local volume directory", "volume", req.VolumeID, "path", localPath, "err", err)
		}
	}

	// The volume is going, so a marker pinning it to this node pins nothing.
	// Left behind it would outlive every copy of the data it describes.
	cfg.purgeVolumeDirty(ctx, req.VolumeID)

	store := providerObjectStoreFactory(cfg)
	if err := deleteObjectPrefix(ctx, store, cfg.Bucket, req.VolumeID+"-efi/"); err != nil {
		slog.Error("ebs.provider.volume.delete: failed to delete aux objects", "volume", req.VolumeID, "err", err)
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: internalError("delete aux objects: %v", err)})
		return
	}
	if err := deleteObjectPrefix(ctx, store, cfg.Bucket, req.VolumeID+"/"); err != nil {
		slog.Error("ebs.provider.volume.delete: failed to delete volume objects", "volume", req.VolumeID, "err", err)
		respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v, Error: internalError("delete volume objects: %v", err)})
		return
	}

	slog.Info("ebs.provider.volume.delete: deleted", "volume", req.VolumeID)
	respondProvider(ctx, msg, ebsprovider.DeleteVolumeResponse{Versioned: v})
}

func handleDeleteSnapshot(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.DeleteSnapshotRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.snapshot.delete: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.DeleteSnapshotResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.DeleteSnapshotResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.SnapshotID) {
		respondProvider(ctx, msg, ebsprovider.DeleteSnapshotResponse{Versioned: v, Error: invalidArgumentError("invalid snapshot id %q", req.SnapshotID)})
		return
	}

	store := providerObjectStoreFactory(cfg)
	if err := deleteObjectPrefix(ctx, store, cfg.Bucket, req.SnapshotID+"/"); err != nil {
		slog.Error("ebs.provider.snapshot.delete: failed", "snapshot", req.SnapshotID, "err", err)
		respondProvider(ctx, msg, ebsprovider.DeleteSnapshotResponse{Versioned: v, Error: internalError("delete snapshot objects: %v", err)})
		return
	}

	slog.Info("ebs.provider.snapshot.delete: deleted", "snapshot", req.SnapshotID)
	respondProvider(ctx, msg, ebsprovider.DeleteSnapshotResponse{Versioned: v})
}

// handleCopySnapshot serves ebs.provider.v1.snapshot.copy. Unlike
// handleCreateSnapshot, this is a plain synchronous request: duplicating a
// snapshot's metadata is a couple of small object writes, not a
// flush-drain-upload sequence slow enough to warrant the accept-then-publish
// pattern.
func handleCopySnapshot(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.CopySnapshotRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.snapshot.copy: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.SourceSnapshotID) || !validVolumeName(req.DestinationSnapshotID) || !validVolumeName(req.VolumeID) {
		respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: invalidArgumentError("invalid source snapshot, destination snapshot, or volume id")})
		return
	}
	if req.SourceSnapshotID == req.DestinationSnapshotID {
		respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: invalidArgumentError("destination snapshot %q must differ from the source", req.DestinationSnapshotID)})
		return
	}

	snapshot, err := copySnapshotOnVolume(ctx, cfg, req.VolumeID, req.SourceSnapshotID, req.DestinationSnapshotID)
	if err != nil {
		switch {
		case errors.Is(err, errSnapshotDestinationExists):
			respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: alreadyExistsError("snapshot %s already exists", req.DestinationSnapshotID)})
		case errors.Is(err, viperblock.ErrSnapshotVolumeMismatch):
			respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: invalidArgumentError("%v", err)})
		case errors.Is(err, viperblock.ErrStateNotFound), errors.Is(err, os.ErrNotExist):
			respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: notFoundError("source snapshot %s not found on volume %s", req.SourceSnapshotID, req.VolumeID)})
		default:
			slog.Error("ebs.provider.snapshot.copy: failed", "volume", req.VolumeID, "source", req.SourceSnapshotID, "destination", req.DestinationSnapshotID, "err", err)
			respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Error: internalError("copy snapshot: %v", err)})
		}
		return
	}

	slog.Info("ebs.provider.snapshot.copy: copied", "volume", req.VolumeID, "source", req.SourceSnapshotID, "destination", req.DestinationSnapshotID)
	respondProvider(ctx, msg, ebsprovider.CopySnapshotResponse{Versioned: v, Snapshot: snapshot})
}

// snapshotConfigExists probes whether snapshotID's config object is already
// on the backend, the same check viperblock.CopySnapshotMeta makes
// internally before it writes. Doing it here first lets the handler surface
// a precise already_exists error instead of a generic internal one.
func snapshotConfigExists(vb *viperblock.VB, snapshotID string) (bool, error) {
	if _, err := vb.Backend.ReadFrom(snapshotID, vbtypes.FileTypeConfig, 0, 0, 0); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("probe destination snapshot %s: %w", snapshotID, err)
	}
	return false, nil
}

// copySnapshotOnVolume duplicates srcSnapshotID as dstSnapshotID by opening
// (or reusing) a VB on volumeID and calling viperblock.CopySnapshotMeta,
// which requires the VB to be opened over the snapshot's own source volume.
// Mirrors snapshotVolumeEngine: prefer the already-mounted VB over opening a
// second engine on the same volume, which would be a second writer.
func copySnapshotOnVolume(ctx context.Context, cfg *Config, volumeID, srcSnapshotID, dstSnapshotID string) (*ebsprovider.Snapshot, error) {
	if mv, ok := findMountedVolume(cfg, volumeID); ok && mv.VB != nil {
		return copySnapshotMetaWithVB(mv.VB, volumeID, srcSnapshotID, dstSnapshotID)
	}

	vb, lease, err := openDetachedVolumeVB(ctx, cfg, volumeID)
	if err != nil {
		return nil, err
	}
	defer func() {
		vb.Detach()
		cfg.releaseVolumeLease(ctx, lease)
	}()
	return copySnapshotMetaWithVB(vb, volumeID, srcSnapshotID, dstSnapshotID)
}

// copySnapshotMetaWithVB runs the destination-exists probe and the actual
// copy against an already-resolved VB, shared by copySnapshotOnVolume's
// mounted and freshly-opened branches.
func copySnapshotMetaWithVB(vb *viperblock.VB, volumeID, srcSnapshotID, dstSnapshotID string) (*ebsprovider.Snapshot, error) {
	exists, err := snapshotConfigExists(vb, dstSnapshotID)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, errSnapshotDestinationExists
	}

	dst, err := vb.CopySnapshotMeta(srcSnapshotID, dstSnapshotID)
	if err != nil {
		return nil, fmt.Errorf("copy snapshot meta: %w", err)
	}
	return &ebsprovider.Snapshot{
		ID:             dstSnapshotID,
		SourceVolumeID: volumeID,
		SizeBytes:      safecast.Uint64ToInt64(vb.GetVolumeSize()),
		CreatedAt:      dst.CreatedAt.UTC(),
		State:          ebsprovider.SnapshotStateCompleted,
		Handle:         snapshotHandle(dstSnapshotID),
	}, nil
}

func handleCreateSnapshot(ctx context.Context, cfg *Config, nc *nats.Conn, msg *nats.Msg) {
	var req ebsprovider.CreateSnapshotRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.snapshot.create: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.CreateSnapshotResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.CreateSnapshotResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}

	// handleCreateSnapshot serves both the wildcard queue subject (volume ID
	// is the whole suffix) and the owner subject (volume ID is the first
	// token); try the queue shape first since it is the common case.
	subjectVolumeID := strings.TrimPrefix(msg.Subject, ebsprovider.SnapshotCreateSubjectPrefix)
	if subjectVolumeID == msg.Subject {
		if ownerVolumeID, _, ok := ebsprovider.ParseOwnerSubject(msg.Subject); ok {
			subjectVolumeID = ownerVolumeID
		}
	}
	if !validVolumeName(subjectVolumeID) || subjectVolumeID != req.VolumeID {
		slog.Error("ebs.provider.snapshot.create: subject/volume mismatch", "subject", msg.Subject, "volume", req.VolumeID)
		respondProvider(ctx, msg, ebsprovider.CreateSnapshotResponse{Versioned: v, Error: invalidArgumentError("volume id %q in subject does not match request volume id %q", subjectVolumeID, req.VolumeID)})
		return
	}
	if !validVolumeName(req.SnapshotID) {
		respondProvider(ctx, msg, ebsprovider.CreateSnapshotResponse{Versioned: v, Error: invalidArgumentError("invalid snapshot id %q", req.SnapshotID)})
		return
	}

	completionSubject, err := ebsprovider.SnapshotCompletionSubject(req.SnapshotID)
	if err != nil {
		respondProvider(ctx, msg, ebsprovider.CreateSnapshotResponse{Versioned: v, Error: invalidArgumentError("%s", err.Error())})
		return
	}

	operationID := awsidentifiers.GenerateResourceID("op")
	respondProvider(ctx, msg, ebsprovider.CreateSnapshotResponse{
		Versioned:         v,
		OperationID:       operationID,
		CompletionSubject: completionSubject,
		Snapshot: &ebsprovider.Snapshot{
			ID:             req.SnapshotID,
			SourceVolumeID: req.VolumeID,
			State:          ebsprovider.SnapshotStatePending,
		},
	})

	// The drain runs in the background with the snapshot, so only the accept
	// reply is freed of it; a caller waiting on completion still waits for it.
	// WithoutCancel keeps the trace context but drops the request's deadline.
	go completeCreateSnapshot(context.WithoutCancel(ctx), cfg, nc, req, operationID, completionSubject)
}

// completeCreateSnapshot runs the snapshot work in the background and
// publishes the result to completionSubject, matching the accept-then-publish
// contract NATSProvider.CreateSnapshot waits on.
func completeCreateSnapshot(ctx context.Context, cfg *Config, nc *nats.Conn, req ebsprovider.CreateSnapshotRequest, operationID, completionSubject string) {
	completion := ebsprovider.CreateSnapshotResponse{
		Versioned:         ebsprovider.ReplyVersioned(req.SchemaVersion),
		OperationID:       operationID,
		CompletionSubject: completionSubject,
	}

	snapshot, err := snapshotVolumeEngine(ctx, cfg, req.VolumeID, req.SnapshotID)
	if err != nil {
		slog.Error("ebs.provider.snapshot.create: snapshot failed", "volume", req.VolumeID, "snapshot", req.SnapshotID, "err", err)
		completion.Error = &ebsprovider.ProviderError{Code: snapshotErrorCode(err), Message: err.Error()}
	} else {
		completion.Snapshot = snapshot
	}

	data, err := json.Marshal(completion)
	if err != nil {
		slog.Error("ebs.provider.snapshot.create: failed to marshal completion", "volume", req.VolumeID, "snapshot", req.SnapshotID, "err", err)
		return
	}
	if err := nc.Publish(completionSubject, data); err != nil {
		slog.Error("ebs.provider.snapshot.create: failed to publish completion", "subject", completionSubject, "err", err)
	}
}

// snapshotErrorCode classifies a failed snapshot for the caller. Only
// ErrorCodeUnavailable invites a retry, so a refusal that will clear on its own
// has to be told apart from one that will not.
func snapshotErrorCode(err error) ebsprovider.ErrorCode {
	switch {
	case errors.Is(err, viperblock.ErrStateNotFound):
		return ebsprovider.ErrorCodeNotFound
	case errors.Is(err, errSnapshotExistsElsewhere):
		return ebsprovider.ErrorCodeAlreadyExists
	case errors.Is(err, errVolumeLeaseHeld), errors.Is(err, errNoVolumeLeaseStore), errors.Is(err, errExportSettling),
		errors.Is(err, ErrLeaseStoreUnavailable):
		// Exclusive access could not be established. The holder gives the
		// volume up on detach, so this is worth repeating rather than the
		// permanent failure an internal error reads as.
		return ebsprovider.ErrorCodeUnavailable
	default:
		return ebsprovider.ErrorCodeInternal
	}
}

// checkSnapshotIDFree reports whether snapshotID is already this volume's
// snapshot, and refuses it as already_exists if it is another's. An identity
// that cannot be read is refused as internal, since it may yet read as ours.
func checkSnapshotIDFree(vb *viperblock.VB, volumeID, snapshotID string) (taken bool, err error) {
	exists, err := snapshotConfigExists(vb, snapshotID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	_, ident, err := vb.LoadSnapshotBlockMap(snapshotID)
	if err != nil {
		return false, fmt.Errorf("read snapshot %s identity: %w", snapshotID, err)
	}
	if ident.SourceVolumeName != volumeID {
		return false, fmt.Errorf("%w: %s", errSnapshotExistsElsewhere, snapshotID)
	}
	return true, nil
}

// snapshotVolumeEngine creates snapshotID off volumeID's live checkpoint,
// preferring an already-mounted VB, drained first so the checkpoint is
// current, over opening a second engine on the same volume.
func snapshotVolumeEngine(ctx context.Context, cfg *Config, volumeID, snapshotID string) (*ebsprovider.Snapshot, error) {
	if mv, ok := findMountedVolume(cfg, volumeID); ok && mv.VB != nil {
		if err := drainMountedExport(ctx, cfg, volumeID); err != nil {
			return nil, err
		}
		return createSnapshotWithVB(mv.VB, volumeID, snapshotID)
	}

	// The lease refuses a volume another node holds. It is reentrant here, so
	// an export this node runs but has not registered is excluded or drained
	// separately, and the engine opens only once that is settled.
	lease, err := cfg.acquireDetachedOpLease(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	defer cfg.releaseVolumeLease(ctx, lease)

	lock, err := excludeLocalWriter(ctx, cfg, volumeID)
	if err != nil {
		return nil, err
	}
	defer releaseWriterLock(ctx, lock, volumeID)

	// A repeat is answered from the stored snapshot before the volume is
	// opened, so it still answers once the source volume is deleted.
	stored, storedErr := storedSnapshot(ctx, cfg, volumeID, snapshotID)
	switch {
	case storedErr == nil && stored != nil:
		return stored, nil
	case errors.Is(storedErr, errSnapshotExistsElsewhere):
		return nil, storedErr
	case storedErr != nil:
		// The engine below repeats the lookup; this failure stands in for
		// its not_found, which an unread snapshot does not prove.
		slog.WarnContext(ctx, "ebs.provider.snapshot.create: stored snapshot lookup failed", "volume", volumeID, "snapshot", snapshotID, "err", storedErr)
	}

	vb, err := openLeasedVolumeVB(ctx, cfg, volumeID, lease)
	if err != nil {
		if storedErr != nil && errors.Is(err, viperblock.ErrStateNotFound) {
			return nil, storedErr
		}
		return nil, err
	}
	defer vb.Detach()
	return createSnapshotWithVB(vb, volumeID, snapshotID)
}

// storedSnapshot answers a repeated CreateSnapshot from the snapshot already
// stored under snapshotID, without opening or leasing volumeID. It returns nil
// when no snapshot is stored, and refuses one taken from another volume.
func storedSnapshot(ctx context.Context, cfg *Config, volumeID, snapshotID string) (*ebsprovider.Snapshot, error) {
	vbconfig, s3cfg := volumeVBConfig(cfg, volumeID)
	vb, err := viperblock.NewStateReader(&vbconfig, "s3", s3cfg)
	if err != nil {
		return nil, fmt.Errorf("new snapshot reader: %w", err)
	}
	if err := vb.InitBackendForRead(ctx); err != nil {
		return nil, fmt.Errorf("backend init: %w", err)
	}
	taken, err := checkSnapshotIDFree(vb, volumeID, snapshotID)
	if err != nil || !taken {
		return nil, err
	}
	createdAt, err := snapshotCreatedAt(vb, snapshotID)
	if err != nil {
		return nil, err
	}
	// The snapshot records no size of its own, so it is the source volume's
	// size while that volume exists, and zero once it is deleted.
	var sizeBytes int64
	switch volume, err := describeVolumeEngine(ctx, cfg, volumeID); {
	case err == nil:
		sizeBytes = volume.CapacityBytes
	case !errors.Is(err, viperblock.ErrStateNotFound):
		return nil, fmt.Errorf("read source volume %s: %w", volumeID, err)
	}
	return completedSnapshot(snapshotID, volumeID, sizeBytes, createdAt), nil
}

// completedSnapshot is the answer for snapshotID of volumeID, which this
// provider takes whole before it answers.
func completedSnapshot(snapshotID, volumeID string, sizeBytes int64, createdAt time.Time) *ebsprovider.Snapshot {
	return &ebsprovider.Snapshot{
		ID:             snapshotID,
		SourceVolumeID: volumeID,
		SizeBytes:      sizeBytes,
		CreatedAt:      createdAt,
		State:          ebsprovider.SnapshotStateCompleted,
		Handle:         snapshotHandle(snapshotID),
	}
}

// snapshotCreatedAt reads the creation time stored in snapshotID's config.
// The caller has authenticated the config through checkSnapshotIDFree; an
// encrypted config is an envelope whose payload is the plaintext state.
func snapshotCreatedAt(vb *viperblock.VB, snapshotID string) (time.Time, error) {
	data, err := vb.Backend.ReadFrom(snapshotID, vbtypes.FileTypeConfig, 0, 0, 0)
	if err != nil {
		return time.Time{}, fmt.Errorf("read snapshot %s config: %w", snapshotID, err)
	}
	var config struct {
		Payload   json.RawMessage `json:"payload"`
		CreatedAt time.Time       `json:"CreatedAt"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return time.Time{}, fmt.Errorf("parse snapshot %s config: %w", snapshotID, err)
	}
	if len(config.Payload) > 0 {
		if err := json.Unmarshal(config.Payload, &config); err != nil {
			return time.Time{}, fmt.Errorf("parse snapshot %s config payload: %w", snapshotID, err)
		}
	}
	return config.CreatedAt.UTC(), nil
}

// createSnapshotWithVB takes the snapshot against an already-resolved VB,
// shared by snapshotVolumeEngine's mounted and freshly-opened branches so the
// two cannot drift on what a snapshot of a volume means.
func createSnapshotWithVB(vb *viperblock.VB, volumeID, snapshotID string) (*ebsprovider.Snapshot, error) {
	taken, err := checkSnapshotIDFree(vb, volumeID, snapshotID)
	if err != nil {
		return nil, err
	}
	// A repeat that raced the first call past storedSnapshot returns the first
	// snapshot rather than retaking it over writes made since.
	if taken {
		createdAt, err := snapshotCreatedAt(vb, snapshotID)
		if err != nil {
			return nil, err
		}
		return completedSnapshot(snapshotID, volumeID, safecast.Uint64ToInt64(vb.GetVolumeSize()), createdAt), nil
	}
	if err := vb.LoadLiveCheckpoint(); err != nil {
		return nil, fmt.Errorf("load live checkpoint: %w", err)
	}
	state, err := vb.CreateSnapshot(snapshotID)
	if err != nil {
		return nil, fmt.Errorf("create snapshot: %w", err)
	}
	return completedSnapshot(snapshotID, volumeID, safecast.Uint64ToInt64(vb.GetVolumeSize()), state.CreatedAt.UTC()), nil
}

// ownerVerbHandlers pairs each owner-routable verb's subject builder with
// the exact handler its queue subject already dispatches to, so mounted vs.
// unmounted routing differs only in which node answers, never in behavior.
func ownerVerbHandlers(cfg *Config, nc *nats.Conn) []struct {
	subjectFn func(string) (string, error)
	handler   nats.MsgHandler
} {
	return []struct {
		subjectFn func(string) (string, error)
		handler   nats.MsgHandler
	}{
		{ebsprovider.SnapshotCreateOwnerSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
			handleCreateSnapshot(ctx, cfg, nc, msg)
		})},
		{ebsprovider.SnapshotCopyOwnerSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
			handleCopySnapshot(ctx, cfg, msg)
		})},
		{ebsprovider.ExpandVolumeOwnerSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
			handleExpandVolume(ctx, cfg, msg)
		})},
		{ebsprovider.GetVolumeOwnerSubject, tracedProviderHandler(func(ctx context.Context, msg *nats.Msg) {
			handleGetVolume(ctx, cfg, msg)
		})},
	}
}

// subscribeOwnerSubjects registers volumeName's owner subjects as plain,
// non-queue subscriptions, so a request for a mounted volume reaches this node
// rather than a random worker. A failure is logged and skipped.
func subscribeOwnerSubjects(ctx context.Context, cfg *Config, nc *nats.Conn, volumeName string) []*nats.Subscription {
	var subs []*nats.Subscription
	for _, o := range ownerVerbHandlers(cfg, nc) {
		subject, err := o.subjectFn(volumeName)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to build owner subject", "volume", volumeName, "err", err)
			continue
		}
		sub, err := nc.Subscribe(subject, o.handler)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to subscribe to owner subject", "subject", subject, "volume", volumeName, "err", err)
			continue
		}
		subs = append(subs, sub)
	}
	return subs
}

// unsubscribeOwnerSubjects tears down subs, logging (not failing) any
// individual Unsubscribe error.
func unsubscribeOwnerSubjects(volumeName string, subs []*nats.Subscription) {
	for _, sub := range subs {
		if sub == nil {
			continue
		}
		if err := sub.Unsubscribe(); err != nil {
			slog.Error("Failed to unsubscribe owner subject", "volume", volumeName, "err", err)
		}
	}
}

// constructMountedVB builds and opens the daemon-side viperblock engine: cache
// sizing (0 for -efi), StopChunkUploader (nbdkit owns the data path),
// Backend.Init, LoadState. Shared by mountVolume and startup recovery.
func constructMountedVB(ctx context.Context, cfg *Config, volumeName string) (*viperblock.VB, int, error) {
	s3cfg := cfg.volumeS3Config(volumeName)

	// Operator-set via [nodes.<node>.ebs] cache_size_mb. Costed per volume:
	// one nbdkit process holds one of these, and there is one per volume.
	defaultCache := (cfg.CacheSizeMB * 1024 * 1024) / int(viperblock.DefaultBlockSize)

	vbconfig := viperblock.VB{
		VolumeName: volumeName,
		VolumeSize: 1, // Workaround, calculated on LoadState()
		BaseDir:    cfg.BaseDir,
		WALBaseDir: cfg.WALBaseDir,
		Cache: viperblock.Cache{
			Config: viperblock.CacheConfig{
				Size: defaultCache,
			},
		},
		VolumeConfig:      viperblock.VolumeConfig{},
		MasterKey:         cfg.masterKey,
		EncryptionEnabled: cfg.masterKey != nil,
	}

	// Checked before the cache sizing below: viperblock.New returns a nil VB
	// alongside its error, so calling SetCacheSize first panics the caller.
	vb, err := viperblock.New(&vbconfig, "s3", s3cfg)
	if err != nil {
		return nil, 0, fmt.Errorf("connect to viperblock store: %w", err)
	}

	// New starts the chunk uploader and WAL syncer, so a failure below must
	// release them: the caller gets no handle to stop them with.
	opened := false
	defer func() {
		if !opened {
			vb.Detach()
		}
	}()

	// Enable 128MB cache for main volumes, disable for efi (small, rarely read)
	// This cacheSize is passed to nbdkit plugin (separate viperblock instance)
	var nbdCacheSize int
	if strings.HasSuffix(volumeName, "-efi") {
		slog.InfoContext(ctx, "Disabling cache for auxiliary volume", "volume", volumeName)
		if err := vb.SetCacheSize(0, 0); err != nil {
			slog.ErrorContext(ctx, "Failed to set cache size", "err", err)
		}
		nbdCacheSize = 0
	} else {
		slog.InfoContext(ctx, "Enabling read cache for main volume", "volume", volumeName, "mb", cfg.CacheSizeMB, "blocks", defaultCache)
		if err := vb.SetCacheSize(defaultCache, 0); err != nil {
			slog.ErrorContext(ctx, "Failed to set cache size", "err", err)
		}
		nbdCacheSize = defaultCache
	}

	// This daemon-side VB tracks state only; the nbdkit plugin process owns
	// the data path and its own uploader. Stop this VB's background uploader
	// so it cannot overwrite the live checkpoint every 30s (AEAD corruption).
	vb.StopChunkUploader()

	if cfg.Debug {
		vb.SetDebug(true)
	}

	if err := vb.Backend.InitCtx(ctx); err != nil {
		return nil, 0, err
	}

	// Retry on transient backend errors so daemon recovery doesn't tip a healthy volume into cleanup.
	if err := loadStateWithRetry(ctx, cfg, vb, volumeName); err != nil {
		return nil, 0, err
	}

	opened = true
	return vb, nbdCacheSize, nil
}

// mountErrRetryable reports whether a mount failure was caused by the
// backing store not yet being ready (a transient state-load gap) rather
// than a permanent condition. Only these sentinels qualify for the
// recovery-relaunch retry in vm.Manager.
//
// ErrLeaseStoreUnavailable belongs here for the same reason the other two do,
// and its absence is what made a routine cluster update destructive: the lease
// is claimed before any state is read, so a node coming up alongside NATS fails
// there first and never reaches the conditions these sentinels describe.
//
// errVolumeLeaseHeld deliberately does not. This classifier drives the restore
// path, where a lease held by another node means that node owns the guest now,
// and retrying would fight the owner rather than wait for one. The recovery
// reconciler wants the opposite and reads that refusal itself.
func mountErrRetryable(err error) bool {
	return errors.Is(err, viperblock.ErrStateNotFound) ||
		errors.Is(err, viperblock.ErrStateBackendUnavailable) ||
		errors.Is(err, ErrLeaseStoreUnavailable)
}

// mountResult is what mountVolume reports to its contract caller.
type mountResult struct {
	URI       string
	Mounted   bool
	Error     string
	Retryable bool
}

// unmountResult is what unmountVolume reports to its contract caller. Reaped
// says a volume with no registry entry still had a live nbdkit, now killed.
type unmountResult struct {
	Mounted  bool
	Error    string
	NotFound bool
	Reaped   bool
}

// mountVolume starts (or fails to start) nbdkit for volumeName and registers
// the result in cfg.MountedVolumes; it does not publish a response, that stays
// with the caller. A non-empty label is the SELinux label of the guest that
// opens the export: the socket carries it before mountVolume returns.
func mountVolume(ctx context.Context, cfg *Config, nc *nats.Conn, volumeName string, readOnly bool, label string) (mountResult, error) {
	// A volume this node already exports must not get a second nbdkit, which
	// is the double-writer hazard the provider boundary exists to prevent: a
	// retried publish racing a fresh one would otherwise start two exports.
	if mv, ok := findMountedVolume(cfg, volumeName); ok {
		// Returning a dead entry's URI makes the volume unstartable forever:
		// every caller waits for a socket nothing will create. The entry is
		// dropped and the volume mounted again once its nbdkit is gone.
		if stale, why := mountEntryIsStale(mv); stale {
			slog.WarnContext(ctx, "ebs.mount: dropping stale mount entry and remounting",
				"volume", volumeName, "uri", mv.NBDURI, "reason", why)
			if err := releaseStaleMount(ctx, cfg, volumeName); err != nil {
				return mountResult{Error: err.Error()}, err
			}
		} else {
			// Access mode is fixed when nbdkit starts, so a remount asking for
			// the other mode cannot be answered with the running export.
			if mv.ReadOnly != readOnly {
				err := fmt.Errorf("volume %s is already mounted read_only=%t on this node: %w", volumeName, mv.ReadOnly, errReadOnlyMismatch)
				return mountResult{Error: err.Error()}, err
			}
			// The guest that opens it now may not be the one it was labelled for.
			if err := selinux.LabelExport(cfg.exportLabeler(), mv.Socket, label); err != nil {
				return mountResult{Error: err.Error()}, err
			}
			slog.InfoContext(ctx, "ebs.mount: already mounted, returning existing export", "volume", volumeName, "uri", mv.NBDURI)
			return mountResult{URI: mv.NBDURI, Mounted: true}, nil
		}
	}

	if cfg.NBDTransport == NBDTransportTCP && label != "" {
		err := fmt.Errorf("volume %s: a TCP export cannot carry an SELinux label; use the socket transport", volumeName)
		return mountResult{Error: err.Error()}, err
	}

	// Clear any receipt left by a previous mount before anything else can
	// return early, so a stale receipt can never survive into this mount.
	clearStaleSealReceipt(cfg.BaseDir, volumeName)

	ctx, mountSpan := otel.Tracer(viperblockdTracerName).Start(ctx, "ebs.mount",
		trace.WithAttributes(attribute.String("volume.id", volumeName)))

	var ebsResponse mountResult
	ebsResponse.Mounted = false
	defer func() { endSpanWithResponseError(mountSpan, ebsResponse.Error) }()

	vb, nbdCacheSize, lease, err := cfg.buildVB(ctx, volumeName)
	if err != nil {
		ebsResponse.Error = err.Error()
		ebsResponse.Retryable = mountErrRetryable(err)
		return ebsResponse, err
	}

	// The lease belongs to the export from here on. Every failure below leaves
	// without one, so it has to go back or the volume stays wedged until it
	// expires.
	mounted := false
	defer func() {
		if !mounted {
			cfg.releaseVolumeLease(ctx, lease)
		}
	}()

	mountSpan.SetAttributes(attribute.Int64("volume.size_bytes", safecast.Uint64ToInt64(vb.GetVolumeSize())))

	// Every launch takes its own epoch, a shared open on this node included:
	// a format-2 volume commits under it, and a format-1 volume converts
	// under it.
	launchEpoch, err := lease.launchEpoch(ctx)
	if err != nil {
		ebsResponse.Error = err.Error()
		ebsResponse.Retryable = true
		return ebsResponse, err
	}

	readCacheDir, readCacheMB := cfg.reserveReadCache(ctx, volumeName, vb.GetVolumeSize(), readOnly)
	defer cfg.releaseReadCache(volumeName)

	useTCP := cfg.NBDTransport == NBDTransportTCP

	var nbdURI string
	var nbdSocket string
	var nbdPort int

	if useTCP {
		// TCP transport - find a free port
		portStr, err := viperblock.FindFreePort()
		if err != nil {
			ebsResponse.Error = err.Error()
			return ebsResponse, err
		}

		// Parse the port from the address
		parts := strings.Split(portStr, ":")
		nbdPort, err = strconv.Atoi(parts[len(parts)-1])
		if err != nil {
			slog.ErrorContext(ctx, "Failed to convert port to int", "err", err)
			ebsResponse.Error = fmt.Sprintf("failed to parse port: %v", err)
			return ebsResponse, err
		}

		nbdURI = nbd.FormatNBDTCPURI("127.0.0.1", nbdPort)
		slog.InfoContext(ctx, "Mounting volume (TCP)", "name", volumeName, "port", nbdPort, "uri", nbdURI)
	} else {
		// Unix socket transport (default) - generate unique socket path
		nbdSocket, err = nbd.GenerateUniqueSocketFile(volumeName)
		if err != nil {
			ebsResponse.Error = err.Error()
			return ebsResponse, err
		}

		nbdURI = nbd.FormatNBDSocketURI(nbdSocket)
		slog.InfoContext(ctx, "Mounting volume (socket)", "name", volumeName, "socket", nbdSocket, "uri", nbdURI)
	}

	// Generate PID file for nbdkit process
	nbdPidFile, err := hostprocess.GeneratePidFile(fmt.Sprintf("nbdkit-vol-%s", volumeName))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to generate nbdkit pid file", "err", err)
		ebsResponse.Error = fmt.Sprintf("failed to generate pid file: %v", err)
		return ebsResponse, err
	}

	nbdConfig := nbd.NBDKitConfig{
		Port:                  nbdPort,
		Socket:                nbdSocket,
		UseTCP:                useTCP,
		PidFile:               nbdPidFile,
		PluginPath:            cfg.PluginPath,
		BaseDir:               cfg.BaseDir,
		Host:                  netaddr.DialTarget(cfg.S3Host),
		FallbackHosts:         cfg.s3FallbackHosts(),
		Verbose:               false,
		Size:                  safecast.Uint64ToInt64(vb.GetVolumeSize()),
		Volume:                volumeName,
		Bucket:                cfg.Bucket,
		Region:                cfg.Region,
		AccessKey:             cfg.AccessKey,
		SecretKey:             cfg.SecretKey,
		CacheSize:             nbdCacheSize,
		ShardWAL:              cfg.ShardWAL,
		GCEnabled:             cfg.GCEnabled,
		CompactMaxBytesPerSec: cfg.CompactMaxBytesPerSec,
		WALBaseDir:            cfg.WALBaseDir,
		ReadCacheDir:          readCacheDir,
		ReadCacheMB:           readCacheMB,
		EncryptionKeyFile:     cfg.EncryptionKeyFile,
		ReadOnly:              readOnly,
		Threads:               cfg.Threads,
		LeaseEpoch:            launchEpoch,
	}

	// Create a unique error channel for this specific mount request
	processChan := make(chan int, 1)
	exitChan := make(chan int, 1)

	// TODO: Improve, use a process manager to track the (multiple) nbdkit process
	go func() {
		slog.Debug("Executing nbdkit")

		cmd, err := nbdConfig.ExecuteWith(cfg.startNbdkit)
		if err != nil {
			slog.Error("Failed to execute nbdkit", "err", err)
			// Signal error (no PID) to parent goroutine
			processChan <- 0
			return
		}

		pid := cmd.Process.Pid
		// Signal successful startup w/ PID
		processChan <- pid

		err = cmd.Wait()

		if err != nil {
			slog.Error("Failed to wait for nbdkit", "err", err)
			exitChan <- 1
			return
		}

		exitCode := cmd.ProcessState.ExitCode()

		exitChan <- exitCode

		slog.Info("NBDKit exited", "code", exitCode)
	}()

	pid := <-processChan

	if pid == 0 {
		ebsResponse.Error = "Failed to start nbdkit"
		return ebsResponse, errors.New(ebsResponse.Error)
	}

	ctx, readySpan := otel.Tracer(viperblockdTracerName).Start(ctx, "ebs.mount.nbdkit_ready")
	readyDeadline := time.Now().Add(nbdkitReadyDeadline)

	network, address := "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nbdPort))
	if nbdSocket != "" {
		network, address = "unix", nbdSocket

		// NBDKit creates the socket with its own umask (typically 0755).
		// The daemon (different user, same group) needs write access to
		// connect, and the file has to exist before it can be chmod'd.
		if err := waitForSocketFile(ctx, nbdSocket, exitChan, readyDeadline); err != nil {
			readySpan.End()
			ebsResponse.Error = err.Error()
			return ebsResponse, err
		}
		if err := os.Chmod(nbdSocket, 0770); err != nil { //nolint:gosec // socket needs group-write for cross-service access
			slog.WarnContext(ctx, "Failed to chmod NBD socket", "socket", nbdSocket, "err", err)
		}
		// Only this process's user owns the socket, so only it can relabel it.
		// An export it cannot label goes through unmount, which keeps the
		// entry and the lease until nbdkit is known to have exited.
		if err := selinux.LabelExport(cfg.exportLabeler(), nbdSocket, label); err != nil {
			readySpan.End()
			cfg.mu.Lock()
			cfg.MountedVolumes = append(cfg.MountedVolumes, MountedVolume{
				Name: volumeName, Socket: nbdSocket, NBDURI: nbdURI, PID: pid, VB: vb, ReadOnly: readOnly, Lease: lease,
			})
			cfg.mu.Unlock()
			mounted = true
			if _, uerr := unmountVolume(ctx, cfg, volumeName); uerr != nil {
				slog.ErrorContext(ctx, "ebs.mount: cannot stop an export that failed its label; it stays registered",
					"volume", volumeName, "err", uerr)
			}
			ebsResponse.Error = err.Error()
			return ebsResponse, err
		}
	}

	if err := waitForNBDDial(ctx, network, address, exitChan, readyDeadline); err != nil {
		readySpan.End()
		ebsResponse.Error = err.Error()
		return ebsResponse, err
	}
	readySpan.End()

	slog.InfoContext(ctx, "NBDKit is accepting connections", "network", network, "address", address)

	ebsResponse.Mounted = true
	ebsResponse.URI = nbdURI

	// Owner-routed subscriptions let snapshot/expand/describe requests reach
	// this node directly while it holds the live engine, instead of the
	// spinifex-workers queue group delivering them to a random node.
	ownerSubs := subscribeOwnerSubjects(ctx, cfg, nc, volumeName)

	cfg.mu.Lock()
	cfg.MountedVolumes = append(cfg.MountedVolumes, MountedVolume{
		Name:        volumeName,
		Port:        nbdPort,
		Socket:      nbdSocket,
		NBDURI:      nbdURI,
		PID:         pid,
		VB:          vb,
		OwnerSubs:   ownerSubs,
		ReadOnly:    readOnly,
		Lease:       lease,
		ReadCacheMB: readCacheMB,
	})
	cfg.mu.Unlock()

	mounted = true
	return ebsResponse, nil
}

// unmountVolume is the seal-decision path behind UnpublishVolume.
//
// A failed seal leaves volumeName in cfg.MountedVolumes (response.Error set,
// response.Mounted stays false but the entry is not removed) so a retry
// re-attempts the seal; a volume with no matching entry gets
// response.NotFound set instead of a bare error, so callers can tell "never
// mounted here" apart from "seal failed".
func unmountVolume(ctx context.Context, cfg *Config, volumeName string) (unmountResult, error) {
	ctx, unmountSpan := otel.Tracer(viperblockdTracerName).Start(ctx, "ebs.unmount",
		trace.WithAttributes(attribute.String("volume.id", volumeName)))

	// Find the volume and extract references while holding the lock,
	// then release before calling VB.Close() (which does heavy S3 I/O).
	var ebsResponse unmountResult
	defer func() { endSpanWithResponseError(unmountSpan, ebsResponse.Error) }()
	var matched MountedVolume
	var matchIdx = -1
	cfg.mu.Lock()
	for i, volume := range cfg.MountedVolumes {
		if volume.Name == volumeName {
			matched = volume
			matchIdx = i
			break
		}
	}
	cfg.mu.Unlock()

	if matchIdx >= 0 {
		ebsResponse = unmountResult{Mounted: false}

		unsubscribeOwnerSubjects(matched.Name, matched.OwnerSubs)

		// Stop background goroutines on the state-tracking VB.
		// Actual I/O is in the nbdkit plugin process; sealVolumeVB below
		// opens a fresh VB and calls Close() for the proper seal.
		if matched.VB != nil {
			matched.VB.Detach()
		}

		// Removing the guest device starts the plugin's own Close, which
		// drains to the backend and leaves a receipt. SIGKILLing into that
		// discards the drain and leaves the WAL for the fallback seal below to
		// replay, which costs far more than the caller's deadline allows.
		hostprocess.TerminateProcess(matched.PID, cfg.exportSealGrace())

		// The seal below rewrites the directory nbdkit writes, so a kill that
		// did not take makes it a concurrent write to that directory. Fail the
		// unmount instead: the entry stays mounted and a retry re-attempts
		// both, which is what a failed seal already does.
		if err := cfg.forceKill(matched.PID); err != nil {
			slog.ErrorContext(ctx, "ebs.unmount: nbdkit did not exit, refusing to seal underneath a live writer",
				"volume", matched.Name, "pid", matched.PID, "err", err)
			ebsResponse.Error = fmt.Sprintf("kill nbdkit for %s: %v", matched.Name, err)
			return ebsResponse, errors.New(ebsResponse.Error)
		}

		// nbdkit is now dead, so no process writes the shared BaseDir: seal
		// the block map to predastore for volumes that hold local state to
		// flush (see volumeNeedsSeal).
		if isAuxVolume(matched.Name) {
			// Auxiliary volumes carry no durable guest data, so there is
			// nothing to seal even when local state is present.
		} else if volumeNeedsSeal(matched.Name, cfg.BaseDir) {
			// Local state survived: the plugin's seal either failed or was
			// cut short, so this fallback is the real seal.
			if err := cfg.seal(ctx, matched.Name); err != nil {
				slog.ErrorContext(ctx, "ebs.unmount: failed to seal volume to predastore", "volume", matched.Name, "err", err)
				ebsResponse.Error = fmt.Sprintf("seal volume: %v", err)
				// The un-uploaded writes are now this node's alone, and the
				// lease saying so dies with the node. Record it durably.
				cfg.markVolumeDirtyAfterFailedSeal(ctx, matched.Name, matched.leaseGeneration(), err.Error())
			} else {
				slog.InfoContext(ctx, "ebs.unmount: volume sealed to predastore", "volume", matched.Name)
				cfg.clearVolumeDirty(ctx, matched.Name, matched.leaseGeneration())
			}
		} else if consumeSealReceipt(cfg.BaseDir, matched.Name) {
			// Healthy path: the plugin sealed to predastore and removed
			// its local state itself, leaving this receipt as proof.
			slog.InfoContext(ctx, "ebs.unmount: volume already sealed by nbdkit plugin", "volume", matched.Name)
			cfg.clearVolumeDirty(ctx, matched.Name, matched.leaseGeneration())
		} else {
			// A durable volume reached unmount with no local WAL and no
			// seal receipt: this node never held its state, so there is
			// nothing to seal. WARN since this can mask a durability gap
			// the seal would otherwise close.
			slog.WarnContext(ctx, "ebs.unmount: no local viperblock state for volume, skipping seal", "volume", matched.Name, "baseDir", cfg.BaseDir)
		}

		// Remove the socket file if using socket transport
		if matched.Socket != "" {
			slog.InfoContext(ctx, "Removing socket file", "socket", matched.Socket)
			if err := os.Remove(matched.Socket); err != nil && !os.IsNotExist(err) {
				slog.ErrorContext(ctx, "Failed to delete nbd socket", "err", err, "socket", matched.Socket)
			}
		}

		// Only drop the volume from MountedVolumes once the seal actually
		// succeeded (or none was needed): a failed seal must leave it
		// mounted so a retry re-attempts sealVolumeVB, rather than a
		// caller seeing "not found" and mistaking a failed seal for a
		// completed one.
		if ebsResponse.Error == "" {
			// The read cache lock spans the removal, so no mount is admitted
			// between the volume leaving MountedVolumes and its cap moving.
			cfg.readCacheMu.Lock()
			cfg.mu.Lock()
			for i, volume := range cfg.MountedVolumes {
				if volume.Name == matched.Name {
					cfg.MountedVolumes = append(cfg.MountedVolumes[:i], cfg.MountedVolumes[i+1:]...)
					break
				}
			}
			cfg.mu.Unlock()
			cfg.noteReadCacheDetachLocked(matched.Name, matched.ReadCacheMB)
			cfg.readCacheMu.Unlock()

			// The export is gone, so the volume may be opened elsewhere. A
			// failed seal keeps the entry, and so keeps the lease, because the
			// retry has to be the only writer too.
			cfg.releaseVolumeLease(ctx, matched.Lease)
		}
	}

	if matchIdx < 0 {
		// No registry entry, but the export can still be live: recovery gives
		// up on a survivor it could not adopt, and nothing else ever reaps it.
		// Unmount is the point the volume is going away, so an nbdkit this
		// daemon owns for this volume is a leak whatever left it behind.
		reaped := reapUnregisteredNbdkit(ctx, cfg, volumeName)

		ebsResponse = unmountResult{
			Error:    fmt.Sprintf("Volume %s not found", volumeName),
			NotFound: true,
			Reaped:   reaped,
		}
	}

	if ebsResponse.Error != "" {
		return ebsResponse, errors.New(ebsResponse.Error)
	}
	return ebsResponse, nil
}

// handlePublishVolume serves ebs.provider.v1.<node>.mount over mountVolume's
// nbdkit mount path. It is node-addressed (subscribed on cfg.NodeName's
// subject), so there is no queue-group fallback to reason about.
func handlePublishVolume(ctx context.Context, cfg *Config, nc *nats.Conn, msg *nats.Msg) {
	var req ebsprovider.PublishVolumeRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.publish: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.PublishVolumeResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		slog.Error("ebs.provider.volume.publish: unsupported schema version", "version", req.SchemaVersion)
		respondProvider(ctx, msg, ebsprovider.PublishVolumeResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	if !validVolumeName(req.VolumeID) {
		respondProvider(ctx, msg, ebsprovider.PublishVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", req.VolumeID)})
		return
	}
	// mountVolume returns a live entry's export, and drops and remounts one
	// whose export has died, so a republish never hands back a dead URI.
	mountResp, err := mountVolume(ctx, cfg, nc, req.VolumeID, req.ReadOnly, req.Label)
	if err != nil {
		respondProvider(ctx, msg, ebsprovider.PublishVolumeResponse{Versioned: v, Error: publishError(req.SchemaVersion, req.VolumeID, err)})
		return
	}

	slog.Info("ebs.provider.volume.publish: published", "volume", req.VolumeID, "node", cfg.NodeName)
	respondPublishedVolume(ctx, msg, req.SchemaVersion, &ebsprovider.PublishedVolume{
		VolumeID: req.VolumeID,
		NodeID:   cfg.NodeName,
		Export:   ebsprovider.NewNBDExport(mountResp.URI),
	})
}

// publishError classifies a failed mount for the contract reply. A lease held
// by another node is the exclusion working, and a backing store that is not
// ready yet is worth retrying, so neither is reported as internal.
func publishError(version uint16, volumeID string, err error) *ebsprovider.ProviderError {
	switch {
	case errors.Is(err, viperblock.ErrStateNotFound):
		return notFoundError("volume %s not found", volumeID)
	case errors.Is(err, errVolumeLeaseHeld) && version >= ebsprovider.HeldElsewhereSchemaVersion:
		return heldElsewhereError("volume %s is held by another node: %v", volumeID, err)
	case errors.Is(err, errVolumeLeaseHeld):
		// Below version 3 the refusal keeps the code v1.23.0 sends.
		return volumeInUseError("volume %s is held by another node: %v", volumeID, err)
	case errors.Is(err, errReadOnlyMismatch):
		return volumeInUseError("%v", err)
	case mountErrRetryable(err), errors.Is(err, ebsprovider.ErrUnavailable):
		return unavailableError("mount volume %s: %v", volumeID, err)
	default:
		slog.Error("ebs.provider.volume.publish: mount failed", "volume", volumeID, "err", err)
		return internalError("mount volume: %v", err)
	}
}

// handleUnpublishVolume serves ebs.provider.v1.<node>.unmount over
// unmountVolume's seal-decision path. A failed seal is reported as an error
// while leaving the volume in cfg.MountedVolumes, never as success.
func handleUnpublishVolume(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.UnpublishVolumeRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		slog.Error("ebs.provider.volume.unpublish: bad request", "err", err)
		respondProvider(ctx, msg, ebsprovider.UnpublishVolumeResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if err := ebsprovider.CheckUnpublishVersion(req); err != nil {
		slog.Error("ebs.provider.volume.unpublish: request refused", "version", req.SchemaVersion, "no_seal", req.NoSeal, "err", err)
		respondProvider(ctx, msg, ebsprovider.UnpublishVolumeResponse{Versioned: v, Error: unpublishRequestError(req.SchemaVersion, err)})
		return
	}
	if !validVolumeName(req.VolumeID) {
		respondProvider(ctx, msg, ebsprovider.UnpublishVolumeResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", req.VolumeID)})
		return
	}

	tornDown, err := unpublishVolume(ctx, cfg, req)
	if err != nil {
		slog.Error("ebs.provider.volume.unpublish: unmount failed", "volume", req.VolumeID, "no_seal", req.NoSeal, "err", err)
		respondProvider(ctx, msg, ebsprovider.UnpublishVolumeResponse{Versioned: v, Error: internalError("unmount volume: %v", err)})
		return
	}

	slog.Info("ebs.provider.volume.unpublish: unpublished", "volume", req.VolumeID, "node", cfg.NodeName, "no_seal", req.NoSeal, "torn_down", tornDown)
	respondProvider(ctx, msg, ebsprovider.UnpublishVolumeResponse{Versioned: v, TornDown: tornDown})
}

// unpublishRequestError classifies a CheckUnpublishVersion refusal.
func unpublishRequestError(version uint16, err error) *ebsprovider.ProviderError {
	if errors.Is(err, ebsprovider.ErrUnsupportedVersion) {
		return unsupportedVersionError(version)
	}
	return invalidArgumentError("%v", err)
}

// unpublishVolume tears down this node's export and reports whether there was
// one, which is only reported from NoSealSchemaVersion on. NoSeal drops it
// unsealed, as an abandon does; otherwise unmountVolume seals it first.
func unpublishVolume(ctx context.Context, cfg *Config, req ebsprovider.UnpublishVolumeRequest) (bool, error) {
	tornDown, err := tearDownPublication(ctx, cfg, req)
	return tornDown && req.SchemaVersion >= ebsprovider.NoSealSchemaVersion, err
}

func tearDownPublication(ctx context.Context, cfg *Config, req ebsprovider.UnpublishVolumeRequest) (bool, error) {
	if req.NoSeal {
		return cfg.abandonVolume(ctx, req.VolumeID, "unpublish with no_seal")
	}
	unmountResp, err := unmountVolume(ctx, cfg, req.VolumeID)
	if err != nil {
		// Nothing mounted here is already the state unpublish asks for. A reaped
		// unregistered export was only signalled, never closed through the
		// registry, so it is no proof of a close.
		if unmountResp.NotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func handleHoldsUnsealedWrites(ctx context.Context, cfg *Config, msg *nats.Msg) {
	var req ebsprovider.HoldsUnsealedWritesRequest
	err := json.Unmarshal(msg.Data, &req)
	v := ebsprovider.ReplyVersioned(req.SchemaVersion)
	if err != nil {
		respondProvider(ctx, msg, ebsprovider.HoldsUnsealedWritesResponse{Versioned: v, Error: badRequestError(err)})
		return
	}
	if !ebsprovider.SupportsSchemaVersion(req.SchemaVersion) {
		respondProvider(ctx, msg, ebsprovider.HoldsUnsealedWritesResponse{Versioned: v, Error: unsupportedVersionError(req.SchemaVersion)})
		return
	}
	for _, volume := range req.VolumeIDs {
		if !validVolumeName(volume) {
			respondProvider(ctx, msg, ebsprovider.HoldsUnsealedWritesResponse{Versioned: v, Error: invalidArgumentError("invalid volume id %q", volume)})
			return
		}
	}

	held, err := cfg.unsealedWritesHeld(ctx, req.VolumeIDs)
	if err != nil {
		slog.Error("ebs.provider.unsealed: could not read dirty markers", "node", cfg.NodeName, "err", err)
		respondProvider(ctx, msg, ebsprovider.HoldsUnsealedWritesResponse{Versioned: v, Error: internalError("read dirty markers: %v", err)})
		return
	}
	respondProvider(ctx, msg, ebsprovider.HoldsUnsealedWritesResponse{Versioned: v, Held: held})
}

// mountEntryIsStale reports whether a MountedVolume describes an export that no
// new client can reach, and why.
//
// Only positive evidence counts: an absent socket or a dead pid. An absent
// socket does not mean the nbdkit has exited, since a client that connected
// before it went keeps writing through it, so releaseStaleMount stops it.
func mountEntryIsStale(mv MountedVolume) (bool, string) {
	if mv.Socket != "" {
		if _, err := os.Stat(mv.Socket); errors.Is(err, os.ErrNotExist) {
			return true, "socket is gone"
		}
	}
	if mv.PID > 0 && !hostprocess.ProcessAlive(mv.PID) {
		return true, "nbdkit process is gone"
	}
	return false, ""
}

// releaseStaleMount drops a dead export's entry and everything it held, so the
// remount that follows starts from the same state a clean unmount would leave.
//
// An nbdkit still running behind a lost socket is a writer, so it goes through
// unmountVolume, which stops it and seals its copy. If it will not stop, the
// entry stays and the error wraps ErrUnavailable: a remount would be a second writer.
func releaseStaleMount(ctx context.Context, cfg *Config, volumeName string) error {
	if mv, ok := findMountedVolume(cfg, volumeName); ok && hostprocess.ProcessAlive(mv.PID) {
		if _, err := unmountVolume(ctx, cfg, volumeName); err != nil {
			return fmt.Errorf("%w: stop nbdkit %d behind the lost socket of %s: %w", ebsprovider.ErrUnavailable, mv.PID, volumeName, err)
		}
		return nil
	}

	cfg.readCacheMu.Lock()
	cfg.mu.Lock()
	var matched MountedVolume
	found := false
	for i, volume := range cfg.MountedVolumes {
		if volume.Name == volumeName {
			matched, found = volume, true
			cfg.MountedVolumes = append(cfg.MountedVolumes[:i], cfg.MountedVolumes[i+1:]...)
			break
		}
	}
	cfg.mu.Unlock()
	if found {
		cfg.noteReadCacheDetachLocked(matched.Name, matched.ReadCacheMB)
	}
	cfg.readCacheMu.Unlock()
	if !found {
		return nil
	}

	for _, sub := range matched.OwnerSubs {
		if sub == nil {
			continue
		}
		if err := sub.Unsubscribe(); err != nil {
			slog.ErrorContext(ctx, "stale mount: unsubscribe owner topic", "volume", volumeName, "err", err)
		}
	}
	if matched.VB != nil {
		matched.VB.Detach()
	}
	if matched.Socket != "" {
		if err := os.Remove(matched.Socket); err != nil && !os.IsNotExist(err) {
			slog.ErrorContext(ctx, "stale mount: remove socket", "volume", volumeName, "socket", matched.Socket, "err", err)
		}
	}
	cfg.releaseVolumeLease(ctx, matched.Lease)
	return nil
}
