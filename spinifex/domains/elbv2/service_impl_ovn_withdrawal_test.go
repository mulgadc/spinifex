//test:in-package — the tests call the unexported projectOVNFixtureWithdrawal
//and rewrite owner records through the package ovnCreateHarness.

package elbv2

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureWithdrawalSource gives the network stage the withdrawal projection
// of one named load balancer, so the stage sees no ELBv2 record.
type fixtureWithdrawalSource struct {
	svc       *ELBv2ServiceImpl
	arn       string
	accountID string
}

var _ reconcile.NLBWithdrawalSource = (*fixtureWithdrawalSource)(nil)

func (s *fixtureWithdrawalSource) NLBWithdrawal(ctx context.Context) (*reconcile.NLBWithdrawal, error) {
	wd, err := s.svc.projectOVNFixtureWithdrawal(ctx, s.arn, s.accountID)
	if err != nil || wd == nil {
		return nil, err
	}
	return &reconcile.NLBWithdrawal{
		AccountID: wd.AccountID, Region: wd.Region, LoadBalancerID: wd.LoadBalancerID,
		VpcID: wd.VpcID, SubnetID: wd.SubnetID, OwnerRevision: wd.OwnerRevision,
		AllocationToken: wd.AllocationToken, VIP: wd.VIP,
	}, nil
}

// A sealed owner gives a withdrawal only once DeleteLoadBalancer marks it,
// at the marked revision, and the live projection then gives none.
func TestOVNFixtureWithdrawal_ProjectsTheMarkedOwner(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	arn := p.root.LoadBalancerArn

	got, err := h.svc.projectOVNFixtureWithdrawal(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, got, "a live owner is not marked")
	live, err := h.svc.projectOVNFixture(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, live)

	require.NoError(t, h.deleteLB(arn, testAccountID))
	h.takeOps()
	before := h.readOnlyState()
	got, err = h.svc.projectOVNFixtureWithdrawal(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, ovnFixtureWithdrawal{
		AccountID: testAccountID, Region: fixtureRegion, LoadBalancerID: p.root.LoadBalancerID,
		VpcID: h.vpcID, SubnetID: h.subnetID, OwnerRevision: live.OwnerRevision + 1,
		AllocationToken: p.root.LoadBalancerID, VIP: p.vip,
	}, *got)
	h.requireReadOnly(ipamKV, before)

	gone, err := h.svc.projectOVNFixture(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, gone, "a marked owner has no live candidate")

	wd, err := (&fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}).NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.NotNil(t, wd)
	assert.Equal(t, reconcile.NLBWithdrawal{AccountID: testAccountID, Region: fixtureRegion, LoadBalancerID: p.root.LoadBalancerID,
		VpcID: h.vpcID, SubnetID: h.subnetID, OwnerRevision: got.OwnerRevision, AllocationToken: p.root.LoadBalancerID, VIP: p.vip}, *wd)
}

// A mark needs no listener: a listenerless owner with a reservation gives a
// withdrawal, and a marked owner with no reservation gives none.
func TestOVNFixtureWithdrawal_ListenerAndReservation(t *testing.T) {
	t.Run("listenerless with a reservation", func(t *testing.T) {
		h := newOVNCreateHarness(t)
		arn := aws.StringValue(h.sealedOVN("ovn-nlb").LoadBalancerArn)
		h.openVIPs()
		vip, err := h.svc.reserveOVNFixtureVIP(t.Context(), arn, testAccountID)
		require.NoError(t, err)
		require.NoError(t, h.deleteLB(arn, testAccountID))
		owner := h.owner("ovn-nlb")
		require.True(t, owner.Deleting)
		require.Nil(t, owner.Listener)

		got, err := h.svc.projectOVNFixtureWithdrawal(t.Context(), arn, testAccountID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, owner.OwnerRevision, got.OwnerRevision)
		assert.Equal(t, vip, got.VIP)
		assert.Equal(t, owner.Root.LoadBalancerID, got.AllocationToken)
	})
	t.Run("no reservation", func(t *testing.T) {
		h := newOVNCreateHarness(t)
		p := h.projected(false)
		require.NoError(t, h.deleteLB(p.root.LoadBalancerArn, testAccountID))
		ipamKV := h.openVIPs()
		h.takeOps()
		before := h.readOnlyState()
		got, err := h.svc.projectOVNFixtureWithdrawal(t.Context(), p.root.LoadBalancerArn, testAccountID)
		require.NoError(t, err)
		assert.Nil(t, got, "a marked owner with no reservation is an obligation with no effect")
		assert.Equal(t, 1, ipamKV.readCount(), "the reservation was read")
		h.requireReadOnly(ipamKV, before)
	})
}

