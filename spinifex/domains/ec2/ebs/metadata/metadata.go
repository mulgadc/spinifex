// Package ebsmetadata owns Spinifex's control-plane view of EBS resources.
// These documents deliberately do not mirror viperblock's VBState schema.
package ebsmetadata

import (
	"encoding/json"
	"errors"
	"fmt"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"strings"
	"time"
)

// SchemaVersion is the document's field generation, and moves independently of
// the key layout's v2 prefix. They start aligned on a fresh install and are not
// promised to stay so: adding a field bumps this without re-keying anything.
const SchemaVersion uint16 = 2

// ErrCorruptDocument wraps decode and schema-version failures so callers can
// tell a document that exists but cannot be read from one that is absent. The
// two deserve different answers: salvage versus not-found.
var ErrCorruptDocument = errors.New("corrupt EBS metadata document")

// ErrInvalidID is an ID that cannot name a document, so no document has it.
var ErrInvalidID = errors.New("invalid EBS metadata ID")

// Volume is the control-plane record used for EC2 Describe/Modify/attachment
// operations. ProviderHandle is opaque and is never decoded by the API layer.
type Volume struct {
	SchemaVersion       uint16              `json:"schema_version"`
	VolumeID            string              `json:"volume_id"`
	VolumeName          string              `json:"volume_name,omitempty"`
	TenantID            string              `json:"tenant_id"`
	CapacityGiB         uint64              `json:"capacity_gib"`
	State               string              `json:"state"`
	CreatedAt           time.Time           `json:"created_at"`
	AttachedAt          time.Time           `json:"attached_at,omitzero"`
	AvailabilityZone    string              `json:"availability_zone"`
	AttachedInstance    string              `json:"attached_instance,omitempty"`
	DeviceName          string              `json:"device_name,omitempty"`
	VolumeType          string              `json:"volume_type"`
	IOPS                int                 `json:"iops"`
	Throughput          int                 `json:"throughput,omitempty"`
	Tags                map[string]string   `json:"tags,omitempty"`
	SnapshotID          string              `json:"snapshot_id,omitempty"`
	DeleteOnTermination bool                `json:"delete_on_termination,omitempty"`
	Encrypted           bool                `json:"encrypted,omitempty"`
	ProviderHandle      string              `json:"provider_handle,omitempty"`
	Modification        *VolumeModification `json:"modification,omitempty"`
}

// VolumeModification is the control-plane record of a completed or in-flight
// ModifyVolume operation, read back by DescribeVolumesModifications. It owns
// its own fields rather than reusing viperblock.VolumeModification: this
// package must stay free of viperblock types. VolumeID is deliberately not
// duplicated here — callers have it from the owning Volume.
type VolumeModification struct {
	ModificationState  string    `json:"modification_state"`
	Progress           int64     `json:"progress"`
	StatusMessage      string    `json:"status_message,omitempty"`
	OriginalSize       int64     `json:"original_size"`
	OriginalIOPS       int64     `json:"original_iops"`
	OriginalVolumeType string    `json:"original_volume_type"`
	TargetSize         int64     `json:"target_size"`
	TargetIOPS         int64     `json:"target_iops"`
	TargetVolumeType   string    `json:"target_volume_type"`
	StartTime          time.Time `json:"start_time"`
	EndTime            time.Time `json:"end_time,omitzero"`
}

