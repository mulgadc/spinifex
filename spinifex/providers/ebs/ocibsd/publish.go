package ocibsd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/providers/cloud/oci"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
)

func targetOf(a oci.VolumeAttachment) Target {
	return Target{IQN: a.IQN, IPv4: a.IPv4, Port: a.Port}
}

// checkNode refuses a request for another node: this provider can attach a
// volume only to its own instance.
func (p *Provider) checkNode(nodeID string) error {
	if nodeID != p.cfg.NodeID {
		return fmt.Errorf("%w: node %s is served by its own provider, not %s's", ebsprovider.ErrInvalidArgument, nodeID, p.cfg.NodeID)
	}
	return nil
}

// errPublishTimeout is the cause of a publish that ran out of its own budget.
var errPublishTimeout = errors.New("ocibsd: publish budget spent")

// PublishVolume attaches the volume to this node's instance over iSCSI and
// returns its block device. An attachment here in the same access mode is
// reused; any other attachment refuses the publish.
func (p *Provider) PublishVolume(ctx context.Context, req ebsprovider.PublishVolumeRequest) (*ebsprovider.PublishedVolume, error) {
	publishCtx, cancel := context.WithTimeoutCause(ctx, p.cfg.PublishTimeout, errPublishTimeout)
	defer cancel()
	published, err := p.publishVolume(publishCtx, req)
	if err != nil && ctx.Err() == nil && errors.Is(context.Cause(publishCtx), errPublishTimeout) {
		slog.WarnContext(ctx, "ocibsd: publish ran out of its budget", "volume", req.VolumeID, "budget_ms", otelsetup.Millis(p.cfg.PublishTimeout))
		// Retry-later, since a retry reuses any attachment left behind. The cause is
		// text so a sentinel inside it cannot override that classification.
		return nil, fmt.Errorf("%w: publish of volume %s did not finish in time: %s", ebsprovider.ErrUnavailable, req.VolumeID, err.Error())
	}
	return published, err
}

func (p *Provider) publishVolume(ctx context.Context, req ebsprovider.PublishVolumeRequest) (*ebsprovider.PublishedVolume, error) {
	if err := ebsprovider.CheckVersion(req.SchemaVersion); err != nil {
		return nil, err
	}
	// A block export has no form below the descriptor version, so refuse
	// before attaching rather than attach a volume the caller cannot read.
	if req.SchemaVersion < ebsprovider.DescriptorSchemaVersion {
		return nil, fmt.Errorf("%w: a block export requires schema version %d, got %d", ebsprovider.ErrUnsupportedVersion, ebsprovider.DescriptorSchemaVersion, req.SchemaVersion)
	}
	if req.VolumeID == "" || req.NodeID == "" {
		return nil, fmt.Errorf("%w: volume and node IDs are required", ebsprovider.ErrInvalidArgument)
	}
	if err := p.checkNode(req.NodeID); err != nil {
		return nil, err
	}
	if err := p.checkStarted(); err != nil {
		return nil, err
	}
	unlock := p.lockVolume(req.VolumeID)
	defer unlock()

	v, ok, err := p.findVolume(ctx, req.VolumeID, req.Handle)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
	}
	capacity, err := capacityOf(v.FreeformTags)
	if err != nil {
		return nil, err
	}

	attached, err := p.attachments(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	if err := p.heldElsewhere(req, attached); err != nil {
		return nil, err
	}
	var mine *oci.VolumeAttachment
	if len(attached) > 0 {
		mine = &attached[len(attached)-1]
		// OCI changes an attachment's access mode only by detaching it.
		if mine.ReadOnly != req.ReadOnly {
			return nil, fmt.Errorf("%w: volume %s is already attached here read_only=%t", ebsprovider.ErrVolumeInUse, req.VolumeID, mine.ReadOnly)
		}
		if mine.State == oci.AttachmentDetaching {
			return nil, fmt.Errorf("%w: volume %s is still detaching from this node", ebsprovider.ErrUnavailable, req.VolumeID)
		}
	} else {
		a, err := p.attach(ctx, req, v.ID)
		if err != nil {
			return nil, err
		}
		mine = &a
	}

	ready, err := p.awaitAttached(ctx, mine.ID)
	if err != nil {
		return nil, err
	}
	// A login to an open session also succeeds, so the session is checked first:
	// a failed label closes only a session that this publish opened.
	opened := false
	if req.Label != "" {
		opened = p.sessionClosed(ctx, targetOf(ready))
	}
	device, err := p.cfg.Initiator.Login(ctx, targetOf(ready))
	if err != nil {
		return nil, fmt.Errorf("%w: log in to volume %s: %w", ebsprovider.ErrUnavailable, req.VolumeID, err)
	}
	// A device the guest cannot open is not published, and the attachment
	// stays for a retry to reuse, as after a failed login.
	if err := selinux.LabelExport(p.labeler(), device, req.Label); err != nil {
		if opened {
			if lerr := p.cfg.Initiator.Logout(ctx, targetOf(ready)); lerr != nil {
				slog.ErrorContext(ctx, "ocibsd: log out after a failed label", "volume", req.VolumeID, "err", lerr)
			}
		}
		return nil, fmt.Errorf("label volume %s: %w", req.VolumeID, err)
	}
	return &ebsprovider.PublishedVolume{
		VolumeID: req.VolumeID,
		NodeID:   req.NodeID,
		Export: ebsprovider.VolumeExport{
			Kind:  ebsprovider.ExportKindBlock,
			Block: &ebsprovider.BlockExport{DevicePath: device, SizeBytes: uint64(capacity)}, //nolint:gosec // G115: capacityOf refuses a capacity below 1
		},
	}, nil
}

