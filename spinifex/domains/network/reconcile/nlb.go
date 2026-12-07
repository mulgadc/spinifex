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
// is a known missing or pending mapping; an error leaves the stage incomplete.
// A returned value must not change while the stage reads and copies it.
type NLBSource interface {
	NLBCandidate(ctx context.Context) (*NLBCandidate, error)
}

// NLBObserver receives each candidate confirmed under the pass acquisition.
type NLBObserver interface {
	ObserveNLB(ctx context.Context, c NLBCandidate)
}

// NLBStage is the optional network load balancer stage of an elected drift
// pass. The observer only records a candidate; the writer, when set, realizes
// it on the Northbound server. Neither changes an address or the owner.
type NLBStage struct {
	Source   NLBSource
	Observer NLBObserver
	Writer   NLBWriter
	// Withdrawals and Unpublisher are set together or not at all. They close
	// the VIP of a sealed owner marked for deletion in a pass with no live
	// candidate.
	Withdrawals NLBWithdrawalSource
	Unpublisher NLBUnpublisher
}

// classNLB names the network load balancer stage in the pass summary.
const classNLB = "nlb"

// errNLBChanged reports a candidate that differed between its two reads.
var errNLBChanged = errors.New("reconcile: load balancer candidate changed during the pass")

// passAuthority is the acquisition an elected drift pass runs under, and the
// sync stream sampled on both sides of its grant, or why none matched.
type passAuthority struct {
	lease   *kvsync.Lease
	token   kvsync.Token
	stream  kvsync.StreamStamp
	unbound error
}

func (a passAuthority) confirm(ctx context.Context) error {
	if a.unbound != nil {
		return a.unbound
	}
	return a.lease.ConfirmHeldOn(ctx, a.token, a.stream)
}

// bindStream gives the stamp sampled before the grant when a fresh sample after
// it matches, or the reason the grant cannot be bound to one stream.
func bindStream(ctx context.Context, lease *kvsync.Lease, before kvsync.StreamStamp, beforeErr error) (kvsync.StreamStamp, error) {
	if beforeErr != nil {
		return kvsync.StreamStamp{}, fmt.Errorf("sample the sync stream before the grant: %w", beforeErr)
	}
	after, err := lease.StreamStamp(ctx)
	if err != nil {
		return kvsync.StreamStamp{}, fmt.Errorf("sample the sync stream after the grant: %w", err)
	}
	if !before.Matches(after) {
		return kvsync.StreamStamp{}, fmt.Errorf("sync stream %s replaced around the grant: %w", before.Stream, kvsync.ErrLost)
	}
	return before, nil
}

// electedReconciler is a Reconciler whose drift pass can use the acquisition
// it was elected under. Startup and host-local passes have no such authority.
type electedReconciler interface {
	Reconciler
	reconcileElected(ctx context.Context, intent IntentState, auth passAuthority) error
	// selectsNLB reports whether the pass runs the load balancer stage, the
	// only reader of the sync stream samples.
	selectsNLB() bool
}

var _ electedReconciler = (*reconciler)(nil)

func (r *reconciler) selectsNLB() bool { return r.nlb != nil }

// reconcileElected is the drift pass under auth, the elected acquisition that
// alone runs the network load balancer stage.
func (r *reconciler) reconcileElected(ctx context.Context, intent IntentState, auth passAuthority) error {
	return r.reconcile(ctx, intent, true, &auth)
}

// applyNLB copies two samples of the candidate, compares them and confirms the
// pass acquisition before each consumer gets its own checked copy. A difference
// or an unconfirmed acquisition records nothing.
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
		r.withdrawNLB(ctx, auth, res)
		return
	}
	sampled := first.clone()
	again, err := r.nlb.Source.NLBCandidate(ctx)
	if err != nil {
		res.fail(classNLB, sampled.LoadBalancerID, err)
		return
	}
	if again == nil {
		res.fail(classNLB, sampled.LoadBalancerID, errNLBChanged)
		return
	}
	checked := again.clone()
	if !sampled.equal(checked) {
		res.fail(classNLB, sampled.LoadBalancerID, errNLBChanged)
		return
	}
	if err := auth.confirm(ctx); err != nil {
		res.fail(classNLB, sampled.LoadBalancerID, fmt.Errorf("confirm pass acquisition: %w", err))
		return
	}
	if r.nlb.Observer != nil {
		r.nlb.Observer.ObserveNLB(ctx, checked.clone())
	}
	if r.nlb.Writer == nil {
		return
	}
	recheck := func(ctx context.Context) error {
		again, err := r.nlb.Source.NLBCandidate(ctx)
		if err != nil {
			return err
		}
		if again == nil || !checked.equal(again.clone()) {
			return errNLBChanged
		}
		return auth.confirm(ctx)
	}
	grant := NLBGrant{Token: auth.token, Stream: auth.stream}
	if err := r.nlb.Writer.WriteNLB(ctx, checked.clone(), grant, recheck); err != nil {
		res.fail(classNLB, sampled.LoadBalancerID, err)
	}
}
