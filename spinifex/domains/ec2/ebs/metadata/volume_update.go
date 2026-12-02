package ebsmetadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// The volume states a document can hold. An empty State reads as available.
const (
	VolumeStateCreating  = "creating"
	VolumeStateAvailable = "available"
	VolumeStateInUse     = "in-use"
	VolumeStateDeleting  = "deleting"
)

var (
	// ErrConditionalWriteUnsupported is every volume write on a store that
	// cannot write conditionally. Nothing falls back to an unconditional write.
	ErrConditionalWriteUnsupported = errors.New("object store does not support conditional writes")
	// ErrVolumeContended is an update that lost every compare-and-set round.
	ErrVolumeContended = errors.New("volume document kept changing")
	// ErrVolumeWriteAmbiguous is a write whose outcome is unknown. It may have
	// landed, so it is never reported as done.
	ErrVolumeWriteAmbiguous = errors.New("volume document write outcome unknown")
	// ErrIllegalVolumeTransition is a move the transition table refuses.
	ErrIllegalVolumeTransition = errors.New("illegal volume state transition")
)

// volumeUpdateAttempts bounds the compare-and-set rounds of UpdateVolume.
const volumeUpdateAttempts = 5

// Attachment identifies one attachment. AttachedAt tells apart successive
// attachments of the same instance.
type Attachment struct {
	InstanceID string
	AttachedAt time.Time
}

// Attachment returns the attachment the document records, zero when none.
func (v Volume) Attachment() Attachment {
	return Attachment{InstanceID: v.AttachedInstance, AttachedAt: v.AttachedAt}
}

// IsZero reports no attachment.
func (a Attachment) IsZero() bool { return a.InstanceID == "" }

// Same reports the same attachment: the same instance, attached at the same time.
func (a Attachment) Same(b Attachment) bool {
	return a.InstanceID == b.InstanceID && a.AttachedAt.Equal(b.AttachedAt)
}

// EffectiveState reads an empty State as available.
func (v Volume) EffectiveState() string {
	if v.State == "" {
		return VolumeStateAvailable
	}
	return v.State
}

// CheckVolumeTransition is the volume state machine. Deleting is final: only
// the reclaim reaper leaves it, by removing the document.
func CheckVolumeTransition(from, to Volume) error {
	f, t := from.EffectiveState(), to.EffectiveState()
	fa, ta := from.Attachment(), to.Attachment()
	sameAttachment := fa.Same(ta) && from.DeviceName == to.DeviceName
	switch {
	case f == t:
		if sameAttachment {
			return nil
		}
		// An available document that still names an attachment may be cleared.
		if f == VolumeStateAvailable && !fa.IsZero() && ta.IsZero() && to.DeviceName == "" {
			return nil
		}
	case f == VolumeStateDeleting:
	case f == VolumeStateCreating && t == VolumeStateAvailable:
		if fa.IsZero() && ta.IsZero() {
			return nil
		}
	case f == VolumeStateAvailable && t == VolumeStateInUse:
		if fa.IsZero() && !ta.IsZero() && !ta.AttachedAt.IsZero() {
			return nil
		}
	case f == VolumeStateInUse && t == VolumeStateAvailable:
		if !fa.IsZero() && ta.IsZero() && to.DeviceName == "" {
			return nil
		}
	case f == VolumeStateAvailable && t == VolumeStateDeleting:
		if fa.IsZero() && ta.IsZero() {
			return nil
		}
	}
	return fmt.Errorf("%w: %s (attached %q) to %s (attached %q)", ErrIllegalVolumeTransition, f, fa.InstanceID, t, ta.InstanceID)
}

func (s *Store) conditional() (objectstore.ConditionalPutter, error) {
	if s == nil || s.objects == nil {
		return nil, errors.New("metadata store is not configured")
	}
	putter, ok := s.objects.(objectstore.ConditionalPutter)
	if !ok {
		return nil, ErrConditionalWriteUnsupported
	}
	return putter, nil
}

