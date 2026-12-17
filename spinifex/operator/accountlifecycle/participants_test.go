package accountlifecycle

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	operatorv1 "github.com/mulgadc/spinifex/contracts/operator/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDeclaration is a participant no domain serves, so these tests compose
// the phase without the canonical participant classification.
func testDeclaration() accountlifecyclev1.Declaration {
	return accountlifecyclev1.Declaration{
		Name: "fixture", DeclarationVersion: 1, Classes: []string{"alpha", "beta"},
		InventoryContractVersion: accountlifecyclev1.ContractVersion,
		CommandContractVersion:   accountlifecyclev1.ContractVersion,
		DrainBudget:              2 * time.Minute,
	}
}

func classes(status string) []accountlifecyclev1.ClassReport {
	var out []accountlifecyclev1.ClassReport
	for _, c := range testDeclaration().Classes {
		r := accountlifecyclev1.ClassReport{Class: c, Status: status}
		if status == accountlifecyclev1.StatusPresent {
			r.Remaining = 1
		}
		out = append(out, r)
	}
	return out
}

// fakeParticipant answers as the test declaration. cleanAfter is the command
// pass from which the inventory reads clean; zero never does.
type fakeParticipant struct {
	cleanAfter  int
	commands    int
	inventories int
	commandErr  error
	mutate      func(*accountlifecyclev1.InventoryReply)
	reply       func(pass int, r *accountlifecyclev1.TerminateReply)
	onCommand   func(req accountlifecyclev1.TerminateRequest)
	requests    []accountlifecyclev1.TerminateRequest
	reads       []accountlifecyclev1.InventoryRequest
	deadlines   []time.Time
	order       *[]string
}

func (f *fakeParticipant) Inventory(_ context.Context, req accountlifecyclev1.InventoryRequest) (*accountlifecyclev1.InventoryReply, error) {
	f.inventories++
	f.reads = append(f.reads, req)
	status := accountlifecyclev1.StatusPresent
	if f.cleanAfter > 0 && f.commands >= f.cleanAfter {
		status = accountlifecyclev1.StatusClean
	}
	reply := &accountlifecyclev1.InventoryReply{
		AccountID: req.AccountID, Participant: "fixture", DeclarationVersion: 1,
		ContractVersion: accountlifecyclev1.ContractVersion, Classes: classes(status), Bounded: req.Bounded,
	}
	if f.mutate != nil {
		f.mutate(reply)
	}
	return reply, nil
}

func (f *fakeParticipant) Terminate(ctx context.Context, req accountlifecyclev1.TerminateRequest) (*accountlifecyclev1.TerminateReply, error) {
	f.commands++
	f.requests = append(f.requests, req)
	if d, ok := ctx.Deadline(); ok {
		f.deadlines = append(f.deadlines, d)
	}
	if f.order != nil {
		*f.order = append(*f.order, "participant")
	}
	if f.onCommand != nil {
		f.onCommand(req)
	}
	if f.commandErr != nil {
		return nil, f.commandErr
	}
	reply := &accountlifecyclev1.TerminateReply{
		AccountID: req.AccountID, Participant: "fixture", DeclarationVersion: 1,
		ContractVersion: accountlifecyclev1.ContractVersion, Classes: classes(accountlifecyclev1.StatusPresent),
	}
	if f.reply != nil {
		f.reply(f.commands, reply)
	}
	return reply, nil
}

// fakeTime is the engine clock; each wait advances it instead of sleeping.
type fakeTime struct {
	now    time.Time
	waits  int
	onWait func()
}

func (c *fakeTime) install(e *Engine) {
	e.now = func() time.Time { return c.now }
	e.wait = func(_ context.Context, d time.Duration) error {
		c.waits++
		c.now = c.now.Add(d)
		if c.onWait != nil {
			c.onWait()
		}
		return nil
	}
}

