package reconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
)

// NLBTarget is one admitted instance and the port it receives traffic on.
type NLBTarget struct {
	InstanceID string
	Port       int64
}

// NLBCandidate is one sealed internal IPv4 network load balancer mapping at one
// owner revision, as its owner projects it. The targets are admitted members
// and the security groups are policy references, not resolved state.
type NLBCandidate struct {
	AccountID       string
	Region          string
	LoadBalancerID  string
	VpcID           string
	SubnetID        string
	OwnerRevision   uint64
	AllocationToken string
	VIP             string
	ListenerArn     string
	ListenerPort    int64
	TargetGroupArn  string
	TargetPort      int64
	// Digest identifies the owner's listener and target snapshot.
	Digest         string
	Targets        []NLBTarget
	SecurityGroups []string
}

func (c NLBCandidate) clone() NLBCandidate {
	c.Targets = slices.Clone(c.Targets)
	c.SecurityGroups = slices.Clone(c.SecurityGroups)
	return c
}

func (c NLBCandidate) equal(o NLBCandidate) bool {
	return c.AccountID == o.AccountID && c.Region == o.Region && c.LoadBalancerID == o.LoadBalancerID &&
		c.VpcID == o.VpcID && c.SubnetID == o.SubnetID && c.OwnerRevision == o.OwnerRevision &&
		c.AllocationToken == o.AllocationToken && c.VIP == o.VIP &&
		c.ListenerArn == o.ListenerArn && c.ListenerPort == o.ListenerPort &&
		c.TargetGroupArn == o.TargetGroupArn && c.TargetPort == o.TargetPort && c.Digest == o.Digest &&
		slices.Equal(c.Targets, o.Targets) && slices.Equal(c.SecurityGroups, o.SecurityGroups)
}

// NLBSource reads the one mapping a stage is configured for. nil with no error
// is a known missing or pending mapping; an error is unavailable or
// contradictory evidence, which leaves the stage incomplete.
type NLBSource interface {
	NLBCandidate(ctx context.Context) (*NLBCandidate, error)
}

// NLBObserver receives each candidate confirmed under the pass acquisition.
type NLBObserver interface {
	ObserveNLB(ctx context.Context, c NLBCandidate)
}

// NLBStage is the optional network load balancer stage of an elected drift
// pass. It observes a candidate and makes no OVN, address or owner change.
type NLBStage struct {
	Source   NLBSource
	Observer NLBObserver
}

// classNLB names the network load balancer stage in the pass summary.
const classNLB = "nlb"

// errNLBChanged reports a candidate that differed between its two reads.
var errNLBChanged = errors.New("reconcile: load balancer candidate changed during the pass")

// passAuthority is the acquisition an elected drift pass runs under.
type passAuthority struct {
	lease *kvsync.Lease
	token kvsync.Token
}

func (a passAuthority) confirm(ctx context.Context) error {
	return a.lease.ConfirmHeld(ctx, a.token)
}

// electedReconciler is a Reconciler whose drift pass can use the acquisition
// it was elected under. Startup and host-local passes have no such authority.
type electedReconciler interface {
	Reconciler
	reconcileElected(ctx context.Context, intent IntentState, auth passAuthority) error
}

var _ electedReconciler = (*reconciler)(nil)

func (r *reconciler) reconcileElected(ctx context.Context, intent IntentState, auth passAuthority) error {
	return r.reconcile(ctx, intent, true, &auth)
}

// applyNLB re-reads the candidate immediately before it observes it and then
// confirms the pass acquisition at the lease leader. A changed candidate or an
// unconfirmed acquisition observes nothing and leaves the stage incomplete.
func (r *reconciler) applyNLB(ctx context.Context, auth *passAuthority, res *passResult) {
	if r.nlb == nil || auth == nil {
		return
	}
	first, err := r.nlb.Source.NLBCandidate(ctx)
	if err != nil {
		res.fail(classNLB, "candidate", err)
		return
	}
	if first == nil {
		return
	}
	again, err := r.nlb.Source.NLBCandidate(ctx)
	switch {
	case err != nil:
		res.fail(classNLB, first.LoadBalancerID, err)
		return
	case again == nil || !first.equal(*again):
		res.fail(classNLB, first.LoadBalancerID, errNLBChanged)
		return
	}
	if err := auth.confirm(ctx); err != nil {
		res.fail(classNLB, first.LoadBalancerID, fmt.Errorf("confirm pass acquisition: %w", err))
		return
	}
	r.nlb.Observer.ObserveNLB(ctx, again.clone())
}
