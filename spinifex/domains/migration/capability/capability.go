// Package capability is the migration readiness gate: the responder each
// gateway and daemon serves, and the probe the gateway runs before it admits
// migration work.
package capability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
)

// probeWait bounds one whole probe; every process is probed in parallel.
const probeWait = 3 * time.Second

// probeGrace is how long a probe keeps listening after the expected reply,
// so a second process claiming the same node is caught as a duplicate.
const probeGrace = 150 * time.Millisecond

// Reasons, one per failing process. Each names a category, never wire text.
const (
	ReasonNoReply       = "no-reply"
	ReasonDuplicate     = "duplicate"
	ReasonWrongIdentity = "wrong-identity"
	ReasonWrongRole     = "wrong-role"
	ReasonErrorReply    = "error-reply"
	ReasonMalformed     = "malformed"
	ReasonOldVersion    = "old-version"
	ReasonNotReady      = "not-ready"
	ReasonTransport     = "transport"
	ReasonInvalidNodeID = "invalid-node-id"
	ReasonRosterUnknown = "configured-node-set-unknown"
	ReasonCancelled     = "cancelled"
	ReasonUnsettled     = "unsettled"
	ReasonCorrelation   = "wrong-correlation"
)

// Roster is the configured process set: the nodes that run awsgw and the
// nodes that run the daemon, whether or not they enable migration.
type Roster struct {
	Gateways []string
	Daemons  []string
}

// Process is one probed process and why it is not ready, if it is not.
type Process struct {
	Role    string
	Node    string
	Missing []string
	Reason  string
}

// Report is one probe's result, one entry per configured process.
type Report struct {
	Ready     bool
	Processes []Process
}

// Probe asks every configured process for its capability on each call. It
// never reuses an earlier result.
type Probe struct {
	NC     *nats.Conn
	Roster Roster
	Wait   time.Duration
	Grace  time.Duration
}

// NewProbe builds a probe with the default bounds.
func NewProbe(nc *nats.Conn, roster Roster) *Probe {
	return &Probe{NC: nc, Roster: roster, Wait: probeWait, Grace: probeGrace}
}

// Check probes every configured process in parallel within one deadline. An
// empty role in the roster is never ready.
func (p *Probe) Check(ctx context.Context, correlationRef string) Report {
	if len(p.Roster.Gateways) == 0 || len(p.Roster.Daemons) == 0 {
		return Report{}
	}
	var targets []Process
	for _, n := range slices.Sorted(slices.Values(p.Roster.Gateways)) {
		targets = append(targets, Process{Role: migrationv1.RoleGateway, Node: n})
	}
	for _, n := range slices.Sorted(slices.Values(p.Roster.Daemons)) {
		targets = append(targets, Process{Role: migrationv1.RoleDaemon, Node: n})
	}
	wait := p.Wait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline))
	}
	if ctx.Err() != nil || wait <= 0 || p.NC == nil {
		reason := ReasonNoReply
		if ctx.Err() != nil {
			reason = ReasonCancelled
		}
		for i := range targets {
			targets[i].Reason = reason
		}
		return Report{Processes: targets}
	}
	var wg sync.WaitGroup
	for i := range targets {
		wg.Go(func() { targets[i] = p.checkOne(ctx, targets[i], correlationRef, wait) })
	}
	wg.Wait()
	ready := true
	for _, t := range targets {
		if t.Reason != "" {
			ready = false
		}
	}
	return Report{Ready: ready, Processes: targets}
}

// checkOne is ready only when exactly one identified, decodable reply of the
// current version arrived from the node and role asked, the grace window for
// a duplicate settled inside the deadline, and nothing is missing.
func (p *Probe) checkOne(ctx context.Context, t Process, correlationRef string, wait time.Duration) Process {
	if !migrationv1.ValidCapabilityNode(t.Node) {
		t.Reason = ReasonInvalidNodeID
		return t
	}
	data, err := json.Marshal(migrationv1.CapabilityRequest{Node: t.Node, Role: t.Role, CorrelationRef: correlationRef})
	if err != nil {
		t.Reason = ReasonMalformed
		return t
	}
	frames, sum, err := natsmsg.Gather(ctx, p.NC, migrationv1.CapabilitySubject(t.Role, t.Node), data, natsmsg.GatherOpts{
		Timeout: wait, ExpectedResponders: 1, Mode: natsmsg.CollectUntilDeadline, ResponderGrace: p.Grace,
	})
	switch {
	case err != nil:
		t.Reason = ReasonTransport
	case ctx.Err() != nil:
		t.Reason = ReasonCancelled
	case sum.CapHit, len(sum.ConflictNodes) > 0, sum.DuplicateFrames > 0, sum.Received > 1, len(sum.Responders) > 1, len(frames) > 1:
		t.Reason = ReasonDuplicate
	case sum.Unidentified > 0:
		t.Reason = ReasonWrongIdentity
	case len(sum.ErrorResponders) > 0:
		t.Reason = ReasonErrorReply
	case sum.Received == 0, len(frames) == 0:
		t.Reason = ReasonNoReply
	case frames[0].NodeID != t.Node:
		t.Reason = ReasonWrongIdentity
	case !sum.SettledEarly:
		t.Reason = ReasonUnsettled
	}
	if t.Reason != "" {
		return t
	}
	var reply migrationv1.CapabilityReply
	switch {
	case json.Unmarshal(frames[0].Data, &reply) != nil:
		t.Reason = ReasonMalformed
	case reply.Node != t.Node:
		t.Reason = ReasonWrongIdentity
	case reply.Role != t.Role:
		t.Reason = ReasonWrongRole
	case reply.ContractVersion < migrationv1.CapabilityContractVersion:
		t.Reason = ReasonOldVersion
	case correlationRef != "" && reply.CorrelationRef != correlationRef:
		t.Reason = ReasonCorrelation
	case len(reply.Missing) > 0:
		for _, m := range reply.Missing {
			if !migrationv1.ValidMissing(m) {
				t.Reason = ReasonMalformed
				return t
			}
		}
		t.Missing, t.Reason = reply.Missing, ReasonNotReady
	}
	return t
}

