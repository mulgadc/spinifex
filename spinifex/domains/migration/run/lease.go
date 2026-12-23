package run

import (
	"errors"
	"fmt"
	"time"
)

// Copy states of a migration record. The executor does every transition after
// requested.
const (
	CopyRequested = "requested"
	CopyClaimed   = "claimed"
	CopyCopying   = "copying"
	CopyCopied    = "copied"
	CopyFailed    = "failed"
)

// Apply states of a job with a role. The daemon does every transition.
const (
	ApplyClaimed = "claimed"
	ApplyFailed  = "failed"
	ApplyHeld    = "held"
	ApplyQueued  = "queued"
	ApplyDone    = "done"
)

// ApplyNodeDaemon is the ApplyNode of a job that the daemon applies. It is
// never a node ID, so no gateway takes the job as its own.
const ApplyNodeDaemon = "daemon"

// msgApplyHeld is the status of an apply that stopped and cannot run again here.
const msgApplyHeld = "The apply is held and needs an operator"

// Volume copy steps.
const (
	StepPending  = "pending"
	StepSnapshot = "snapshot"
	StepWriting  = "writing"
	StepReleased = "released"
	StepImaged   = "imaged"
	StepDone     = "done"
	StepRetained = "retained"
)

const (
	// leaseDuration is how long a claim lasts unless its holder renews it.
	leaseDuration = 60 * time.Second
	// fenceMargin ends the holder's writes this long before the lease ends.
	fenceMargin = 15 * time.Second
	// takeoverGrace is how long after the lease another executor waits.
	takeoverGrace = 30 * time.Second
)

var (
	errNotClaimable  = errors.New("migration is not claimable")
	errLostClaim     = errors.New("the claim moved to another executor")
	errDeleteStop    = errors.New("delete requested")
	errFenced        = errors.New("the lease is too old to write")
	errNotTransition = errors.New("copy state does not allow this change")
)

// copyPlan is what the executor stores with the claimed to copying write.
type copyPlan struct {
	Volumes     []VolumeCopy
	Buckets     []BucketCopy
	Planned     int
	Differences []string
}

func ms(t time.Time) int64 { return t.UnixMilli() }

// canClaim says whether an executor of zone may claim m at now. A record
// with no role is never claimed.
func (m *Migration) canClaim(now time.Time, zone string) error {
	switch {
	case m.Role == nil:
		return fmt.Errorf("%w: no role", errNotClaimable)
	case m.DeleteRequested:
		return fmt.Errorf("%w: delete requested", errNotClaimable)
	case m.CopyState == CopyRequested:
	case m.CopyState == CopyClaimed || m.CopyState == CopyCopying:
		if ms(now) <= m.LeaseExpiresAt+takeoverGrace.Milliseconds() {
			return fmt.Errorf("%w: the lease is live", errNotClaimable)
		}
	default:
		return fmt.Errorf("%w: copy state %q", errNotClaimable, m.CopyState)
	}
	if m.PlanStored && !m.zoneServes(zone) {
		return fmt.Errorf("%w: zone %q does not serve every volume", errNotClaimable, zone)
	}
	return nil
}

// zoneServes is true when every volume of the plan is in zone.
func (m *Migration) zoneServes(zone string) bool {
	for _, v := range m.Volumes {
		if v.AZ != zone {
			return false
		}
	}
	return true
}

// claim makes node the holder with a new epoch. A bucket that was running
// is failed, because no write into it can be proven to be this copy's own.
func (m *Migration) claim(node string, now time.Time) {
	m.CopyState, m.ClaimNode = CopyClaimed, node
	m.ClaimEpoch++
	m.LeaseExpiresAt = ms(now.Add(leaseDuration))
	for i := range m.Buckets {
		if b := &m.Buckets[i]; b.Status == StatusRunning {
			b.Status = StatusFailed
			b.Error = "copy interrupted; the bucket keeps the objects copied so far"
		}
	}
}

// holds is true while node and epoch are the claim of the record.
func (m *Migration) holds(node string, epoch int64) bool {
	return m.ClaimNode == node && m.ClaimEpoch == epoch &&
		(m.CopyState == CopyClaimed || m.CopyState == CopyCopying)
}

// canClaimApply says whether a daemon may claim the apply of m: its copy is
// done and no apply ran, or a retry queued the next generation.
func (m *Migration) canClaimApply() error {
	switch {
	case m.Role == nil:
		return fmt.Errorf("%w: no role", errNotClaimable)
	case m.DeleteRequested:
		return fmt.Errorf("%w: delete requested", errNotClaimable)
	case m.Status != StatusRunning || m.CopyState != CopyCopied:
		return fmt.Errorf("%w: status %q, copy state %q", errNotClaimable, m.Status, m.CopyState)
	case m.ApplyState == "" && m.Phase == PhaseCopy, m.ApplyState == ApplyQueued:
		return nil
	}
	return fmt.Errorf("%w: apply state %q", errNotClaimable, m.ApplyState)
}

// noEffect is true when no apply of m recorded an effect.
func (m *Migration) noEffect() bool {
	return m.Checkpoint == nil && m.Intent == nil && len(m.Applied) == 0 && len(m.Started) == 0 && m.Phase != PhaseApply
}

