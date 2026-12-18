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

// canClaim says whether an executor of zone may claim m at now.
func (m *Migration) canClaim(now time.Time, zone string) error {
	switch {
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

// claimApply makes node the apply holder with a new epoch. A later generation
// after a run that began to apply is held: this node cannot read its state.
func (m *Migration) claimApply(node string, now time.Time) (held bool) {
	m.ClaimNode = node
	m.ClaimEpoch++
	m.LeaseExpiresAt = ms(now.Add(leaseDuration))
	m.ApplyGen = max(m.ApplyGen, 1)
	m.ApplyStarted, m.ApplyNode = true, ApplyNodeDaemon
	if m.ApplyGen > 1 && (m.Phase == PhaseApply || len(m.Started) > 0 || len(m.Applied) > 0) {
		m.ApplyState = ApplyHeld
		m.StatusMessage = msgApplyHeld + ": an earlier run changed resources, and this node cannot read its OpenTofu state"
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