// ErrNotReady is the cause of every refusal by Gate.
var ErrNotReady = errors.New("AWS migration is not ready on this cluster")

// Gate refuses with a retryable ServiceUnavailable unless every configured
// process is ready now. The refusal names no node; the log names each.
func (p *Probe) Gate(ctx context.Context) error {
	report := p.Check(ctx, correlationRef())
	if report.Ready {
		return nil
	}
	slog.WarnContext(ctx, "AWS migration refused: cluster capability incomplete", "processes", Describe(report))
	return Refusal()
}

// Refusal is the error a migration request gets while the cluster is not
// ready for it.
func Refusal() error {
	return awserrors.WithRetryAfter(
		awserrors.Errorf(awserrors.ErrorServiceUnavailable, "%s", ErrNotReady.Error()), 5*time.Second)
}

// correlationRef ties each reply to this probe, so a reply to another probe
// is never read as this one's.
func correlationRef() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Describe names each process that is not ready as role/node=reason.
func Describe(r Report) string {
	if len(r.Processes) == 0 {
		return ReasonRosterUnknown
	}
	var parts []string
	for _, t := range r.Processes {
		if t.Reason == "" {
			continue
		}
		s := t.Role + "/" + t.Node + "=" + t.Reason
		if len(t.Missing) > 0 {
			s += "(" + strings.Join(t.Missing, ",") + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// Serve answers on this process's own subject with no queue group, so a second
// process claiming the node is a duplicate. missing is read per request; an
// invalid role or node, or a nil missing, serves nothing and reads not ready.
func Serve(nc *nats.Conn, role, node string, missing func() []string) (*nats.Subscription, error) {
	if !migrationv1.ValidCapabilityRole(role) || !migrationv1.ValidCapabilityNode(node) || missing == nil {
		slog.Error("Not serving migration capability: invalid role, node or wiring", "role", role, "node", node)
		return nil, nil
	}
	return nc.Subscribe(migrationv1.CapabilitySubject(role, node), func(msg *nats.Msg) {
		out := nats.NewMsg("")
		out.Data = reply(role, node, missing, msg.Data)
		out.Header.Set(natsmsg.NodeIDHeader, node)
		if err := msg.RespondMsg(out); err != nil {
			slog.Error("Migration capability: respond failed", "err", err)
		}
	})
}

func reply(role, node string, missing func() []string, data []byte) []byte {
	var req migrationv1.CapabilityRequest
	if errResp := awserrors.UnmarshalJsonPayload(&req, data); errResp != nil {
		return errResp
	}
	ans, err := Answer(role, node, missing, &req)
	if err != nil {
		return awserrors.GenerateErrorPayloadWithMessage(awserrors.ErrorInvalidParameterValue, err.Error())
	}
	out, err := json.Marshal(ans)
	if err != nil {
		return awserrors.GenerateErrorPayload(awserrors.ErrorServerInternal)
	}
	return out
}

// Answer is one process's reply to a capability request. A request for
// another node or role is a caller mistake: the subject names both.
func Answer(role, node string, missing func() []string, req *migrationv1.CapabilityRequest) (*migrationv1.CapabilityReply, error) {
	if req.Node != node || req.Role != role {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"capability request for %s/%s answered by %s/%s", req.Role, req.Node, role, node)
	}
	return &migrationv1.CapabilityReply{
		Node: node, Role: role, ContractVersion: migrationv1.CapabilityContractVersion,
		Missing: missing(), CorrelationRef: req.CorrelationRef,
	}, nil
}

// Wiring is what one process has installed for migration. Each check is read
// per request; a nil check reads as not installed.
type Wiring struct {
	AdmissionSeal          func() bool
	ParticipantComposition func() bool
	ParticipantRoutes      func() bool
	CleanupLoop            func() bool
	Owner                  func() bool
}

// For is the missing function Serve reads for role.
func (w Wiring) For(role string) func() []string {
	return func() []string { return w.Missing(role) }
}

type wiringCheck struct {
	category string
	ok       func() bool
}

// Missing lists what the role needs and has not installed. A gateway composes
// the participant; a daemon serves its routes and runs the cleanup loop.
func (w Wiring) Missing(role string) []string {
	checks := []wiringCheck{{migrationv1.MissingAdmissionSeal, w.AdmissionSeal}}
	switch role {
	case migrationv1.RoleGateway:
		checks = append(checks, wiringCheck{migrationv1.MissingParticipantComposition, w.ParticipantComposition})
	case migrationv1.RoleDaemon:
		checks = append(checks, wiringCheck{migrationv1.MissingParticipantRoutes, w.ParticipantRoutes},
			wiringCheck{migrationv1.MissingCleanupLoop, w.CleanupLoop})
	}
	checks = append(checks, wiringCheck{migrationv1.MissingOwnerWiring, w.Owner})
	var missing []string
	for _, c := range checks {
		if c.ok == nil || !c.ok() {
			missing = append(missing, c.category)
		}
	}
	return missing
}
