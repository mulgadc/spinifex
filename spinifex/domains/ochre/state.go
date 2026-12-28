// Package ochre owns placement and lifecycle of self-hosted vLLM
// serving VMs: it decides where a model's endpoint runs, launches and probes
// the VM, and persists the result as the single source of truth other
// components (the gateway's inference path) read over NATS.
package ochre

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"
)

// EndpointState is the lifecycle state of one model's serving endpoint.
type EndpointState string

const (
	// StateAbsent is the zero value: no record exists (or it was deleted). Not
	// itself stored — its "record" is simply a missing KV key.
	StateAbsent EndpointState = "ABSENT"
	// StateStarting covers admission through VM launch and the readiness probe.
	StateStarting EndpointState = "STARTING"
	// StateReady means the readiness probe observed a 200 from /v1/models;
	// BaseURL is safe to route inference traffic to.
	StateReady EndpointState = "READY"
	// StateDraining means a delete was requested; the VM is being torn down.
	StateDraining EndpointState = "DRAINING"
)

// ErrIllegalTransition is returned by validateTransition for any state change
// not in the table below.
var ErrIllegalTransition = errors.New("bedrock: illegal endpoint state transition")

// legalTransitions enumerates every allowed from->to move. A STARTING that
// fails (launch error or readiness timeout) goes back to ABSENT — the record
// is deleted rather than parked in a terminal FAILED state — so a retried
// Ensure gets a clean claim instead of piling up dead records.
var legalTransitions = map[EndpointState][]EndpointState{
	StateAbsent:   {StateStarting},
	StateStarting: {StateReady, StateAbsent},
	StateReady:    {StateDraining},
	StateDraining: {StateAbsent},
}

// validateTransition reports whether moving from -> to is legal.
func validateTransition(from, to EndpointState) error {
	if slices.Contains(legalTransitions[from], to) {
		return nil
	}
	return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, from, to)
}

// PendingENI is an acknowledged interface ID and its system subnet.
type PendingENI struct {
	ID       string `json:"id"`
	SubnetID string `json:"subnet_id"`
}

// EndpointRecord is the KV-persisted state of one model's serving endpoint.
// JSON tags are explicit as this struct crosses NATS subjects (DescribeEndpoint).
type EndpointRecord struct {
	AccountID string        `json:"account_id"`
	ModelID   string        `json:"model_id"`
	State     EndpointState `json:"state"`

	InstanceID string `json:"instance_id,omitempty"`
	// NodeID is the cluster node the VM landed on, so a caller can route a
	// node-scoped follow-up (e.g. a terminate) without a fleet-wide fan-out.
	NodeID string `json:"node_id,omitempty"`
	// BaseURL is the vLLM OpenAI-compatible server's base address
	// ("http://{eniIP}:{port}"), set once STARTING reaches READY.
	BaseURL string `json:"base_url,omitempty"`

	// ENIID and WeightsVolumeID are not in the bead's minimum field list but
	// are required to tear the VM down cleanly on DRAINING->ABSENT: without
	// them a delete has no way to find and release these resources again.
	// For a bundle, WeightsVolumeID mirrors the generative (vLLM) member's own
	// volume — see Members for every member's.
	ENIID           string `json:"eni_id,omitempty"`
	WeightsVolumeID string `json:"weights_volume_id,omitempty"`

	// PendingENI names a serving interface the VPC owner acknowledged before it
	// allocated anything. The full inventory write replaces it with ENIID.
	PendingENI *PendingENI `json:"pending_eni,omitempty"`

	// PrivateIP is the bundle's shared serving VM's own system-VPC address.
	// Every member listens here, at its own Members[modelID].Port.
	PrivateIP string `json:"private_ip,omitempty"`

	// Members maps every co-served model this bundle's VM carries to its own
	// port and weights volume. A standalone model is a bundle of one: a
	// single entry keyed by its own ModelID. BaseURL/WeightsVolumeID above
	// mirror the generative member for callers (the reaper's Prometheus
	// scrape, the CLI summary) that only care about the bundle's primary model.
	Members map[string]MemberEndpoint `json:"members,omitempty"`

	CreatedAt time.Time `json:"created_at,omitzero"`
	ReadyAt   time.Time `json:"ready_at,omitzero"`

	// Pinned is the recorded reservation for this endpoint.
	Pinned bool `json:"pinned,omitempty"`
	// OperatorReserved marks a pin an operator made explicitly, as opposed to
	// one a provisioned-throughput commitment made on the same key.
	OperatorReserved bool `json:"operator_reserved,omitempty"`

	// The reaper's persisted observation, kept across leader changes: the last
	// sweep that saw work, the last scrape's queue depth and completed-request
	// count, and the run of consecutive failed scrapes.
	LastActiveAt   time.Time `json:"last_active_at,omitzero"`
	InFlight       int       `json:"in_flight,omitempty"`
	SuccessTotal   float64   `json:"success_total,omitempty"`
	ScrapeFailures int       `json:"scrape_failures,omitempty"`

	// Generation increments on every write and is the CAS single-flight token:
	// a concurrent Ensure that lost the local-mutex race re-reads the record and
	// checks Generation before deciding whether a launch is still needed.
	Generation uint64 `json:"generation"`
}

// LastActive is the last sweep that saw this endpoint serving, or ReadyAt if
// none has. The fallback stops an endpoint quiet since launch reading as idle
// since the zero time.
func (r EndpointRecord) LastActive() time.Time {
	if !r.LastActiveAt.IsZero() {
		return r.LastActiveAt
	}
	return r.ReadyAt
}

// MemberEndpoint is one co-served model's own address within a bundle's
// shared VM: the port it listens on at the record's PrivateIP, the weights
// volume cloned for it, its family, and the engine it serves under. Field order
// mirrors LaunchMemberOutput so runLaunch's MemberEndpoint(m) conversion
// between the two stays a plain type conversion.
type MemberEndpoint struct {
	Port            int    `json:"port"`
	WeightsVolumeID string `json:"weights_volume_id,omitempty"`
	Family          string `json:"family,omitempty"`
	Engine          string `json:"engine,omitempty"`
}

// servingEngine returns the engine m serves under. A record predating the
// Engine field resolves it from the family.
func (m MemberEndpoint) servingEngine() string {
	if m.Engine != "" {
		return m.Engine
	}
	return engineForFamily(m.Family)
}

// engineForFamily returns the engine a family ran under before records named
// their own: familyMeta ran vLLM, every other family ran TEI.
func engineForFamily(family string) string {
	if family == familyMeta {
		return engineVLLM
	}
	return engineTEI
}

// MemberBaseURL returns modelID's own base address within this bundle:
// "http://{PrivateIP}:{port}". Falls back to the legacy BaseURL field when
// Members/PrivateIP are unpopulated for modelID (a record predating this
// field, or a synthetic test fixture), so a bundle-of-one's resolution is
// unaffected.
func (r EndpointRecord) MemberBaseURL(modelID string) string {
	if member, ok := r.Members[modelID]; ok && r.PrivateIP != "" {
		return "http://" + net.JoinHostPort(r.PrivateIP, strconv.Itoa(member.Port))
	}
	return r.BaseURL
}
