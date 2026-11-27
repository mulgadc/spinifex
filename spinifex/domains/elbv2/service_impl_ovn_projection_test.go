//test:in-package — the tests call the unexported projectOVNFixture and rewrite owner records
//through the package ovnCreateHarness.

package elbv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// projected is the fixture load balancer with a listener, two admitted
// targets and a reserved address, as the service's own APIs build it.
type projected struct {
	root  *LoadBalancerRecord
	tgArn string
	vip   string
}

func (h *ovnCreateHarness) projected(reserve bool) projected {
	h.t.Helper()
	tgArn := h.bound()
	require.NoError(h.t, h.register(tgArn, tuple(h.running(2), 9000), tuple(h.running(1), 0)))
	root := h.owner("ovn-nlb").Root
	p := projected{root: root, tgArn: tgArn}
	if reserve {
		h.openVIPs()
		vip, err := h.svc.reserveOVNFixtureVIP(h.t.Context(), root.LoadBalancerArn, testAccountID)
		require.NoError(h.t, err)
		p.vip = vip
	}
	h.takeOps()
	return p
}

// fixtureDigest is the SHA-256 of the listener snapshot the owner persists,
// written out from the listener and group identities, ports and one or more
// sorted targets.
func fixtureDigest(listenerArn string, port int64, groupArn string, groupPort int64, targets ...fixtureTarget) string {
	parts := make([]string, 0, len(targets))
	for _, t := range targets {
		parts = append(parts, fmt.Sprintf(`{"instanceId":%q,"port":%d}`, t.InstanceID, t.Port))
	}
	doc := fmt.Sprintf(`{"listenerArn":%q,"port":%d,"targetGroupArn":%q,"targetPort":%d,"targets":[%s]}`,
		listenerArn, port, groupArn, groupPort, strings.Join(parts, ","))
	sum := sha256.Sum256([]byte(doc))
	return hex.EncodeToString(sum[:])
}

// requireReadOnly asserts the calls since the last take only read, and that
// no owner, slot, parent or IPAM entry changed since before.
func (h *ovnCreateHarness) requireReadOnly(ipamKV *vipIPAMKV, before map[string]map[string]uint64) {
	h.t.Helper()
	for bucket, ops := range h.takeOps() {
		for _, op := range ops {
			assert.True(h.t, strings.HasPrefix(op, "Get ") || strings.HasPrefix(op, "LeaderGet "), "%s: %s is not a read", bucket, op)
		}
	}
	assert.Zero(h.t, ipamKV.writeCount(), "no IPAM write")
	assert.Equal(h.t, before, h.readOnlyState())
}

func (h *ovnCreateHarness) readOnlyState() map[string]map[string]uint64 {
	out := map[string]map[string]uint64{}
	for _, b := range []string{KVBucketELBv2, ec2vpc.KVBucketVPCs, ec2vpc.KVBucketSubnets, ec2vpc.KVBucketIPAM} {
		out[b] = h.state(b)
	}
	return out
}

func TestOVNFixtureProjection_ReadsCoherentCopyAfterReopen(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	before := h.readOnlyState()

	listenerArn := h.owner("ovn-nlb").Listener.ListenerArn
	pair := []fixtureTarget{tuple(targetID(1), 8080), tuple(targetID(2), 9000)}
	digest := fixtureDigest(listenerArn, 80, p.tgArn, 8080, pair...)

	got, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, ovnFixtureCandidate{
		AccountID: testAccountID, Region: fixtureRegion,
		LoadBalancerID: p.root.LoadBalancerID, LoadBalancerArn: p.root.LoadBalancerArn,
		VpcID: h.vpcID, SubnetID: h.subnetID, OwnerRevision: 3,
		AllocationToken: p.root.LoadBalancerID, VIP: "10.81.1.4",
		ListenerArn: listenerArn, ListenerPort: 80,
		TargetGroupArn: p.tgArn, TargetPort: 8080, Digest: digest,
		Targets:        pair,
		SecurityGroups: []string{h.groups[0]},
	}, *got)
	assert.Equal(t, p.vip, got.VIP)
	h.requireReadOnly(ipamKV, before)

	got.Targets[0].Port = 1
	got.SecurityGroups[0] = "sg-0123456789abcdef0"
	got.VIP = "10.81.1.9"
	again, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, again)
	assert.Equal(t, tuple(targetID(1), 8080), again.Targets[0], "a change to the copy does not reach the next view")
	assert.Equal(t, []string{h.groups[0]}, again.SecurityGroups)
	assert.Equal(t, "10.81.1.4", again.VIP)
	assert.Equal(t, digest, again.Digest)

	require.NoError(t, h.register(p.tgArn, tuple(h.running(3), 0)))
	edited, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, uint64(4), edited.OwnerRevision)
	assert.NotEqual(t, digest, edited.Digest, "a target edit changes the digest")
	assert.Equal(t, fixtureDigest(listenerArn, 80, p.tgArn, 8080, append(slices.Clone(pair), tuple(targetID(3), 8080))...), edited.Digest)
	assert.Len(t, edited.Targets, 3)

	require.NoError(t, h.deregister(p.tgArn, tuple(targetID(3), 0)))
	restored, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, uint64(5), restored.OwnerRevision)
	assert.Equal(t, digest, restored.Digest, "the digest follows the snapshot, not the revision")
	assert.Equal(t, again.Targets, restored.Targets)

	h.rewrite(KVBucketELBv2, LBNameKey(p.root.Name, testAccountID), func(v map[string]any) {
		v["listener"].(map[string]any)["port"] = 81
	})
	relistened, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, relistened)
	assert.Equal(t, int64(81), relistened.ListenerPort)
	assert.Equal(t, pair, relistened.Targets, "the edit leaves the targets as they were")
	assert.NotEqual(t, digest, relistened.Digest, "a listener edit changes the digest")
	assert.Equal(t, fixtureDigest(listenerArn, 81, p.tgArn, 8080, pair...), relistened.Digest)
}

