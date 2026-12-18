// Package migrationworker runs one OpenTofu command of a migration in an
// isolated systemd worker unit. The daemon prepares a per-run directory,
// serves the worker's control, credential and egress sockets, and stops it.
package migrationworker

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"time"
)

const (
	// HostRoot holds one directory per run on the host, private to the daemon.
	HostRoot = "/run/spinifex/migration-worker"
	// MountDir is where the unit binds the run's directory, read-only.
	MountDir = "/run/spinifex-migration-worker"
	// UnitPrefix and UnitSuffix make the unit name of a run ID.
	UnitPrefix = "spinifex-migration-worker@"
	UnitSuffix = ".service"
	// HelperPath is the root helper that starts and stops a worker unit.
	HelperPath = "/usr/local/lib/spinifex/spx-migration-worker-ctl"

	// CtlSocket carries the command, the output and the exit of the worker.
	CtlSocket = "ctl.sock"
	// CredSocket answers the worker's credential_process requests.
	CredSocket = "cred.sock"
	// NetSocket relays one TCP connection to an allowed endpoint per connection.
	NetSocket = "net.sock"
	// ProjectDir holds the OpenTofu project files, relative to the run directory.
	ProjectDir = "in/project"
	// CAFile is the cluster CA that the provider trusts, relative to the run directory.
	CAFile = "in/ca.pem"

	// Version is the protocol version of every socket message.
	Version = 1
)

// Stop bounds. UnitStopTimeout must equal the template's TimeoutStopSec, and
// StopBound plus the exit record must fit in the daemon's shutdown wait.
const (
	UnitStopTimeout = 20 * time.Second
	// HelperSlack covers sudo and systemctl around the unit's own stop.
	HelperSlack = 5 * time.Second
	// EmptyWait bounds the check that the unit's cgroup has no process left.
	EmptyWait = 2 * time.Second
	// RevokeTimeout bounds the revoke of the run's sessions, with its retries.
	RevokeTimeout = 15 * time.Second
	// StopBound is the longest a stop takes from its start to its result.
	StopBound = UnitStopTimeout + HelperSlack + EmptyWait + RevokeTimeout
)

// Limits on what a run hands to the worker.
const (
	MaxProjectFiles = 1024
	MaxProjectBytes = 64 << 20
)

// Hello is the worker's first message on the control socket.
type Hello struct {
	Version int
	RunID   string
}

// Request is the daemon's answer to Hello: the one command the worker runs.
type Request struct {
	Version int
	Args    []string
	Region  string
}

// Event is one message from the worker after the request: an output line, or
// the exit of OpenTofu with its error. A run ends with the exit.
type Event struct {
	Line  string `json:",omitempty"`
	Exit  *int   `json:",omitempty"`
	Error string `json:",omitempty"`
}

// MaxErrorBytes bounds the error text that the worker reports at its exit.
const MaxErrorBytes = 8 << 10

// CredentialRequest asks the credential socket for the run's session.
type CredentialRequest struct {
	Version int
}

// CredentialReply is the credential socket's answer. Error is set on a refusal.
type CredentialReply struct {
	Version         int    `json:"Version"`
	AccessKeyID     string `json:"AccessKeyId,omitempty"`
	SecretAccessKey string `json:"SecretAccessKey,omitempty"`
	SessionToken    string `json:"SessionToken,omitempty"`
	Expiration      string `json:"Expiration,omitempty"`
	Error           string `json:"Error,omitempty"`
}

// commands are the only OpenTofu commands a worker runs, with their fixed flags.
var commands = [][]string{
	{"init", "-input=false", "-no-color", "-json"},
	{"plan", "-input=false", "-no-color", "-json", "-out=tfplan"},
	{"apply", "-input=false", "-no-color", "-json", "tfplan"},
}

// ValidArgs reports whether args is one of the fixed OpenTofu commands.
func ValidArgs(args []string) bool {
	for _, c := range commands {
		if slices.Equal(c, args) {
			return true
		}
	}
	return false
}

// ValidRunID reports whether id is 16 lowercase hexadecimal characters.
func ValidRunID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NewRunID returns a random run ID.
func NewRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// UnitName is the worker unit of a run ID.
func UnitName(runID string) string { return UnitPrefix + runID + UnitSuffix }
