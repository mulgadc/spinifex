//test:in-package — the retirement cases build the receiver from the unexported
//stamp helpers and the fixture topology of the publication tests.

package reconcile

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	retireRecorded = NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	retireNewer    = NLBGrant{Token: kvsync.Token{Holder: "node-2", Generation: 41}, Stream: testStream}
)

// unpublishedRealized is the receiver after an unpublish of the realized,
// policed mapping at revision 4 under the recorded grant.
func unpublishedRealized() *fakeReceiver {
	return unpublishedAt(closedVIP(livePublished()), marked(4), retireRecorded)
}

// unpublishedSeed is the listenerless seed after an unpublish.
func unpublishedSeed() *fakeReceiver {
	return unpublishedAt(seededReceiver(*nlbCandidate(3), testStream), marked(4), retireRecorded)
}

// targetPortUUID is the collected target port: the target switch's last port.
func targetPortUUID(rx *fakeReceiver) string {
	return rx.switches[0].Ports[len(rx.switches[0].Ports)-1]
}

// withoutPolicy removes the owned policy rows and their attachments from rx.
func withoutPolicy(rx *fakeReceiver) *fakeReceiver {
	rx.graph.ACLs, rx.graph.QoS, rx.graph.Policies, rx.graph.Switches[0].ACLs = nil, nil, nil, nil
	rx.groups[0].ACLs = slices.DeleteFunc(slices.Clone(rx.groups[0].ACLs), func(id string) bool { return id == "target-acl" })
	rx.switches[0].QoSRules = slices.DeleteFunc(slices.Clone(rx.switches[0].QoSRules), func(id string) bool { return id == "mark-qos" })
	rx.routers[1].Policies = slices.DeleteFunc(slices.Clone(rx.routers[1].Policies), func(id string) bool { return id == "return-policy" })
	return rx
}

// goneTargetSwitch deletes the target switch, and with it the rows only it held.
func goneTargetSwitch(rx *fakeReceiver) *fakeReceiver {
	tp := targetPortUUID(rx)
	rx.graph.SwitchPorts = slices.DeleteFunc(rx.graph.SwitchPorts, func(p nbdb.LogicalSwitchPort) bool { return p.UUID == tp })
	rx.graph.QoS = nil
	rx.switches = rx.switches[1:]
	return rx
}

// goneTargetGroup deletes the target port group, and with it the target ACL.
func goneTargetGroup(rx *fakeReceiver) *fakeReceiver {
	rx.groups = nil
	rx.graph.ACLs = slices.DeleteFunc(rx.graph.ACLs, func(a ovn.NLBACL) bool { return a.UUID == "target-acl" })
	return rx
}

// refreshedTargetGroup replaces the target port group's ACLs, as an ordinary
// security group refresh does, which deletes the target ACL and keeps the group.
func refreshedTargetGroup(rx *fakeReceiver) *fakeReceiver {
	rx.graph.ACLs = slices.DeleteFunc(rx.graph.ACLs, func(a ovn.NLBACL) bool { return a.UUID == "target-acl" })
	rx.groups[0].ACLs = []string{"sg-refresh-acl"}
	return rx
}

// withoutTransitRule deletes the transit ACL at priority with its attachment,
// as a collected row and its reference would leave the graph.
func withoutTransitRule(priority int) func(*fakeReceiver) {
	return func(rx *fakeReceiver) {
		i := slices.IndexFunc(rx.graph.ACLs, func(a ovn.NLBACL) bool { return a.Priority == priority && a.Direction == "from-lport" })
		id := rx.graph.ACLs[i].UUID
		rx.graph.ACLs = slices.Delete(slices.Clone(rx.graph.ACLs), i, i+1)
		rx.graph.Switches[0].ACLs = slices.DeleteFunc(slices.Clone(rx.graph.Switches[0].ACLs), func(a string) bool { return a == id })
	}
}

func targetACL(rx *fakeReceiver) *ovn.NLBACL {
	for i := range rx.graph.ACLs {
		if rx.graph.ACLs[i].UUID == "target-acl" {
			return &rx.graph.ACLs[i]
		}
	}
	return nil
}