// replaceRoot rewrites the sealed owner at root's name as another load balancer
// with ID next, whose ARN and listener agree with it, then applies edit.
func (h *ovnCreateHarness) replaceRoot(root *LoadBalancerRecord, next string, edit func(root map[string]any)) {
	h.t.Helper()
	nextArn := resourcearn.FormatELBv2LoadBalancer(fixtureRegion, testAccountID, root.Name, next, LoadBalancerTypeNetwork)
	h.rewrite(KVBucketELBv2, LBNameKey(root.Name, testAccountID), func(v map[string]any) {
		v["ownerId"] = next
		r := v["root"].(map[string]any)
		r["load_balancer_id"], r["load_balancer_arn"] = next, nextArn
		l := v["listener"].(map[string]any)
		l["listenerArn"] = strings.Replace(l["listenerArn"].(string), root.LoadBalancerID, next, 1)
		edit(r)
	})
}

// A known missing, replaced, unsealed, listenerless or unreserved mapping is
// no candidate and no error.
func TestOVNFixtureProjection_PendingIsNoCandidate(t *testing.T) {
	cases := map[string]struct {
		listener, reserve bool
		setup             func(h *ovnCreateHarness, root *LoadBalancerRecord) string
	}{
		"no load balancer": {true, true, func(h *ovnCreateHarness, root *LoadBalancerRecord) string {
			return resourcearn.FormatELBv2LoadBalancer(fixtureRegion, testAccountID, "absent-nlb", root.LoadBalancerID, LoadBalancerTypeNetwork)
		}},
		"replaced at the name": {true, true, func(h *ovnCreateHarness, root *LoadBalancerRecord) string {
			h.replaceRoot(root, "0123456789abcdef", func(map[string]any) {})
			return root.LoadBalancerArn
		}},
		"unsealed owner": {false, false, func(h *ovnCreateHarness, root *LoadBalancerRecord) string {
			h.rewrite(KVBucketELBv2, LBNameKey(root.Name, testAccountID), func(v map[string]any) { delete(v, "sealed") })
			return root.LoadBalancerArn
		}},
		"no listener":    {false, true, func(h *ovnCreateHarness, root *LoadBalancerRecord) string { return root.LoadBalancerArn }},
		"no reservation": {true, false, func(h *ovnCreateHarness, root *LoadBalancerRecord) string { return root.LoadBalancerArn }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			var root *LoadBalancerRecord
			if tc.listener {
				root = h.projected(tc.reserve).root
			} else {
				h.sealedOVN("ovn-nlb")
				root = h.owner("ovn-nlb").Root
				if tc.reserve {
					h.openVIPs()
					_, err := h.svc.reserveOVNFixtureVIP(t.Context(), root.LoadBalancerArn, testAccountID)
					require.NoError(t, err)
				}
			}
			arn := tc.setup(h, root)
			h.restart()
			ipamKV := h.openVIPs()
			before := h.readOnlyState()

			got, err := h.svc.projectOVNFixture(t.Context(), arn, testAccountID)
			require.NoError(t, err)
			assert.Nil(t, got)
			if name == "unsealed owner" {
				assert.Zero(t, ipamKV.readCount(), "a pending owner reads no reservation")
			}
			h.requireReadOnly(ipamKV, before)
		})
	}
}