// Snapshot is the control-plane record used for EC2 snapshot operations. It
// deliberately excludes viperblock's own half of the snapshot prefix — the
// block checkpoint and config.json — which stays at the bucket root.
type Snapshot struct {
	SchemaVersion    uint16            `json:"schema_version"`
	SnapshotID       string            `json:"snapshot_id"`
	VolumeID         string            `json:"volume_id"`
	VolumeSize       int64             `json:"volume_size"`
	State            string            `json:"state"`
	Progress         string            `json:"progress"`
	StartTime        time.Time         `json:"start_time"`
	Description      string            `json:"description"`
	Encrypted        bool              `json:"encrypted"`
	OwnerID          string            `json:"owner_id"`
	AvailabilityZone string            `json:"availability_zone"`
	Tags             map[string]string `json:"tags,omitempty"`
	ProviderHandle   string            `json:"provider_handle,omitempty"`
	// DeleteRequested is a DeleteSnapshot accepted before the snapshot could be
	// deleted; the snapshot is hidden from then on and the reaper deletes it.
	DeleteRequested bool `json:"delete_requested,omitempty"`
	// AmbiguousCreate is set before every provider CreateSnapshot call and kept
	// while any call on the document went unanswered, as one may still be accepted.
	AmbiguousCreate bool `json:"ambiguous_create,omitempty"`
	// TombstonedAt is when a deleted AmbiguousCreate snapshot's document became
	// a tombstone, under which a late-accepted snapshot of its ID is deleted.
	TombstonedAt time.Time `json:"tombstoned_at,omitzero"`
}

// SnapshotIndexDeleteFence is the entry DeleteVolume writes into a volume's
// snapshot-index list before it records the delete. It is never a snapshot ID,
// and a writer that finds it adds no snapshot of the volume.
const SnapshotIndexDeleteFence = "!deleting"

// HasDeleteFence reports a volume's index list that carries the delete fence.
// The fence is written only on a list with no snapshot IDs, and no ID is added
// after it, so a fenced list holds the fence alone.
func HasDeleteFence(list []string) bool {
	return len(list) == 1 && list[0] == SnapshotIndexDeleteFence
}

// SnapshotIDsOf returns the snapshot IDs in a volume's index list, without the
// delete fence, and whether the fence is present.
func SnapshotIDsOf(list []string) (ids []string, fenced bool) {
	for _, id := range list {
		if id == SnapshotIndexDeleteFence {
			fenced = true
			continue
		}
		ids = append(ids, id)
	}
	return ids, fenced
}

// Hidden reports a snapshot a customer has deleted: it is absent to every
// request, and only the reaper still acts on its document.
func (s Snapshot) Hidden() bool {
	return s.DeleteRequested || !s.TombstonedAt.IsZero()
}

// Tombstoned reports a document kept only to catch a late-accepted create.
func (s Snapshot) Tombstoned() bool {
	return !s.TombstonedAt.IsZero()
}

// SnapshotStateCompleted is the one snapshot state a consumer may use.
const SnapshotStateCompleted = "completed"

// The states of an AMI document. A CreateImage's AMI is pending until its
// snapshot settles; available is the one state an instance may launch from.
const (
	AMIStatePending   = "pending"
	AMIStateAvailable = "available"
	AMIStateFailed    = "failed"
)

// Ready reports a snapshot whose contents a consumer may read.
func (s Snapshot) Ready() bool {
	return s.State == SnapshotStateCompleted
}

// NotReadyError is the IncorrectState a consumer answers for a snapshot that
// is not Ready.
func (s Snapshot) NotReadyError() error {
	return awserrors.Errorf(awserrors.ErrorIncorrectState, "Snapshot is in invalid state - %s", s.State)
}

// RootDeviceName is the device every image this platform serves reports as its
// root. DescribeImages returns it, so it is also the name a caller's root block
// device mapping carries, and the name that says which mapping is the root.
const RootDeviceName = "/dev/sda1"

