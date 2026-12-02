package elbv2

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (h *ovnCreateHarness) deleteLB(arn, accountID string) error {
	ctx, cancel := h.bounded()
	defer cancel()
	_, err := h.svc.DeleteLoadBalancer(ctx, &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(arn)}, accountID)
	return err
}

// A delete that lands between the two samples of a held pass refuses the
// retired candidate, and the next pass observes nothing.
func TestOVNFixtureDelete_HeldSampleRefusesRetiredCandidate(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	fixture := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	first, err := fixture.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, first, "the live owner projects a candidate")

	src := newHeldSource(fixture, 2)
	obs := newHoldingRecorder()
	store := &sequenceStore{Bucket: kvstore.OpenSyncBucket(h.js)}
	loop := h.stageLoop(src, obs, store)
	h.takeOps()
	loop.trigger <- struct{}{}
	awaitClosed(t, src.reached, "the second sample of the held pass")
	h.requireOnlyReads()

	require.NoError(t, h.deleteLB(p.root.LoadBalancerArn, testAccountID))
	marked := h.state(KVBucketELBv2)
	close(src.resume)
	loop.trigger <- struct{}{}
	require.Eventually(t, func() bool { return src.count() >= 3 }, nextPassDeadline, 10*time.Millisecond, "a later pass reads the marked owner")
	loop.stop()
	obs.requireNone(t)
	assert.Zero(t, store.readCount(), "no pass reached its lease check")
	assert.Equal(t, marked, h.state(KVBucketELBv2))
	assert.Zero(t, ipamKV.writeCount(), "the stage writes no IPAM")
	h.requireOneVIP(p.root.LoadBalancerID, p.vip)
}

// A listener or target edit whose CAS is held while the delete commits loses.
// Its re-read sees the mark, so the edit does not run again and maps to the
// existing absent or invalid configuration result.
func TestOVNFixtureDelete_HeldEditLosesToDelete(t *testing.T) {
	cases := map[string]struct {
		setup func(h *ovnCreateHarness) (lbArn string, edit func() error)
		code  string
		// reads is the instance reads of the one edit run.
		reads int
	}{
		"CreateListener": {func(h *ovnCreateHarness) (string, func() error) {
			lbArn := aws.StringValue(h.sealedOVN("ovn-nlb").LoadBalancerArn)
			tgArn := aws.StringValue(h.tcpGroup("ovn-tg", 8080).TargetGroupArn)
			return lbArn, func() error {
				_, err := h.listener(listenerInput(lbArn, tgArn, 80))
				return err
			}
		}, awserrors.ErrorELBv2LoadBalancerNotFound, 0},
		"RegisterTargets": {func(h *ovnCreateHarness) (string, func() error) {
			tgArn := h.bound()
			id := h.running(1)
			h.instance.take()
			return h.owner("ovn-nlb").Root.LoadBalancerArn, func() error { return h.register(tgArn, tuple(id, 0)) }
		}, awserrors.ErrorELBv2InvalidConfigurationRequest, 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lbArn, edit := tc.setup(h)
			prior := *h.owner("ovn-nlb")
			var lost error
			h.elbKV.interceptUpdate(KeyPrefixLBName, func(_ string, _ []byte, update func() (uint64, error)) (uint64, error) {
				require.NoError(t, h.deleteLB(lbArn, testAccountID))
				rev, err := update()
				lost = err
				return rev, err
			})
			h.takeOps()

			requireFenceCode(t, edit(), tc.code)
			assert.True(t, definiteKVConflict(lost), "the held edit's CAS is refused: %v", lost)
			nameKey := LBNameKey("ovn-nlb", testAccountID)
			ops := h.takeOps()[KVBucketELBv2]
			assert.Equal(t, 2, countOps(ops, "Update "+nameKey), "one delete write and one refused edit write: %v", ops)
			assert.Len(t, h.instance.take(), tc.reads, "the edit is not run again on the marked owner")

			got := h.owner("ovn-nlb")
			want := prior
			want.Deleting = true
			want.OwnerRevision = prior.OwnerRevision + 1
			assert.Equal(t, want, *got, "the marked snapshot is the one before the edit")
		})
	}
}

func countOps(ops []string, op string) int {
	n := 0
	for _, o := range ops {
		if o == op {
			n++
		}
	}
	return n
}