// An unsealed owner whose root contradicts its key, account or fixture
// profile is incomplete, not pending, and reads no reservation.
func TestOVNFixtureProjection_ContradictoryPendingIsIncomplete(t *testing.T) {
	cases := map[string]func(root *LoadBalancerRecord, r map[string]any){
		"root names another load balancer": func(_ *LoadBalancerRecord, r map[string]any) { r["name"] = "other-nlb" },
		"root names another account":       func(_ *LoadBalancerRecord, r map[string]any) { r["account_id"] = otherAccountID },
		"root ARN in another Region": func(root *LoadBalancerRecord, r map[string]any) {
			r["load_balancer_arn"] = resourcearn.FormatELBv2LoadBalancer("us-east-1", testAccountID, root.Name, root.LoadBalancerID, LoadBalancerTypeNetwork)
		},
		"dualstack address type": func(_ *LoadBalancerRecord, r map[string]any) { r["ip_address_type"] = "dualstack" },
		"internet-facing scheme": func(_ *LoadBalancerRecord, r map[string]any) { r["scheme"] = SchemeInternetFacing },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.sealedOVN("ovn-nlb")
			root := h.owner("ovn-nlb").Root
			h.rewrite(KVBucketELBv2, LBNameKey(root.Name, testAccountID), func(v map[string]any) {
				delete(v, "sealed")
				edit(root, v["root"].(map[string]any))
			})
			h.restart()
			ipamKV := h.openVIPs()
			before := h.readOnlyState()

			got, err := h.svc.projectOVNFixture(t.Context(), root.LoadBalancerArn, testAccountID)
			require.ErrorIs(t, err, errOVNProjectionIncomplete)
			assert.Nil(t, got)
			assert.Zero(t, ipamKV.readCount())
			h.requireReadOnly(ipamKV, before)
		})
	}
}

// failingLeaderParents fails the leader read of one kind of parent.
type failingLeaderParents struct {
	ovnLeaderParents

	vpcErr, subnetErr error
}

func (p failingLeaderParents) VPC(ctx context.Context, accountID, vpcID string) (*ec2vpc.VPCRecord, uint64, error) {
	if p.vpcErr != nil {
		return nil, 0, p.vpcErr
	}
	return p.ovnLeaderParents.VPC(ctx, accountID, vpcID)
}

func (p failingLeaderParents) Subnet(ctx context.Context, accountID, subnetID string) (*ec2vpc.SubnetRecord, uint64, error) {
	if p.subnetErr != nil {
		return nil, 0, p.subnetErr
	}
	return p.ovnLeaderParents.Subnet(ctx, accountID, subnetID)
}