func participantEngine(t *testing.T, accounts AccountStore, p ParticipantClient, reapers ...Reaper) (*Engine, *fakeTime) {
	t.Helper()
	e := quietEngine(accounts, reapers...)
	e.Timeouts.DrainPoll = 10 * time.Second
	e.Participants = []Participant{{Declaration: testDeclaration(), Client: p}}
	clock := &fakeTime{now: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	clock.install(e)
	return e, clock
}

func fencedRequest() Request {
	req := request()
	req.OperationID, req.Fence = "op-1", 7
	return req
}

func TestParticipantRunsAfterQuiescenceAndBeforeEveryLegacyStage(t *testing.T) {
	accounts := newFakeAccounts()
	var order []string
	p := &fakeParticipant{cleanAfter: 1, order: &order}
	p.onCommand = func(accountlifecyclev1.TerminateRequest) {
		assert.Equal(t, AccountStatusTerminating, accounts.account.Status, "the command runs only once the account is quiesced")
	}
	reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}, order: &order}
	e, _ := participantEngine(t, accounts, p, reaper)
	e.Timeouts.DrainPoll = 5 * time.Millisecond
	quiesced := false
	e.OnQuiesced = func(context.Context, operatorv1.IAMQuiescence) {
		if !quiesced {
			assert.Empty(t, order, "the first quiescence record precedes the participant")
		}
		quiesced = true
	}

	result, err := e.Teardown(t.Context(), request())
	require.NoError(t, err)
	assert.True(t, quiesced)
	assert.True(t, result.AccountDeleted)
	assert.Equal(t, []string{"participant", "vpc/vpc-1"}, order)
	require.Len(t, result.Participants, 1)
	assert.True(t, result.Participants[0].Clean)
	assert.Equal(t, 2, p.inventories, "one read in the phase and one final read")
}

// The command carries the deletion job's identity and fence, and every
// request names the operation as its correlation.
func TestParticipantRequestsCarryTheOperationAndFence(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{cleanAfter: 1}
	e, _ := participantEngine(t, accounts, p)

	_, err := e.Teardown(t.Context(), fencedRequest())
	require.NoError(t, err)
	require.Len(t, p.requests, 1)
	assert.Equal(t, accountlifecyclev1.TerminateRequest{
		AccountID: testAccountID, CorrelationRef: "op-1", OperationID: "op-1", Fence: 7,
	}, p.requests[0])
	for _, r := range p.reads {
		assert.Equal(t, accountlifecyclev1.InventoryRequest{AccountID: testAccountID, CorrelationRef: "op-1"}, r)
	}
	assert.Equal(t, quiesceCall{"op-1", 7}, accounts.deletedUnder)
}

// A holder whose fence was taken over sends no further command.
func TestParticipantStopsWhenTheFenceIsLost(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{}
	e, clock := participantEngine(t, accounts, p)
	clock.onWait = func() { accounts.account.TerminationOp = &TerminationOp{OperationID: "op-2", Fence: 8} }

	result, err := e.Teardown(t.Context(), fencedRequest())
	require.ErrorIs(t, err, errFenceLost)
	assert.NotErrorIs(t, err, ErrParticipantBlocked)
	assert.Equal(t, 1, p.commands)
	assert.False(t, accounts.deleted)
	require.Len(t, result.Participants, 1)
	assert.False(t, result.Participants[0].Clean)
}

// The engine repeats the command until the participant reads clean, so an
// owner that stops after a few passes still lets the account go.
func TestParticipantIsRepeatedUntilClean(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{cleanAfter: 3}
	e, clock := participantEngine(t, accounts, p)

	result, err := e.Teardown(t.Context(), request())
	require.NoError(t, err)
	assert.True(t, accounts.deleted)
	assert.Equal(t, 3, p.commands)
	assert.Equal(t, 2, clock.waits)
	assert.Equal(t, 3, result.Participants[0].Passes)
}

// Verifies: ADR-0003:S7. A participant still not clean at the end of its
// drain budget keeps the account TERMINATING and runs no later stage.
func TestS7_BlockedParticipantKeepsTheAccount(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{}
	reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}}
	e, clock := participantEngine(t, accounts, p, reaper)
	start := clock.now

	result, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	assert.False(t, accounts.deleted)
	assert.False(t, result.AccountDeleted)
	assert.Zero(t, reaper.deletesAttempted, "no legacy stage runs after a blocked participant")
	assert.Equal(t, start.Add(testDeclaration().DrainBudget), clock.now, "the budget is spent before blocking")
	assert.Equal(t, "drain-budget-exhausted", result.Participants[0].Reason)
	assert.Equal(t, []string{AccountStatusTerminating}, accounts.statuses)
}

