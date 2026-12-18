package migrationv1

// WorkDirContractVersion is the version of the work-directory shapes below.
const WorkDirContractVersion = 1

// Work-directory actions. Present reads; retire removes.
const (
	WorkDirActionPresent = "present"
	WorkDirActionRetire  = "retire"
)

// Work-directory states a reply reports.
const (
	WorkDirAbsent  = "absent"
	WorkDirPresent = "present"
	WorkDirFailed  = "failed"
)

// Reasons for a failed reply. They never carry paths or wire error text.
const (
	WorkDirReasonStoreError    = "store-error"
	WorkDirReasonAuthorityLost = "authority-lost"
)

// WorkDirSubject is one process's work-directory route for action. Each
// process answers on its own subject, with no queue group.
func WorkDirSubject(role, node, action string) string {
	return "migration.v1.WorkDir." + role + "." + node + "." + action
}

// WorkDirRequest asks one process about, or to retire, the account's
// OpenTofu work directory. A retire names the deletion's operation and fence.
type WorkDirRequest struct {
	Node           string `json:"node"`
	Role           string `json:"role"`
	AccountID      string `json:"account_id"`
	OperationID    string `json:"operation_id,omitempty"`
	Fence          uint64 `json:"fence,omitempty"`
	CorrelationRef string `json:"correlation_ref,omitempty"`
}

// WorkDirReply is one process's answer. A retire that succeeded reports
// WorkDirAbsent.
type WorkDirReply struct {
	Node            string `json:"node"`
	Role            string `json:"role"`
	AccountID       string `json:"account_id"`
	ContractVersion int    `json:"contract_version"`
	State           string `json:"state"`
	Reason          string `json:"reason,omitempty"`
	CorrelationRef  string `json:"correlation_ref,omitempty"`
}
