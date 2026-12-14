package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	ec2placementgroup "github.com/mulgadc/spinifex/spinifex/domains/ec2/placementgroup"
	ec2volume "github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/dhcp"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// stateStoreAdapter satisfies vm.StateStore by delegating to JetStreamManager.
// Tolerates nil JetStreamManager during early boot. The running set is the one
// exception: it goes through the daemon's persist path so that the local file,
// not just KV, sees every change the vm package makes.
type stateStoreAdapter struct {
	js      *JetStreamManager
	persist func(nodeID string, view func(func(map[string]*vm.VM))) error
}

var _ vm.StateStore = (*stateStoreAdapter)(nil)

func newStateStoreAdapter(js *JetStreamManager, persist func(string, func(func(map[string]*vm.VM))) error) *stateStoreAdapter {
	return &stateStoreAdapter{js: js, persist: persist}
}

func (a *stateStoreAdapter) SaveRunningState(nodeID string, view func(func(map[string]*vm.VM))) error {
	return a.persist(nodeID, view)
}

func (a *stateStoreAdapter) LoadRunningState(nodeID string) (map[string]*vm.VM, bool, error) {
	return a.js.LoadState(nodeID)
}

func (a *stateStoreAdapter) WriteStoppedInstance(id string, v *vm.VM) error {
	return a.js.WriteStoppedInstance(id, v)
}

func (a *stateStoreAdapter) LoadStoppedInstance(id string) (*vm.VM, error) {
	return a.js.LoadStoppedInstance(id)
}

func (a *stateStoreAdapter) DeleteStoppedInstance(id string) error {
	return a.js.DeleteStoppedInstance(id)
}

func (a *stateStoreAdapter) UpdateStoppedInstance(id string, mutate func(*vm.VM)) (*vm.VM, error) {
	return a.js.UpdateStoppedInstance(id, mutate)
}

func (a *stateStoreAdapter) ClaimStoppedInstance(id string) (*vm.VM, error) {
	return a.js.ClaimStoppedInstance(id)
}

func (a *stateStoreAdapter) ListStoppedInstances() ([]*vm.VM, error) {
	return a.js.ListStoppedInstances()
}

func (a *stateStoreAdapter) WriteTerminatedInstance(id string, v *vm.VM) error {
	return a.js.WriteTerminatedInstance(id, v)
}

func (a *stateStoreAdapter) UpdateTerminatedInstance(id string, mutate func(*vm.VM)) (*vm.VM, error) {
	return a.js.UpdateTerminatedInstance(id, mutate)
}

func (a *stateStoreAdapter) ListTerminatedInstances() ([]*vm.VM, error) {
	return a.js.ListTerminatedInstances()
}

func (a *stateStoreAdapter) DeleteTerminatedInstance(id string) error {
	return a.js.DeleteTerminatedInstance(id)
}

// volumeMounterAdapter satisfies vm.VolumeMounter over the EBS contract's
// PublishVolume and UnpublishVolume, sent at the cluster's one contract
// version to this node's provider.
type volumeMounterAdapter struct {
	node     string
	provider mounterProvider
	// vms is the manager whose lock guards the VM records Mount writes.
	vms *vm.Manager
	// abandonTimeout bounds each no-seal unpublish Abandon sends.
	abandonTimeout time.Duration
	// volumes serialises every publish and unpublish of a volume on this
	// node with the unpublish obligation reaper.
	volumes volumeLocks
}

// volumeLocks is a lock per volume, and the time this process last published
// each volume it has not unpublished since. A publish never waits behind a
// seal: it refuses while one holds the lock, and a waiting seal yields to it.
type volumeLocks struct {
	mu    sync.Mutex
	locks map[string]*volumeLock
}

// volumeLock is guarded by volumeLocks.mu.
type volumeLock struct {
	wake        *sync.Cond
	held        bool
	waiting     int
	publishes   int // waiting publishes, which every waiting seal lets go first
	publishedAt time.Time
	// sealing is set while the holder seals the volume.
	sealing bool
}

// acquireMode says what acquire does when the lock is wanted elsewhere.
type acquireMode int

const (
	// acquireWait blocks behind any holder. Abandon uses it: it never seals.
	acquireWait acquireMode = iota
	// acquirePublish refuses while a seal holds the lock, and otherwise waits
	// only for holders that do not seal.
	acquirePublish
	// acquireSeal waits for the holder and for every waiting publish, then
	// holds the lock sealing.
	acquireSeal
	// acquireIdle takes the lock sealing only when nobody holds or awaits it.
	// The obligation reaper uses it.
	acquireIdle
)

// acquire returns volumeID's lock entry, held, or false when mode refuses to
// wait for the holder.
func (l *volumeLocks) acquire(volumeID string, mode acquireMode) (*volumeLock, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = make(map[string]*volumeLock)
	}
	entry, ok := l.locks[volumeID]
	if !ok {
		entry = &volumeLock{wake: sync.NewCond(&l.mu)}
		l.locks[volumeID] = entry
	}
	switch mode {
	case acquireIdle:
		if entry.held || entry.waiting > 0 {
			return nil, false
		}
	case acquirePublish:
		if entry.sealing {
			return nil, false
		}
		entry.publishes++
		entry.wait(func() bool { return entry.held })
		entry.publishes--
	case acquireSeal:
		entry.wait(func() bool { return entry.held || entry.publishes > 0 })
	default:
		entry.wait(func() bool { return entry.held })
	}
	entry.held = true
	entry.sealing = mode == acquireSeal || mode == acquireIdle
	return entry, true
}

// wait blocks while busy reports true. The caller holds volumeLocks.mu.
func (e *volumeLock) wait(busy func() bool) {
	e.waiting++
	for busy() {
		e.wake.Wait()
	}
	e.waiting--
}

// release gives the lock up. An entry nobody holds or awaits and that records
// no publish is forgotten.
func (l *volumeLocks) release(volumeID string, entry *volumeLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry.held = false
	entry.sealing = false
	entry.wake.Broadcast()
	if entry.waiting == 0 && entry.publishedAt.IsZero() {
		delete(l.locks, volumeID)
	}
}

// withVolume runs fn holding volumeID's lock in mode.
func (a *volumeMounterAdapter) withVolume(volumeID string, mode acquireMode, fn func(*volumeLock) error) error {
	entry, _ := a.volumes.acquire(volumeID, mode)
	defer a.volumes.release(volumeID, entry)
	return fn(entry)
}

// recordPublished stamps a publish that may have exported the volume, and
// clears the stamp once an unpublish has torn it down. The caller holds the lock.
func (a *volumeMounterAdapter) recordPublished(entry *volumeLock, at time.Time) {
	a.volumes.mu.Lock()
	entry.publishedAt = at
	a.volumes.mu.Unlock()
}

// mounterProvider is the part of the EBS contract the mounter drives.
type mounterProvider interface {
	PublishVolume(context.Context, ebsprovider.PublishVolumeRequest) (*ebsprovider.PublishedVolume, error)
	UnpublishVolume(context.Context, ebsprovider.UnpublishVolumeRequest) (*ebsprovider.UnpublishedVolume, error)
}

