package accountlifecycle

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
)

// participantRequestTimeout bounds one inventory or command request.
const participantRequestTimeout = 30 * time.Second

// Participant is one composed participant: its declaration and the client
// that reaches its inventory and command.
type Participant struct {
	Declaration accountlifecyclev1.Declaration
	Client      ParticipantClient
}

// ParticipantClient reaches one participant's inventory and command.
type ParticipantClient interface {
	Inventory(ctx context.Context, req accountlifecyclev1.InventoryRequest) (*accountlifecyclev1.InventoryReply, error)
	Terminate(ctx context.Context, req accountlifecyclev1.TerminateRequest) (*accountlifecyclev1.TerminateReply, error)
}

// natsParticipantClient sends each request to the participant's subjects.
// No responder, a timeout or an error reply is an error.
type natsParticipantClient struct {
	nc      *nats.Conn
	name    string
	timeout time.Duration
}

var _ ParticipantClient = (*natsParticipantClient)(nil)

func (c *natsParticipantClient) Inventory(ctx context.Context, req accountlifecyclev1.InventoryRequest) (*accountlifecyclev1.InventoryReply, error) {
	return natsmsg.NATSRequest[accountlifecyclev1.InventoryReply](ctx, c.nc, accountlifecyclev1.InventorySubject(c.name), &req, c.bound(ctx), req.AccountID)
}

func (c *natsParticipantClient) Terminate(ctx context.Context, req accountlifecyclev1.TerminateRequest) (*accountlifecyclev1.TerminateReply, error) {
	return natsmsg.NATSRequest[accountlifecyclev1.TerminateReply](ctx, c.nc, accountlifecyclev1.TerminateSubject(c.name), &req, c.bound(ctx), req.AccountID)
}

func (c *natsParticipantClient) bound(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return max(min(c.timeout, time.Until(deadline)), time.Millisecond)
	}
	return c.timeout
}

// ComposeParticipants builds a client for each declaration, in order. A
// declaration that cannot be served refuses the whole set.
func ComposeParticipants(nc *nats.Conn, decls []accountlifecyclev1.Declaration) ([]Participant, error) {
	out := make([]Participant, 0, len(decls))
	seen := map[string]bool{}
	for _, d := range decls {
		if err := checkDeclaration(d); err != nil {
			return nil, err
		}
		if seen[d.Name] {
			return nil, fmt.Errorf("participant %s is declared twice", d.Name)
		}
		seen[d.Name] = true
		out = append(out, Participant{Declaration: d, Client: &natsParticipantClient{nc: nc, name: d.Name, timeout: participantRequestTimeout}})
	}
	return out, nil
}

// WithParticipants binds composed participants to the engine. An engine
// without this option runs no participant phase.
func WithParticipants(participants []Participant) ClusterOption {
	return func(e *Engine) {
		e.Participants = participants
	}
}

func checkDeclaration(d accountlifecyclev1.Declaration) error {
	switch {
	case !accountlifecyclev1.ValidParticipantName(d.Name):
		return fmt.Errorf("participant %q: invalid name", d.Name)
	case len(d.Classes) == 0:
		return fmt.Errorf("participant %s declares no classes", d.Name)
	case d.DeclarationVersion <= 0:
		return fmt.Errorf("participant %s declares no declaration version", d.Name)
	case d.InventoryContractVersion != accountlifecyclev1.ContractVersion || d.CommandContractVersion != accountlifecyclev1.ContractVersion:
		return fmt.Errorf("participant %s serves contract versions this engine does not speak", d.Name)
	case d.DrainBudget <= 0:
		return fmt.Errorf("participant %s declares no drain budget", d.Name)
	}
	for i, c := range d.Classes {
		if c == "" || slices.Contains(d.Classes[:i], c) {
			return fmt.Errorf("participant %s declares an empty or repeated class", d.Name)
		}
	}
	return nil
}

// ParticipantResult is what one participant reported in a run.
type ParticipantResult struct {
	Participant string                           `json:"participant"`
	Classes     []accountlifecyclev1.ClassReport `json:"classes,omitempty"`
	Blocked     []accountlifecyclev1.BlockedItem `json:"blocked,omitempty"`
	Clean       bool                             `json:"clean"`
	Reason      string                           `json:"reason,omitempty"`
	Passes      int                              `json:"passes,omitempty"`
}

// ErrParticipantBlocked reports a participant that was not clean at the end
// of its drain budget. The account stays TERMINATING.
var ErrParticipantBlocked = errors.New("account-termination participant blocked")