// CreateVolume writes a new volume document only when none exists. A refusal
// wraps objectstore.ErrPreconditionFailed: a document of that ID exists.
func (s *Store) CreateVolume(ctx context.Context, volume Volume) error {
	putter, err := s.conditional()
	if err != nil {
		return err
	}
	key, err := VolumeKey(volume.TenantID, volume.VolumeID)
	if err != nil {
		return err
	}
	data, err := MarshalVolume(volume)
	if err != nil {
		return fmt.Errorf("marshal volume metadata: %w", err)
	}
	return s.putVolumeIf(ctx, putter, key, data, objectstore.WriteCondition{IfNoneMatch: true})
}

// UpdateVolume applies mutate to the current document and writes it with
// If-Match, reading again and calling mutate again when another writer won.
// An error from mutate or from the transition table writes nothing.
func (s *Store) UpdateVolume(ctx context.Context, accountID, volumeID string, mutate func(*Volume) error) (Volume, error) {
	putter, err := s.conditional()
	if err != nil {
		return Volume{}, err
	}
	key, err := VolumeKey(accountID, volumeID)
	if err != nil {
		return Volume{}, err
	}
	for range volumeUpdateAttempts {
		current, etag, err := s.getVolumeTagged(ctx, key)
		if err != nil {
			return Volume{}, err
		}
		next := current
		next.Tags = cloneTags(current.Tags)
		if err := mutate(&next); err != nil {
			return Volume{}, err
		}
		if next.VolumeID != current.VolumeID || next.TenantID != current.TenantID {
			return Volume{}, fmt.Errorf("volume %s: an update may not change the volume or account ID", volumeID)
		}
		if err := CheckVolumeTransition(current, next); err != nil {
			return Volume{}, err
		}
		data, err := MarshalVolume(next)
		if err != nil {
			return Volume{}, fmt.Errorf("marshal volume metadata: %w", err)
		}
		err = s.putVolumeIf(ctx, putter, key, data, objectstore.WriteCondition{IfMatch: etag})
		if errors.Is(err, objectstore.ErrPreconditionFailed) {
			continue
		}
		if err != nil {
			return Volume{}, err
		}
		return next, nil
	}
	return Volume{}, fmt.Errorf("%w: %s", ErrVolumeContended, volumeID)
}

// VolumeDocumentAbsent reports a create whose document is confirmed absent,
// so the provider volume it made may be rolled back. A refusal proves a
// document of that ID exists, and an unreadable key proves nothing.
func (s *Store) VolumeDocumentAbsent(ctx context.Context, accountID, volumeID string, createErr error) bool {
	if errors.Is(createErr, objectstore.ErrPreconditionFailed) {
		return false
	}
	_, err := s.GetVolume(ctx, accountID, volumeID)
	return objectstore.IsNoSuchKeyError(err)
}

// putVolumeIf maps a store error: a refusal and an absent key are definite,
// and every other failure is ambiguous.
func (s *Store) putVolumeIf(ctx context.Context, putter objectstore.ConditionalPutter, key string, data []byte, cond objectstore.WriteCondition) error {
	_, err := putter.PutObjectIf(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), Body: bytes.NewReader(data),
		ContentType: aws.String("application/json"),
	}, cond)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, objectstore.ErrPreconditionFailed), objectstore.IsNoSuchKeyError(err),
		errors.Is(err, objectstore.ErrUnsafeKey):
		return err
	default:
		return fmt.Errorf("%w: %w", ErrVolumeWriteAmbiguous, err)
	}
}

func (s *Store) getVolumeTagged(ctx context.Context, key string) (Volume, string, error) {
	result, err := s.objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return Volume{}, "", err
	}
	defer result.Body.Close()
	data, err := io.ReadAll(result.Body)
	if err != nil {
		return Volume{}, "", err
	}
	etag := aws.StringValue(result.ETag)
	if etag == "" {
		return Volume{}, "", fmt.Errorf("volume document %s was read with no ETag", key)
	}
	volume, err := UnmarshalVolume(data)
	return volume, etag, err
}

func cloneTags(tags map[string]string) map[string]string {
	if tags == nil {
		return nil
	}
	out := make(map[string]string, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}
