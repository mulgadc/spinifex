package qemunbdd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// nbdSharedClients bounds how many simultaneous NBD connections qemu-nbd
// accepts against one export. A volume has exactly one attaching client, so
// this stays at qemu-nbd's own default rather than inviting concurrent writers through the same socket.
const nbdSharedClients = 1

// maxUnixSocketPath is the kernel's sun_path limit for an AF_UNIX address.
// A base directory deep enough to push a socket past it must fail with that
// reason rather than with qemu-nbd's raw exit status.
const maxUnixSocketPath = 108

// capabilities is fixed: this provider offers crash consistent snapshots and
// base:allocation extents but, unlike viperblockd, cannot expand a published
// volume or answer for a volume over an owner subject.
var capabilities = ebsprovider.Capabilities{
	CrashConsistentSnapshot: true,
	OnlineExpansion:         false,
	SparseExtentReporting:   true,
	VolumeSeeding:           true,
	ReadOnlyPublish:         true,
	OwnerRouting:            false,
	VolumeEnumeration:       true,
	SnapshotEnumeration:     true,
	SnapshotCopy:            true,
	// Publication is tracked in this process's own map, so a second publish
	// is refused here and nowhere else. Another node running against the same
	// baseDir would not be seen, which is why this is node and not cluster.
	Exclusion: ebsprovider.ExclusionSemantics{Scope: ebsprovider.ExclusionScopeNode},
}

// volumeMeta carries the request attributes CreateVolume's idempotency check
// needs but a qcow2 file has no field for: a bare image has no notion of
// availability zone or opaque caller parameters. Kept in memory only, so it does not survive a provider restart.
type volumeMeta struct {
	availabilityZone string
	parameters       []byte
}

// snapshotMeta records a snapshot's source volume. CreateSnapshot copies the
// volume file outright rather than leaving a backing-file pointer (the
// snapshot must survive the source volume's deletion), so this is the only place that link is recorded; it is memory-only like volumeMeta.
type snapshotMeta struct {
	sourceVolumeID string
}

// publication is a running qemu-nbd export: its socket, its node, and the PID
// captured from --pid-file so UnpublishVolume can stop it. qemu-nbd forks
// into the background on success (--fork), so this PID is the only handle this process retains on it.
type publication struct {
	nodeID     string
	socketPath string
	pid        int
	readOnly   bool
	// stopping is set while UnpublishVolume waits for the process to exit.
	stopping bool
}

// dead reports positive evidence that the export is no longer serving: its
// qemu-nbd has exited or its socket is gone. Without a PID nothing is known.
// A qemu-nbd whose socket is gone can still be writing for a connected client.
func (p *publication) dead() bool {
	if p.pid <= 0 {
		return false
	}
	if !hostprocess.ProcessAlive(p.pid) {
		return true
	}
	_, err := os.Stat(p.socketPath)
	return errors.Is(err, os.ErrNotExist)
}

// defaultStopWait bounds the wait for a qemu-nbd to exit after SIGTERM
// before a republish over its dead socket is refused.
const defaultStopWait = 10 * time.Second

// Provider is an EBSProvider backed by qcow2 files and qemu-nbd. One volume
// is one qcow2 file; a snapshot is an independent copy, not a chunk
// reference, so DeleteVolume never has to consult a snapshot the way viperblock does.
type Provider struct {
	baseDir string
	run     runner

	// stopWait overrides defaultStopWait. Zero means the default.
	stopWait time.Duration

	mu           sync.Mutex
	published    map[string]*publication
	volumeMeta   map[string]volumeMeta
	snapshotMeta map[string]snapshotMeta
}

var _ ebsprovider.EBSProvider = (*Provider)(nil)

// NewProvider creates a Provider rooted at baseDir, creating its volumes,
// snapshots, sockets and tmp subdirectories if they do not already exist.
func NewProvider(baseDir string) (*Provider, error) {
	return newProvider(baseDir, execRunner{})
}

func newProvider(baseDir string, run runner) (*Provider, error) {
	if baseDir == "" {
		return nil, fmt.Errorf("qemunbdd: base directory is required")
	}
	absBaseDir, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("qemunbdd: resolve base directory: %w", err)
	}
	for _, sub := range []string{"volumes", "snapshots", "sockets", "tmp"} {
		if err := os.MkdirAll(filepath.Join(absBaseDir, sub), 0o750); err != nil {
			return nil, fmt.Errorf("qemunbdd: create %s directory: %w", sub, err)
		}
	}
	return &Provider{
		baseDir:      absBaseDir,
		run:          run,
		published:    make(map[string]*publication),
		volumeMeta:   make(map[string]volumeMeta),
		snapshotMeta: make(map[string]snapshotMeta),
	}, nil
}