// participantReplyError names how a reply breaks the contract, or is empty.
func participantReplyError(d accountlifecyclev1.Declaration, accountID, gotAccount, gotName string, gotDecl, gotContract int, classes []accountlifecyclev1.ClassReport) string {
	switch {
	case gotAccount != accountID:
		return "reply-wrong-account"
	case gotName != d.Name:
		return "reply-wrong-participant"
	case gotDecl < d.DeclarationVersion:
		return "reply-older-declaration"
	case gotContract != accountlifecyclev1.ContractVersion:
		return "reply-contract-version"
	case len(classes) != len(d.Classes):
		return "reply-class-set"
	}
	seen := map[string]bool{}
	for _, c := range classes {
		if !slices.Contains(d.Classes, c.Class) || seen[c.Class] {
			return "reply-class-set"
		}
		seen[c.Class] = true
		if c.Remaining < 0 {
			return "reply-negative-count"
		}
		switch c.Status {
		case accountlifecyclev1.StatusClean:
			if c.Remaining != 0 {
				return "reply-clean-with-remaining"
			}
		case accountlifecyclev1.StatusPresent, accountlifecyclev1.StatusIncomplete:
		default:
			return "reply-unknown-status"
		}
		for _, r := range c.Reasons {
			if !accountlifecyclev1.ValidReason(r) {
				return "reply-unknown-reason"
			}
		}
	}
	return ""
}

func blockedReplyError(d accountlifecyclev1.Declaration, blocked []accountlifecyclev1.BlockedItem) string {
	for _, b := range blocked {
		if !slices.Contains(d.Classes, b.Class) || b.Count < 0 || !accountlifecyclev1.ValidReason(b.Reason) {
			return "reply-blocked-item"
		}
	}
	return ""
}

// readParticipant reads one participant's full inventory and reports whether
// every class is clean. A reply that breaks the contract is never clean.
func readParticipant(ctx context.Context, p Participant, accountID, correlationRef string) ParticipantResult {
	return readInventory(ctx, p, accountID, correlationRef, false)
}

// previewParticipant reads one participant's bounded inventory. A reply that
// does not echo the bound is incomplete in every class.
func previewParticipant(ctx context.Context, p Participant, accountID string) ParticipantResult {
	return readInventory(ctx, p, accountID, "", true)
}

func readInventory(ctx context.Context, p Participant, accountID, correlationRef string, bounded bool) ParticipantResult {
	res := ParticipantResult{Participant: p.Declaration.Name}
	if p.Client == nil {
		res.Reason = "participant-uncomposed"
		return res
	}
	if ctx.Err() != nil {
		res.Reason = "cancelled"
		return res
	}
	reply, err := p.Client.Inventory(ctx, accountlifecyclev1.InventoryRequest{AccountID: accountID, CorrelationRef: correlationRef, Bounded: bounded})
	if err != nil {
		res.Reason = "inventory-unanswered"
		return res
	}
	if reply == nil {
		res.Reason = "reply-missing"
		return res
	}
	if reason := participantReplyError(p.Declaration, accountID, reply.AccountID, reply.Participant,
		reply.DeclarationVersion, reply.ContractVersion, reply.Classes); reason != "" {
		res.Reason = reason
		return res
	}
	if reply.Bounded != bounded {
		res.Reason = "reply-bound-mismatch"
		if bounded {
			for _, c := range p.Declaration.Classes {
				res.Classes = append(res.Classes, accountlifecyclev1.ClassReport{Class: c, Status: accountlifecyclev1.StatusIncomplete})
			}
		}
		return res
	}
	res.Classes = reply.Classes
	res.Clean = allClean(reply.Classes)
	return res
}

func allClean(classes []accountlifecyclev1.ClassReport) bool {
	for _, c := range classes {
		if c.Status != accountlifecyclev1.StatusClean {
			return false
		}
	}
	return len(classes) > 0
}

// commandNotClean names why a command reply forbids a clean pass: a class it
// could not read completely, or an item it reports blocked.
func commandNotClean(reply *accountlifecyclev1.TerminateReply) string {
	for _, c := range reply.Classes {
		if c.Status == accountlifecyclev1.StatusIncomplete {
			return "command-incomplete"
		}
	}
	if len(reply.Blocked) > 0 {
		return "command-blocked"
	}
	return ""
}

// runParticipant repeats the command and the inventory until every class is
// clean or the drain budget ends. A lost fence or a cancelled context is an
// error. No call starts, and no clean result counts, once the budget is spent.
func (e *Engine) runParticipant(ctx context.Context, p Participant, req Request) (ParticipantResult, error) {
	now, wait := e.clock(), e.wait
	if wait == nil {
		wait = waitContext
	}
	deadline := now().Add(p.Declaration.DrainBudget)
	res := ParticipantResult{Participant: p.Declaration.Name}
	exhausted := func() (ParticipantResult, error) {
		res.Clean = false
		if res.Reason == "" {
			res.Reason = "drain-budget-exhausted"
		}
		return res, nil
	}
	for pass := 1; ; pass++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if !now().Before(deadline) {
			return exhausted()
		}
		if err := e.holdsFence(ctx, req); err != nil {
			return res, err
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return exhausted()
		}
		passCtx, cancel := context.WithTimeout(ctx, remaining)
		res = e.participantPass(passCtx, p, req, func() bool { return now().Before(deadline) })
		cancel()
		res.Passes = pass
		if err := ctx.Err(); err != nil {
			res.Clean = false
			return res, err
		}
		if !now().Before(deadline) {
			return exhausted()
		}
		if res.Clean {
			return res, nil
		}
		if err := wait(ctx, min(e.drainPoll(), deadline.Sub(now()))); err != nil {
			return res, err
		}
	}
}