// A missing, replaced or unmarked owner gives no withdrawal and no error.
func TestOVNFixtureWithdrawal_NoAuthority(t *testing.T) {
	cases := map[string]func(h *ovnCreateHarness, root *LoadBalancerRecord) string{
		"no load balancer": func(h *ovnCreateHarness, root *LoadBalancerRecord) string {
			return resourcearn.FormatELBv2LoadBalancer(fixtureRegion, testAccountID, "absent-nlb", root.LoadBalancerID, LoadBalancerTypeNetwork)
		},
		"replaced at the name": func(h *ovnCreateHarness, root *LoadBalancerRecord) string {
			h.replaceRoot(root, "0123456789abcdef", func(map[string]any) {})
			return root.LoadBalancerArn
		},
		"mark removed": func(h *ovnCreateHarness, root *LoadBalancerRecord) string {
			h.rewrite(KVBucketELBv2, LBNameKey(root.Name, testAccountID), func(v map[string]any) {
				delete(v, "deleting")
				v["ownerRevision"] = v["ownerRevision"].(float64) - 1
			})
			return root.LoadBalancerArn
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			root := h.projected(true).root
			require.NoError(t, h.deleteLB(root.LoadBalancerArn, testAccountID))
			arn := setup(h, root)
			h.restart()
			ipamKV := h.openVIPs()
			before := h.readOnlyState()
			got, err := h.svc.projectOVNFixtureWithdrawal(t.Context(), arn, testAccountID)
			require.NoError(t, err)
			assert.Nil(t, got)
			assert.Zero(t, ipamKV.readCount(), "no reservation read")
			h.requireReadOnly(ipamKV, before)
		})
	}
}

// Unreadable or contradictory evidence of a marked owner is incomplete, not
// absent, and reads no reservation.
func TestOVNFixtureWithdrawal_IncompleteEvidence(t *testing.T) {
	injected := errors.New("injected read failure")
	cases := map[string]struct {
		setup func(h *ovnCreateHarness, root *LoadBalancerRecord)
		want  error
	}{
		"owner read fails": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.elbKV.setFailGetPrefix(KeyPrefixLBName, injected)
		}, want: injected},
		"malformed mark": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.rewrite(KVBucketELBv2, LBNameKey(root.Name, testAccountID), func(v map[string]any) { v["deleting"] = "yes" })
		}, want: errFixtureClaimMalformed},
		"root names another account": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["account_id"] = otherAccountID })
		}},
		"application type": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["type"] = LoadBalancerTypeApplication })
		}},
		"missing subnet slot": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			require.NoError(h.t, h.bucket(KVBucketELBv2).Delete(h.t.Context(), subnetSlotKey(testAccountID, h.subnetID)))
		}, want: errOVNVIPRefused},
		"VPC slot of another owner": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.rewrite(KVBucketELBv2, vpcSlotKey(testAccountID, h.vpcID), func(v map[string]any) { v["ownerId"] = "lb-0123456789abcdef" })
		}, want: errOVNVIPRefused},
		"VPC leader read fails": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.svc.ovn.leaderParents = failingLeaderParents{ovnLeaderParents: h.svc.ovn.leaderParents, vpcErr: injected}
		}, want: injected},
		"subnet in another VPC": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) {
			h.rewrite(ec2vpc.KVBucketSubnets, kvstore.AccountKey(testAccountID, h.subnetID), func(v map[string]any) { v["vpc_id"] = "vpc-0123456789abcdef0" })
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			root := h.projected(true).root
			require.NoError(t, h.deleteLB(root.LoadBalancerArn, testAccountID))
			h.restart()
			ipamKV := h.openVIPs()
			tc.setup(h, root)
			h.takeOps()
			before := h.readOnlyState()

			got, err := h.svc.projectOVNFixtureWithdrawal(t.Context(), root.LoadBalancerArn, testAccountID)
			require.ErrorIs(t, err, errOVNProjectionIncomplete)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			assert.Nil(t, got)
			assert.Zero(t, ipamKV.readCount(), "no reservation read")
			h.requireReadOnly(ipamKV, before)
		})
	}
}