// applyBase says why the next apply of m cannot start from what is recorded,
// or "" when it can: no effect, or a checkpoint of an earlier generation
// that covers every recorded effect.
func (m *Migration) applyBase() string {
	if m.Intent != nil && m.Intent.State != IntentSettled {
		return "an apply intent is open, so a create may have finished without a record"
	}
	if m.noEffect() {
		return ""
	}
	cp := m.Checkpoint
	switch {
	case cp == nil:
		return "an earlier run changed resources, and no checkpoint covers them"
	case !cp.check(m.AccountID, m.MigrationID, m.ClaimEpoch) || cp.Gen >= m.ApplyGen:
		return "the checkpoint pointer does not match the record"
	case m.Intent == nil || m.Intent.Gen != cp.Gen || m.Intent.Epoch != cp.Epoch:
		return "the checkpoint does not match the settled apply intent"
	}
	if ledger, err := ledgerDigest(m); err != nil || ledger != cp.LedgerDigest {
		return "the recorded resources changed after the checkpoint"
	}
	return ""
}

// applyLeaseEnded is true for an apply claim whose holder let its lease end
// more than takeoverGrace ago.
func (m *Migration) applyLeaseEnded(now time.Time) bool {
	return m.Role != nil && !m.DeleteRequested && m.Status == StatusRunning && m.CopyState == CopyCopied &&
		m.ApplyState == ApplyClaimed && ms(now) > m.LeaseExpiresAt+takeoverGrace.Milliseconds()
}

// takeoverReady says whether another daemon may claim the apply of m at a
// new epoch. Retry and takeover use the same base rule.
func (m *Migration) takeoverReady(now time.Time) bool {
	return m.applyLeaseEnded(now) && m.applyBase() == ""
}

// releasable is true for a hold whose job recorded no effect, so a retry
// cannot repeat a change.
func (m *Migration) releasable() bool {
	return m.Role != nil && !m.DeleteRequested && m.Status == StatusRunning && m.CopyState == CopyCopied &&
		m.ApplyState == ApplyHeld && m.ClaimEpoch > 0 && m.noEffect()
}

// claimApply makes node the apply holder with a new epoch. The apply is held
// when what is recorded does not show its effects.
func (m *Migration) claimApply(node string, now time.Time) (held bool) {
	why := m.applyBase()
	m.ClaimNode = node
	m.ClaimEpoch++
	m.LeaseExpiresAt = ms(now.Add(leaseDuration))
	m.ApplyGen = max(m.ApplyGen, 1)
	m.ApplyStarted, m.ApplyNode = true, ApplyNodeDaemon
	if why != "" {
		m.ApplyState = ApplyHeld
		m.StatusMessage = msgApplyHeld + ": " + why
		return true
	}
	m.ApplyState = ApplyClaimed
	m.Phase, m.StatusMessage, m.Progress = PhasePlan, "Planning the generated project", 60
	return false
}

// holdsApply is true while node and epoch hold the apply claim of the record.
func (m *Migration) holdsApply(node string, epoch int64) bool {
	return m.ClaimNode == node && m.ClaimEpoch == epoch && m.ApplyState == ApplyClaimed
}

// renew pushes the lease end to a full lease after now.
func (m *Migration) renew(now time.Time) { m.LeaseExpiresAt = ms(now.Add(leaseDuration)) }

// startCopying moves claimed to copying. With no stored plan, plan is stored
// in the same write; a stored plan is kept.
func (m *Migration) startCopying(plan *copyPlan) error {
	if m.CopyState != CopyClaimed {
		return fmt.Errorf("%w: %s to copying", errNotTransition, m.CopyState)
	}
	if !m.PlanStored {
		if plan == nil {
			return fmt.Errorf("%w: no copy plan to store", errNotTransition)
		}
		m.Volumes, m.Buckets, m.Planned, m.Differences = plan.Volumes, plan.Buckets, plan.Planned, plan.Differences
		m.PlanStored = true
	}
	m.CopyState = CopyCopying
	return nil
}

// finishCopied moves copying to copied. Only a stored plan whose every copy
// finished can end here.
func (m *Migration) finishCopied() error {
	if m.CopyState != CopyCopying || !m.PlanStored {
		return fmt.Errorf("%w: %s to copied", errNotTransition, m.CopyState)
	}
	for _, v := range m.Volumes {
		if v.Step != StepDone {
			return fmt.Errorf("%w: volume %s is not done", errNotTransition, v.Address)
		}
	}
	for _, b := range m.Buckets {
		if b.Status != StatusSucceeded {
			return fmt.Errorf("%w: bucket %s is not succeeded", errNotTransition, b.Address)
		}
	}
	results, ok := copiedResults(m)
	if !ok {
		return fmt.Errorf("%w: the copy results are incomplete", errNotTransition)
	}
	m.CopyState, m.CopyResults = CopyCopied, &results
	m.Progress = 60
	return nil
}

// finishFailed moves claimed or copying to failed and shows the error.
func (m *Migration) finishFailed(msg string, now time.Time) error {
	if m.CopyState != CopyClaimed && m.CopyState != CopyCopying {
		return fmt.Errorf("%w: %s to failed", errNotTransition, m.CopyState)
	}
	m.CopyState = CopyFailed
	m.Status, m.StatusMessage, m.FinishedAt = StatusFailed, msg, ms(now)
	return nil
}