// Unreadable or contradictory evidence before the reservation is incomplete
// and reads no IPAM row; invalid identity reads nothing at all.
func TestOVNFixtureProjection_IncompleteBeforeReservationRead(t *testing.T) {
	injected := errors.New("injected read failure")
	cases := map[string]struct {
		setup   func(h *ovnCreateHarness, root *LoadBalancerRecord) (arn, accountID string)
		want    error
		noReads bool
	}{
		"malformed ARN": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			return "arn:aws:elasticloadbalancing:" + fixtureRegion, testAccountID
		}, noReads: true},
		"another Region": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			return resourcearn.FormatELBv2LoadBalancer("us-east-1", testAccountID, root.Name, root.LoadBalancerID, LoadBalancerTypeNetwork), testAccountID
		}, noReads: true},
		"another account": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			return root.LoadBalancerArn, otherAccountID
		}, noReads: true},
		"application ARN": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			return resourcearn.FormatELBv2LoadBalancer(fixtureRegion, testAccountID, root.Name, root.LoadBalancerID, LoadBalancerTypeApplication), testAccountID
		}, noReads: true},
		"target group ARN": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			return h.owner("ovn-nlb").Listener.TargetGroupArn, testAccountID
		}, noReads: true},
		"invalid name": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			return resourcearn.FormatELBv2LoadBalancer(fixtureRegion, testAccountID, "a.b", root.LoadBalancerID, LoadBalancerTypeNetwork), testAccountID
		}, noReads: true},
		"no address reader": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.svc.ovn.vips = nil
			return root.LoadBalancerArn, testAccountID
		}, noReads: true},
		"owner read fails": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.elbKV.setFailGetPrefix(KeyPrefixLBName, injected)
			return root.LoadBalancerArn, testAccountID
		}, want: injected},
		"malformed owner": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewrite(KVBucketELBv2, LBNameKey(root.Name, testAccountID), func(v map[string]any) { delete(v, "listener") })
			return root.LoadBalancerArn, testAccountID
		}, want: errFixtureClaimMalformed},
		"root names another load balancer": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["name"] = "other-nlb" })
			return root.LoadBalancerArn, testAccountID
		}},
		"root names another account": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["account_id"] = otherAccountID })
			return root.LoadBalancerArn, testAccountID
		}},
		"root ARN in another Region": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) {
				r["load_balancer_arn"] = resourcearn.FormatELBv2LoadBalancer("us-east-1", testAccountID, root.Name, root.LoadBalancerID, LoadBalancerTypeNetwork)
			})
			return root.LoadBalancerArn, testAccountID
		}},
		"replacement with an invalid profile": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.replaceRoot(root, "0123456789abcdef", func(r map[string]any) { r["ip_address_type"] = "dualstack" })
			return root.LoadBalancerArn, testAccountID
		}},
		"replacement with an extra path segment": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.replaceRoot(root, "0123456789abcdef/extra", func(map[string]any) {})
			return root.LoadBalancerArn, testAccountID
		}},
		"application type": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["type"] = LoadBalancerTypeApplication })
			return root.LoadBalancerArn, testAccountID
		}},
		"another realization": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["realization"] = "vm" })
			return root.LoadBalancerArn, testAccountID
		}},
		"internet-facing scheme": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["scheme"] = SchemeInternetFacing })
			return root.LoadBalancerArn, testAccountID
		}},
		"dualstack address type": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["ip_address_type"] = "dualstack" })
			return root.LoadBalancerArn, testAccountID
		}},
		"two subnets": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewriteRoot(root.Name, func(r map[string]any) { r["subnets"] = []string{h.subnetID, h.subnet2ID} })
			return root.LoadBalancerArn, testAccountID
		}},
		"missing subnet slot": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			require.NoError(h.t, h.bucket(KVBucketELBv2).Delete(h.t.Context(), subnetSlotKey(testAccountID, h.subnetID)))
			return root.LoadBalancerArn, testAccountID
		}, want: errOVNVIPRefused},
		"VPC slot of another owner": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewrite(KVBucketELBv2, vpcSlotKey(testAccountID, h.vpcID), func(v map[string]any) { v["ownerId"] = "lb-0123456789abcdef" })
			return root.LoadBalancerArn, testAccountID
		}, want: errOVNVIPRefused},
		"slot read fails": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.elbKV.setFailGetPrefix(keyPrefixOVNSubnetSlot, injected)
			return root.LoadBalancerArn, testAccountID
		}, want: injected},
		"VPC leader read fails": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.svc.ovn.leaderParents = failingLeaderParents{ovnLeaderParents: h.svc.ovn.leaderParents, vpcErr: injected}
			return root.LoadBalancerArn, testAccountID
		}, want: injected},
		"subnet leader read fails": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.svc.ovn.leaderParents = failingLeaderParents{ovnLeaderParents: h.svc.ovn.leaderParents, subnetErr: injected}
			return root.LoadBalancerArn, testAccountID
		}, want: injected},
		"subnet in another VPC": {setup: func(h *ovnCreateHarness, root *LoadBalancerRecord) (string, string) {
			h.rewrite(ec2vpc.KVBucketSubnets, kvstore.AccountKey(testAccountID, h.subnetID), func(v map[string]any) { v["vpc_id"] = "vpc-0123456789abcdef0" })
			return root.LoadBalancerArn, testAccountID
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			root := h.projected(true).root
			h.restart()
			ipamKV := h.openVIPs()
			arn, accountID := tc.setup(h, root)
			h.takeOps()
			before := h.readOnlyState()

			got, err := h.svc.projectOVNFixture(t.Context(), arn, accountID)
			require.ErrorIs(t, err, errOVNProjectionIncomplete)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			assert.Nil(t, got)
			assert.Zero(t, ipamKV.readCount(), "no reservation read")
			if tc.noReads {
				for bucket, ops := range h.takeOps() {
					assert.Empty(t, ops, "%s was read", bucket)
				}
			}
			h.requireReadOnly(ipamKV, before)
		})
	}
}