// Verifies: ADR-0003:S7. A command reply that reports an incomplete class or
// a blocked item is never clean, even when the inventory then reads clean.
func TestS7_IncompleteOrBlockedCommandReplyIsNeverClean(t *testing.T) {
	for name, tc := range map[string]struct {
		mark   func(r *accountlifecyclev1.TerminateReply)
		reason string
	}{
		"incomplete class": {func(r *accountlifecyclev1.TerminateReply) {
			r.Classes[1].Status, r.Classes[1].Reasons = accountlifecyclev1.StatusIncomplete, []string{accountlifecyclev1.ReasonStoreError}
		}, "command-incomplete"},
		"blocked item": {func(r *accountlifecyclev1.TerminateReply) {
			r.Blocked = []accountlifecyclev1.BlockedItem{{Class: "beta", Reason: accountlifecyclev1.ReasonOwnerNotStopped, Count: 1}}
		}, "command-blocked"},
	} {
		t.Run(name+" until the budget ends", func(t *testing.T) {
			accounts := newFakeAccounts()
			p := &fakeParticipant{cleanAfter: 1, reply: func(_ int, r *accountlifecyclev1.TerminateReply) { tc.mark(r) }}
			reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}}
			e, _ := participantEngine(t, accounts, p, reaper)

			result, err := e.Teardown(t.Context(), request())
			require.ErrorIs(t, err, ErrParticipantBlocked)
			assert.False(t, accounts.deleted)
			assert.Zero(t, reaper.deletesAttempted, "no legacy stage runs")
			assert.Equal(t, tc.reason, result.Participants[0].Reason)
			assert.Greater(t, p.commands, 1, "the command is repeated within the budget")
		})
		t.Run(name+" then clean", func(t *testing.T) {
			accounts := newFakeAccounts()
			p := &fakeParticipant{cleanAfter: 1, reply: func(pass int, r *accountlifecyclev1.TerminateReply) {
				if pass < 3 {
					tc.mark(r)
				}
			}}
			e, _ := participantEngine(t, accounts, p)

			result, err := e.Teardown(t.Context(), request())
			require.NoError(t, err)
			assert.True(t, accounts.deleted)
			assert.Equal(t, 3, result.Participants[0].Passes)
		})
	}
}

// The phase never runs past the drain budget: the last wait is cut to what
// remains, and every call carries a deadline no later than the budget.
func TestParticipantPassesAndWaitsStayInsideTheBudget(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{}
	e, clock := participantEngine(t, accounts, p)
	e.Timeouts.DrainPoll = 50 * time.Second
	start := clock.now
	realStart := time.Now()

	_, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	assert.Equal(t, start.Add(testDeclaration().DrainBudget), clock.now, "waits of 50s, 50s and 20s end on the budget")
	assert.Equal(t, 3, p.commands)
	require.Len(t, p.deadlines, 3)
	for _, d := range p.deadlines {
		assert.False(t, d.After(realStart.Add(testDeclaration().DrainBudget).Add(time.Second)), "a pass deadline is inside the budget")
	}
}

func TestParticipantCancelledDuringAWaitIsAnError(t *testing.T) {
	accounts := newFakeAccounts()
	e, _ := participantEngine(t, accounts, &fakeParticipant{})
	e.wait = func(context.Context, time.Duration) error { return context.Canceled }

	_, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, accounts.deleted)
}

func TestParticipantWithoutResponderBlocks(t *testing.T) {
	accounts := newFakeAccounts()
	e, _ := participantEngine(t, accounts, &fakeParticipant{commandErr: nats.ErrNoResponders})
	result, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	assert.False(t, accounts.deleted)
	assert.Equal(t, "command-unanswered", result.Participants[0].Reason)
}

