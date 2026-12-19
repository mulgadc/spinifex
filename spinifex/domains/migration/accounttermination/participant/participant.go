// Package participant serves the migration domain's account-termination
// participant routes: the read-only inventory and the termination command.
package participant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
)

// QueueGroup spreads each request over the serving processes, so one of them
// answers it.
const QueueGroup = "migration-participant"

// requestTimeout bounds one answer below the engine's own request bound, so
// the engine reads a reply and not a timeout.
const requestTimeout = 25 * time.Second

// previewTimeout bounds the work of one bounded inventory.
const previewTimeout = 5 * time.Second

// Owner is the migration owner logic of one account.
type Owner interface {
	Seal(ctx context.Context, accountID, operationID string, fence uint64) error
	Inventory(ctx context.Context, accountID string) (run.AccountInventory, error)
	// Preview counts what it can within a fixed bound and starts no full scan.
	Preview(ctx context.Context, accountID string) (run.AccountInventory, error)
	// Resolved is true when the seal names this operation and fence and the
	// cleanup obligation is gone.
	Resolved(ctx context.Context, accountID, operationID string, fence uint64) (bool, error)
}

// Retire is the Owner over the migration bucket. It seals the account; the
// daemons' sweeper then drains and retires its data.
type Retire struct {
	*run.AccountRetire
}

var _ Owner = Retire{}

// Seal records the account's cleanup obligation and seal.
func (r Retire) Seal(ctx context.Context, accountID, operationID string, fence uint64) error {
	if r.AccountRetire == nil || r.Drain == nil || r.Drain.Sealer == nil {
		return errors.New("account seal is not wired")
	}
	_, err := r.Drain.Sealer.Seal(ctx, accountID, operationID, fence)
	return err
}

// Resolved reads the seal and the obligation at the stream leader.
func (r Retire) Resolved(ctx context.Context, accountID, operationID string, fence uint64) (bool, error) {
	if r.AccountRetire == nil || r.Drain == nil || r.Drain.Sealer == nil {
		return false, errors.New("account seal is not wired")
	}
	return r.Drain.Sealer.Resolved(ctx, accountID, operationID, fence)
}

// Server answers the migration participant routes.
type Server struct {
	// Open returns the owner over the migration bucket. Any error leaves every
	// class incomplete.
	Open func(ctx context.Context) (Owner, error)
	// Timeout bounds one answer. Zero uses the default.
	Timeout time.Duration
}

// Serve subscribes both routes in the queue group. The returned function
// drains the subscriptions.
func (s *Server) Serve(nc *nats.Conn) (func(), error) {
	if nc == nil || s.Open == nil {
		return nil, errors.New("migration participant is not wired")
	}
	inv, err := nc.QueueSubscribe(accountlifecyclev1.InventorySubject(migrationv1.ParticipantName), QueueGroup, func(msg *nats.Msg) {
		var req accountlifecyclev1.InventoryRequest
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			slog.Warn("migration participant: request not decoded", "subject", msg.Subject, "err", err)
			return
		}
		ctx, cancel := s.context()
		defer cancel()
		respond(msg, s.Inventory(ctx, req))
	})
	if err != nil {
		return nil, err
	}
	term, err := nc.QueueSubscribe(accountlifecyclev1.TerminateSubject(migrationv1.ParticipantName), QueueGroup, func(msg *nats.Msg) {
		var req accountlifecyclev1.TerminateRequest
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			slog.Warn("migration participant: request not decoded", "subject", msg.Subject, "err", err)
			return
		}
		ctx, cancel := s.context()
		defer cancel()
		respond(msg, s.Terminate(ctx, req))
	})
	if err != nil {
		_ = inv.Unsubscribe()
		return nil, err
	}
	return func() {
		_ = inv.Drain()
		_ = term.Drain()
	}, nil
}

func (s *Server) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), cmp.Or(s.Timeout, requestTimeout))
}

func respond(msg *nats.Msg, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		slog.Warn("migration participant: reply not encoded", "subject", msg.Subject, "err", err)
		return
	}
	_ = msg.Respond(data)
}

