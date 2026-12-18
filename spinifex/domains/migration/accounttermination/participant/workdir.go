package participant

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
)

// Bounds of one work-directory fan-out, and how long it keeps listening after
// each owner answered so that a second process claiming the node is caught.
const (
	workDirPresentWait = 3 * time.Second
	workDirRetireWait  = 10 * time.Second
	workDirGrace       = 150 * time.Millisecond
)

// An owner's answer bounds stay below the requester's waits, so a slow
// answer arrives as a failure and not as silence.
const (
	workDirPresentAnswer = 2 * time.Second
	workDirRetireAnswer  = 8 * time.Second
)

// ErrWorkDirUnanswered is a work-directory fan-out without exactly one valid
// answer from each owner.
var ErrWorkDirUnanswered = errors.New("a work-directory owner did not answer")

// WorkDirs asks each configured gateway, and each daemon when daemons run
// applies, about the account's OpenTofu work directory. Nil Daemons asks no
// daemon, so a daemon of an earlier build cannot hold a retirement.
type WorkDirs struct {
	NC       *nats.Conn
	Gateways []string
	Daemons  []string
	// Wait, RetireWait and Grace bound each fan-out. Zero uses the defaults.
	Wait       time.Duration
	RetireWait time.Duration
	Grace      time.Duration
}

var _ run.WorkDirOwners = (*WorkDirs)(nil)

// WorkDirPresent is true when any owner holds the directory. An owner
// that does not answer, or cannot read its directory, is an error.
func (w *WorkDirs) WorkDirPresent(ctx context.Context, accountID string) (bool, error) {
	replies, err := w.fanOut(ctx, migrationv1.WorkDirActionPresent, migrationv1.WorkDirRequest{AccountID: accountID}, cmp.Or(w.Wait, workDirPresentWait))
	if err != nil {
		return false, err
	}
	present := false
	for _, r := range replies {
		switch r.State {
		case migrationv1.WorkDirPresent:
			present = true
		case migrationv1.WorkDirAbsent:
		default:
			return false, fmt.Errorf("%w: %s %s cannot read its work directory", ErrWorkDirUnanswered, r.Role, r.Node)
		}
	}
	return present, nil
}

// RetireWorkDir asks every owner to remove the directory, each proving the
// operation and fence first. A lost authority on any owner is
// accounttermination.ErrUnknown, which ends the retirement pass.
func (w *WorkDirs) RetireWorkDir(ctx context.Context, accountID, operationID string, fence uint64) error {
	req := migrationv1.WorkDirRequest{AccountID: accountID, OperationID: operationID, Fence: fence}
	replies, err := w.fanOut(ctx, migrationv1.WorkDirActionRetire, req, cmp.Or(w.RetireWait, workDirRetireWait))
	if err != nil {
		return err
	}
	var failed error
	for _, r := range replies {
		switch {
		case r.State == migrationv1.WorkDirAbsent:
		case r.Reason == migrationv1.WorkDirReasonAuthorityLost:
			return fmt.Errorf("%w: %s %s refused the retirement", accounttermination.ErrUnknown, r.Role, r.Node)
		default:
			failed = fmt.Errorf("%s %s did not retire the work directory", r.Role, r.Node)
		}
	}
	return failed
}