func (p *Provider) volumePath(volumeID string) string {
	return filepath.Join(p.baseDir, "volumes", volumeID+".qcow2")
}

func (p *Provider) snapshotPath(snapshotID string) string {
	return filepath.Join(p.baseDir, "snapshots", snapshotID+".qcow2")
}

// partialSnapshotPath is where a snapshot's file is written before it is
// renamed to snapshotPath. It does not end in .qcow2, so no listing, lookup or
// create ever counts it as a snapshot.
func (p *Provider) partialSnapshotPath(snapshotID string) string {
	return filepath.Join(p.baseDir, "snapshots", "."+snapshotID+".qcow2.partial")
}

func (p *Provider) socketPath(volumeID string) string {
	return filepath.Join(p.baseDir, "sockets", volumeID+".sock")
}

func (p *Provider) pidFilePath(volumeID string) string {
	return filepath.Join(p.baseDir, "sockets", volumeID+".pid")
}

func validCapacityRange(cr ebsprovider.CapacityRange) bool {
	return cr.RequiredBytes > 0 && (cr.LimitBytes == 0 || cr.RequiredBytes <= cr.LimitBytes)
}

func (p *Provider) GetCapabilities(_ context.Context, req ebsprovider.GetCapabilitiesRequest) (*ebsprovider.GetCapabilitiesResponse, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	return &ebsprovider.GetCapabilitiesResponse{
		Versioned:        ebsprovider.ReplyVersioned(req.SchemaVersion),
		Capabilities:     capabilities,
		ContractVersions: ebsprovider.SupportedSchemaVersions(),
	}, nil
}

// qemuImgInfo is the subset of `qemu-img info --output=json` this provider
// reads: the image's logical size, and the backing file a CoW clone points
// at, which stands in for a Go-side "created from snapshot X" record.
type qemuImgInfo struct {
	VirtualSize     int64  `json:"virtual-size"`
	BackingFilename string `json:"backing-filename"`
}

// imgInfo reads an image's metadata. --force-share is required because a
// published volume is held under qemu-nbd's write lock, and describing a
// volume must not depend on whether it is currently attached.
func (p *Provider) imgInfo(ctx context.Context, path string) (*qemuImgInfo, error) {
	out, err := p.run.Run(ctx, "qemu-img", "info", "--output=json", "--force-share", path)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	var info qemuImgInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("parse qemu-img info for %s: %w", path, err)
	}
	return &info, nil
}