// AMI is the control-plane record used for EC2 image operations.
type AMI struct {
	SchemaVersion   uint16            `json:"schema_version"`
	ImageID         string            `json:"image_id"`
	Name            string            `json:"name"`
	Description     string            `json:"description,omitempty"`
	Architecture    string            `json:"architecture"`
	PlatformDetails string            `json:"platform_details"`
	CreationDate    time.Time         `json:"creation_date"`
	RootDeviceType  string            `json:"root_device_type"`
	Virtualization  string            `json:"virtualization"`
	ImageOwnerAlias string            `json:"image_owner_alias"`
	VolumeSizeGiB   uint64            `json:"volume_size_gib"`
	SnapshotID      string            `json:"snapshot_id,omitempty"`
	BootMode        string            `json:"boot_mode,omitempty"`
	EnaSupport      *bool             `json:"ena_support,omitempty"`
	Distro          string            `json:"distro,omitempty"`
	DistroFamily    string            `json:"distro_family,omitempty"`
	Tags            map[string]string `json:"tags,omitempty"`
	SourceDigest    *ImageDigest      `json:"source_digest,omitempty"`
	State           string            `json:"state,omitempty"`
	// SourceInstanceID names the instance CreateImage made the image from.
	SourceInstanceID string `json:"source_instance_id,omitempty"`
	// ImdsSupport is "v2.0" for an image whose instances require IMDSv2.
	ImdsSupport string `json:"imds_support,omitempty"`
	// RootIOPS and RootThroughput are the root volume's performance at CreateImage.
	RootIOPS       int `json:"root_iops,omitempty"`
	RootThroughput int `json:"root_throughput,omitempty"`
	// UEFIData names the image's own UEFI variable store object; nil launches
	// from the node's VARS template.
	UEFIData *UEFIDataRef `json:"uefi_data,omitempty"`
	// DeregistrationProtection is the protection state; empty is disabled.
	DeregistrationProtection string `json:"deregistration_protection,omitempty"`
	// DeprecationTime is when EnableImageDeprecation deprecates the image;
	// nil means the image is never deprecated.
	DeprecationTime *time.Time `json:"deprecation_time,omitempty"`
}

// The DeregistrationProtection states EC2 renders for an image.
const (
	DeregistrationProtectionDisabled               = "disabled"
	DeregistrationProtectionEnabledWithoutCooldown = "enabled-without-cooldown"
)

// DeregistrationProtectionState renders the stored protection, an absent
// field being AWS's default of disabled.
func (a AMI) DeregistrationProtectionState() string {
	if a.DeregistrationProtection == "" {
		return DeregistrationProtectionDisabled
	}
	return a.DeregistrationProtection
}

// Available reports an AMI an instance may launch from or a copy may read. An
// empty State predates the field, and every such image is complete.
func (a AMI) Available() bool {
	return a.State == "" || a.State == AMIStateAvailable
}

// UnavailableError is the InvalidAMIID.Unavailable answer for imageID, whose
// document is a, when a is not Available.
func (a AMI) UnavailableError(imageID string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidAMIIDUnavailable, "The image '%s' is %s, not available.", imageID, a.State)
}

// amiReadFailedMessage is the fixed, client-safe reason for an AMI document a
// node cannot read or decode. Placement matches it after the reply crosses NATS.
const amiReadFailedMessage = "The image metadata could not be read. Retry your request."

// AMIReadError is the ServerInternal answer for an AMI document a node cannot
// read or decode.
func AMIReadError() error {
	return awserrors.Errorf(awserrors.ErrorServerInternal, "%s", amiReadFailedMessage)
}

// IsAMIReadError reports whether err carries exactly the AMIReadError code and
// message, as rebuilt from a node's encoded reply.
func IsAMIReadError(err error) bool {
	code, message, ok := awserrors.ResolveErrorDetail(err)
	return ok && code == awserrors.ErrorServerInternal && message == amiReadFailedMessage
}

// UEFIDataRef names an image's UEFI variable store object and the firmware it
// was written under, so a launch can check the firmware without reading it.
type UEFIDataRef struct {
	Key      string       `json:"key"`
	Firmware UEFIFirmware `json:"firmware"`
}

// UEFIFirmware is the firmware a variable store was written under.
type UEFIFirmware struct {
	Arch       string `json:"arch"`
	VarsSize   int64  `json:"vars_size"`
	CodeSHA256 string `json:"code_sha256"`
}

// ImageDigest identifies the artifact an AMI was imported from, not the
// volume's current bytes; Verification says who vouched for it.
type ImageDigest struct {
	Algorithm    string `json:"algorithm"`
	Value        string `json:"value"`
	Verification string `json:"verification"`
	Source       string `json:"source,omitempty"`
	Filename     string `json:"filename"`
}

// ImageDigest.Verification values.
const (
	DigestOperator   = "operator"
	DigestCatalog    = "catalog"
	DigestUnverified = "unverified"
)