func TestGuardedNLBWriter_RetiresTheUnpublishedMapping(t *testing.T) {
	wd := marked(4)
	scope := nlbScope(wd.candidate())
	for name, tc := range map[string]struct {
		rx                      *fakeReceiver
		group                   string
		lb, graph, policed      bool
		targetSwitch, groupLive bool
	}{
		"listenerless seed":           {rx: unpublishedSeed()},
		"realized with policy":        {rx: unpublishedRealized(), lb: true, graph: true, policed: true, targetSwitch: true, groupLive: true},
		"realized without policy":     {rx: withoutPolicy(unpublishedRealized()), lb: true, graph: true, targetSwitch: true},
		"gone target switch":          {rx: goneTargetSwitch(unpublishedRealized()), lb: true, graph: true, policed: true, groupLive: true},
		"gone target switch, no rule": {rx: goneTargetSwitch(withoutPolicy(unpublishedRealized())), lb: true, graph: true},
		"gone target port group": {rx: goneTargetGroup(unpublishedRealized()), group: testTargetGroup,
			lb: true, graph: true, policed: true, targetSwitch: true},
		"gone switch and group": {rx: goneTargetGroup(goneTargetSwitch(unpublishedRealized())), group: testTargetGroup,
			lb: true, graph: true, policed: true},
		"target ACL removed by a group refresh": {rx: refreshedTargetGroup(unpublishedRealized()), group: testTargetGroup,
			lb: true, graph: true, policed: true, targetSwitch: true},
	} {
		t.Run(name, func(t *testing.T) {
			router := tc.rx.routers[0]
			var tp string
			if tc.targetSwitch {
				tp = targetPortUUID(tc.rx)
			}
			w := withdrawer(tc.rx)
			w.TargetGroup = tc.group
			rechecks := 0
			require.NoError(t, w.UnpublishNLB(t.Context(), wd, retireNewer, func(context.Context) error {
				rechecks++
				return nil
			}))
			assert.Equal(t, 1, rechecks)
			assert.Empty(t, tc.rx.unpublished)
			assert.Empty(t, tc.rx.writes())
			require.Len(t, tc.rx.retired, 1)
			r := tc.rx.retired[0]
			assert.Equal(t, router, r.Router, "the router is compared as read")
			assert.Equal(t, nlbWithdrawnStamp(scope, wd, retireNewer), r.Stamp)
			assert.Equal(t, "withdrawn", r.Stamp[nlbKeyState])
			assert.Equal(t, map[string]string{nlbKeyScope: scope}, r.LBTags)
			assert.Equal(t, map[string]string{nlbKeyScope: scope, nlbKeyAllocation: wd.AllocationToken}, r.Tags)
			assert.Equal(t, "10.81.1.4/32", r.Prefix)
			assert.Equal(t, "tenant-uuid", r.TenantRouter.UUID)
			assert.Equal(t, "mapped-switch", r.MappedSwitch.UUID)
			assert.Equal(t, "mapped-port", r.MappedPort.UUID)
			assert.Equal(t, "mapped-rport", r.MappedRouterPort.UUID)
			if !tc.lb {
				assert.Nil(t, r.Current)
				assert.Nil(t, r.Graph, "a seed is only stamped")
				return
			}
			require.NotNil(t, r.Current)
			assert.Equal(t, "lb-1", r.Current.UUID)
			require.NotNil(t, r.Graph)
			g := r.Graph
			assert.Equal(t, tc.rx.graph.Switches[0].UUID, g.Transit.UUID)
			assert.NotEmpty(t, g.TenantPort.Port.UUID)
			assert.Contains(t, tc.rx.routers[1].Ports, g.TenantPort.Port.UUID)
			for _, sp := range g.ServicePorts {
				assert.Contains(t, router.Ports, sp.Port.UUID)
			}
			assert.Len(t, g.ServicePorts, len(router.Ports))
			assert.Len(t, g.TransitPorts, len(g.Transit.Ports))
			assert.Equal(t, router.StaticRoutes, uuids(g.Routes))
			assert.Equal(t, topology.SubnetSwitch(testTargetSubnet), g.TargetSwitchName)
			if tc.targetSwitch {
				require.NotNil(t, g.TargetSwitch)
				assert.Equal(t, "target-uuid", g.TargetSwitch.UUID)
				assert.Equal(t, tp, g.TargetPort.UUID)
			} else {
				assert.Nil(t, g.TargetSwitch)
				assert.Empty(t, g.TargetPort.UUID, "a gone switch's port is named, not read")
				assert.Equal(t, w.closedTopology(scope, wd.candidate()).TargetPort.Name, g.TargetPort.Name)
				assert.Nil(t, g.Mark)
			}
			if !tc.policed {
				assert.Empty(t, g.TransitACLs)
				assert.Nil(t, g.Mark)
				assert.Nil(t, g.TargetACL)
				assert.Nil(t, g.Return)
				assert.Empty(t, g.TargetGroupName)
				return
			}
			assert.Equal(t, g.Transit.ACLs, aclUUIDs(g.TransitACLs))
			require.NotNil(t, g.Return)
			assert.Equal(t, "return-policy", g.Return.UUID)
			assert.Equal(t, topology.SecurityGroupPortGroup(testTargetGroup), g.TargetGroupName)
			if tc.targetSwitch {
				require.NotNil(t, g.Mark)
				assert.Equal(t, "mark-qos", g.Mark.UUID)
			}
			if tc.groupLive {
				require.NotNil(t, g.TargetGroup)
				assert.Equal(t, "group-uuid", g.TargetGroup.UUID)
				require.NotNil(t, g.TargetACL)
				assert.Equal(t, "target-acl", g.TargetACL.UUID)
			} else {
				assert.Nil(t, g.TargetGroup)
				assert.Nil(t, g.TargetACL)
			}
		})
	}
}