// participantPass sends the command once and then reads the inventory. A
// command reply with an incomplete class or a blocked item is never clean,
// whatever the inventory then reads. inBudget gates each call of the pass.
func (e *Engine) participantPass(ctx context.Context, p Participant, req Request, inBudget func() bool) ParticipantResult {
	res := ParticipantResult{Participant: p.Declaration.Name}
	if p.Client == nil {
		res.Reason = "participant-uncomposed"
		return res
	}
	if reason := callBlocked(ctx, inBudget); reason != "" {
		res.Reason = reason
		return res
	}
	reply, err := p.Client.Terminate(ctx, accountlifecyclev1.TerminateRequest{
		AccountID: req.AccountID, CorrelationRef: req.OperationID, OperationID: req.OperationID, Fence: req.Fence,
	})
	if err != nil {
		res.Reason = "command-unanswered"
		return res
	}
	if reply == nil {
		res.Reason = "reply-missing"
		return res
	}
	reason := participantReplyError(p.Declaration, req.AccountID, reply.AccountID, reply.Participant,
		reply.DeclarationVersion, reply.ContractVersion, reply.Classes)
	if reason == "" {
		reason = blockedReplyError(p.Declaration, reply.Blocked)
	}
	if reason != "" {
		res.Reason = reason
		return res
	}
	if reason := callBlocked(ctx, inBudget); reason != "" {
		res.Reason, res.Blocked = reason, reply.Blocked
		return res
	}
	read := readParticipant(ctx, p, req.AccountID, req.OperationID)
	read.Blocked = reply.Blocked
	if reason := commandNotClean(reply); reason != "" {
		read.Clean, read.Reason = false, reason
		read.Classes = reply.Classes
	}
	return read
}

// runParticipants is the participant phase: each participant in order. A
// participant that is not clean stops every later one and every legacy stage.
func (e *Engine) runParticipants(ctx context.Context, req Request, result *Result) error {
	for _, p := range e.Participants {
		res, err := e.runParticipant(ctx, p, req)
		result.Participants = append(result.Participants, res)
		if err != nil {
			return fmt.Errorf("participant %s: %w", p.Declaration.Name, err)
		}
		if !res.Clean {
			e.logger().ErrorContext(ctx, "Account teardown: participant blocked, account kept",
				"accountID", req.AccountID, "participant", res.Participant, "reason", res.Reason)
			return fmt.Errorf("participant %s: %s: %w", res.Participant, describeBlocked(res), ErrParticipantBlocked)
		}
	}
	return nil
}

// rereadParticipants is the final inventory read before the account record is
// deleted. Any class that is not clean keeps the account, and the result then
// shows that read in place of the participant's phase report.
func (e *Engine) rereadParticipants(ctx context.Context, req Request, result *Result) error {
	for i, p := range e.Participants {
		res := readParticipant(ctx, p, req.AccountID, req.OperationID)
		if res.Clean {
			continue
		}
		if res.Reason == "" {
			res.Reason = "final-read-not-clean"
		}
		if i < len(result.Participants) {
			result.Participants[i] = res
		} else {
			result.Participants = append(result.Participants, res)
		}
		return fmt.Errorf("participant %s on final read: %s: %w", res.Participant, describeBlocked(res), ErrParticipantBlocked)
	}
	return nil
}

// inventoryParticipants reports every participant's inventory and sends no command.
func (e *Engine) inventoryParticipants(ctx context.Context, accountID string) []ParticipantResult {
	out := make([]ParticipantResult, 0, len(e.Participants))
	for _, p := range e.Participants {
		out = append(out, previewParticipant(ctx, p, accountID))
	}
	return out
}

// callBlocked names why no further call of a pass may start, or is empty.
func callBlocked(ctx context.Context, inBudget func() bool) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || !inBudget() {
		return "drain-budget-exhausted"
	}
	if ctx.Err() != nil {
		return "cancelled"
	}
	return ""
}

func describeBlocked(res ParticipantResult) string {
	var parts []string
	if res.Reason != "" {
		parts = append(parts, res.Reason)
	}
	for _, c := range res.Classes {
		if c.Status != accountlifecyclev1.StatusClean {
			parts = append(parts, fmt.Sprintf("%s=%s(%d)", c.Class, c.Status, c.Remaining))
		}
	}
	for _, b := range res.Blocked {
		parts = append(parts, fmt.Sprintf("%s:%s(%d)", b.Class, b.Reason, b.Count))
	}
	if len(parts) == 0 {
		return "not clean"
	}
	return strings.Join(parts, ", ")
}

func (e *Engine) clock() func() time.Time {
	if e.now != nil {
		return e.now
	}
	return time.Now
}
