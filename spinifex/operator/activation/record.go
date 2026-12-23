// Package activation holds the cluster activation record: the cluster id, the
// operator email and whether that email is confirmed. The gateway serves it to
// the console before sign-in and keeps it current with the activation API.
package activation

import (
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// RecordVersion is the only record schema this build reads or writes.
const RecordVersion = 1

// Mode says whether the console waits for activation.
type Mode string

const (
	// ModeRequired blocks console sign-in until the email is confirmed.
	ModeRequired Mode = "required"
	// ModeOff is a cluster with call home off: no gate and no outbound call.
	ModeOff Mode = "off"
)

// State is the confirmation state of the cluster email.
type State string

const (
	StateNoEmail   State = "no-email"
	StatePending   State = "pending"
	StateActivated State = "activated"
)

// Record is the one activation record of a cluster, in the cluster config
// bucket. State holds only pending or activated; no-email is derived.
type Record struct {
	Version   int    `json:"version"`
	ClusterID string `json:"cluster_id"`
	Email     string `json:"email,omitempty"`
	// PendingEmail replaces Email on an activated cluster only once its code
	// is confirmed, so the verified contact is never lost to a typo.
	PendingEmail string `json:"pending_email,omitempty"`
	Mode         Mode   `json:"mode"`
	State        State  `json:"state"`
	// StartSent is set once the activation API has accepted a /start for
	// this email, so a restart does not send a second code.
	StartSent    bool      `json:"start_sent,omitempty"`
	Latest       string    `json:"latest,omitempty"`
	ChangelogURL string    `json:"changelog_url,omitempty"`
	LatestAt     time.Time `json:"latest_at,omitzero"`
	// LatestCheckedAt is the last claimed /status call, whether it succeeded
	// or not; LatestAt is the last successful answer.
	LatestCheckedAt time.Time `json:"latest_checked_at,omitzero"`
}

// Seed is the activation input that spinifex.toml carries.
type Seed struct {
	ClusterID  string
	Email      string
	Activation string
}

// NewRecord builds the first record from the config. A config with no cluster
// id is an upgraded cluster: it gets a new id and is gated like a new one.
func NewRecord(seed Seed) (Record, error) {
	rec := Record{
		Version:   RecordVersion,
		ClusterID: strings.TrimSpace(seed.ClusterID),
		Email:     strings.TrimSpace(seed.Email),
		Mode:      ModeRequired,
		State:     StatePending,
	}
	if rec.ClusterID == "" {
		id, err := NewClusterID()
		if err != nil {
			return Record{}, err
		}
		rec.ClusterID = id
	} else if Mode(strings.TrimSpace(seed.Activation)) == ModeOff {
		rec.Mode = ModeOff
	}
	if rec.Email != "" && ValidateEmail(rec.Email) != nil {
		rec.Email = ""
	}
	return rec, nil
}

// PublicState is the state the console sees.
func (r *Record) PublicState() State {
	switch {
	case r.State == StateActivated:
		return StateActivated
	case r.Email == "":
		return StateNoEmail
	default:
		return StatePending
	}
}

// Gated reports whether the console must wait for activation.
func (r *Record) Gated() bool {
	return r.Mode == ModeRequired && r.State != StateActivated
}

// NewClusterID returns a random UUIDv4.
func NewClusterID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate cluster id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

var clusterIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ValidClusterID reports whether id is a lower-case UUIDv4.
func ValidClusterID(id string) bool {
	return clusterIDRE.MatchString(id)
}

// ShortID is the part of a cluster id that is safe to log.
func ShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// The check catches obvious typos only; it does not try to validate RFC 5321.
var emailRE = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

// ErrInvalidEmail marks an address that fails ValidateEmail.
var ErrInvalidEmail = errors.New("invalid email address")

// emailError is an ErrInvalidEmail whose text names only the problem.
type emailError struct{ msg string }

func (e emailError) Error() string        { return e.msg }
func (e emailError) Is(target error) bool { return target == ErrInvalidEmail }

// ValidateEmail returns nil if addr is a plausible email address.
func ValidateEmail(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return emailError{"email is required"}
	}
	if !emailRE.MatchString(addr) {
		return emailError{fmt.Sprintf("%q is not a valid email address", addr)}
	}
	return nil
}

// MaskEmail keeps the first character of the local part and the domain:
// "alice@example.com" becomes "a***@example.com".
func MaskEmail(addr string) string {
	local, domain, ok := strings.Cut(addr, "@")
	if !ok || local == "" {
		return ""
	}
	return local[:1] + "***@" + domain
}