func (p *Provider) CreateVolume(ctx context.Context, req ebsprovider.CreateVolumeRequest) (*ebsprovider.Volume, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	if req.VolumeID == "" || !validCapacityRange(req.CapacityRange) {
		return nil, fmt.Errorf("%w: invalid volume ID or capacity range", ebsprovider.ErrInvalidArgument)
	}
	if req.SourceSnapshotID != "" && req.SourceSnapshotVolumeID == "" {
		return nil, fmt.Errorf("%w: source_snapshot_volume_id is required with source_snapshot_id", ebsprovider.ErrInvalidArgument)
	}
	if err := ebsprovider.ValidateSeedData(req.SeedData); err != nil {
		return nil, err
	}
	if int64(len(req.SeedData)) > req.CapacityRange.RequiredBytes {
		return nil, fmt.Errorf("%w: seed data is larger than the requested capacity", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	volPath := p.volumePath(req.VolumeID)
	expectedBacking := ""
	if req.SourceSnapshotID != "" {
		expectedBacking = p.snapshotPath(req.SourceSnapshotID)
	}

	if _, err := os.Stat(volPath); err == nil {
		info, err := p.imgInfo(ctx, volPath)
		if err != nil {
			return nil, err
		}
		meta := p.volumeMeta[req.VolumeID]
		if info.VirtualSize != req.CapacityRange.RequiredBytes ||
			meta.availabilityZone != req.AvailabilityZone ||
			info.BackingFilename != expectedBacking ||
			!bytes.Equal(meta.parameters, req.Parameters) {
			return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrAlreadyExists, req.VolumeID)
		}
		return p.buildVolume(req.VolumeID, info.VirtualSize, meta.availabilityZone), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	sizeArg := strconv.FormatInt(req.CapacityRange.RequiredBytes, 10)
	switch {
	case req.SourceSnapshotID != "":
		snapPath := p.snapshotPath(req.SourceSnapshotID)
		snapInfo, err := p.statSnapshot(ctx, snapPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: snapshot %s", ebsprovider.ErrNotFound, req.SourceSnapshotID)
			}
			return nil, err
		}
		if req.CapacityRange.RequiredBytes < snapInfo.VirtualSize {
			return nil, fmt.Errorf("%w: requested capacity is smaller than snapshot %s", ebsprovider.ErrInvalidArgument, req.SourceSnapshotID)
		}
		// Only refuse an origin we can disprove: a snapshot file left by an
		// earlier process has no snapshotMeta entry, so its origin is unknown
		// rather than mismatched.
		if snapMeta, ok := p.snapshotMeta[req.SourceSnapshotID]; ok && snapMeta.sourceVolumeID != req.SourceSnapshotVolumeID {
			return nil, fmt.Errorf("%w: snapshot %s was taken from volume %q, not %q",
				ebsprovider.ErrInvalidArgument, req.SourceSnapshotID, snapMeta.sourceVolumeID, req.SourceSnapshotVolumeID)
		}
		if _, err := p.run.Run(ctx, "qemu-img", "create", "-f", "qcow2", "-b", snapPath, "-F", "qcow2", volPath, sizeArg); err != nil {
			return nil, fmt.Errorf("create volume %s from snapshot %s: %w", req.VolumeID, req.SourceSnapshotID, err)
		}

	default:
		if _, err := p.run.Run(ctx, "qemu-img", "create", "-f", "qcow2", volPath, sizeArg); err != nil {
			return nil, fmt.Errorf("create volume %s: %w", req.VolumeID, err)
		}
	}

	if err := p.writeSeed(ctx, volPath, req.SeedData); err != nil {
		_ = os.Remove(volPath)
		return nil, err
	}

	p.volumeMeta[req.VolumeID] = volumeMeta{availabilityZone: req.AvailabilityZone, parameters: bytes.Clone(req.Parameters)}
	return p.buildVolume(req.VolumeID, req.CapacityRange.RequiredBytes, req.AvailabilityZone), nil
}

// statSnapshot resolves os.ErrNotExist through os.Stat before shelling out,
// so a missing source snapshot is reported without invoking qemu-img on a
// path that cannot exist.
func (p *Provider) statSnapshot(ctx context.Context, snapPath string) (*qemuImgInfo, error) {
	if _, err := os.Stat(snapPath); err != nil {
		return nil, err
	}
	return p.imgInfo(ctx, snapPath)
}

// writeSeed stages SeedData to a temporary file and writes it at offset 0
// with qemu-io. qemu-img has no operation for arbitrary byte writes, and
// qemu-io's write command reads its buffer from a file (-s), not an inline argument, so the bytes must round-trip through disk first.
func (p *Provider) writeSeed(ctx context.Context, volPath string, seed []byte) error {
	if len(seed) == 0 {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Join(p.baseDir, "tmp"), "seed-*.bin")
	if err != nil {
		return fmt.Errorf("stage seed data: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(seed); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("stage seed data: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("stage seed data: %w", err)
	}
	writeCmd := fmt.Sprintf("write -s %s 0 %d", tmpPath, len(seed))
	if _, err := p.run.Run(ctx, "qemu-io", "-f", "qcow2", "-c", writeCmd, volPath); err != nil {
		return fmt.Errorf("write seed data: %w", err)
	}
	return nil
}

// buildVolume must be called with p.mu held: it consults the published map.
func (p *Provider) buildVolume(volumeID string, size int64, az string) *ebsprovider.Volume {
	state := ebsprovider.VolumeStateAvailable
	if _, ok := p.published[volumeID]; ok {
		state = ebsprovider.VolumeStateInUse
	}
	return &ebsprovider.Volume{
		ID:               volumeID,
		CapacityBytes:    size,
		State:            state,
		Handle:           p.volumePath(volumeID),
		AvailabilityZone: az,
	}
}

func (p *Provider) GetVolume(ctx context.Context, req ebsprovider.GetVolumeRequest) (*ebsprovider.Volume, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	if req.VolumeID == "" {
		return nil, fmt.Errorf("%w: volume ID is required", ebsprovider.ErrInvalidArgument)
	}
	volPath := p.volumePath(req.VolumeID)
	if _, err := os.Stat(volPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
		}
		return nil, err
	}
	if req.Handle != "" && req.Handle != volPath {
		return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
	}
	info, err := p.imgInfo(ctx, volPath)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	meta := p.volumeMeta[req.VolumeID]
	return p.buildVolume(req.VolumeID, info.VirtualSize, meta.availabilityZone), nil
}

// ListVolumes reads the volumes directory rather than the in-memory maps.
// The qcow2 files are what actually exists: volumeMeta does not survive a
// restart, and a volume the provider has forgotten is exactly what a caller
// enumerating is looking for.
func (p *Provider) ListVolumes(_ context.Context, req ebsprovider.ListVolumesRequest) (*ebsprovider.ListVolumesResponse, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(p.baseDir, "volumes"))
	if err != nil {
		return nil, fmt.Errorf("qemunbdd: read volumes directory: %w", err)
	}

	response := &ebsprovider.ListVolumesResponse{Versioned: ebsprovider.ReplyVersioned(req.SchemaVersion)}
	response.Volumes, response.NextToken = ebsprovider.Page(qcow2IDs(entries), req.StartingToken, int(req.PageSize()),
		func(id string) ebsprovider.VolumeRef {
			return ebsprovider.VolumeRef{ID: id, Handle: p.volumePath(id)}
		})
	return response, nil
}