// fanOut asks every owner in parallel and returns one checked reply each.
func (w *WorkDirs) fanOut(ctx context.Context, action string, req migrationv1.WorkDirRequest, wait time.Duration) ([]migrationv1.WorkDirReply, error) {
	if w.NC == nil || len(w.Gateways) == 0 {
		return nil, fmt.Errorf("%w: the gateway roster is unknown", ErrWorkDirUnanswered)
	}
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline))
	}
	if wait <= 0 {
		return nil, fmt.Errorf("%w: no time is left", ErrWorkDirUnanswered)
	}
	type owner struct{ role, node string }
	var owners []owner
	for _, n := range slices.Sorted(slices.Values(w.Gateways)) {
		owners = append(owners, owner{migrationv1.RoleGateway, n})
	}
	for _, n := range slices.Sorted(slices.Values(w.Daemons)) {
		owners = append(owners, owner{migrationv1.RoleDaemon, n})
	}
	replies := make([]migrationv1.WorkDirReply, len(owners))
	errs := make([]error, len(owners))
	var wg sync.WaitGroup
	for i, o := range owners {
		wg.Go(func() {
			r := req
			r.Node, r.Role, r.CorrelationRef = o.node, o.role, correlationRef()
			replies[i], errs[i] = w.ask(ctx, action, r, wait)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return replies, nil
}

// ask accepts exactly one identified, decodable reply of the current version
// from the node asked, for this request, settled inside the deadline.
func (w *WorkDirs) ask(ctx context.Context, action string, req migrationv1.WorkDirRequest, wait time.Duration) (migrationv1.WorkDirReply, error) {
	var reply migrationv1.WorkDirReply
	fail := func(why string) (migrationv1.WorkDirReply, error) {
		return reply, fmt.Errorf("%w: %s %s: %s", ErrWorkDirUnanswered, req.Role, req.Node, why)
	}
	if !migrationv1.ValidCapabilityNode(req.Node) {
		return fail("invalid node ID")
	}
	data, err := json.Marshal(req)
	if err != nil {
		return fail("malformed request")
	}
	frames, sum, err := natsmsg.Gather(ctx, w.NC, migrationv1.WorkDirSubject(req.Role, req.Node, action), data, natsmsg.GatherOpts{
		Timeout: wait, ExpectedResponders: 1, Mode: natsmsg.CollectUntilDeadline, ResponderGrace: cmp.Or(w.Grace, workDirGrace),
	})
	switch {
	case err != nil:
		return fail("transport")
	case ctx.Err() != nil:
		return fail("cancelled")
	case sum.CapHit, len(sum.ConflictNodes) > 0, sum.DuplicateFrames > 0, sum.Received > 1, len(sum.Responders) > 1, len(frames) > 1:
		return fail("duplicate")
	case sum.Unidentified > 0, len(sum.ErrorResponders) > 0:
		return fail("wrong identity or error reply")
	case sum.Received == 0, len(frames) == 0:
		return fail("no reply")
	case frames[0].NodeID != req.Node:
		return fail("wrong identity")
	case !sum.SettledEarly:
		return fail("unsettled")
	}
	switch {
	case json.Unmarshal(frames[0].Data, &reply) != nil:
		return fail("malformed")
	case reply.Node != req.Node, reply.Role != req.Role:
		return fail("wrong identity")
	case reply.AccountID != req.AccountID, reply.CorrelationRef != req.CorrelationRef:
		return fail("wrong correlation")
	case reply.ContractVersion < migrationv1.WorkDirContractVersion:
		return fail("old version")
	}
	return reply, nil
}

func correlationRef() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ServeWorkDir answers this process's work-directory routes from its local
// directory, with no queue group, so a second process claiming the node is a
// duplicate. The returned function drains both subscriptions.
func ServeWorkDir(nc *nats.Conn, role, node string, local run.WorkDirOwners) (func(), error) {
	if nc == nil || local == nil || !migrationv1.ValidCapabilityRole(role) || !migrationv1.ValidCapabilityNode(node) {
		return nil, errors.New("work-directory routes are not wired")
	}
	var subs []*nats.Subscription
	stop := func() {
		for _, s := range subs {
			_ = s.Drain()
		}
	}
	for _, action := range []string{migrationv1.WorkDirActionPresent, migrationv1.WorkDirActionRetire} {
		sub, err := nc.Subscribe(migrationv1.WorkDirSubject(role, node, action), func(msg *nats.Msg) {
			var req migrationv1.WorkDirRequest
			if err := json.Unmarshal(msg.Data, &req); err != nil {
				slog.Warn("migration work directory: request not decoded", "subject", msg.Subject, "err", err)
				return
			}
			if req.Node != node || req.Role != role {
				return
			}
			bound := workDirPresentAnswer
			if action == migrationv1.WorkDirActionRetire {
				bound = workDirRetireAnswer
			}
			ctx, cancel := context.WithTimeout(context.Background(), bound)
			defer cancel()
			reply := answerWorkDir(ctx, local, action, req)
			reply.Node, reply.Role, reply.AccountID, reply.CorrelationRef = node, role, req.AccountID, req.CorrelationRef
			reply.ContractVersion = migrationv1.WorkDirContractVersion
			data, err := json.Marshal(reply)
			if err != nil {
				slog.Warn("migration work directory: reply not encoded", "subject", msg.Subject, "err", err)
				return
			}
			out := nats.NewMsg("")
			out.Data = data
			out.Header.Set(natsmsg.NodeIDHeader, node)
			_ = msg.RespondMsg(out)
		})
		if err != nil {
			stop()
			return nil, err
		}
		subs = append(subs, sub)
	}
	return stop, nil
}

func answerWorkDir(ctx context.Context, local run.WorkDirOwners, action string, req migrationv1.WorkDirRequest) migrationv1.WorkDirReply {
	failed := func(reason string, err error) migrationv1.WorkDirReply {
		slog.WarnContext(ctx, "migration work directory: request failed", "action", action, "account", req.AccountID, "err", err)
		return migrationv1.WorkDirReply{State: migrationv1.WorkDirFailed, Reason: reason}
	}
	switch action {
	case migrationv1.WorkDirActionPresent:
		present, err := local.WorkDirPresent(ctx, req.AccountID)
		if err != nil {
			return failed(migrationv1.WorkDirReasonStoreError, err)
		}
		if present {
			return migrationv1.WorkDirReply{State: migrationv1.WorkDirPresent}
		}
	case migrationv1.WorkDirActionRetire:
		if err := local.RetireWorkDir(ctx, req.AccountID, req.OperationID, req.Fence); err != nil {
			if errors.Is(err, accounttermination.ErrOperationMismatch) || errors.Is(err, accounttermination.ErrUnknown) ||
				errors.Is(err, accounttermination.ErrNotTerminating) || errors.Is(err, accounttermination.ErrNotReady) {
				return failed(migrationv1.WorkDirReasonAuthorityLost, err)
			}
			return failed(migrationv1.WorkDirReasonStoreError, err)
		}
	}
	return migrationv1.WorkDirReply{State: migrationv1.WorkDirAbsent}
}