func TestParticipantReplyThatBreaksTheContractIsNeverClean(t *testing.T) {
	for name, tc := range map[string]struct {
		inventory func(*accountlifecyclev1.InventoryReply)
		command   func(int, *accountlifecyclev1.TerminateReply)
		reason    string
	}{
		"wrong account":      {inventory: func(r *accountlifecyclev1.InventoryReply) { r.AccountID = "999999999999" }, reason: "reply-wrong-account"},
		"wrong participant":  {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Participant = "ec2" }, reason: "reply-wrong-participant"},
		"older declaration":  {inventory: func(r *accountlifecyclev1.InventoryReply) { r.DeclarationVersion = 0 }, reason: "reply-older-declaration"},
		"other contract ver": {inventory: func(r *accountlifecyclev1.InventoryReply) { r.ContractVersion = 2 }, reason: "reply-contract-version"},
		"missing class":      {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Classes = r.Classes[1:] }, reason: "reply-class-set"},
		"duplicated class":   {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Classes[1] = r.Classes[0] }, reason: "reply-class-set"},
		"undeclared class":   {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Classes[0].Class = "gamma" }, reason: "reply-class-set"},
		"unknown status":     {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Classes[0].Status = "gone" }, reason: "reply-unknown-status"},
		"clean with a count": {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Classes[0].Remaining = 1 }, reason: "reply-clean-with-remaining"},
		"negative count":     {inventory: func(r *accountlifecyclev1.InventoryReply) { r.Classes[0].Remaining = -1 }, reason: "reply-negative-count"},
		"command wrong acct": {command: func(_ int, r *accountlifecyclev1.TerminateReply) { r.AccountID = "999999999999" }, reason: "reply-wrong-account"},
		"blocked undeclared": {command: func(_ int, r *accountlifecyclev1.TerminateReply) {
			r.Blocked = []accountlifecyclev1.BlockedItem{{Class: "gamma", Reason: "draining", Count: 1}}
		}, reason: "reply-blocked-item"},
		"class raw reason": {inventory: func(r *accountlifecyclev1.InventoryReply) {
			r.Classes[0].Reasons = []string{"open spinifex-migration-connect: timeout"}
		}, reason: "reply-unknown-reason"},
		"blocked raw reason": {command: func(_ int, r *accountlifecyclev1.TerminateReply) {
			r.Blocked = []accountlifecyclev1.BlockedItem{{Class: "beta", Reason: "worker node-3 busy", Count: 1}}
		}, reason: "reply-blocked-item"},
		"blocked no reason": {command: func(_ int, r *accountlifecyclev1.TerminateReply) {
			r.Blocked = []accountlifecyclev1.BlockedItem{{Class: "beta", Count: 1}}
		}, reason: "reply-blocked-item"},
		"command clean count": {command: func(_ int, r *accountlifecyclev1.TerminateReply) {
			r.Classes[0].Status = accountlifecyclev1.StatusClean
		}, reason: "reply-clean-with-remaining"},
	} {
		t.Run(name, func(t *testing.T) {
			accounts := newFakeAccounts()
			reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}}
			e, _ := participantEngine(t, accounts, &fakeParticipant{cleanAfter: 1, mutate: tc.inventory, reply: tc.command}, reaper)
			result, err := e.Teardown(t.Context(), request())
			require.ErrorIs(t, err, ErrParticipantBlocked)
			assert.False(t, accounts.deleted)
			assert.Zero(t, reaper.deletesAttempted)
			assert.Equal(t, tc.reason, result.Participants[0].Reason)
		})
	}
}

// flipParticipant is clean during the phase and not clean on the final read,
// as when a record appears after the phase ends.
type flipParticipant struct {
	fakeParticipant

	reads  int
	final  func(*accountlifecyclev1.InventoryReply)
	finalE error
}

func (f *flipParticipant) Inventory(ctx context.Context, req accountlifecyclev1.InventoryRequest) (*accountlifecyclev1.InventoryReply, error) {
	f.reads++
	reply, err := f.fakeParticipant.Inventory(ctx, req)
	if f.reads > 1 {
		if f.finalE != nil {
			return nil, f.finalE
		}
		f.final(reply)
	}
	return reply, err
}