// attach asks OCI for a new attachment to this node's instance. A conflict is
// another attachment that appeared since the list, so it is read again.
func (p *Provider) attach(ctx context.Context, req ebsprovider.PublishVolumeRequest, volumeOCID string) (oci.VolumeAttachment, error) {
	a, err := p.cfg.Client.AttachVolume(ctx, oci.AttachVolumeInput{
		InstanceID: p.cfg.InstanceID, VolumeID: volumeOCID, DisplayName: req.VolumeID, ReadOnly: req.ReadOnly,
	})
	switch {
	case err == nil:
		return a, nil
	case errors.Is(err, oci.ErrNotFound):
		return oci.VolumeAttachment{}, fmt.Errorf("%w: volume %s", ebsprovider.ErrNotFound, req.VolumeID)
	case !errors.Is(err, oci.ErrConflict):
		return oci.VolumeAttachment{}, ociError("attach volume "+req.VolumeID, err)
	}
	attached, listErr := p.attachments(ctx, volumeOCID)
	if listErr != nil {
		return oci.VolumeAttachment{}, listErr
	}
	if err := p.heldElsewhere(req, attached); err != nil {
		return oci.VolumeAttachment{}, err
	}
	return oci.VolumeAttachment{}, ociError("attach volume "+req.VolumeID, err, ebsprovider.ErrUnavailable)
}

// heldElsewhere refuses a publish of a volume attached to another instance.
func (p *Provider) heldElsewhere(req ebsprovider.PublishVolumeRequest, attached []oci.VolumeAttachment) error {
	for _, a := range attached {
		if a.InstanceID != p.cfg.InstanceID {
			return fmt.Errorf("%w: volume %s is attached to instance %s", ebsprovider.HeldElsewhereError(req.SchemaVersion), req.VolumeID, a.InstanceID)
		}
	}
	return nil
}

func (p *Provider) awaitAttached(ctx context.Context, attachmentID string) (oci.VolumeAttachment, error) {
	var a oci.VolumeAttachment
	err := p.waitFor(ctx, p.cfg.AttachTimeout, "attachment "+attachmentID+" attaching", func(ctx context.Context) (bool, error) {
		var err error
		if a, err = p.cfg.Client.GetVolumeAttachment(ctx, attachmentID); err != nil {
			return false, ociError("get volume attachment", err)
		}
		switch a.State {
		case oci.AttachmentAttached:
			return true, nil
		case oci.AttachmentAttaching:
			return false, nil
		default:
			return false, fmt.Errorf("%w: attachment %s is %s", ebsprovider.ErrUnavailable, attachmentID, a.State)
		}
	})
	return a, err
}

// UnpublishVolume logs out of the volume's session on this node, detaches it
// from this node's instance, and waits for OCI to report it DETACHED, the
// point after which the old session can write nothing. NoSeal changes nothing.
func (p *Provider) UnpublishVolume(ctx context.Context, req ebsprovider.UnpublishVolumeRequest) (*ebsprovider.UnpublishedVolume, error) {
	if err := ebsprovider.CheckUnpublishVersion(req); err != nil {
		return nil, err
	}
	if req.VolumeID == "" || req.NodeID == "" {
		return nil, fmt.Errorf("%w: volume and node IDs are required", ebsprovider.ErrInvalidArgument)
	}
	if err := p.checkNode(req.NodeID); err != nil {
		return nil, err
	}
	unlock := p.lockVolume(req.VolumeID)
	defer unlock()

	result := &ebsprovider.UnpublishedVolume{}
	v, ok, err := p.findVolume(ctx, req.VolumeID, req.Handle)
	if err != nil || !ok {
		return result, err
	}
	attached, err := p.attachments(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	tornDown := false
	for _, a := range attached {
		if a.InstanceID != p.cfg.InstanceID {
			continue
		}
		// A device that outlives a failed logout must open to no later guest.
		if err := selinux.CloseExport(p.labeler(), ByPathDevice(targetOf(a))); err != nil {
			slog.WarnContext(ctx, "ocibsd: cannot close the device label", "volume", req.VolumeID, "err", err)
		}
		if err := p.cfg.Initiator.Logout(ctx, targetOf(a)); err != nil {
			return nil, fmt.Errorf("%w: log out of volume %s: %w", ebsprovider.ErrUnavailable, req.VolumeID, err)
		}
		if a.State != oci.AttachmentDetaching {
			err := p.cfg.Client.DetachVolume(ctx, a.ID)
			if err != nil && !errors.Is(err, oci.ErrNotFound) && !errors.Is(err, oci.ErrConflict) {
				return nil, ociError("detach volume "+req.VolumeID, err)
			}
		}
		if err := p.awaitDetached(ctx, a.ID); err != nil {
			return nil, err
		}
		tornDown = true
	}
	result.TornDown = tornDown && req.SchemaVersion >= ebsprovider.NoSealSchemaVersion
	return result, nil
}

func (p *Provider) awaitDetached(ctx context.Context, attachmentID string) error {
	return p.waitFor(ctx, p.cfg.DetachTimeout, "attachment "+attachmentID+" detaching", func(ctx context.Context) (bool, error) {
		a, err := p.cfg.Client.GetVolumeAttachment(ctx, attachmentID)
		if errors.Is(err, oci.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, ociError("get volume attachment", err)
		}
		return a.State == oci.AttachmentDetached, nil
	})
}

// sessionClosed reports whether this node holds no session to t. A session
// list it cannot read counts as open, so a rollback keeps the session.
func (p *Provider) sessionClosed(ctx context.Context, t Target) bool {
	sessions, err := p.cfg.Initiator.Sessions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "ocibsd: cannot list iSCSI sessions; a failed label keeps the session", "iqn", t.IQN, "err", err)
		return false
	}
	return !slices.Contains(sessions, t)
}
