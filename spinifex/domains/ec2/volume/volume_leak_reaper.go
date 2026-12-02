package volume

import (
	"context"
	"errors"
	"log/slog"
	"time"

	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// orphanTagKey marks a volume the GC has surfaced as orphaned. It is a
// non-destructive tag, never a delete: volumes carry customer data.
const (
	orphanTagKey         = "spinifex:orphaned"
	orphanInstanceTagKey = "spinifex:orphaned-instance"
)

// VolumeLeakReaper is the data-safety GC override from historic PROP-LIFECYCLE-005 §3 (behaviour per ADR-0003:S2). The shared GC backstop
// reaps actual−desired for every other resource class; for volumes that default
// is forbidden. This reaper finds a volume left attached to an instance that is
// definitively gone and MARKS it orphaned + ALARMS — it never issues a delete.
// A wrongful reap of an OVN port reboots a VM; a wrongful reap of a volume loses
// customer data, so reclamation is always an explicit operator action.
type VolumeLeakReaper struct {
	svc *VolumeServiceImpl
	// leaked returns the set of instance IDs this node owns whose teardown
	// leaked a volume (terminated here with a failed volumes-teardown). Keying
	// on this node's definitively-gone instances keeps the shared-store scan
	// from ever false-marking a volume attached to another node's live instance.
	leaked func() (map[string]bool, error)
}

var _ vm.Reaper = (*VolumeLeakReaper)(nil)

// NewVolumeLeakReaper builds the data-safety reaper. leaked supplies the
// node-owned instance IDs whose volume teardown failed.
func (s *VolumeServiceImpl) NewVolumeLeakReaper(leaked func() (map[string]bool, error)) *VolumeLeakReaper {
	return &VolumeLeakReaper{svc: s, leaked: leaked}
}

func (r *VolumeLeakReaper) Class() string         { return "volume-leak" }
func (r *VolumeLeakReaper) Scope() vm.ReaperScope { return vm.ScopeNodeLocal }

// Sweep marks every volume attached to a leaked instance as orphaned and alarms.
// It never deletes — that is the deliberate data-safety exception to the GC's
// reap-actual−desired default (ADR-0003:S2 behaviour; mechanism from historic PROP-LIFECYCLE-005 §3).
func (r *VolumeLeakReaper) Sweep(ctx context.Context) (int, error) {
	leaked, err := r.leaked()
	if err != nil {
		return 0, err
	}
	if len(leaked) == 0 {
		return 0, nil
	}

	// The sweep is node-local GC with no caller account, so each volume's own
	// document supplies the account its key is under. Listing documents rather
	// than IDs is what makes that available without a second read.
	volumes, err := r.svc.metadata.ListAllVolumes(ctx)
	if err != nil {
		return 0, err
	}

	marked := 0
	for _, meta := range volumes {
		select {
		case <-ctx.Done():
			return marked, ctx.Err()
		default:
		}

		id := meta.VolumeID
		attachedInstance, tags, sizeGiB := meta.AttachedInstance, meta.Tags, meta.CapacityGiB

		if attachedInstance == "" || !leaked[attachedInstance] {
			continue
		}
		if tags[orphanTagKey] != "" {
			continue // already surfaced; idempotent
		}

		if err := r.svc.markVolumeOrphaned(ctx, meta.TenantID, id, attachedInstance); err != nil {
			if errors.Is(err, errNoChange) {
				continue // attached elsewhere since the listing
			}
			slog.Error("volume-leak: failed to mark orphaned volume", "volumeId", id, "err", err)
			continue
		}
		// ALARM — surface the retained orphan to the operator. NEVER delete:
		// reclamation is the explicit --purge / operator path (ADR-0003:S2 behaviour; mechanism from historic PROP-LIFECYCLE-005 §3).
		slog.Warn("DATA-SAFETY ALARM: orphaned volume retained, not deleted",
			"volumeId", id, "attachedInstance", attachedInstance, "sizeGiB", sizeGiB)

		// Reconcile the attachment record only — never the volume data. The
		// owning instance is definitively terminated (this node's leaked
		// set), so nothing still claims the volume; clearing the stale
		// attachment lets an operator DeleteVolume it after seeing the alarm.
		if _, err := r.svc.detachForTerminate(ctx, meta.TenantID, id, attachedInstance); err != nil {
			slog.Error("volume-leak: failed to reconcile orphaned volume attachment", "volumeId", id, "err", err)
		}
		marked++
	}
	return marked, nil
}

// markVolumeOrphaned tags the volume as orphaned; its data and state remain
// untouched. The tag is written only while the volume is still attached to
// the leaked instance, and errNoChange says it no longer is.
func (s *VolumeServiceImpl) markVolumeOrphaned(ctx context.Context, accountID, volumeID, attachedInstance string) error {
	stamp := time.Now().UTC().Format(time.RFC3339)
	_, err := s.metadata.UpdateVolume(ctx, accountID, volumeID, func(meta *ebsmetadata.Volume) error {
		if meta.AttachedInstance != attachedInstance {
			return errNoChange
		}
		if meta.Tags == nil {
			meta.Tags = make(map[string]string)
		}
		meta.Tags[orphanTagKey] = stamp
		meta.Tags[orphanInstanceTagKey] = attachedInstance
		return nil
	})
	return err
}