func uuids(rs []nbdb.LogicalRouterStaticRoute) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.UUID)
	}
	return out
}

func aclUUIDs(as []ovn.NLBACL) []string {
	var out []string
	for _, a := range as {
		out = append(out, a.UUID)
	}
	return out
}

func TestGuardedNLBWriter_RetireRefusals(t *testing.T) {
	edit := func(rx *fakeReceiver, f func(*fakeReceiver)) *fakeReceiver {
		f(rx)
		return rx
	}
	live := func(f func(*fakeReceiver)) *fakeReceiver { return edit(unpublishedRealized(), f) }
	moved := func(rx *fakeReceiver) {
		a := targetACL(rx)
		a.Match = strings.Replace(a.Match, topology.SecurityGroupPortGroup(testTargetGroup), topology.SecurityGroupPortGroup("sg-0ffffffffffffffff"), 1)
	}
	older := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 39}, Stream: testStream}
	sameGenOther := NLBGrant{Token: kvsync.Token{Holder: "node-2", Generation: 40}, Stream: testStream}
	for name, tc := range map[string]struct {
		rx    *fakeReceiver
		wd    NLBWithdrawal
		group string
		grant NLBGrant
		want  error
	}{
		"older grant":                   {rx: unpublishedRealized(), wd: marked(4), grant: older, want: ErrNLBOlder},
		"same generation, other holder": {rx: unpublishedRealized(), wd: marked(4), grant: sameGenOther, want: ErrNLBOlder},
		"later marked revision":         {rx: unpublishedRealized(), wd: marked(5), grant: retireNewer, want: ErrNLBEvidence},
		"earlier marked revision":       {rx: unpublishedRealized(), wd: marked(3), grant: retireNewer, want: ErrNLBEvidence},
		"another allocation": {rx: unpublishedRealized(), grant: retireNewer, want: ErrNLBEvidence,
			wd: func() NLBWithdrawal { wd := marked(4); wd.AllocationToken += "-reused"; return wd }()},
		"partial stamp": {rx: live(func(rx *fakeReceiver) { rx.routers[0].ExternalIDs[nlbKeyGrantHolder] = "" }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"VIP route reopened": {rx: unpublishedAt(livePublished(), marked(4), retireRecorded), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"responder reopened": {rx: unpublishedRealized().withProxy("10.81.1.77 10.81.1.4"), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"router holds a policy": {rx: live(func(rx *fakeReceiver) { rx.routers[0].Policies = []string{"svc-policy"} }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"owned topology without the load balancer": {rx: live(func(rx *fakeReceiver) {
			rx.lbs, rx.routers[0].LoadBalancer, rx.routers[0].Ports, rx.routers[0].StaticRoutes = nil, nil, nil, nil
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"missing mark of a live switch": {rx: live(func(rx *fakeReceiver) { rx.graph.QoS = nil }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"mark not held by the live switch": {rx: live(func(rx *fakeReceiver) { rx.switches[0].QoSRules = []string{"target-qos"} }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"missing target port of a live switch": {rx: live(func(rx *fakeReceiver) {
			tp := targetPortUUID(rx)
			rx.graph.SwitchPorts = slices.DeleteFunc(rx.graph.SwitchPorts, func(p nbdb.LogicalSwitchPort) bool { return p.UUID == tp })
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"refreshed group without fixture identity": {rx: refreshedTargetGroup(unpublishedRealized()),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"router holds a load balancer group": {rx: live(func(rx *fakeReceiver) { rx.routers[0].LoadBalancerGroup = []string{"lbg"} }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"seed router holds a load balancer group": {rx: edit(unpublishedSeed(), func(rx *fakeReceiver) {
			rx.routers[0].LoadBalancerGroup = []string{"lbg"}
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"target ACL not held by the live group": {rx: live(func(rx *fakeReceiver) { rx.groups[0].ACLs = []string{"group-acl"} }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"missing return policy": {rx: live(func(rx *fakeReceiver) { rx.graph.Policies = nil }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"return policy not held by the tenant": {rx: live(func(rx *fakeReceiver) { rx.routers[1].Policies = []string{"tenant-policy"} }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"mark survives a gone switch": {rx: edit(unpublishedRealized(), func(rx *fakeReceiver) {
			q := slices.Clone(rx.graph.QoS)
			goneTargetSwitch(rx)
			rx.graph.QoS = q
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"target port survives a gone switch": {rx: edit(unpublishedRealized(), func(rx *fakeReceiver) {
			ports := slices.Clone(rx.graph.SwitchPorts)
			goneTargetSwitch(rx)
			rx.graph.SwitchPorts = ports
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"target ACL survives a gone group": {rx: edit(unpublishedRealized(), func(rx *fakeReceiver) { rx.groups = nil }),
			wd: marked(4), group: testTargetGroup, grant: retireNewer, want: ErrNLBEvidence},
		"moved target ACL":                {rx: live(moved), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"moved target ACL, fixture group": {rx: live(moved), wd: marked(4), group: testTargetGroup, grant: retireNewer, want: ErrNLBEvidence},
		"gone group without fixture identity": {rx: goneTargetGroup(unpublishedRealized()),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"two target switches": {rx: live(func(rx *fakeReceiver) { rx.switches = append(rx.switches, rx.switches[0]) }),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"target switch of another subnet": {rx: live(func(rx *fakeReceiver) {
			rx.switches[0].ExternalIDs = map[string]string{keySubnetID: "subnet-other", keyVPCID: nlbCandidate(3).VpcID}
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"foreign ACL on the transit switch": {rx: live(func(rx *fakeReceiver) {
			rx.graph.Switches[0].ACLs = append(slices.Clone(rx.graph.Switches[0].ACLs), "foreign-acl")
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"attached load balancer with no owned topology": {rx: live(func(rx *fakeReceiver) {
			rx.graph, rx.routers[0].Ports, rx.routers[0].StaticRoutes = ovn.NLBGraph{}, nil, nil
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"missing transit drop rule": {rx: live(withoutTransitRule(topology.NLBTransitDropPriority)),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"missing transit listener allow": {rx: live(withoutTransitRule(topology.NLBTransitAllowPriority)),
			wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
		"transit rule of no known role": {rx: live(func(rx *fakeReceiver) {
			for i := range rx.graph.ACLs {
				if rx.graph.ACLs[i].Priority == topology.NLBTransitAllowPriority {
					rx.graph.ACLs[i].Action = "allow-related"
				}
			}
		}), wd: marked(4), grant: retireNewer, want: ErrNLBEvidence},
	} {
		t.Run(name, func(t *testing.T) {
			w := withdrawer(tc.rx)
			w.TargetGroup = tc.group
			rechecks := 0
			err := w.UnpublishNLB(t.Context(), tc.wd, tc.grant, func(context.Context) error {
				rechecks++
				return nil
			})
			require.ErrorIs(t, err, tc.want)
			assert.Zero(t, rechecks)
			assert.Empty(t, tc.rx.retired)
			assert.Empty(t, tc.rx.unpublished)
		})
	}

	t.Run("same grant adopts the unpublish", func(t *testing.T) {
		rx := unpublishedRealized()
		require.NoError(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), retireRecorded, noRecheck))
		assert.Empty(t, rx.retired)
		assert.Empty(t, rx.unpublished)
	})
	t.Run("same grant refuses to adopt a router with a load balancer group", func(t *testing.T) {
		for _, rx := range []*fakeReceiver{unpublishedRealized(), unpublishedSeed()} {
			rx.routers[0].LoadBalancerGroup = []string{"lbg"}
			rechecks := 0
			err := withdrawer(rx).UnpublishNLB(t.Context(), marked(4), retireRecorded, func(context.Context) error {
				rechecks++
				return nil
			})
			require.ErrorIs(t, err, ErrNLBEvidence)
			assert.Zero(t, rechecks)
			assert.Empty(t, rx.retired)
			assert.Empty(t, rx.unpublished)
			assert.Empty(t, rx.writes())
		}
	})
	t.Run("failed recheck submits nothing", func(t *testing.T) {
		rx := unpublishedRealized()
		lost := errors.New("lost")
		require.ErrorIs(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), retireNewer, func(context.Context) error { return lost }), lost)
		assert.Empty(t, rx.retired)
	})
	t.Run("receiver refusal", func(t *testing.T) {
		rx := unpublishedRealized()
		rx.retireErr = ovn.ErrNLBParentChanged
		require.ErrorIs(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), retireNewer, noRecheck), ovn.ErrNLBParentChanged)
		assert.Len(t, rx.retired, 1)
	})
}

// withdrawnAfter gives rx the rows a committed retirement of wd under grant
// leaves: the stamped router with no attachment, no owned row, a closed VIP.
func withdrawnAfter(rx *fakeReceiver, wd NLBWithdrawal, grant NLBGrant) *fakeReceiver {
	svc := &rx.routers[0]
	svc.ExternalIDs = nlbWithdrawnStamp(nlbScope(wd.candidate()), wd, grant)
	svc.LoadBalancer, svc.Ports, svc.StaticRoutes, svc.Policies = nil, nil, nil, nil
	rx.lbs, rx.graph = nil, ovn.NLBGraph{}
	return rx
}

// A committed retirement whose reply was lost is accepted, without a write,
// only at its exact revision and allocation, under the same or a newer grant,
// with no owned row, attachment or scope-tagged load balancer left.
func TestGuardedNLBWriter_WithdrawnReplay(t *testing.T) {
	realized := func() *fakeReceiver { return withdrawnAfter(unpublishedRealized(), marked(4), retireNewer) }
	seed := func() *fakeReceiver { return withdrawnAfter(unpublishedSeed(), marked(4), retireNewer) }
	at := func(holder string, gen uint64) NLBGrant {
		return NLBGrant{Token: kvsync.Token{Holder: holder, Generation: gen}, Stream: testStream}
	}
	edit := func(rx *fakeReceiver, f func(*fakeReceiver)) *fakeReceiver {
		f(rx)
		return rx
	}
	scope := nlbScope(marked(4).candidate())
	for name, tc := range map[string]struct {
		rx    *fakeReceiver
		wd    NLBWithdrawal
		grant NLBGrant
		want  error
	}{
		"same grant, realized":          {realized(), marked(4), retireNewer, nil},
		"newer grant, realized":         {realized(), marked(4), at("node-3", 42), nil},
		"same grant, seed":              {seed(), marked(4), retireNewer, nil},
		"newer grant, seed":             {seed(), marked(4), at("node-3", 42), nil},
		"older grant":                   {realized(), marked(4), retireRecorded, ErrNLBOlder},
		"same generation, other holder": {realized(), marked(4), at("node-1", 41), ErrNLBOlder},
		"later marked revision":         {realized(), marked(5), retireNewer, ErrNLBEvidence},
		"another allocation": {realized(), func() NLBWithdrawal { wd := marked(4); wd.AllocationToken += "-reused"; return wd }(),
			retireNewer, ErrNLBEvidence},
		"detached scope-tagged load balancer": {edit(realized(), func(rx *fakeReceiver) {
			rx.lbs = []ovn.NLBLoadBalancer{{UUID: "lb-1", ExternalIDs: map[string]string{nlbKeyScope: scope, nlbKeyDigest: "d"}}}
		}), marked(4), retireNewer, ErrNLBEvidence},
		"attached load balancer": {edit(realized(), func(rx *fakeReceiver) {
			rx.lbs = []ovn.NLBLoadBalancer{{UUID: "lb-1", ExternalIDs: map[string]string{nlbKeyScope: scope, nlbKeyDigest: "d"}}}
			rx.routers[0].LoadBalancer = []string{"lb-1"}
		}), marked(4), retireNewer, ErrNLBEvidence},
		"router keeps a port":   {edit(realized(), func(rx *fakeReceiver) { rx.routers[0].Ports = []string{"service-port"} }), marked(4), retireNewer, ErrNLBEvidence},
		"router keeps a policy": {edit(realized(), func(rx *fakeReceiver) { rx.routers[0].Policies = []string{"p"} }), marked(4), retireNewer, ErrNLBEvidence},
		"same grant, router holds a load balancer group": {edit(realized(), func(rx *fakeReceiver) {
			rx.routers[0].LoadBalancerGroup = []string{"lbg"}
		}), marked(4), retireNewer, ErrNLBEvidence},
		"newer grant, router holds a load balancer group": {edit(realized(), func(rx *fakeReceiver) {
			rx.routers[0].LoadBalancerGroup = []string{"lbg"}
		}), marked(4), at("node-3", 42), ErrNLBEvidence},
		"newer grant, seed router holds a load balancer group": {edit(seed(), func(rx *fakeReceiver) {
			rx.routers[0].LoadBalancerGroup = []string{"lbg"}
		}), marked(4), at("node-3", 42), ErrNLBEvidence},
		"owned row remains": {edit(realized(), func(rx *fakeReceiver) {
			rx.graph.Policies = []nbdb.LogicalRouterPolicy{{UUID: "return-policy", ExternalIDs: map[string]string{nlbKeyScope: scope}}}
		}), marked(4), retireNewer, ErrNLBEvidence},
		"responder reopened": {realized().withProxy("10.81.1.77 10.81.1.4"), marked(4), retireNewer, ErrNLBEvidence},
	} {
		t.Run(name, func(t *testing.T) {
			rechecks := 0
			err := withdrawer(tc.rx).UnpublishNLB(t.Context(), tc.wd, tc.grant, func(context.Context) error {
				rechecks++
				return nil
			})
			if tc.want == nil {
				require.NoError(t, err)
				assert.Equal(t, 1, rechecks, "acceptance follows a recheck")
			} else {
				require.ErrorIs(t, err, tc.want)
				assert.Zero(t, rechecks)
			}
			assert.Empty(t, tc.rx.retired, "replay submits nothing")
			assert.Empty(t, tc.rx.unpublished)
			assert.Empty(t, tc.rx.writes())
		})
	}

	t.Run("failed recheck refuses acceptance", func(t *testing.T) {
		lost := errors.New("lost")
		require.ErrorIs(t, withdrawer(realized()).UnpublishNLB(t.Context(), marked(4), retireNewer, func(context.Context) error { return lost }), lost)
	})
}

// A retirement whose reply is lost converges on the next pass: the replay
// accepts the committed rows with no further effect.
func TestGuardedNLBWriter_RetireLostAck(t *testing.T) {
	rx := unpublishedRealized()
	rx.retireErr = ovn.ErrNLBWriteUnknown
	require.ErrorIs(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), retireNewer, noRecheck), ovn.ErrNLBWriteUnknown)
	require.Len(t, rx.retired, 1)

	withdrawnAfter(rx, marked(4), retireNewer)
	rx.retireErr = nil
	require.NoError(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), retireNewer, noRecheck))
	assert.Len(t, rx.retired, 1, "the replay submits nothing")
	assert.Empty(t, rx.unpublished)
	assert.Equal(t, "router-uuid", rx.routers[0].UUID, "the service router is kept")
}