// Inventory reads the account's remaining migration data. It writes nothing.
// A bounded request gets the owner's preview, done within previewTimeout.
func (s *Server) Inventory(ctx context.Context, req accountlifecyclev1.InventoryRequest) accountlifecyclev1.InventoryReply {
	reply := accountlifecyclev1.InventoryReply{
		AccountID: req.AccountID, Participant: migrationv1.ParticipantName,
		DeclarationVersion: migrationv1.DeclarationVersion, ContractVersion: accountlifecyclev1.ContractVersion,
		Bounded: req.Bounded,
	}
	if req.Bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, previewTimeout)
		defer cancel()
	}
	owner, err := s.open(ctx)
	switch {
	case err != nil:
		reply.Classes = classes(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
	case req.Bounded:
		reply.Classes = s.preview(ctx, owner, req.AccountID)
	default:
		reply.Classes = s.read(ctx, owner, req.AccountID)
	}
	return reply
}

// Terminate seals the account and returns. The daemons' sweeper retires the
// data; until it resolves the obligation, every class is incomplete and the
// reply blocks the pass.
func (s *Server) Terminate(ctx context.Context, req accountlifecyclev1.TerminateRequest) accountlifecyclev1.TerminateReply {
	reply := accountlifecyclev1.TerminateReply{
		AccountID: req.AccountID, Participant: migrationv1.ParticipantName,
		DeclarationVersion: migrationv1.DeclarationVersion, ContractVersion: accountlifecyclev1.ContractVersion,
	}
	owner, err := s.open(ctx)
	if err != nil {
		reply.Classes = classes(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
		return reply
	}
	if err := owner.Seal(ctx, req.AccountID, req.OperationID, req.Fence); err != nil {
		slog.WarnContext(ctx, "migration participant: seal failed", "account", req.AccountID, "err", err)
		reply.Classes = classes(accountlifecyclev1.StatusIncomplete, authorityReason(err, accountlifecyclev1.ReasonSealFailed))
		return reply
	}
	done, err := owner.Resolved(ctx, req.AccountID, req.OperationID, req.Fence)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "migration participant: cleanup state unreadable", "account", req.AccountID, "err", err)
		reply.Classes = classes(accountlifecyclev1.StatusIncomplete, authorityReason(err, accountlifecyclev1.ReasonStoreError))
	case done:
		reply.Classes = classes(accountlifecyclev1.StatusClean, "")
	default:
		reply.Classes = classes(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonDraining)
		reply.Blocked = []accountlifecyclev1.BlockedItem{{Class: migrationv1.ClassMigration, Reason: accountlifecyclev1.ReasonDraining, Count: 1}}
	}
	return reply
}

func (s *Server) open(ctx context.Context) (Owner, error) {
	owner, err := s.Open(ctx)
	if err != nil {
		slog.WarnContext(ctx, "migration participant: the migration store is unreadable", "err", err)
		return nil, err
	}
	return owner, nil
}

func (s *Server) read(ctx context.Context, owner Owner, accountID string) []accountlifecyclev1.ClassReport {
	inv, err := owner.Inventory(ctx, accountID)
	if err != nil || len(inv.Classes) == 0 {
		return classes(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
	}
	return inv.Classes
}

func (s *Server) preview(ctx context.Context, owner Owner, accountID string) []accountlifecyclev1.ClassReport {
	inv, err := owner.Preview(ctx, accountID)
	if err != nil || len(inv.Classes) == 0 {
		return classes(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
	}
	return inv.Classes
}

// classes reports every declared class with one status.
func classes(status, reason string) []accountlifecyclev1.ClassReport {
	out := []accountlifecyclev1.ClassReport{}
	for _, c := range migrationv1.Declaration().Classes {
		r := accountlifecyclev1.ClassReport{Class: c, Status: status}
		if reason != "" {
			r.Reasons = []string{reason}
		}
		out = append(out, r)
	}
	return out
}

// authorityReason maps a lost or refused authority to its reason, and any
// other error to def.
func authorityReason(err error, def string) string {
	if errors.Is(err, accounttermination.ErrNotTerminating) {
		return accountlifecyclev1.ReasonNotTerminating
	}
	if errors.Is(err, accounttermination.ErrOperationMismatch) || errors.Is(err, accounttermination.ErrUnknown) ||
		errors.Is(err, accounttermination.ErrNotReady) {
		return accountlifecyclev1.ReasonSealFailed
	}
	return def
}
