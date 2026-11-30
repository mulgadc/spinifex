// Package accounttermination is the migration domain's account-termination
// participant: its owned inventory and its termination command.
package accounttermination

import (
	"context"
	"errors"
	"log/slog"
	"time"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/admission"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/executor"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/store"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/nats-io/nats.go/jetstream"
)

// Participant serves the inventory and the termination command.
type Participant struct {
	js          jetstream.KeyValueManager
	terminating admission.TerminationChecker
	seals       *admission.Seals
	cache       executor.SessionCache
	now         func() time.Time
}

// New returns the participant. cache may be nil while this process holds no
// session cache. now is the clock.
func New(js jetstream.KeyValueManager, terminating admission.TerminationChecker,
	cache executor.SessionCache, now func() time.Time,
) (*Participant, error) {
	if js == nil || terminating == nil {
		return nil, errors.New("migration participant needs JetStream and a termination checker")
	}
	if now == nil {
		now = time.Now
	}
	return &Participant{js: js, terminating: terminating, seals: admission.NewSeals(js), cache: cache, now: now}, nil
}

func checkAccount(accountID string) error {
	if !awsidentifiers.IsAccountID(accountID) || accountID == awsidentifiers.GlobalAccountID {
		return awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "%q is not a tenant account ID", accountID)
	}
	return nil
}

// Inventory reports every owned class for the account from the account
// bucket. A bucket that still exists is not clean, even when it is empty,
// because the executor sweep removes the objects before the bucket.
func (p *Participant) Inventory(ctx context.Context, req *accountlifecyclev1.InventoryRequest, _ string) (*accountlifecyclev1.InventoryReply, error) {
	if err := checkAccount(req.AccountID); err != nil {
		return nil, err
	}
	classes := p.read(ctx, req.AccountID)
	return &accountlifecyclev1.InventoryReply{
		AccountID: req.AccountID, Participant: migrationv1.ParticipantName,
		DeclarationVersion: migrationv1.DeclarationVersion, ContractVersion: accountlifecyclev1.ContractVersion,
		Classes: classes,
	}, nil
}

// Terminate seals the account and returns. The seal is the cleanup
// obligation: every node's executor sweep retires each sealed account. The
// command reads no record; the engine reads the inventory after it.
func (p *Participant) Terminate(ctx context.Context, req *accountlifecyclev1.TerminateRequest, _ string) (*accountlifecyclev1.TerminateReply, error) {
	if err := checkAccount(req.AccountID); err != nil {
		return nil, err
	}
	account := req.AccountID
	if err := p.seals.Seal(ctx, p.terminating, account, p.now()); err != nil {
		if errors.Is(err, admission.ErrNotTerminating) {
			return nil, awserrors.Errorf(awserrors.ErrorIncorrectState, "account %s is not TERMINATING", account)
		}
		return nil, err
	}
	if p.cache != nil {
		p.cache.DropAccount(account)
	}
	return &accountlifecyclev1.TerminateReply{
		AccountID: account, Participant: migrationv1.ParticipantName,
		DeclarationVersion: migrationv1.DeclarationVersion, ContractVersion: accountlifecyclev1.ContractVersion,
		Classes: p.presence(ctx, account),
	}, nil
}

// presence reports every class from the bucket's existence alone: clean when
// the bucket is gone, present while it exists, and incomplete when unknown.
func (p *Participant) presence(ctx context.Context, account string) []accountlifecyclev1.ClassReport {
	_, err := store.Open(ctx, p.js, account)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return allClasses(accountlifecyclev1.StatusClean)
	case err != nil:
		slog.WarnContext(ctx, "Migration bucket read failed", "accountID", account, "err", err)
		return allClasses(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
	}
	return allClasses(accountlifecyclev1.StatusPresent, accountlifecyclev1.ReasonDraining)
}

// read builds the class reports. A store failure, an unreadable record or a
// key of no declared kind makes a class incomplete, never clean. A class with
// a job owner that has not stopped names that reason.
func (p *Participant) read(ctx context.Context, account string) []accountlifecyclev1.ClassReport {
	all := allClasses

	s, err := store.Open(ctx, p.js, account)
	if errors.Is(err, store.ErrNotFound) {
		return all(accountlifecyclev1.StatusClean)
	}
	if err != nil {
		slog.WarnContext(ctx, "Migration inventory read failed", "accountID", account, "err", err)
		return all(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
	}
	listing, err := s.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "Migration inventory read failed", "accountID", account, "err", err)
		return all(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonStoreError)
	}
	if listing.Unknown > 0 {
		return all(accountlifecyclev1.StatusIncomplete, accountlifecyclev1.ReasonUnreadableRecord)
	}

	kinds := store.Kinds()
	out := make([]accountlifecyclev1.ClassReport, 0, len(kinds))
	counts, running := map[string]int{}, map[string]int{}
	for _, e := range listing.Entries {
		counts[e.Record.Kind]++
		if e.Record.Owner != nil && !e.Record.Owner.Stopped {
			running[e.Record.Kind]++
		}
	}
	for _, kind := range kinds {
		r := accountlifecyclev1.ClassReport{Class: kind, Remaining: counts[kind], Status: accountlifecyclev1.StatusPresent}
		switch {
		case listing.Unreadable[kind] > 0:
			r.Status, r.Reasons = accountlifecyclev1.StatusIncomplete, []string{accountlifecyclev1.ReasonUnreadableRecord}
		case running[kind] > 0:
			r.Reasons = []string{accountlifecyclev1.ReasonOwnerNotStopped}
		case counts[kind] == 0:
			r.Reasons = []string{accountlifecyclev1.ReasonDraining}
		}
		out = append(out, r)
	}
	return out
}

// allClasses reports every owned class with one status.
func allClasses(status string, reasons ...string) []accountlifecyclev1.ClassReport {
	kinds := store.Kinds()
	out := make([]accountlifecyclev1.ClassReport, 0, len(kinds))
	for _, kind := range kinds {
		out = append(out, accountlifecyclev1.ClassReport{Class: kind, Status: status, Reasons: reasons})
	}
	return out
}
