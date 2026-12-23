// Package migrationworker runs one OpenTofu command of a migration in an
// isolated systemd worker unit. The daemon prepares a per-run directory,
// serves the worker's control, credential and egress sockets, and stops it.
package migrationworker

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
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
	// StateIn is the checkpoint state that init installs, relative to the run directory.
	StateIn = "in/state"

	// Version is the protocol version of the credential messages.
	Version = 1
	// CtlVersion is the protocol version of the control socket. Version 3
	// sends a checkpoint state into init and returns the state, the lock file
	// and the plan digest after each command.
	CtlVersion = 3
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
	MaxProjectFiles = run.WorkerMaxFiles
	MaxProjectBytes = run.WorkerMaxBytes
)

// Hello is the worker's first message on the control socket.
type Hello struct {
	Version int    `json:"Version"`
	RunID   string `json:"RunID"`
}

// Request is the daemon's answer to Hello: the one command the worker runs.
// PlanDigest is the sha256 of the plan file that an apply must run.
// StateDigest, set only for init, is the sha256 of the state in StateIn.
type Request struct {
	Version     int      `json:"Version"`
	Args        []string `json:"Args"`
	Region      string   `json:"Region"`
	PlanDigest  string   `json:"PlanDigest,omitempty"`
	StateDigest string   `json:"StateDigest,omitempty"`
}

// Event is one message from the worker after the request: an output line, a
// part of the state, the end of the state, or the exit of OpenTofu with its
// error. A run ends with the exit.
type Event struct {
	Line       string    `json:"Line,omitempty"`
	StateChunk []byte    `json:"StateChunk,omitempty"`
	StateEnd   *StateEnd `json:"StateEnd,omitempty"`
	Exit       *int      `json:"Exit,omitempty"`
	Error      string    `json:"Error,omitempty"`
}

// StateEnd closes the state chunks: their total size and sha256, the lock
// file and, after a plan, the sha256 of the plan file.
type StateEnd struct {
	Size       int64  `json:"Size"`
	SHA256     string `json:"SHA256"`
	Lock       []byte `json:"Lock,omitempty"`
	PlanDigest string `json:"PlanDigest,omitempty"`
}

// MaxStateChunk bounds one state chunk.
const MaxStateChunk = 1 << 20

// State and plan files in the worker's project, relative to the project.
const (
	StateFile = "terraform.tfstate"
	LockFile  = ".terraform.lock.hcl"
	PlanFile  = "tfplan"
)

// MaxErrorBytes bounds the error text that the worker reports at its exit.
const MaxErrorBytes = 8 << 10

// CredentialRequest asks the credential socket for the run's session.
type CredentialRequest struct {
	Version int `json:"Version"`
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

// ValidArgs reports whether args is one of the fixed OpenTofu commands.
func ValidArgs(args []string) bool { return run.ValidWorkerArgs(args) }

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