func TestFinalInventoryReadKeepsTheAccount(t *testing.T) {
	for name, p := range map[string]*flipParticipant{
		"present":    {final: func(r *accountlifecyclev1.InventoryReply) { r.Classes = classes(accountlifecyclev1.StatusPresent) }},
		"incomplete": {final: func(r *accountlifecyclev1.InventoryReply) { r.Classes = classes(accountlifecyclev1.StatusIncomplete) }},
		"malformed":  {final: func(r *accountlifecyclev1.InventoryReply) { r.Classes = r.Classes[1:] }},
		"unanswered": {finalE: nats.ErrNoResponders},
	} {
		t.Run(name, func(t *testing.T) {
			p.cleanAfter = 1
			accounts := newFakeAccounts()
			order := []string{}
			reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}, order: &order}
			e, _ := participantEngine(t, accounts, p, reaper)
			e.Timeouts.DrainPoll = 5 * time.Millisecond
			result, err := e.Teardown(t.Context(), request())
			require.ErrorIs(t, err, ErrParticipantBlocked)
			assert.Equal(t, []string{"vpc/vpc-1"}, order, "the legacy stages ran before the final read")
			assert.False(t, accounts.deleted)
			assert.False(t, result.AccountDeleted)
			require.Len(t, result.Participants, 1)
			final := result.Participants[0]
			assert.False(t, final.Clean, "the result shows the final read, not the clean phase report")
			assert.NotEmpty(t, final.Reason)
			assert.Contains(t, err.Error(), final.Reason)
		})
	}
}

// Inventory, the dry run and a teardown dry run read the participant and
// send no command.
func TestInventoryAndDryRunSendNoCommand(t *testing.T) {
	for name, run := range map[string]func(e *Engine) (*Result, error){
		"inventory": func(e *Engine) (*Result, error) { return e.Inventory(t.Context(), testAccountID) },
		"dry run":   func(e *Engine) (*Result, error) { return e.DryRun(t.Context(), testAccountID) },
		"teardown dry run": func(e *Engine) (*Result, error) {
			req := request()
			req.DryRun = true
			return e.Teardown(t.Context(), req)
		},
	} {
		t.Run(name, func(t *testing.T) {
			accounts := newFakeAccounts()
			p := &fakeParticipant{}
			e, _ := participantEngine(t, accounts, p)
			result, err := run(e)
			require.NoError(t, err)
			require.Len(t, result.Participants, 1)
			assert.False(t, result.Participants[0].Clean)
			assert.Empty(t, result.Participants[0].Reason)
			assert.Zero(t, p.commands)
			assert.Equal(t, 1, p.inventories)
			assert.True(t, p.reads[0].Bounded, "a preview asks for a bounded read")
			assert.Empty(t, accounts.statuses, "the account is not quiesced")
		})
	}
}

// A preview reply that does not echo the bound is incomplete in every class,
// and a final read never counts a bounded reply as clean.
func TestABoundMismatchIsNeverAFullCount(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{mutate: func(r *accountlifecyclev1.InventoryReply) { r.Bounded = false }}
	e, _ := participantEngine(t, accounts, p)
	result, err := e.DryRun(t.Context(), testAccountID)
	require.NoError(t, err)
	res := result.Participants[0]
	assert.Equal(t, "reply-bound-mismatch", res.Reason)
	require.Len(t, res.Classes, len(testDeclaration().Classes))
	for _, c := range res.Classes {
		assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status, c.Class)
	}

	clean := &fakeParticipant{cleanAfter: 1, mutate: func(r *accountlifecyclev1.InventoryReply) { r.Bounded = true }}
	final := readParticipant(t.Context(), Participant{Declaration: testDeclaration(), Client: clean}, testAccountID, "op-1")
	assert.False(t, final.Clean)
	assert.Equal(t, "reply-bound-mismatch", final.Reason)
	assert.False(t, clean.reads[0].Bounded, "the final read is not bounded")
}