// qcow2IDs returns the sorted resource IDs backing a directory of qcow2 files.
// Sorted on the trimmed ID rather than the filename: trimming ".qcow2" can
// reorder entries, since '-' sorts before '.'.
func qcow2IDs(entries []os.DirEntry) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".qcow2")
		if entry.IsDir() || id == entry.Name() {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (p *Provider) ExpandVolume(ctx context.Context, req ebsprovider.ExpandVolumeRequest) (*ebsprovider.Volume, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	if req.VolumeID == "" || !validCapacityRange(req.CapacityRange) {
		return nil, fmt.Errorf("%w: invalid volume ID or capacity range", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	volPath := p.volumePath(req.VolumeID)
	if _, err := os.Stat(volPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
		}
		return nil, err
	}
	if req.Handle != "" && req.Handle != volPath {
		return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
	}
	info, err := p.imgInfo(ctx, volPath)
	if err != nil {
		return nil, err
	}
	if req.CapacityRange.RequiredBytes < info.VirtualSize {
		return nil, fmt.Errorf("%w: volume expansion is grow-only", ebsprovider.ErrInvalidArgument)
	}
	// providers/ebs/errors.go has no failed-precondition sentinel, so a
	// published volume this provider cannot expand online is reported as
	// ErrVolumeInUse, matching memory.go's identical refusal.
	if _, published := p.published[req.VolumeID]; published && req.CapacityRange.RequiredBytes > info.VirtualSize {
		return nil, fmt.Errorf("%w: provider does not support online expansion", ebsprovider.ErrVolumeInUse)
	}
	if req.CapacityRange.RequiredBytes != info.VirtualSize {
		if _, err := p.run.Run(ctx, "qemu-img", "resize", volPath, strconv.FormatInt(req.CapacityRange.RequiredBytes, 10)); err != nil {
			return nil, fmt.Errorf("expand volume %s: %w", req.VolumeID, err)
		}
	}
	meta := p.volumeMeta[req.VolumeID]
	return p.buildVolume(req.VolumeID, req.CapacityRange.RequiredBytes, meta.availabilityZone), nil
}

func (p *Provider) DeleteVolume(_ context.Context, req ebsprovider.DeleteVolumeRequest) error {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return err
	}
	if req.VolumeID == "" {
		return fmt.Errorf("%w: volume ID is required", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	volPath := p.volumePath(req.VolumeID)
	if _, err := os.Stat(volPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if req.Handle != "" && req.Handle != volPath {
		return nil
	}
	if _, published := p.published[req.VolumeID]; published {
		return fmt.Errorf("%w: volume %s", ebsprovider.ErrVolumeInUse, req.VolumeID)
	}
	if err := os.Remove(volPath); err != nil {
		return fmt.Errorf("delete volume %s: %w", req.VolumeID, err)
	}
	delete(p.volumeMeta, req.VolumeID)
	return nil
}

func (p *Provider) buildSnapshot(ctx context.Context, snapshotID, sourceVolumeID, path string) (*ebsprovider.Snapshot, error) {
	info, err := p.imgInfo(ctx, path)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat snapshot %s: %w", snapshotID, err)
	}
	return &ebsprovider.Snapshot{
		ID:             snapshotID,
		SourceVolumeID: sourceVolumeID,
		SizeBytes:      info.VirtualSize,
		CreatedAt:      fi.ModTime().UTC(),
		State:          ebsprovider.SnapshotStateCompleted,
		Handle:         path,
	}, nil
}

func (p *Provider) CreateSnapshot(ctx context.Context, req ebsprovider.CreateSnapshotRequest) (*ebsprovider.Snapshot, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	if req.SnapshotID == "" || req.VolumeID == "" {
		return nil, fmt.Errorf("%w: snapshot and volume IDs are required", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	snapPath := p.snapshotPath(req.SnapshotID)
	if meta, ok := p.snapshotMeta[req.SnapshotID]; ok {
		if meta.sourceVolumeID != req.VolumeID {
			return nil, fmt.Errorf("%w: snapshot %s", ebsprovider.ErrAlreadyExists, req.SnapshotID)
		}
		return p.buildSnapshot(ctx, req.SnapshotID, meta.sourceVolumeID, snapPath)
	}
	// The provider restarted since it took this snapshot, so its source is
	// unknown; the control plane mints each ID once, so this is a repeat.
	if _, err := os.Stat(snapPath); err == nil {
		return p.buildSnapshot(ctx, req.SnapshotID, "", snapPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	volPath := p.volumePath(req.VolumeID)
	if _, err := os.Stat(volPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
		}
		return nil, err
	}
	if req.VolumeHandle != "" && req.VolumeHandle != volPath {
		return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
	}

	// qemu-nbd holds a published volume's file locked and keeps writing it, so
	// no copy of it is point-in-time. The volume must be unpublished first.
	if pub, ok := p.published[req.VolumeID]; ok && !pub.dead() {
		return nil, fmt.Errorf("%w: volume %s is published, so it cannot be snapshotted until it is unpublished", ebsprovider.ErrVolumeInUse, req.VolumeID)
	}
	if err := p.writeSnapshotFile(req.SnapshotID, func(partial string) error {
		_, err := p.run.Run(ctx, "qemu-img", "convert", "-O", "qcow2", volPath, partial)
		return err
	}); err != nil {
		return nil, fmt.Errorf("create snapshot %s: %w", req.SnapshotID, err)
	}
	p.snapshotMeta[req.SnapshotID] = snapshotMeta{sourceVolumeID: req.VolumeID}
	return p.buildSnapshot(ctx, req.SnapshotID, req.VolumeID, snapPath)
}

// ListSnapshots walks the snapshots directory rather than snapshotMeta, so a
// snapshot that outlived the process still appears. Its SourceVolumeID comes
// back empty in that case: the link was only ever in memory.
func (p *Provider) ListSnapshots(_ context.Context, req ebsprovider.ListSnapshotsRequest) (*ebsprovider.ListSnapshotsResponse, error) {
	if err := ebsprovider.CheckListSnapshotsVersion(req); err != nil {
		return nil, err
	}
	if req.SnapshotID != "" {
		return p.filteredSnapshot(req)
	}
	entries, err := os.ReadDir(filepath.Join(p.baseDir, "snapshots"))
	if err != nil {
		return nil, fmt.Errorf("qemunbdd: read snapshots directory: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	response := &ebsprovider.ListSnapshotsResponse{Versioned: ebsprovider.ReplyVersioned(req.SchemaVersion)}
	response.Snapshots, response.NextToken = ebsprovider.Page(qcow2IDs(entries), req.StartingToken, int(req.PageSize()),
		func(id string) ebsprovider.SnapshotRef {
			return p.snapshotRef(req.SchemaVersion, id)
		})
	return response, nil
}

// filteredSnapshot answers a ListSnapshots filtered on one ID from its file. An
// ID that is not a single path element names no file this provider wrote.
func (p *Provider) filteredSnapshot(req ebsprovider.ListSnapshotsRequest) (*ebsprovider.ListSnapshotsResponse, error) {
	if filepath.Base(req.SnapshotID) != req.SnapshotID {
		return ebsprovider.FilteredSnapshots(req, nil), nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := os.Stat(p.snapshotPath(req.SnapshotID)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ebsprovider.FilteredSnapshots(req, nil), nil
		}
		return nil, fmt.Errorf("qemunbdd: stat snapshot %s: %w", req.SnapshotID, err)
	}
	ref := p.snapshotRef(req.SchemaVersion, req.SnapshotID)
	return ebsprovider.FilteredSnapshots(req, &ref), nil
}

// snapshotRef is snapshotID as a ref in a reply at version. Every snapshot is
// completed, because CreateSnapshot copies it before answering. The caller
// holds p.mu.
func (p *Provider) snapshotRef(version uint16, snapshotID string) ebsprovider.SnapshotRef {
	return ebsprovider.SnapshotRef{
		ID:             snapshotID,
		SourceVolumeID: p.snapshotMeta[snapshotID].sourceVolumeID,
		Handle:         p.snapshotPath(snapshotID),
		State:          ebsprovider.RefState(version, ebsprovider.SnapshotStateCompleted),
	}
}

// snapshotInUse reports whether any volume file still points at snapPath as
// its qcow2 backing file, the same relationship CreateVolume establishes for
// a SourceSnapshotID clone.
func (p *Provider) snapshotInUse(ctx context.Context, snapPath string) (bool, error) {
	volumesDir := filepath.Join(p.baseDir, "volumes")
	entries, err := os.ReadDir(volumesDir)
	if err != nil {
		return false, fmt.Errorf("list volumes: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := p.imgInfo(ctx, filepath.Join(volumesDir, entry.Name()))
		if err != nil {
			return false, err
		}
		if info.BackingFilename == snapPath {
			return true, nil
		}
	}
	return false, nil
}

func (p *Provider) DeleteSnapshot(ctx context.Context, req ebsprovider.DeleteSnapshotRequest) error {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return err
	}
	if req.SnapshotID == "" {
		return fmt.Errorf("%w: snapshot ID is required", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	snapPath := p.snapshotPath(req.SnapshotID)
	if _, err := os.Stat(snapPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if req.Handle != "" && req.Handle != snapPath {
		return nil
	}
	inUse, err := p.snapshotInUse(ctx, snapPath)
	if err != nil {
		return err
	}
	if inUse {
		// Same sentinel-substitution as ExpandVolume/DeleteVolume: no
		// failed-precondition error exists, so a snapshot a volume still
		// backs onto is reported as ErrVolumeInUse.
		return fmt.Errorf("%w: snapshot %s is a backing file for another volume", ebsprovider.ErrVolumeInUse, req.SnapshotID)
	}
	if err := os.Remove(snapPath); err != nil {
		return fmt.Errorf("delete snapshot %s: %w", req.SnapshotID, err)
	}
	delete(p.snapshotMeta, req.SnapshotID)
	return nil
}

func (p *Provider) CopySnapshot(ctx context.Context, req ebsprovider.CopySnapshotRequest) (*ebsprovider.Snapshot, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	if req.SourceSnapshotID == "" || req.DestinationSnapshotID == "" || req.VolumeID == "" {
		return nil, fmt.Errorf("%w: source snapshot, destination snapshot, and volume IDs are required", ebsprovider.ErrInvalidArgument)
	}
	if req.SourceSnapshotID == req.DestinationSnapshotID {
		return nil, fmt.Errorf("%w: destination snapshot must differ from the source", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	srcMeta, ok := p.snapshotMeta[req.SourceSnapshotID]
	if !ok {
		return nil, fmt.Errorf("%w: snapshot %s", ebsprovider.ErrNotFound, req.SourceSnapshotID)
	}
	if srcMeta.sourceVolumeID != req.VolumeID {
		return nil, fmt.Errorf("%w: snapshot %s belongs to volume %s, not %s", ebsprovider.ErrInvalidArgument, req.SourceSnapshotID, srcMeta.sourceVolumeID, req.VolumeID)
	}
	dstPath := p.snapshotPath(req.DestinationSnapshotID)
	if _, ok := p.snapshotMeta[req.DestinationSnapshotID]; ok {
		return nil, fmt.Errorf("%w: snapshot %s", ebsprovider.ErrAlreadyExists, req.DestinationSnapshotID)
	}
	// A stray file with no metadata entry is the same restart-orphan case
	// CreateSnapshot refuses: without provenance it cannot be told apart
	// from a legitimate destination, so it is treated as already existing.
	if _, err := os.Stat(dstPath); err == nil {
		return nil, fmt.Errorf("%w: snapshot %s", ebsprovider.ErrAlreadyExists, req.DestinationSnapshotID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	srcPath := p.snapshotPath(req.SourceSnapshotID)
	if err := p.writeSnapshotFile(req.DestinationSnapshotID, func(partial string) error {
		return copyFile(srcPath, partial)
	}); err != nil {
		return nil, fmt.Errorf("copy snapshot %s to %s: %w", req.SourceSnapshotID, req.DestinationSnapshotID, err)
	}
	p.snapshotMeta[req.DestinationSnapshotID] = snapshotMeta{sourceVolumeID: req.VolumeID}
	return p.buildSnapshot(ctx, req.DestinationSnapshotID, req.VolumeID, dstPath)
}

// writeSnapshotFile has write fill the snapshot's partial file, then syncs it
// and renames it to the snapshot's name, so an interrupted write never leaves a
// file there. A partial file an earlier interrupted write left is replaced.
func (p *Provider) writeSnapshotFile(snapshotID string, write func(partial string) error) error {
	partial := p.partialSnapshotPath(snapshotID)
	if err := removeIfExists(partial); err != nil {
		return fmt.Errorf("remove partial snapshot file: %w", err)
	}
	if err := write(partial); err != nil {
		return errors.Join(err, removeIfExists(partial))
	}
	if err := syncPath(partial); err != nil {
		return errors.Join(fmt.Errorf("sync partial snapshot file: %w", err), removeIfExists(partial))
	}
	final := p.snapshotPath(snapshotID)
	if err := os.Rename(partial, final); err != nil {
		return errors.Join(fmt.Errorf("publish snapshot file: %w", err), removeIfExists(partial))
	}
	// Without the directory's sync the rename may not survive a crash, so the
	// snapshot is not reported until it has; a failure unpublishes it.
	if err := syncPath(filepath.Dir(final)); err != nil {
		return errors.Join(fmt.Errorf("sync snapshots directory: %w", err), removeIfExists(final))
	}
	return nil
}

// syncPath flushes a file's or a directory's contents to stable storage.
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// copyFile duplicates a snapshot file directly: CopySnapshot's job is to
// produce a second, independent file, not a CoW clone, so this is plain
// filesystem I/O and never touches the runner.
func copyFile(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer dst.Close()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	return dst.Close()
}

func (p *Provider) PublishVolume(ctx context.Context, req ebsprovider.PublishVolumeRequest) (*ebsprovider.PublishedVolume, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	if req.VolumeID == "" || req.NodeID == "" {
		return nil, fmt.Errorf("%w: volume and node IDs are required", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	volPath := p.volumePath(req.VolumeID)
	if _, err := os.Stat(volPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
		}
		return nil, err
	}
	if req.Handle != "" && req.Handle != volPath {
		return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
	}
	if pub, ok := p.published[req.VolumeID]; ok {
		if pub.nodeID != req.NodeID {
			return nil, fmt.Errorf("%w: volume %s is published to %s", ebsprovider.HeldElsewhereError(req.SchemaVersion), req.VolumeID, pub.nodeID)
		}
		if pub.stopping {
			return nil, fmt.Errorf("%w: volume %s: its export is stopping", ebsprovider.ErrUnavailable, req.VolumeID)
		}
		// A dead export's entry is dropped and the volume exported again, so
		// a republish after a crash never returns a socket nothing serves.
		if pub.dead() {
			if err := p.stopOrphanedExport(pub); err != nil {
				return nil, fmt.Errorf("%w: volume %s: %w", ebsprovider.ErrUnavailable, req.VolumeID, err)
			}
			delete(p.published, req.VolumeID)
		} else {
			if pub.readOnly != req.ReadOnly {
				return nil, fmt.Errorf("%w: volume %s is already published read_only=%t", ebsprovider.ErrVolumeInUse, req.VolumeID, pub.readOnly)
			}
			return &ebsprovider.PublishedVolume{VolumeID: req.VolumeID, NodeID: pub.nodeID, Export: ebsprovider.NewNBDExport(nbd.FormatNBDSocketURI(pub.socketPath))}, nil
		}
	}

	sockPath := p.socketPath(req.VolumeID)
	if len(sockPath) >= maxUnixSocketPath {
		return nil, fmt.Errorf("%w: socket path %s is %d bytes, over the %d-byte kernel limit",
			ebsprovider.ErrInvalidArgument, sockPath, len(sockPath), maxUnixSocketPath)
	}
	pidPath := p.pidFilePath(req.VolumeID)
	_ = os.Remove(sockPath)
	_ = os.Remove(pidPath)

	args := []string{
		"--socket", sockPath,
		"--format", "qcow2",
		"--persistent",
		"--shared=" + strconv.Itoa(nbdSharedClients),
		"--fork",
		"--pid-file", pidPath,
	}
	if req.ReadOnly {
		args = append(args, "-r")
	}
	args = append(args, volPath)
	if _, err := p.run.Run(ctx, "qemu-nbd", args...); err != nil {
		return nil, fmt.Errorf("publish volume %s: %w", req.VolumeID, err)
	}

	pid := readPID(pidPath)
	p.published[req.VolumeID] = &publication{nodeID: req.NodeID, socketPath: sockPath, pid: pid, readOnly: req.ReadOnly}
	return &ebsprovider.PublishedVolume{VolumeID: req.VolumeID, NodeID: req.NodeID, Export: ebsprovider.NewNBDExport(nbd.FormatNBDSocketURI(sockPath))}, nil
}

// stopOrphanedExport stops a dead entry's qemu-nbd if it is still running,
// since a connected client keeps writing through it and a second export would
// make two writers. It stops it as UnpublishVolume does, with SIGTERM.
func (p *Provider) stopOrphanedExport(pub *publication) error {
	if !hostprocess.ProcessAlive(pub.pid) {
		return nil
	}
	if !hostprocess.TerminateProcess(pub.pid, p.stopWaitOrDefault()) {
		return fmt.Errorf("qemu-nbd %d lost its socket and did not exit", pub.pid)
	}
	return nil
}

func (p *Provider) stopWaitOrDefault() time.Duration {
	if p.stopWait == 0 {
		return defaultStopWait
	}
	return p.stopWait
}

// readPID best-effort reads the PID qemu-nbd's --fork wrote to pidPath. A
// missing or unparsable file (as in tests, where no real qemu-nbd runs)
// yields 0, meaning UnpublishVolume will skip signaling a process.
func readPID(pidPath string) int {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(string(bytes.TrimSpace(data)))
	if err != nil {
		return 0
	}
	return pid
}

// UnpublishVolume honours NoSeal trivially: qemu-nbd writes straight to the
// volume's qcow2 file, so there is no separate copy to seal or to drop. It
// reports TornDown only after qemu-nbd exits, and keeps a survivor's entry.
func (p *Provider) UnpublishVolume(_ context.Context, req ebsprovider.UnpublishVolumeRequest) (*ebsprovider.UnpublishedVolume, error) {
	if err := ebsprovider.CheckUnpublishVersion(req); err != nil {
		return nil, err
	}
	if req.VolumeID == "" || req.NodeID == "" {
		return nil, fmt.Errorf("%w: volume and node IDs are required", ebsprovider.ErrInvalidArgument)
	}

	p.mu.Lock()
	result := &ebsprovider.UnpublishedVolume{}
	pub, ok := p.published[req.VolumeID]
	if !ok || pub.nodeID != req.NodeID {
		p.mu.Unlock()
		return result, nil
	}
	if pub.stopping {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: volume %s: qemu-nbd %d is stopping", ebsprovider.ErrUnavailable, req.VolumeID, pub.pid)
	}
	pub.stopping = true
	p.mu.Unlock()

	// The wait runs without the lock; the stopping mark holds off a republish.
	stopped := pub.pid <= 0 || hostprocess.TerminateProcess(pub.pid, p.stopWaitOrDefault())

	p.mu.Lock()
	defer p.mu.Unlock()
	pub.stopping = false
	if !stopped {
		return nil, fmt.Errorf("%w: volume %s: qemu-nbd %d did not exit", ebsprovider.ErrUnavailable, req.VolumeID, pub.pid)
	}
	if p.published[req.VolumeID] == pub {
		_ = os.Remove(pub.socketPath)
		_ = os.Remove(p.pidFilePath(req.VolumeID))
		delete(p.published, req.VolumeID)
	}
	result.TornDown = req.SchemaVersion >= ebsprovider.NoSealSchemaVersion
	return result, nil
}

// HoldsUnsealedWrites answers that none are held: the qcow2 file qemu-nbd
// writes is the backend, so no write is held anywhere it does not already have.
func (p *Provider) HoldsUnsealedWrites(_ context.Context, nodeID string, volumeIDs []string) ([]string, error) {
	if nodeID == "" {
		return nil, fmt.Errorf("%w: node ID is required", ebsprovider.ErrInvalidArgument)
	}
	if slices.Contains(volumeIDs, "") {
		return nil, fmt.Errorf("%w: empty volume ID", ebsprovider.ErrInvalidArgument)
	}
	return nil, nil
}
