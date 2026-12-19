package migrationv1

import "strings"

// CapabilityContractVersion is the version of the capability shapes below. A
// reply with a lower version keeps the migration gate closed.
const CapabilityContractVersion = 1

// Capability roles. Each configured process of a role answers on its own
// subject, so a gateway and a daemon on one node never answer for each other.
const (
	RoleGateway = "awsgw"
	RoleDaemon  = "daemon"
)

// Missing wiring categories. A process lists each one it cannot prove, and a
// reply that lists any keeps the migration gate closed.
const (
	// MissingAdmissionSeal: a migration writer can admit work for a sealed account.
	MissingAdmissionSeal = "admission-seal"
	// MissingParticipantComposition: account delete or its resumer does not
	// compose the migration participant.
	MissingParticipantComposition = "participant-composition"
	// MissingParticipantRoutes: the participant inventory and command are not served.
	MissingParticipantRoutes = "participant-routes"
	// MissingCleanupLoop: the cleanup loop for terminated accounts is not running.
	MissingCleanupLoop = "cleanup-loop"
	// MissingOwnerWiring: migration is enabled on the process, but its owner
	// services did not start.
	MissingOwnerWiring = "owner-wiring"
)

// ValidMissing reports whether category is one of the fixed categories above.
func ValidMissing(category string) bool {
	switch category {
	case MissingAdmissionSeal, MissingParticipantComposition, MissingParticipantRoutes, MissingCleanupLoop, MissingOwnerWiring:
		return true
	}
	return false
}

// ValidCapabilityRole reports whether role is a capability role.
func ValidCapabilityRole(role string) bool {
	return role == RoleGateway || role == RoleDaemon
}

// ValidCapabilityNode reports whether node is exactly one NATS subject token.
func ValidCapabilityNode(node string) bool {
	return node != "" && !strings.ContainsAny(node, ".*>\t\n\r ")
}

// CapabilitySubject is the read-only capability route of one process.
func CapabilitySubject(role, node string) string {
	return "migration.v1.Capability." + role + "." + node
}

// CapabilityRequest asks one process for its migration capability.
// CorrelationRef is opaque and grants nothing.
type CapabilityRequest struct {
	Node           string `json:"node"`
	Role           string `json:"role"`
	CorrelationRef string `json:"correlation_ref,omitempty"`
}

// CapabilityReply reports one process's capability at the moment it was
// sent. It carries no account data.
type CapabilityReply struct {
	Node            string   `json:"node"`
	Role            string   `json:"role"`
	ContractVersion int      `json:"contract_version"`
	Missing         []string `json:"missing,omitempty"`
	CorrelationRef  string   `json:"correlation_ref,omitempty"`
}