func TestComposeRefusesADeclarationItCannotServe(t *testing.T) {
	good := testDeclaration()
	for name, mutate := range map[string]func(*accountlifecyclev1.Declaration){
		"subject wildcard":    func(d *accountlifecyclev1.Declaration) { d.Name = "mig.*" },
		"no classes":          func(d *accountlifecyclev1.Declaration) { d.Classes = nil },
		"empty class":         func(d *accountlifecyclev1.Declaration) { d.Classes = []string{"alpha", ""} },
		"repeated class":      func(d *accountlifecyclev1.Declaration) { d.Classes = []string{"alpha", "alpha"} },
		"no decl version":     func(d *accountlifecyclev1.Declaration) { d.DeclarationVersion = 0 },
		"command contract":    func(d *accountlifecyclev1.Declaration) { d.CommandContractVersion = 2 },
		"inventory contract":  func(d *accountlifecyclev1.Declaration) { d.InventoryContractVersion = 2 },
		"no drain budget":     func(d *accountlifecyclev1.Declaration) { d.DrainBudget = 0 },
		"negative drain time": func(d *accountlifecyclev1.Declaration) { d.DrainBudget = -time.Second },
	} {
		d := good
		mutate(&d)
		_, err := ComposeParticipants(nil, []accountlifecyclev1.Declaration{d})
		require.Error(t, err, name)
	}
	_, err := ComposeParticipants(nil, []accountlifecyclev1.Declaration{good, good})
	require.Error(t, err, "a participant declared twice")

	ps, err := ComposeParticipants(nil, []accountlifecyclev1.Declaration{good, migrationv1.Declaration()})
	require.NoError(t, err, "the published migration declaration is composable")
	require.Len(t, ps, 2)
	assert.Equal(t, []string{"fixture", migrationv1.ParticipantName}, []string{ps[0].Declaration.Name, ps[1].Declaration.Name})
}

// The cluster engine binds the record's participants by default, and a caller's
// composition replaces them.
func TestClusterEngineBindsTheRecordUnlessTheCallerComposes(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)

	engine, err := NewClusterEngine(t.Context(), nc, testClusterNodes(), svc, newFakeBuckets(), &stubCleaner{})
	require.NoError(t, err)
	require.Len(t, engine.Participants, 1)
	assert.Equal(t, migrationv1.ParticipantName, engine.Participants[0].Declaration.Name)

	ps, err := ComposeParticipants(nc, []accountlifecyclev1.Declaration{testDeclaration()})
	require.NoError(t, err)
	engine, err = NewClusterEngine(t.Context(), nc, testClusterNodes(), svc, newFakeBuckets(), &stubCleaner{}, withParticipants(ps))
	require.NoError(t, err)
	require.Len(t, engine.Participants, 1)
	assert.Equal(t, "fixture", engine.Participants[0].Declaration.Name)
}

// With no participant composed the teardown sends nothing on any participant
// route and deletes the account as before.
func TestUncomposedDeclarationSendsNothing(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	sub, err := nc.SubscribeSync("accountlifecycle.v1.participant.>")
	require.NoError(t, err)

	accounts := newFakeAccounts()
	e := quietEngine(accounts)
	result, err := e.Teardown(t.Context(), request())
	require.NoError(t, err)
	assert.True(t, accounts.deleted)
	assert.Empty(t, result.Participants)
	require.NoError(t, nc.Flush())
	_, err = sub.NextMsg(50 * time.Millisecond)
	require.ErrorIs(t, err, nats.ErrTimeout)
}