// Against the marked owner every API reads only: Create keeps the name busy,
// Describe and CreateListener see no load balancer, the retained listener is
// already deleted, target edits are refused and the target group stays.
func TestOVNFixtureDelete_MarkedOwnerAPIResults(t *testing.T) {
	h := newOVNCreateHarness(t)
	tgArn := h.bound()
	a := h.running(1)
	require.NoError(t, h.register(tgArn, tuple(a, 0)))
	owner := *h.owner("ovn-nlb")
	lbArn := owner.Root.LoadBalancerArn
	listenerArn := owner.Listener.ListenerArn
	require.NoError(t, h.deleteLB(lbArn, testAccountID))
	marked := *h.owner("ovn-nlb")
	require.True(t, marked.Deleting)
	tgBefore, err := h.svc.store.GetTargetGroupByArn(t.Context(), tgArn)
	require.NoError(t, err)
	require.NotNil(t, tgBefore)
	elbBefore := h.state(KVBucketELBv2)
	sideBefore := h.sideEffects()
	ctx := t.Context()

	for name, tc := range map[string]struct {
		call func() error
		code string
	}{
		"Create with the same settings": {func() error {
			_, err := h.create(h.input("ovn-nlb", h.subnetID, h.groups[0]))
			return err
		}, awserrors.ErrorELBv2DuplicateLoadBalancer},
		"Create with other settings": {func() error {
			_, err := h.create(h.input("ovn-nlb", h.subnetID, h.groups[1]))
			return err
		}, awserrors.ErrorELBv2DuplicateLoadBalancer},
		"Describe": {func() error {
			_, err := h.describe(testAccountID, byARN(lbArn))
			return err
		}, awserrors.ErrorELBv2LoadBalancerNotFound},
		"CreateListener": {func() error {
			_, err := h.listener(listenerInput(lbArn, tgArn, 80))
			return err
		}, awserrors.ErrorELBv2LoadBalancerNotFound},
		"DeleteListener of the retained listener": {func() error {
			_, err := h.svc.DeleteListener(ctx, &elbv2.DeleteListenerInput{ListenerArn: aws.String(listenerArn)}, testAccountID)
			return err
		}, ""},
		"DeleteListener of another listener": {func() error {
			other := resourcearn.FormatELBv2Listener(fixtureRegion, testAccountID, owner.Root.Name, owner.Root.LoadBalancerID, "ffff000000000006", owner.Root.Type)
			_, err := h.svc.DeleteListener(ctx, &elbv2.DeleteListenerInput{ListenerArn: aws.String(other)}, testAccountID)
			return err
		}, ""},
		"RegisterTargets":          {func() error { return h.register(tgArn, tuple(h.running(2), 0)) }, awserrors.ErrorELBv2InvalidConfigurationRequest},
		"DeregisterTargets":        {func() error { return h.deregister(tgArn, tuple(a, 0)) }, awserrors.ErrorELBv2InvalidConfigurationRequest},
		"DeleteLoadBalancer again": {func() error { return h.deleteLB(lbArn, testAccountID) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h.takeOps()
			h.instance.take()
			err := tc.call()
			if tc.code == "" {
				require.NoError(t, err)
			} else {
				requireFenceCode(t, err, tc.code)
			}
			h.requireNoEffects(elbBefore, sideBefore)
			assert.Empty(t, h.instance.take(), "no instance read")
			assert.Equal(t, marked, *h.owner("ovn-nlb"))
		})
	}
	tgAfter, err := h.svc.store.GetTargetGroupByArn(t.Context(), tgArn)
	require.NoError(t, err)
	assert.Equal(t, tgBefore, tgAfter, "the target group stays")
}

// Protected, contradictory or unreadable owner evidence refuses the delete
// with no write, and the owner stays live.
func TestOVNFixtureDelete_RefusesWithoutWriting(t *testing.T) {
	cases := map[string]struct {
		setup func(h *ovnCreateHarness)
		code  string
	}{
		"deletion protection": {func(h *ovnCreateHarness) {
			h.rewriteRoot("ovn-nlb", func(root map[string]any) {
				root["attributes"] = map[string]any{AttrDeletionProtection: "true"}
			})
		}, awserrors.ErrorOperationNotPermitted},
		"contradictory stored account": {func(h *ovnCreateHarness) {
			h.rewriteRoot("ovn-nlb", func(root map[string]any) { root["account_id"] = otherAccountID })
		}, awserrors.ErrorServerInternal},
		"unreadable owner": {func(h *ovnCreateHarness) {
			h.elbKV.setFailGetPrefix(KeyPrefixLBName, errInjectedRead)
		}, awserrors.ErrorServerInternal},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			arn := aws.StringValue(h.sealedOVN("ovn-nlb").LoadBalancerArn)
			tc.setup(h)
			elbBefore := h.state(KVBucketELBv2)
			sideBefore := h.sideEffects()
			h.takeOps()

			requireFenceCode(t, h.deleteLB(arn, testAccountID), tc.code)
			h.elbKV.setFailGet(nil)
			h.requireNoEffects(elbBefore, sideBefore)
			assert.False(t, h.owner("ovn-nlb").Deleting)
		})
	}
}
