package ebsmetadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// CloneIntent is an accepted platform weights clone, written before its
// provider request. It is kept outside the volume namespace, so describe,
// attach, completion and discard never treat it as a volume.
type CloneIntent struct {
	SchemaVersion    uint16            `json:"schema_version"`
	AccountID        string            `json:"account_id"`
	VolumeID         string            `json:"volume_id"`
	AvailabilityZone string            `json:"availability_zone"`
	SnapshotID       string            `json:"snapshot_id"`
	SourceVolumeID   string            `json:"source_volume_id"`
	CapacityGiB      uint64            `json:"capacity_gib"`
	VolumeType       string            `json:"volume_type"`
	IOPS             int               `json:"iops"`
	Throughput       int               `json:"throughput"`
	Parameters       json.RawMessage   `json:"parameters,omitempty"`
	Encrypted        bool              `json:"encrypted"`
	ProviderBinding  string            `json:"provider_binding"`
	Tags             map[string]string `json:"tags,omitempty"`
	// Parent names the record that acknowledged VolumeID before this write.
	Parent     string    `json:"parent"`
	AcceptedAt time.Time `json:"accepted_at"`
}

const cloneIntentPrefix = "spinifex/ebsmetadata/v2/clone-intents/"

// CloneIntentKey keys an intent under its own account, apart from volumes.
func CloneIntentKey(accountID, volumeID string) (string, error) {
	return partitionedKey("clone-intents", accountID, volumeID)
}

// CreateCloneIntent writes intent only when none exists for its volume ID.
// A refusal wraps objectstore.ErrPreconditionFailed; an unknown outcome wraps
// ErrVolumeWriteAmbiguous.
func (s *Store) CreateCloneIntent(ctx context.Context, intent CloneIntent) error {
	putter, err := s.conditional()
	if err != nil {
		return err
	}
	key, err := CloneIntentKey(intent.AccountID, intent.VolumeID)
	if err != nil {
		return err
	}
	intent.SchemaVersion = SchemaVersion
	data, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("marshal clone intent: %w", err)
	}
	return s.putVolumeIf(ctx, putter, key, data, objectstore.WriteCondition{IfNoneMatch: true})
}

// GetCloneIntent reads the intent for volumeID under accountID.
func (s *Store) GetCloneIntent(ctx context.Context, accountID, volumeID string) (CloneIntent, error) {
	key, err := CloneIntentKey(accountID, volumeID)
	if err != nil {
		return CloneIntent{}, err
	}
	data, err := s.get(ctx, key)
	if err != nil {
		return CloneIntent{}, err
	}
	var intent CloneIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return CloneIntent{}, fmt.Errorf("%w: clone intent %s: %w", ErrCorruptDocument, volumeID, err)
	}
	if intent.SchemaVersion != SchemaVersion || intent.AccountID != accountID || intent.VolumeID != volumeID {
		return CloneIntent{}, fmt.Errorf("%w: clone intent %s does not match its key", ErrCorruptDocument, volumeID)
	}
	return intent, nil
}

// ListCloneIntentsPartial returns one account's clone intents and the ones it
// could not read, like ListVolumesPartial. An intent filed under another
// account is reported as unreadable.
func (s *Store) ListCloneIntentsPartial(ctx context.Context, accountID string) ([]CloneIntent, []UnreadableDocument, error) {
	if s == nil || s.objects == nil {
		return nil, nil, errors.New("metadata store is not configured")
	}
	prefix, err := accountPrefix(cloneIntentPrefix, accountID)
	if err != nil {
		return nil, nil, err
	}
	decoded, unreadable, err := collectDocuments(ctx, s, prefix, unmarshalCloneIntent, listPartial)
	if err != nil {
		return nil, nil, err
	}
	for i := range unreadable {
		unreadable[i].AccountID = accountID
	}
	intents := make([]CloneIntent, 0, len(decoded))
	for _, intent := range decoded {
		if intent.AccountID != accountID {
			key, _ := CloneIntentKey(accountID, intent.VolumeID)
			unreadable = append(unreadable, UnreadableDocument{Key: key, AccountID: accountID, ID: intent.VolumeID,
				Err: fmt.Errorf("%w: clone intent %s names account %s", ErrCorruptDocument, intent.VolumeID, intent.AccountID)})
			continue
		}
		intents = append(intents, intent)
	}
	return intents, unreadable, nil
}

// DeleteCloneIntent removes the intent for volumeID under accountID. An
// absent intent counts as removed.
func (s *Store) DeleteCloneIntent(ctx context.Context, accountID, volumeID string) error {
	if s == nil || s.objects == nil {
		return errors.New("metadata store is not configured")
	}
	key, err := CloneIntentKey(accountID, volumeID)
	if err != nil {
		return err
	}
	_, err = s.objects.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil && !objectstore.IsNoSuchKeyError(err) {
		return err
	}
	return nil
}

func unmarshalCloneIntent(data []byte) (CloneIntent, error) {
	var intent CloneIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return CloneIntent{}, fmt.Errorf("%w: clone intent: %w", ErrCorruptDocument, err)
	}
	if intent.SchemaVersion != SchemaVersion || intent.VolumeID == "" || intent.SnapshotID == "" || intent.AccountID == "" {
		return CloneIntent{}, fmt.Errorf("%w: clone intent schema version %d, volume ID %q, snapshot ID %q or account %q",
			ErrCorruptDocument, intent.SchemaVersion, intent.VolumeID, intent.SnapshotID, intent.AccountID)
	}
	return intent, nil
}