// A replica that still shows the live parent cannot stand in for the leader,
// where the parent is marked or gone.
func TestOVNFixtureProjection_LeaderParentDecidesOverReplica(t *testing.T) {
	cases := map[string]struct {
		bucket string
		id     func(h *ovnCreateHarness) string
		change func(h *ovnCreateHarness, key string)
	}{
		"VPC marked": {ec2vpc.KVBucketVPCs, func(h *ovnCreateHarness) string { return h.vpcID }, func(h *ovnCreateHarness, key string) {
			h.rewrite(ec2vpc.KVBucketVPCs, key, func(v map[string]any) { v["deleting"] = true })
		}},
		"subnet marked": {ec2vpc.KVBucketSubnets, func(h *ovnCreateHarness) string { return h.subnetID }, func(h *ovnCreateHarness, key string) {
			h.rewrite(ec2vpc.KVBucketSubnets, key, func(v map[string]any) { v["deleting"] = true })
		}},
		"subnet missing": {ec2vpc.KVBucketSubnets, func(h *ovnCreateHarness) string { return h.subnetID }, func(h *ovnCreateHarness, key string) {
			require.NoError(h.t, h.bucket(ec2vpc.KVBucketSubnets).Delete(h.t.Context(), key))
		}},
		"VPC missing": {ec2vpc.KVBucketVPCs, func(h *ovnCreateHarness) string { return h.vpcID }, func(h *ovnCreateHarness, key string) {
			require.NoError(h.t, h.bucket(ec2vpc.KVBucketVPCs).Delete(h.t.Context(), key))
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			root := h.projected(true).root
			key := kvstore.AccountKey(testAccountID, tc.id(h))
			stale, err := h.bucket(tc.bucket).Get(t.Context(), key)
			require.NoError(t, err)
			tc.change(h, key)
			h.restart()
			ipamKV := h.openVIPs()
			replica := map[string]*opKV{ec2vpc.KVBucketVPCs: h.vpcKV, ec2vpc.KVBucketSubnets: h.subnetKV}[tc.bucket]
			replica.lag(key, stale)

			cidr, err := h.svc.ovn.parentCIDR(t.Context(), testAccountID, h.vpcID, h.subnetID)
			require.NoError(t, err, "the replica view still shows a live parent")
			assert.Equal(t, "10.81.1.0/24", cidr)
			h.takeOps()
			before := h.readOnlyState()

			got, err := h.svc.projectOVNFixture(t.Context(), root.LoadBalancerArn, testAccountID)
			require.ErrorIs(t, err, errOVNProjectionIncomplete)
			assert.Nil(t, got)
			assert.Zero(t, ipamKV.readCount(), "no reservation read")
			h.requireReadOnly(ipamKV, before)
		})
	}
}

// An IPAM row that cannot be read at the leader, or that contradicts itself,
// is incomplete and is not repaired.
func TestOVNFixtureProjection_ReservationEvidence(t *testing.T) {
	cases := map[string]struct {
		setup func(h *ovnCreateHarness, root *LoadBalancerRecord, vip string)
		want  error
	}{
		"no leader": {func(h *ovnCreateHarness, root *LoadBalancerRecord, vip string) {
			h.svc.ovn.vips = ec2vpc.NewIPAMWithKV(h.bucket(ec2vpc.KVBucketIPAM))
		}, nil},
		"row for another CIDR": {func(h *ovnCreateHarness, root *LoadBalancerRecord, vip string) {
			h.rewrite(ec2vpc.KVBucketIPAM, h.subnetID, func(v map[string]any) { v["cidr_block"] = "10.81.9.0/24" })
		}, ec2vpc.ErrIPAMInconsistent},
		"two addresses for the token": {func(h *ovnCreateHarness, root *LoadBalancerRecord, vip string) {
			h.rewrite(ec2vpc.KVBucketIPAM, h.subnetID, func(v map[string]any) {
				v["allocated"] = append(v["allocated"].([]any), map[string]any{"ip": "10.81.1.20", "purpose": ec2vpc.PurposeLBVIP, "owner_id": root.LoadBalancerID})
			})
		}, ec2vpc.ErrIPAMInconsistent},
		"address shared with an interface": {func(h *ovnCreateHarness, root *LoadBalancerRecord, vip string) {
			h.rewrite(ec2vpc.KVBucketIPAM, h.subnetID, func(v map[string]any) {
				v["allocated"] = append(v["allocated"].([]any), map[string]any{"ip": vip, "purpose": "eni", "owner_id": "eni-0123456789abcdef0"})
			})
		}, ec2vpc.ErrIPAMInconsistent},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			p := h.projected(true)
			h.restart()
			ipamKV := h.openVIPs()
			tc.setup(h, p.root, p.vip)
			h.takeOps()
			before := h.readOnlyState()

			got, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
			require.ErrorIs(t, err, errOVNProjectionIncomplete)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			assert.Nil(t, got)
			h.requireReadOnly(ipamKV, before)
		})
	}
}