// VolumeKey keys a volume document under its owning account, so a listing of
// one account's prefix cannot reach another account's document. accountID comes
// from the document's own TenantID, never from the caller.
func VolumeKey(accountID, volumeID string) (string, error) {
	return partitionedKey("volumes", accountID, volumeID)
}

// SnapshotKey keys a snapshot document under its owning account, taken from the
// document's own OwnerID rather than from the caller.
func SnapshotKey(accountID, snapshotID string) (string, error) {
	return partitionedKey("snapshots", accountID, snapshotID)
}

// AMIKey is unpartitioned: an AMI's owner is an alias rather than an account,
// and system images are visible to every account.
func AMIKey(imageID string) (string, error) { return key("amis", imageID) }

// partitionedKey refuses an owning account that is not an account ID, so an
// untenanted document cannot be written, cannot exist, and never has to be
// read. A transposed (id, account) pair fails here too.
func partitionedKey(kind, accountID, id string) (string, error) {
	if !awsidentifiers.IsAccountID(accountID) {
		return "", fmt.Errorf("invalid EBS metadata account ID %q", accountID)
	}
	return key(kind+"/"+accountID, id)
}

// key rejects an ID that would escape or rename its own path segment.
func key(kind, id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return "", fmt.Errorf("%w %q", ErrInvalidID, id)
	}
	return "spinifex/ebsmetadata/v2/" + kind + "/" + id + ".json", nil
}

// MarshalVolume encodes volume as JSON, stamping the current SchemaVersion over
// whatever the caller set.
func MarshalVolume(volume Volume) ([]byte, error) {
	volume.SchemaVersion = SchemaVersion
	return json.Marshal(volume)
}

// UnmarshalVolume decodes a stored volume document. Malformed JSON or a schema
// version other than SchemaVersion returns an error wrapping ErrCorruptDocument.
func UnmarshalVolume(data []byte) (Volume, error) {
	var volume Volume
	if err := json.Unmarshal(data, &volume); err != nil {
		return Volume{}, fmt.Errorf("%w: %w", ErrCorruptDocument, err)
	}
	if volume.SchemaVersion != SchemaVersion {
		return Volume{}, fmt.Errorf("%w: unsupported volume metadata schema version %d", ErrCorruptDocument, volume.SchemaVersion)
	}
	return volume, nil
}

// MarshalSnapshot encodes snapshot as JSON, stamping the current SchemaVersion over
// whatever the caller set.
func MarshalSnapshot(snapshot Snapshot) ([]byte, error) {
	snapshot.SchemaVersion = SchemaVersion
	return json.Marshal(snapshot)
}

// UnmarshalSnapshot decodes a stored snapshot document. Malformed JSON or a schema
// version other than SchemaVersion returns an error wrapping ErrCorruptDocument.
func UnmarshalSnapshot(data []byte) (Snapshot, error) {
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrCorruptDocument, err)
	}
	if snapshot.SchemaVersion != SchemaVersion {
		return Snapshot{}, fmt.Errorf("%w: unsupported snapshot metadata schema version %d", ErrCorruptDocument, snapshot.SchemaVersion)
	}
	return snapshot, nil
}

// MarshalAMI encodes ami as JSON, stamping the current SchemaVersion over
// whatever the caller set.
func MarshalAMI(ami AMI) ([]byte, error) {
	ami.SchemaVersion = SchemaVersion
	return json.Marshal(ami)
}

// UnmarshalAMI decodes a stored AMI document. Malformed JSON or a schema
// version other than SchemaVersion returns an error wrapping ErrCorruptDocument.
func UnmarshalAMI(data []byte) (AMI, error) {
	var ami AMI
	if err := json.Unmarshal(data, &ami); err != nil {
		return AMI{}, fmt.Errorf("%w: %w", ErrCorruptDocument, err)
	}
	if ami.SchemaVersion != SchemaVersion {
		return AMI{}, fmt.Errorf("%w: unsupported AMI metadata schema version %d", ErrCorruptDocument, ami.SchemaVersion)
	}
	return ami, nil
}