var _ mounterProvider = (*ebsprovider.NATSProvider)(nil)

var _ vm.VolumeMounter = (*volumeMounterAdapter)(nil)

func newVolumeMounterAdapter(provider mounterProvider, node string, vms *vm.Manager) *volumeMounterAdapter {
	return &volumeMounterAdapter{
		node:           node,
		provider:       provider,
		vms:            vms,
		abandonTimeout: abandonTimeout,
	}
}

// publish mounts req's volume on this node through PublishVolume and records
// the export on req. A failure worth retrying is vm.ErrMountRetryable; one
// that leaves unknown whether the provider exported it is vm.ErrMountAmbiguous.
func (a *volumeMounterAdapter) publish(ctx context.Context, accountID string, req *vm.EBSRequest) error {
	entry, ok := a.volumes.acquire(req.Name, acquirePublish)
	if !ok {
		return fmt.Errorf("publish volume %s: %w: %w", req.Name, vm.ErrVolumeSettling, vm.ErrMountRetryable)
	}
	defer a.volumes.release(req.Name, entry)
	return a.publishLocked(ctx, accountID, req, entry)
}

func (a *volumeMounterAdapter) publishLocked(ctx context.Context, accountID string, req *vm.EBSRequest, entry *volumeLock) error {
	// A caller already gone sends nothing, so there is no export to tear down;
	// only a cancellation after the request went out leaves the outcome unknown.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("publish volume %s: %w", req.Name, err)
	}
	started := time.Now()
	published, err := a.provider.PublishVolume(ebsprovider.WithAccountID(ctx, accountID), ebsprovider.PublishVolumeRequest{
		Versioned: ebsprovider.NewLatestVersioned(),
		VolumeID:  req.Name,
		NodeID:    a.node,
		Label:     req.ExportLabel,
	})
	if err != nil {
		switch {
		case publishRetryable(err):
			return fmt.Errorf("publish volume %s: %w: %w", req.Name, err, vm.ErrMountRetryable)
		case publishOutcomeUnknown(err):
			a.recordPublished(entry, started)
			return fmt.Errorf("publish volume %s: %w: %w", req.Name, err, vm.ErrMountAmbiguous)
		}
		return fmt.Errorf("publish volume %s: %w", req.Name, err)
	}
	a.recordPublished(entry, started)
	applyExport(req, published.Export)
	slog.InfoContext(ctx, "Published volume", "volume", req.Name, "node", a.node, "export_kind", string(published.Export.Kind))
	return nil
}

// publishRetryable reports whether a failed publish is worth repeating later.
// A connection that is down never sent the request, and not_found is how a
// volume whose state is not loadable yet is reported; restore backs off on both.
func publishRetryable(err error) bool {
	if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, nats.ErrConnectionClosed) {
		return true
	}
	var providerErr *ebsprovider.ProviderError
	if !errors.As(err, &providerErr) {
		return false
	}
	return providerErr.Code.Retryable() || providerErr.Code == ebsprovider.ErrorCodeNotFound
}

// publishOutcomeUnknown reports whether the provider may have exported the
// volume despite the error: the request was sent but no usable reply came back,
// or the caller stopped waiting for it. A connection found down sends nothing.
func publishOutcomeUnknown(err error) bool {
	for _, unknown := range []error{
		context.DeadlineExceeded, context.Canceled, nats.ErrTimeout, ebsprovider.ErrUnreadableReply,
		ebsprovider.ErrNoPublishedVolume, ebsprovider.ErrInvalidExport,
	} {
		if errors.Is(err, unknown) {
			return true
		}
	}
	return false
}

// applyExport records export on req as the one export field QEMU attaches.
// The provider client has already validated it.
func applyExport(req *vm.EBSRequest, export ebsprovider.VolumeExport) {
	switch export.Kind {
	case ebsprovider.ExportKindBlock:
		req.NBDURI = ""
		req.BlockDevice = export.Block.DevicePath
		req.BlockSizeBytes = export.Block.SizeBytes
	default:
		req.NBDURI = export.NBD.NBDURI
		req.BlockDevice = ""
		req.BlockSizeBytes = 0
	}
}

// unpublish tears down this node's export of req's volume through
// UnpublishVolume, which seals first, and returns nil only once its block map
// is sealed or the provider holds no export of it.
func (a *volumeMounterAdapter) unpublish(ctx context.Context, accountID string, req vm.EBSRequest) error {
	return a.withVolume(req.Name, acquireSeal, func(entry *volumeLock) error {
		return a.unpublishLocked(ctx, accountID, req.Name, "", entry)
	})
}

func (a *volumeMounterAdapter) unpublishLocked(ctx context.Context, accountID, volumeID, handle string, entry *volumeLock) error {
	// The seal takes the provider's data-movement budget, not what is left of
	// the caller's; the caller's trace is kept.
	sealCtx := ebsprovider.WithAccountID(context.WithoutCancel(ctx), accountID)
	_, err := a.provider.UnpublishVolume(sealCtx, ebsprovider.UnpublishVolumeRequest{
		Versioned: ebsprovider.NewLatestVersioned(),
		VolumeID:  volumeID,
		Handle:    handle,
		NodeID:    a.node,
	})
	switch {
	case err == nil:
		a.recordPublished(entry, time.Time{})
		return nil
	case errors.Is(err, ebsprovider.ErrNotFound):
		a.recordPublished(entry, time.Time{})
		slog.InfoContext(ctx, "Unpublish found no volume, counting it as done", "volume", volumeID, "node", a.node)
		return nil
	default:
		return fmt.Errorf("unpublish volume %s: %w", volumeID, err)
	}
}

var _ ec2volume.ObligationUnpublisher = (*volumeMounterAdapter)(nil)

// HoldVolume takes volumeID's lock for the unpublish obligation reaper only when
// nobody holds or awaits it. A sweep never queues behind a publish, and a publish
// refuses rather than queue behind the sweep's seal.
func (a *volumeMounterAdapter) HoldVolume(volumeID string) (ec2volume.VolumeHold, bool) {
	entry, ok := a.volumes.acquire(volumeID, acquireIdle)
	if !ok {
		return nil, false
	}
	return &mounterVolumeHold{a: a, volumeID: volumeID, entry: entry}, true
}

// mounterVolumeHold is one volume's lock, held by the obligation reaper.
type mounterVolumeHold struct {
	a        *volumeMounterAdapter
	volumeID string
	entry    *volumeLock
	released bool
}

var _ ec2volume.VolumeHold = (*mounterVolumeHold)(nil)

func (h *mounterVolumeHold) PublishedSince(t time.Time) bool {
	h.a.volumes.mu.Lock()
	defer h.a.volumes.mu.Unlock()
	return !h.entry.publishedAt.IsZero() && h.entry.publishedAt.After(t)
}