// serveFixture answers the participant routes over NATS with every class clean.
func serveFixture(t *testing.T, nc *nats.Conn, got *[]accountlifecyclev1.TerminateRequest) {
	t.Helper()
	respond := func(m *nats.Msg, v any) {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		require.NoError(t, m.Respond(data))
	}
	sub, err := nc.Subscribe(accountlifecyclev1.InventorySubject("fixture"), func(m *nats.Msg) {
		var req accountlifecyclev1.InventoryRequest
		require.NoError(t, json.Unmarshal(m.Data, &req))
		respond(m, accountlifecyclev1.InventoryReply{AccountID: req.AccountID, Participant: "fixture", DeclarationVersion: 1,
			ContractVersion: accountlifecyclev1.ContractVersion, Classes: classes(accountlifecyclev1.StatusClean)})
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	sub, err = nc.Subscribe(accountlifecyclev1.TerminateSubject("fixture"), func(m *nats.Msg) {
		var req accountlifecyclev1.TerminateRequest
		require.NoError(t, json.Unmarshal(m.Data, &req))
		*got = append(*got, req)
		respond(m, accountlifecyclev1.TerminateReply{AccountID: req.AccountID, Participant: "fixture", DeclarationVersion: 1,
			ContractVersion: accountlifecyclev1.ContractVersion, Classes: classes(accountlifecyclev1.StatusClean)})
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

func TestComposedParticipantOverNATS(t *testing.T) {
	t.Run("a serving participant lets the account go", func(t *testing.T) {
		_, nc, _ := testutil.StartTestJetStream(t)
		var got []accountlifecyclev1.TerminateRequest
		serveFixture(t, nc, &got)
		ps, err := ComposeParticipants(nc, []accountlifecyclev1.Declaration{testDeclaration()})
		require.NoError(t, err)
		accounts := newFakeAccounts()
		e := quietEngine(accounts)
		e.Participants = ps

		_, err = e.Teardown(t.Context(), fencedRequest())
		require.NoError(t, err)
		assert.True(t, accounts.deleted)
		require.Len(t, got, 1)
		assert.Equal(t, "op-1", got[0].OperationID)
		assert.Equal(t, uint64(7), got[0].Fence)
	})
	t.Run("no responder keeps the account", func(t *testing.T) {
		_, nc, _ := testutil.StartTestJetStream(t)
		ps, err := ComposeParticipants(nc, []accountlifecyclev1.Declaration{testDeclaration()})
		require.NoError(t, err)
		accounts := newFakeAccounts()
		e := quietEngine(accounts)
		e.Timeouts.DrainPoll = 10 * time.Second
		e.Participants = ps
		(&fakeTime{now: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}).install(e)

		result, err := e.Teardown(t.Context(), request())
		require.ErrorIs(t, err, ErrParticipantBlocked)
		assert.NotErrorIs(t, err, ErrResourcesStuck)
		assert.False(t, accounts.deleted)
		assert.Equal(t, "command-unanswered", result.Participants[0].Reason)
	})
}

func TestFinalReadResultNamesTheResidue(t *testing.T) {
	p := &flipParticipant{final: func(r *accountlifecyclev1.InventoryReply) {
		r.Classes[1] = accountlifecyclev1.ClassReport{Class: "beta", Remaining: 2, Status: accountlifecyclev1.StatusPresent}
	}}
	p.cleanAfter = 1
	accounts := newFakeAccounts()
	e, _ := participantEngine(t, accounts, p)

	result, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	require.Len(t, result.Participants, 1)
	assert.Equal(t, ParticipantResult{
		Participant: "fixture", Reason: "final-read-not-clean",
		Classes: []accountlifecyclev1.ClassReport{
			{Class: "alpha", Status: accountlifecyclev1.StatusClean},
			{Class: "beta", Remaining: 2, Status: accountlifecyclev1.StatusPresent},
		},
	}, result.Participants[0])
	assert.Contains(t, err.Error(), "beta=present(2)")
}

// A clean reply that arrives after the budget ended does not count, so the
// legacy stages never run on it.
func TestParticipantCleanReplyAfterTheBudgetBlocks(t *testing.T) {
	accounts := newFakeAccounts()
	p := &fakeParticipant{cleanAfter: 1}
	reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}}
	e, clock := participantEngine(t, accounts, p, reaper)
	p.onCommand = func(accountlifecyclev1.TerminateRequest) { clock.now = clock.now.Add(testDeclaration().DrainBudget) }

	result, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	assert.False(t, accounts.deleted)
	assert.Zero(t, reaper.deletesAttempted)
	assert.Equal(t, 1, p.commands)
	assert.Zero(t, p.inventories, "no read starts once the budget is spent")
	assert.False(t, result.Participants[0].Clean)
	assert.Equal(t, "drain-budget-exhausted", result.Participants[0].Reason)
}

// slowAccounts spends the clock on each account read once armed, as a slow
// fence lookup does.
type slowAccounts struct {
	*fakeAccounts

	armed bool
	reads int
	clock *fakeTime
	cost  time.Duration
}

func (s *slowAccounts) GetAccount(id string) (*Account, error) {
	if s.armed {
		s.reads++
		s.clock.now = s.clock.now.Add(s.cost)
	}
	return s.fakeAccounts.GetAccount(id)
}

// A fence lookup that outlasts the budget starts no command.
func TestParticipantSlowFenceLookupStartsNoPass(t *testing.T) {
	slow := &slowAccounts{fakeAccounts: newFakeAccounts(), cost: 3 * time.Minute}
	p := &fakeParticipant{cleanAfter: 1}
	e, clock := participantEngine(t, slow, p)
	slow.clock = clock
	e.OnQuiesced = func(context.Context, operatorv1.IAMQuiescence) { slow.armed = true }

	result, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	assert.Zero(t, p.commands)
	assert.False(t, slow.deleted)
	assert.Equal(t, "drain-budget-exhausted", result.Participants[0].Reason)
}

// Cancellation during a pass ends the phase with the context error, discards
// a clean reply and starts no further call.
func TestParticipantCancelledDuringAPass(t *testing.T) {
	accounts := newFakeAccounts()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &fakeParticipant{cleanAfter: 1}
	p.onCommand = func(accountlifecyclev1.TerminateRequest) { cancel() }
	reaper := &fakeReaper{kind: "vpc", stage: StageNetwork, resources: []Resource{{Kind: "vpc", ID: "vpc-1"}}}
	e, _ := participantEngine(t, accounts, p, reaper)

	result, err := e.Teardown(ctx, request())
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, p.commands)
	assert.Zero(t, p.inventories, "no read starts after the cancellation")
	assert.Zero(t, reaper.deletesAttempted)
	assert.False(t, accounts.deleted)
	assert.False(t, result.Participants[0].Clean)
}

// nilReplies answers without an error and without a reply.
type nilReplies struct{ inventory, command bool }

func (n nilReplies) Inventory(ctx context.Context, req accountlifecyclev1.InventoryRequest) (*accountlifecyclev1.InventoryReply, error) {
	if n.inventory {
		return nil, nil
	}
	return (&fakeParticipant{}).Inventory(ctx, req)
}

func (n nilReplies) Terminate(ctx context.Context, req accountlifecyclev1.TerminateRequest) (*accountlifecyclev1.TerminateReply, error) {
	if n.command {
		return nil, nil
	}
	return (&fakeParticipant{}).Terminate(ctx, req)
}

// A participant with no client or with an empty successful reply blocks the
// teardown and reports why; neither panics.
func TestParticipantMissingClientOrReplyBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		client ParticipantClient
		reason string
	}{
		"no client":        {nil, "participant-uncomposed"},
		"no command reply": {nilReplies{command: true}, "reply-missing"},
		"no inventory":     {nilReplies{inventory: true}, "reply-missing"},
	} {
		t.Run(name, func(t *testing.T) {
			accounts := newFakeAccounts()
			e, _ := participantEngine(t, accounts, nil)
			e.Participants[0].Client = tc.client
			result, err := e.Teardown(t.Context(), request())
			require.ErrorIs(t, err, ErrParticipantBlocked)
			assert.False(t, accounts.deleted)
			assert.Equal(t, tc.reason, result.Participants[0].Reason)

			inv, err := e.Inventory(t.Context(), testAccountID)
			require.NoError(t, err)
			assert.False(t, inv.Participants[0].Clean)
		})
	}
}