func (h *mounterVolumeHold) Unpublish(ctx context.Context, accountID, handle string, noSeal bool) error {
	if !noSeal {
		return h.a.unpublishLocked(ctx, accountID, h.volumeID, handle, h.entry)
	}
	return h.a.abandonLocked(ctx, accountID, "", h.volumeID, handle, "an unpublish obligation for a volume being deleted", h.entry)
}

func (h *mounterVolumeHold) Release() {
	if h.released {
		return
	}
	h.released = true
	h.a.volumes.release(h.volumeID, h.entry)
}

// ebsRequestWithTrace sends an ebs.* NATS request, opening a client span under
// ctx and injecting it into the message headers so viperblockd's consumer span
// (natsmsg.StartConsumerSpan) joins this trace instead of rooting a new one.
//
// accountID names the owner on the span and on the header viperblockd reads,
// so block-storage work is attributable to a tenant. Empty is left off: a
// sweep or a recovery belongs to nobody, and crediting it to whoever happens
// to be admin would be worse than leaving it blank.
func ebsRequestWithTrace(ctx context.Context, nc *nats.Conn, accountID, subject string, data []byte, timeout time.Duration) (msg *nats.Msg, err error) {
	attrs := append([]attribute.KeyValue{
		attribute.String("messaging.system", "nats"),
		attribute.String("messaging.destination.name", subject),
	}, natsmsg.AccountAttrs(accountID)...)

	ctx, span := otel.Tracer(daemonTracerName).Start(ctx, "NATS "+subject,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	reqMsg := nats.NewMsg(subject)
	reqMsg.Data = data
	natsmsg.InjectTraceContext(ctx, reqMsg.Header)
	if accountID != "" {
		reqMsg.Header.Set(natsmsg.AccountIDHeader, accountID)
	}

	msg, err = nc.RequestMsg(reqMsg, timeout)
	return msg, err
}

func (a *volumeMounterAdapter) Mount(ctx context.Context, instance *vm.VM) error {
	requests, err := a.publishAll(ctx, instance)
	if err != nil {
		return err
	}
	a.commitExports(instance, requests)
	return nil
}

// commitExports copies the exports of published to the instance's requests
// under the manager lock.
func (a *volumeMounterAdapter) commitExports(instance *vm.VM, published []vm.EBSRequest) {
	a.vms.InspectRequests(instance, func(v *vm.VM) {
		for k, req := range published {
			if k < len(v.EBSRequests.Requests) && v.EBSRequests.Requests[k].Name == req.Name {
				cur := &v.EBSRequests.Requests[k]
				cur.NBDURI, cur.BlockDevice, cur.BlockSizeBytes = req.NBDURI, req.BlockDevice, req.BlockSizeBytes
			}
		}
	})
}

// publishAll publishes a copy of each of the instance's requests while it holds
// EBSRequests.Mu, and returns the copies with their exports.
func (a *volumeMounterAdapter) publishAll(ctx context.Context, instance *vm.VM) ([]vm.EBSRequest, error) {
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()
	requests := slices.Clone(instance.EBSRequests.Requests)

	mounted := make([]int, 0, len(requests))
	// A seal clears the dirty marker, and a restart in place after a fence
	// needs every marker to still name this node, so that rollback does not seal.
	unsealed := instance.FenceRelaunching()
	rollback := func(origErr error) error {
		var rbErrs []error
		for _, idx := range mounted {
			req := requests[idx]
			release := func() error { return a.unpublish(ctx, instance.AccountID, req) }
			if unsealed {
				release = func() error { return a.abandonOne(ctx, instance, req.Name, "fenced restart rollback") }
			}
			if err := release(); err != nil {
				slog.Error("Mount rollback: unmount failed",
					"volume", req.Name, "err", err)
				rbErrs = append(rbErrs, fmt.Errorf("unmount %s: %w", req.Name, err))
			}
		}
		if len(rbErrs) > 0 {
			return fmt.Errorf("%w; rollback also failed: %w", origErr, errors.Join(rbErrs...))
		}
		return origErr
	}

	for k := range requests {
		if err := a.publish(ctx, instance.AccountID, &requests[k]); err != nil {
			slog.Error("Failed to publish volume", "volume", requests[k].Name, "err", err)
			// The provider may have started this export, so it is torn down too.
			if errors.Is(err, vm.ErrMountAmbiguous) {
				mounted = append(mounted, k)
			}
			return nil, rollback(err)
		}
		mounted = append(mounted, k)
	}
	return requests, nil
}

func (a *volumeMounterAdapter) Unmount(ctx context.Context, instance *vm.VM) error {
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()

	var sealErrs []error
	for _, ebsRequest := range instance.EBSRequests.Requests {
		// Every volume is attempted and the seal failures aggregated. A stop or
		// crash leaves every volume in-use and attached, so no state is written.
		if err := a.unpublish(ctx, instance.AccountID, ebsRequest); err != nil {
			slog.Error("Volume seal failed",
				"instance", instance.ID, "volume", ebsRequest.Name, "err", err)
			sealErrs = append(sealErrs, &vm.VolumeUnpublishError{VolumeID: ebsRequest.Name, Err: err})
			continue
		}
		slog.Info("Unmounted volume", "instance", instance.ID, "volume", ebsRequest.Name)
	}

	return errors.Join(sealErrs...)
}

// abandonTimeout bounds one no-seal unpublish. Generous enough to cover a
// provider killing an export stuck in the storage path, and far short of the
// seal budget because nothing here seals.
const abandonTimeout = 45 * time.Second

// Abandon tears down this node's export of every volume the instance had open
// through UnpublishVolume with NoSeal, so none of them is sealed.
//
// Every volume is attempted and the failures are aggregated, because a volume
// left exported is one the new owner cannot open — the caller is dropping a
// superseded instance and needs to know whether it actually let go.
func (a *volumeMounterAdapter) Abandon(ctx context.Context, instance *vm.VM, reason string) (err error) {
	ctx, span := otel.Tracer(daemonTracerName).Start(ctx, "ebs.mounter.abandon", trace.WithAttributes(append([]attribute.KeyValue{
		attribute.String("instance.id", instance.ID),
		attribute.String("abandon.reason", reason),
	}, natsmsg.AccountAttrs(instance.AccountID)...)...))
	defer func() { endOpSpan(span, err) }()

	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()

	var errs []error
	for _, ebsRequest := range instance.EBSRequests.Requests {
		if err := a.abandonOne(ctx, instance, ebsRequest.Name, reason); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// abandonOne drops this node's export of volumeID unsealed. A volume the
// provider does not know is one this node no longer holds.
func (a *volumeMounterAdapter) abandonOne(ctx context.Context, instance *vm.VM, volumeID, reason string) error {
	return a.withVolume(volumeID, acquireWait, func(entry *volumeLock) error {
		return a.abandonLocked(ctx, instance.AccountID, instance.ID, volumeID, "", reason, entry)
	})
}

func (a *volumeMounterAdapter) abandonLocked(ctx context.Context, accountID, instanceID, volumeID, handle, reason string, entry *volumeLock) error {
	abandonCtx, cancel := context.WithTimeout(ebsprovider.WithAccountID(ctx, accountID), a.abandonTimeout)
	defer cancel()
	unpublished, err := a.provider.UnpublishVolume(abandonCtx, ebsprovider.UnpublishVolumeRequest{
		Versioned: ebsprovider.NewLatestVersioned(),
		VolumeID:  volumeID,
		Handle:    handle,
		NodeID:    a.node,
		NoSeal:    true,
	})
	switch {
	case errors.Is(err, ebsprovider.ErrNotFound):
		a.recordPublished(entry, time.Time{})
		return nil
	case err != nil:
		return fmt.Errorf("abandon %s (%s): %w", volumeID, reason, err)
	}
	a.recordPublished(entry, time.Time{})
	if unpublished.TornDown {
		slog.WarnContext(ctx, "Gave up a volume export unsealed",
			"instance", instanceID, "volume", volumeID, "reason", reason, "node", a.node)
	}
	return nil
}

// MountOne mounts a single request and writes the resolved export back into
// req. Used by hot-attach (Manager.AttachVolume).
func (a *volumeMounterAdapter) MountOne(ctx context.Context, accountID string, req *vm.EBSRequest) error {
	return a.publish(ctx, accountID, req)
}

// UnmountOne unmounts a single request and returns any error. The unmount
// seals the volume's block map to the backend, so the caller decides whether
// a failure blocks the volume's available transition.
func (a *volumeMounterAdapter) UnmountOne(ctx context.Context, accountID string, req vm.EBSRequest) error {
	if err := a.unpublish(ctx, accountID, req); err != nil {
		slog.Error("UnmountOne failed", "volume", req.Name, "err", err)
		return err
	}
	slog.Info("UnmountOne: volume unmounted successfully", "volume", req.Name)
	return nil
}

// instanceTypeResolverAdapter satisfies vm.InstanceTypeResolver by projecting
// EC2 instance type info into the SDK-agnostic vm.InstanceTypeSpec.
type instanceTypeResolverAdapter struct {
	rm *ResourceManager
}

var _ vm.InstanceTypeResolver = (*instanceTypeResolverAdapter)(nil)

func newInstanceTypeResolverAdapter(rm *ResourceManager) *instanceTypeResolverAdapter {
	return &instanceTypeResolverAdapter{rm: rm}
}

func (a *instanceTypeResolverAdapter) Resolve(name string) (vm.InstanceTypeSpec, bool) {
	it := a.rm.instanceTypes[name]
	if it == nil {
		return vm.InstanceTypeSpec{}, false
	}
	architecture := "x86_64"
	if it.ProcessorInfo != nil && len(it.ProcessorInfo.SupportedArchitectures) > 0 && it.ProcessorInfo.SupportedArchitectures[0] != nil {
		architecture = *it.ProcessorInfo.SupportedArchitectures[0]
	}
	return vm.InstanceTypeSpec{
		VCPUs:        int(instanceTypeVCPUs(it)),
		MemoryMiB:    int(instanceTypeMemoryMiB(it)),
		Architecture: architecture,
	}, true
}

// resourceControllerAdapter satisfies vm.ResourceController.
type resourceControllerAdapter struct {
	rm *ResourceManager
}

var _ vm.ResourceController = (*resourceControllerAdapter)(nil)

func newResourceControllerAdapter(rm *ResourceManager) *resourceControllerAdapter {
	return &resourceControllerAdapter{rm: rm}
}

func (a *resourceControllerAdapter) Allocate(instanceType string) error {
	it := a.rm.instanceTypes[instanceType]
	if it == nil {
		return fmt.Errorf("instance type %s not found", instanceType)
	}
	return a.rm.allocate(it)
}

func (a *resourceControllerAdapter) AllocateAdopted(instanceType string) error {
	it := a.rm.instanceTypes[instanceType]
	if it == nil {
		return fmt.Errorf("instance type %s not found", instanceType)
	}
	return a.rm.allocateAdopted(it)
}

func (a *resourceControllerAdapter) BindExport(id string)   { a.rm.BindExport(id) }
func (a *resourceControllerAdapter) ExportOpened(id string) { a.rm.ExportOpened(id) }

func (a *resourceControllerAdapter) Deallocate(instanceType string) {
	it := a.rm.instanceTypes[instanceType]
	if it == nil {
		return
	}
	a.rm.deallocate(it)
}

func (a *resourceControllerAdapter) ReleaseToReservation(reservationID, instanceType string) {
	it := a.rm.instanceTypes[instanceType]
	if it == nil {
		return
	}
	a.rm.ReleaseToReservation(reservationID, it)
}

func (a *resourceControllerAdapter) CanAllocate(instanceType string, count int) int {
	it := a.rm.instanceTypes[instanceType]
	if it == nil {
		return 0
	}
	return a.rm.canAllocate(it, count)
}

// onInstanceRecoveringHook subscribes ec2.cmd.<id> early during Restore so
// terminate commands can land before the relaunch completes.
func (d *Daemon) onInstanceRecoveringHook() func(*vm.VM) {
	return func(instance *vm.VM) {
		d.mu.Lock()
		defer d.mu.Unlock()

		if _, ok := d.natsSubscriptions[instance.ID]; ok {
			return
		}
		sub, err := d.natsConn.Subscribe(ec2v1.InstanceCommandSubject(instance.ID), d.handleEC2Events)
		if err != nil {
			slog.Error("OnInstanceRecovering: failed to early-subscribe per-instance topic",
				"instanceId", instance.ID, "err", err)
			return
		}
		d.natsSubscriptions[instance.ID] = sub
	}
}

// consumeCleanShutdownMarker returns the ConsumeCleanShutdownMarker callback.
// Returns true and deletes the marker when a clean shutdown was recorded.
func (d *Daemon) consumeCleanShutdownMarker() func() bool {
	return func() bool {
		if d.jsManager == nil {
			return false
		}
		marker, err := d.jsManager.ReadShutdownMarker(d.node)
		if err != nil || !marker {
			return false
		}
		slog.Info("Clean shutdown marker found, trusting KV state")
		_ = d.jsManager.DeleteShutdownMarker(d.node)
		return true
	}
}

// onInstanceUpHook subscribes per-instance NATS topics after Pending→Running.
// Returns the first subscribe error so the manager can roll back QMP.
func (d *Daemon) onInstanceUpHook() func(*vm.VM) error {
	return func(instance *vm.VM) error {
		d.mu.Lock()
		defer d.mu.Unlock()

		consoleSubKey := instance.ID + ".console"
		passwordSubKey := instance.ID + ".password"
		for _, key := range []string{instance.ID, consoleSubKey, passwordSubKey} {
			if existing, ok := d.natsSubscriptions[key]; ok {
				_ = existing.Unsubscribe()
			}
		}

		// Bind the whole per-instance topic set as one unit: if any subscribe
		// fails partway through, every topic already bound in this call is
		// unwound so the instance never comes up Running with only some of
		// its topics reachable.
		type topic struct {
			key     string
			subject string
			handler nats.MsgHandler
		}
		topics := []topic{
			{instance.ID, ec2v1.InstanceCommandSubject(instance.ID), d.handleEC2Events},
			{consoleSubKey, fmt.Sprintf("ec2.%s.GetConsoleOutput", instance.ID), d.handleEC2GetConsoleOutput},
			{passwordSubKey, fmt.Sprintf("ec2.%s.GetPasswordData", instance.ID), d.handleEC2GetPasswordData},
		}

		bound := make([]topic, 0, len(topics))
		for _, t := range topics {
			sub, err := d.natsConn.Subscribe(t.subject, t.handler)
			if err != nil {
				slog.Error("OnInstanceUp: failed to subscribe to per-instance topic",
					"instanceId", instance.ID, "subject", t.subject, "err", err)
				for _, b := range bound {
					if unsubErr := d.natsSubscriptions[b.key].Unsubscribe(); unsubErr != nil {
						slog.Warn("OnInstanceUp: failed to unsubscribe during rollback",
							"instanceId", instance.ID, "subject", b.subject, "err", unsubErr)
					}
					delete(d.natsSubscriptions, b.key)
				}
				return fmt.Errorf("subscribe %s: %w", t.subject, err)
			}
			d.natsSubscriptions[t.key] = sub
			bound = append(bound, t)
		}

		// Bind the per-instance terminate subscription for any system-managed VM
		// (ELBv2 load balancers, EKS K3s control-plane VMs). OnInstanceUp is the
		// one funnel every launch path crosses — local placement on the
		// coordinator node, the remote-launch handler, and the
		// reconnect-to-surviving-QEMU recovery after a daemon restart. Without it
		// system.TerminateInstance.{id} has no responder, so a cluster-wide
		// teardown invoked on another node cannot stop this VM and deletes its
		// still-attached ENI (the in-use InvalidParameterValue).
		if tags.IsSystemManaged(instance.ManagedBy) {
			if subErr := d.subscribeSystemTerminateLocked(instance.ID); subErr != nil {
				slog.Error("OnInstanceUp: failed to re-arm system terminate subscription",
					"instanceId", instance.ID, "err", subErr)
			}
			if subErr := d.subscribeSystemRebootLocked(instance.ID); subErr != nil {
				slog.Error("OnInstanceUp: failed to re-arm system reboot subscription",
					"instanceId", instance.ID, "err", subErr)
			}
		}

		// Re-claim GPU(s) after a daemon restart with a still-running QEMU
		// process: the manager's reconnect path fires OnInstanceUp without
		// going through the handler-side Claim, so the GPU pool would
		// otherwise treat the slot as free. ReclaimByAddress is a no-op
		// when the same instance already owns the slot, so the launch and
		// start-stopped paths (which Claim before Run) are unaffected.
		if d.gpuManager != nil {
			for _, att := range instance.GPUAttachments {
				if att.MdevPath != "" {
					if err := d.gpuManager.ReclaimByMdev(att.MdevPath, instance.ID); err != nil {
						slog.Warn("Failed to re-claim MIG instance on restart",
							"mdev", att.MdevPath, "instanceId", instance.ID, "err", err)
					}
				} else if att.PCIAddress != "" {
					if err := d.gpuManager.ReclaimByAddress(att.PCIAddress, instance.ID); err != nil {
						slog.Warn("Failed to re-claim GPU on instance up",
							"gpu", att.PCIAddress, "instanceId", instance.ID, "err", err)
					}
				}
			}
		}

		// Republish vpc.add-nat so vpcd re-establishes the dnat_and_snat
		// rule on host-reboot recovery. The OVN NB entry doesn't always
		// survive the reboot, and vpcd's reconcile loop only re-creates
		// EIP-allocated NATs (reconcile.go:391) — direct-add NATs from
		// LaunchInstance / LaunchSystemInstance are otherwise unrecoverable.
		// Idempotent: vpcd's handler deletes-then-adds (topology.go:1297),
		// so this is a no-op on fresh launches where the initial publish
		// already fired.
		//
		// instance.PublicIP only carries auto-assigned public IPs; an
		// associated Elastic IP lives in the EIP store, so resolve it from
		// there when the instance field is empty — otherwise a rebooted host
		// never re-announces the EIP's NAT and the VM loses connectivity.
		if d.natsConn != nil && instance.ENIId != "" && instance.Instance != nil {
			publicIP := instance.PublicIP
			if resolver, ok := d.eipService.(interface {
				AssociatedPublicIPForInstance(context.Context, string, string) (string, bool)
			}); ok && publicIP == "" {
				if eipIP, ok := resolver.AssociatedPublicIPForInstance(context.Background(), instance.AccountID, instance.ID); ok {
					publicIP = eipIP
				}
			}
			vpcID := ""
			privateIP := ""
			if instance.Instance.VpcId != nil {
				vpcID = *instance.Instance.VpcId
			}
			if instance.Instance.PrivateIpAddress != nil {
				privateIP = *instance.Instance.PrivateIpAddress
			}
			if publicIP != "" && vpcID != "" && privateIP != "" {
				portName := topology.Port(instance.ENIId)
				projection.New(d.natsConn).AddNATBestEffort(vpcID, publicIP, privateIP, portName, instance.ENIMac)
			}
		}
		return nil
	}
}

// onInstanceDownHook returns the daemon's OnInstanceDown callback. It
// unsubscribes the per-instance NATS topics that onInstanceUpHook
// registered.
func (d *Daemon) onInstanceDownHook() func(string) {
	return func(instanceID string) {
		d.mu.Lock()
		defer d.mu.Unlock()

		if sub, ok := d.natsSubscriptions[instanceID]; ok {
			if err := sub.Unsubscribe(); err != nil {
				slog.Error("OnInstanceDown: failed to unsubscribe instance topic",
					"instanceId", instanceID, "err", err)
			}
			delete(d.natsSubscriptions, instanceID)
		}
		consoleSubKey := instanceID + ".console"
		if sub, ok := d.natsSubscriptions[consoleSubKey]; ok {
			if err := sub.Unsubscribe(); err != nil {
				slog.Error("OnInstanceDown: failed to unsubscribe console topic",
					"instanceId", instanceID, "err", err)
			}
			delete(d.natsSubscriptions, consoleSubKey)
		}
		passwordSubKey := instanceID + ".password"
		if sub, ok := d.natsSubscriptions[passwordSubKey]; ok {
			if err := sub.Unsubscribe(); err != nil {
				slog.Error("OnInstanceDown: failed to unsubscribe password topic",
					"instanceId", instanceID, "err", err)
			}
			delete(d.natsSubscriptions, passwordSubKey)
		}
		// Drop the system terminate subscription (system VMs only; a no-op for
		// regular instances that never registered one).
		terminateSubKey := fmt.Sprintf("system.TerminateInstance.%s", instanceID)
		if sub, ok := d.natsSubscriptions[terminateSubKey]; ok {
			if err := sub.Unsubscribe(); err != nil {
				slog.Error("OnInstanceDown: failed to unsubscribe system terminate topic",
					"instanceId", instanceID, "err", err)
			}
			delete(d.natsSubscriptions, terminateSubKey)
		}
		if sub, ok := d.natsSubscriptions[systemRebootSubject(instanceID)]; ok {
			if err := sub.Unsubscribe(); err != nil {
				slog.Error("OnInstanceDown: failed to unsubscribe system reboot topic",
					"instanceId", instanceID, "err", err)
			}
			delete(d.natsSubscriptions, systemRebootSubject(instanceID))
		}
	}
}

// buildVMManagerDeps assembles the vm.Deps struct for the running daemon.
// All collaborators must already be initialized; callers are expected to
// invoke this from Daemon.Start after services and JetStream are ready.
func (d *Daemon) buildVMManagerDeps() vm.Deps {
	return vm.Deps{
		NodeID:             d.node,
		StateStore:         d.stateStore,
		VolumeMounter:      d.volumeMounter(),
		NetworkPlumber:     d.networkPlumber,
		EndpointDemuxer:    d.endpointDemuxer(),
		EndpointIntent:     d.endpointIntent,
		InstanceTypes:      newInstanceTypeResolverAdapter(d.resourceMgr),
		Resources:          newResourceControllerAdapter(d.resourceMgr),
		VolumeStateUpdater: d.volumeService,
		InstanceCleaner:    newInstanceCleanerAdapter(d),
		UEFIStores:         d.newUEFIStoreTerminator(),
		Hooks: vm.ManagerHooks{
			OnInstanceUp:           d.onInstanceUpHook(),
			OnInstanceDown:         d.onInstanceDownHook(),
			OnInstanceRecovering:   d.onInstanceRecoveringHook(),
			BeforeInstanceRelaunch: d.prepareInstanceRelaunch,
		},
		ShutdownSignal:             d.shuttingDown.Load,
		CrashHandler:               d.vmMgr.HandleCrash,
		TransitionState:            d.TransitionState,
		GuestMTU:                   d.guestOverlayMTU(),
		DevNetworking:              d.config.Daemon.DevNetworking,
		BindHost:                   d.config.Host,
		DetachDelay:                d.detachDelay,
		DeviceDeletedTimeout:       d.deviceDeletedTimeout,
		ConsumeCleanShutdownMarker: d.consumeCleanShutdownMarker(),
		BackingStoreReady:          func() bool { return d.checkPredastoreReady() && d.checkJetStreamReady() },
		EBSProviderReady:           d.ebsProviderReady,
		UEFIVarStore: vm.UEFIVarStoreDeps{
			Objects:  d.instanceObjects,
			Bucket:   d.config.Predastore.Bucket,
			DataDir:  DataDirOrDefault(d.config.DataDir),
			Records:  d.uefiStoreRecords(),
			Claims:   d.uefiClaims(),
			Liveness: d.heartbeatLiveness(),
		},
		GuestLabels: vm.NewGuestLabels(selinux.Host{}, hostprocess.RuntimeDir(), DataDirOrDefault(d.config.DataDir)),
	}
}

// instanceCleanerAdapter satisfies vm.InstanceCleaner by delegating to the
// daemon's existing volume/VPC/EIP/placement-group services. The manager
// owns the QMP and tap teardown directly; this adapter covers the
// AWS-resource cleanup steps that require service access.
type instanceCleanerAdapter struct {
	d *Daemon
}

var _ vm.InstanceCleaner = (*instanceCleanerAdapter)(nil)

func newInstanceCleanerAdapter(d *Daemon) *instanceCleanerAdapter {
	return &instanceCleanerAdapter{d: d}
}

// DeleteVolumes deletes user volumes flagged DeleteOnTermination and detaches
// the rest via the volume service, skipping a leftover EFI request.
// Errors are logged per volume; partial failure is tolerated.
func (a *instanceCleanerAdapter) DeleteVolumes(instance *vm.VM) error {
	// Volumes the last unmount here left exported: clearing their attachments
	// owes this node an unpublish, recorded before the clear.
	var leftPublished []string
	if a.d.vmMgr != nil {
		a.d.vmMgr.Inspect(instance, func(v *vm.VM) { leftPublished = slices.Clone(v.UnpublishOwed) })
	} else {
		leftPublished = slices.Clone(instance.UnpublishOwed)
	}
	owedFor := func(volumeID string) ec2instance.OwedUnpublish {
		if !slices.Contains(leftPublished, volumeID) {
			return ec2instance.OwedUnpublish{}
		}
		return ec2instance.OwedUnpublish{NodeID: a.d.node, InstanceID: instance.ID}
	}

	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()

	var firstErr error
	for _, ebsRequest := range instance.EBSRequests.Requests {
		// No release creates an EFI request and start refuses one, so nothing
		// serves it; its objects go with the root volume or the orphan report.
		if ebsRequest.EFI {
			slog.Warn("Skipping leftover EFI volume request on terminate",
				"name", ebsRequest.Name, "id", instance.ID)
			continue
		}

		// User-visible volumes: DeleteOnTermination=false survives terminate, but
		// terminate still implies detach (AWS semantics) for every volume, Boot or
		// not. Unmount's own clear is best-effort and skipped entirely on the force-complete path, so this call is the explicit guarantee.
		if !ebsRequest.DeleteOnTermination {
			slog.Info("Volume has DeleteOnTermination=false, detaching without deleting",
				"name", ebsRequest.Name, "id", instance.ID)
			if a.d.volumeService == nil {
				slog.Warn("Volume service not configured, cannot detach volume",
					"name", ebsRequest.Name, "id", instance.ID)
				continue
			}
			if err := a.d.volumeService.DetachVolumeOnTerminate(context.Background(), ebsRequest.Name, instance.AccountID, instance.ID, owedFor(ebsRequest.Name)); err != nil && !awserrors.IsNotFound(err) && !objectstore.IsNoSuchKeyError(err) {
				slog.Error("Failed to detach volume on termination",
					"name", ebsRequest.Name, "id", instance.ID, "err", err)
				firstErr = cmp.Or(firstErr, err)
			} else {
				slog.Info("Detached volume on termination",
					"name", ebsRequest.Name, "id", instance.ID)
			}
			continue
		}

		slog.Info("Deleting volume with DeleteOnTermination=true",
			"name", ebsRequest.Name, "id", instance.ID)
		if a.d.volumeService == nil {
			slog.Warn("Volume service not configured, cannot delete volume",
				"name", ebsRequest.Name, "id", instance.ID)
			continue
		}
		// Terminate implies detach: DeleteVolumeOnTerminate clears the stale
		// AttachedInstance before deleting. shutdownAndUnmount's Unmount
		// (above, via terminateCleanup) deliberately never clears a Boot
		// volume's attachment, so without this the root volume still hits
		// DeleteVolume's in-use guard here.
		if err := a.d.volumeService.DeleteVolumeOnTerminate(context.Background(), ebsRequest.Name, instance.AccountID, instance.ID, owedFor(ebsRequest.Name)); err != nil && !awserrors.IsNotFound(err) && !objectstore.IsNoSuchKeyError(err) {
			slog.Error("Failed to delete volume on termination",
				"name", ebsRequest.Name, "id", instance.ID, "err", err)
			firstErr = cmp.Or(firstErr, err)
		} else {
			slog.Info("Deleted volume on termination",
				"name", ebsRequest.Name, "id", instance.ID)
		}
	}
	return firstErr
}

// CleanupMgmtNetwork tears down the management TAP device (derived from
// instance.ID so unsetup instances are tolerated), invalidates the host ARP
// entry for the address, and releases the management IP allocation.
func (a *instanceCleanerAdapter) CleanupMgmtNetwork(instance *vm.VM) {
	mgmtTap := vm.MgmtTapName(instance.ID)
	if err := a.d.networkPlumber.CleanupTap(mgmtTap); err != nil {
		slog.Warn("Failed to clean up mgmt tap device",
			"tap", mgmtTap, "instanceId", instance.ID, "err", err)
	}
	// Before Release: once the address is back in the pool the next launch can
	// take it, and it must not find the terminated instance's MAC still cached.
	a.d.invalidateMgmtNeigh(instance.ID, instance.MgmtIP)
	if a.d.mgmtIPAllocator != nil {
		a.d.mgmtIPAllocator.Release(instance.ID)
	}
}

// ReleasePublicIP publishes vpc.delete-nat for the OVN dnat_and_snat rule
// and releases the public IP back to the external IPAM pool. No-op when
// the instance has no public IP. Terminate calls it for whatever the instance
// holds; the stop path calls it only once it has established the address is
// not an Elastic IP.
func (a *instanceCleanerAdapter) ReleasePublicIP(instance *vm.VM) error {
	if instance.PublicIP == "" || instance.PublicIPPool == "" || a.d.externalIPAM == nil {
		return nil
	}

	portName := topology.Port(instance.ENIId)
	vpcId := ""
	logicalIP := ""
	if instance.Instance != nil {
		if instance.Instance.VpcId != nil {
			vpcId = *instance.Instance.VpcId
		}
		if instance.Instance.PrivateIpAddress != nil {
			logicalIP = *instance.Instance.PrivateIpAddress
		}
	}
	projection.New(a.d.natsConn).RemoveNAT(vpcId, instance.PublicIP, logicalIP, portName, "")

	if err := a.d.externalIPAM.ReleaseIP(context.Background(), instance.PublicIPPool, instance.PublicIP, instance.ENIId); err != nil {
		// An untracked lease is terminal: the local pool slot is already free and
		// no retry can make a deleted lease reappear. Returning the error leaves
		// this dependent permanently not-done, so the teardown reaper re-drives it
		// every sweep and its KV write keeps refreshing the record's TTL. Record
		// the strand and report success so teardown completes.
		if errors.Is(err, dhcp.ErrLeaseNotTracked) {
			otelsetup.RecordResourceLeak(context.Background(), "public_ip")
			slog.Error("Public IP lease stranded; address will not be reclaimed automatically",
				"ip", instance.PublicIP, "pool", instance.PublicIPPool,
				"instanceId", instance.ID, "err", err)
			return nil
		}
		slog.Warn("Failed to release public IP",
			"ip", instance.PublicIP, "pool", instance.PublicIPPool, "err", err)
		return err
	}
	slog.Info("Released public IP",
		"ip", instance.PublicIP, "instanceId", instance.ID)
	return nil
}

// ReleaseAutoAssignedPublicIP returns an auto-assigned address to its pool when
// the instance stops, as AWS does. Three things can be holding the address and
// only one of them may be reclaimed here: an EIP allocated through the EIP
// service (PublicIPAllocID), an EIP associated to this ENI after the fact, or
// the address the launch borrowed. The first two are the customer's and stay.
func (a *instanceCleanerAdapter) ReleaseAutoAssignedPublicIP(instance *vm.VM) (bool, error) {
	if instance.PublicIP == "" || instance.PublicIPPool == "" || a.d.externalIPAM == nil {
		return false, nil
	}
	if instance.PublicIPAllocID != "" {
		return false, nil
	}
	ctx := context.Background()
	if instance.ENIId != "" && a.d.vpcService != nil {
		owned, err := a.d.vpcService.ENIHasEIP(ctx, instance.AccountID, instance.ENIId)
		if err != nil {
			// Keeping the address costs a pool slot until terminate; releasing one
			// we could not prove is ours destroys a customer's Elastic IP.
			return false, fmt.Errorf("check EIP association for %s: %w", instance.ENIId, err)
		}
		if owned {
			slog.Info("Stop kept the public address — it belongs to an Elastic IP",
				"instanceId", instance.ID, "ip", instance.PublicIP, "eni", instance.ENIId)
			return false, nil
		}
	}

	if err := a.ReleasePublicIP(instance); err != nil {
		return false, err
	}

	// The reconciler rebuilds the NAT rule from the ENI record, so leaving the
	// address on it puts back the rule the release just took down.
	if instance.ENIId != "" && a.d.vpcService != nil {
		if err := a.d.vpcService.UpdateENIPublicIP(instance.AccountID, instance.ENIId, "", ""); err != nil {
			slog.Warn("Failed to clear ENI public IP on stop",
				"instanceId", instance.ID, "eni", instance.ENIId, "err", err)
		}
	}
	slog.Info("Released auto-assigned public IP on stop",
		"instanceId", instance.ID, "ip", instance.PublicIP, "pool", instance.PublicIPPool)
	return true, nil
}

// DetachAndDeleteENI detaches the auto-created ENI from the instance and
// deletes it via the VPC service. NotFound is tolerated. It then sweeps every
// other ENI the KV records against this instance — post-launch attaches
// (e.g. ECS awsvpc, direct AttachNetworkInterface) never update instance.ENIId,
// so relying on the scalar alone leaves them attached forever, pinning their
// SG/subnet/VPC behind DependencyViolation.
func (a *instanceCleanerAdapter) DetachAndDeleteENI(instance *vm.VM) error {
	if a.d.vpcService == nil {
		return nil
	}

	var primaryErr error
	if instance.ENIId != "" {
		// The owner deletes its in-use primary past the public in-use guard, but
		// only while the record still names this instance; a detach ends that.
		ownedByInstance := func(r *ec2vpc.ENIRecord) bool { return r.InstanceId == instance.ID }
		deleted, err := a.d.vpcService.DeleteENIIf(context.Background(), instance.AccountID, instance.ENIId, ownedByInstance)
		switch {
		case awserrors.IsNotFound(err):
			slog.Info("ENI already absent on termination",
				"eni", instance.ENIId, "instanceId", instance.ID)
			a.disassociateENIEIP(instance.AccountID, instance.ENIId)
		case err != nil:
			slog.Error("Failed to delete ENI on termination",
				"eni", instance.ENIId, "instanceId", instance.ID, "err", err)
			primaryErr = err
		case deleted:
			slog.Info("Deleted ENI on termination",
				"eni", instance.ENIId, "instanceId", instance.ID)
			a.disassociateENIEIP(instance.AccountID, instance.ENIId)
		default:
			slog.Info("Primary ENI no longer names the instance, leaving it",
				"eni", instance.ENIId, "instanceId", instance.ID)
		}
	}

	a.releaseAttachedENIs(instance)

	return primaryErr
}

// releaseAttachedENIs detaches or deletes each ENI still naming the instance,
// by its DeleteOnTermination, while it holds the listed attachment and flag.
// A failure is logged and the sweep continues; a re-run of terminate converges.
func (a *instanceCleanerAdapter) releaseAttachedENIs(instance *vm.VM) {
	ctx := context.Background()
	records, err := a.d.vpcService.ListInstanceENIs(instance.AccountID, instance.ID)
	if err != nil {
		slog.Warn("Failed to enumerate attached ENIs on termination",
			"instanceId", instance.ID, "err", err)
		return
	}

	for i := range records {
		record := &records[i]
		eniId := record.NetworkInterfaceId
		holds := listedAttachment(record)

		if !record.DeletesOnTermination() {
			detached, err := a.d.vpcService.DetachENIIf(ctx, instance.AccountID, eniId, holds)
			switch {
			case err != nil:
				slog.Warn("Failed to detach attached ENI on termination",
					"eni", eniId, "instanceId", instance.ID, "err", err)
			case detached:
				slog.Info("Detached attached ENI on termination, DeleteOnTermination=false",
					"eni", eniId, "instanceId", instance.ID)
			default:
				slog.Info("Attached ENI moved after termination listed it, leaving it",
					"eni", eniId, "instanceId", instance.ID)
			}
			continue
		}

		deleted, err := a.d.vpcService.DeleteENIIf(ctx, instance.AccountID, eniId, holds)
		switch {
		case awserrors.IsNotFound(err):
			// A terminate that stopped after the delete can leave the association.
			a.disassociateENIEIP(instance.AccountID, eniId)
			slog.Info("Attached ENI already absent on termination",
				"eni", eniId, "instanceId", instance.ID)
		case err != nil:
			slog.Error("Failed to delete attached ENI on termination",
				"eni", eniId, "instanceId", instance.ID, "err", err)
		case deleted:
			a.disassociateENIEIP(instance.AccountID, eniId)
			slog.Info("Deleted attached ENI on termination",
				"eni", eniId, "instanceId", instance.ID)
		default:
			slog.Info("Attached ENI moved after termination listed it, leaving it",
				"eni", eniId, "instanceId", instance.ID)
		}
	}
}

// disassociateENIEIP releases any Elastic IP associated with an ENI that has
// just been deleted. Nothing else did: the ENI delete deliberately leaves an
// EIP-owned public address alone, since the allocation outlives the interface,
// but the association is the interface's and has to go with it. Left behind, the
// EIP record stays "associated" and the network reconciler keeps re-asserting a
// NAT rule for a guest that no longer exists.
//
// Called after the delete, never before: the delete decides whether the ENI's
// public address may return to the pool by looking for an EIP that names it.
func (a *instanceCleanerAdapter) disassociateENIEIP(accountID, eniID string) {
	eip, ok := a.d.eipService.(eipDisassociator)
	if !ok {
		return
	}
	found, err := eip.DisassociateByENI(context.Background(), accountID, eniID)
	if err != nil {
		slog.Warn("Failed to disassociate EIP on termination", "eni", eniID, "accountId", accountID, "err", err)
		return
	}
	if found {
		slog.Info("Disassociated EIP on termination", "eni", eniID, "accountId", accountID)
	}
}

// RemoveFromPlacementGroup unbinds the instance from its placement group
// if one is set. No-op for ungrouped instances and when the placement
// group service is not configured.
func (a *instanceCleanerAdapter) RemoveFromPlacementGroup(instance *vm.VM) error {
	if instance.PlacementGroupName == "" || a.d.placementGroupService == nil {
		return nil
	}
	if _, err := a.d.placementGroupService.RemoveInstance(context.Background(), &ec2placementgroup.RemoveInstanceInput{
		GroupName:  instance.PlacementGroupName,
		NodeName:   instance.PlacementGroupNode,
		InstanceID: instance.ID,
	}, instance.AccountID); err != nil {
		slog.Error("Failed to remove instance from placement group",
			"instanceId", instance.ID, "groupName", instance.PlacementGroupName, "err", err)
		return err
	}
	return nil
}

// RemoveFromSpotRequest closes the Spot Instance Request fulfilled by this
// instance, if any. The VM carries no spot marker, so the service scans the
// active bucket by instance ID; a non-spot instance is a cheap no-op. No-op
// when the spot instance service is not configured.
func (a *instanceCleanerAdapter) RemoveFromSpotRequest(instance *vm.VM) error {
	if a.d.spotInstanceService == nil {
		return nil
	}
	if err := a.d.spotInstanceService.CloseForInstance(context.Background(), instance.ID, instance.AccountID); err != nil {
		slog.Error("Failed to close spot request for instance",
			"instanceId", instance.ID, "err", err)
		return err
	}
	return nil
}

// ReleaseGPU unbinds the instance's GPU from vfio-pci and rebinds to its
// original host driver. No-op for instances without a GPU allocation or
// when GPU passthrough is disabled.
//
// Holding no device is success, not failure: teardown re-drives this until it
// reports done, and a stop that already released leaves nothing for the later
// terminate to do. Returning an error there wedges the record forever.
func (a *instanceCleanerAdapter) ReleaseGPU(instance *vm.VM) error {
	if a.d.gpuManager == nil || len(instance.GPUAttachments) == 0 {
		return nil
	}
	err := a.d.gpuManager.Release(instance.ID)
	switch {
	case errors.Is(err, gpu.ErrNoGPUClaimed):
		slog.Info("GPU already released, nothing to do",
			"gpus", instance.GPUAttachments, "instanceId", instance.ID)
		return nil
	case err != nil:
		slog.Error("Failed to release GPU on stop, device may need manual rebind",
			"gpus", instance.GPUAttachments, "instanceId", instance.ID, "err", err)
		return err
	}
	slog.Info("GPU released", "gpus", instance.GPUAttachments, "instanceId", instance.ID)
	return nil
}

// guestOverlayMTU is the MTU a guest NIC advertises via VIRTIO_NET_F_MTU. Same
// derivation as the DHCP option, so the two cannot disagree.
func (d *Daemon) guestOverlayMTU() int {
	if d.clusterConfig == nil {
		return 0
	}
	return topology.SubnetMTU(d.clusterConfig.Network.UnderlayMTU, d.clusterConfig.Network.IPSecEnabled)
}

// nodeStopIntent records stop intents for this node's instances.
type nodeStopIntent struct {
	jsm  *JetStreamManager
	node string
}

var _ ec2instance.StopIntentRecorder = (*nodeStopIntent)(nil)

func (n *nodeStopIntent) RecordStopIntent(ctx context.Context, instanceID string) error {
	return n.jsm.RecordStopIntent(ctx, instanceID, n.node)
}