// A wait that ends on the budget starts no further fence lookup or call.
func TestParticipantWaitThatSpendsTheBudgetStartsNoFenceLookup(t *testing.T) {
	slow := &slowAccounts{fakeAccounts: newFakeAccounts()}
	p := &fakeParticipant{}
	e, clock := participantEngine(t, slow, p)
	slow.clock = clock
	e.Timeouts.DrainPoll = 60 * time.Second
	e.OnQuiesced = func(context.Context, operatorv1.IAMQuiescence) { slow.armed = true }

	_, err := e.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrParticipantBlocked)
	assert.Equal(t, 2, p.commands, "passes at 0s and 60s; the second wait ends on the budget")
	assert.Equal(t, 2, slow.reads, "one fence lookup per pass and none after the budget")
}

// The final read and the inventory start no call on a cancelled context.
func TestParticipantReadStartsNoCallWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := &fakeParticipant{cleanAfter: -1}
	res := readParticipant(ctx, Participant{Declaration: testDeclaration(), Client: p}, testAccountID, "op-1")
	assert.False(t, res.Clean)
	assert.Equal(t, "cancelled", res.Reason)
	assert.Zero(t, p.inventories)
}

// withParticipants binds the given participants in place of the composed ones.
func withParticipants(participants []Participant) ClusterOption {
	return func(e *Engine) { e.Participants = participants }
}
