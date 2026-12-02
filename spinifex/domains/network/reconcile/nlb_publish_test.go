//test:in-package — the publication cases build the receiver from the unexported
//stamp and scope helpers and compare the unexported VIP route.

package reconcile

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishable is a receiver after the write of c with its topology and
// policy, and the mapped subnet's router attachment with the proxy options.
func publishable(c NLBCandidate, options map[string]string) *fakeReceiver {
	name, _ := NLBServiceRouterSeed(c, testStream)
	tcp := "tcp"
	lb := ovn.NLBLoadBalancer{UUID: "lb-1", Name: name, Vips: map[string]string{c.VIP + ":80": testBackend + ":8080"},
		Protocol: &tcp, ExternalIDs: map[string]string{nlbKeyScope: name, nlbKeyDigest: c.Digest}}
	ids := nlbStamp(name, c.AllocationToken, c.OwnerRevision, kvsync.Token{Holder: "node-1", Generation: 30}, testStream)
	rx := realize(withParents(&fakeReceiver{
		routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: name, LoadBalancer: []string{lb.UUID}, ExternalIDs: ids}},
		lbs:     []ovn.NLBLoadBalancer{lb},
	}, c), c)
	rx.ports[len(rx.ports)-1].Options = options
	return rx
}

func proxyOptions(c NLBCandidate, proxy ...string) map[string]string {
	options := map[string]string{"router-port": topology.SubnetRouterPort(c.SubnetID)}
	if len(proxy) > 0 {
		options[ovn.NLBProxyOption] = proxy[0]
	}
	return options
}

// published adds the owned VIP route to the tenant router of rx, and the
// mapped port's options hold the VIP.
func published(rx *fakeReceiver, c NLBCandidate) *fakeReceiver {
	r := publisher(rx, nil).vipRoute(nlbScope(c), c)
	r.UUID = "vip-route"
	rx.routes = append(rx.routes, r)
	rx.graph.StaticRoutes = append(slices.Clone(rx.graph.StaticRoutes), r)
	rx.routers[1].StaticRoutes = append(slices.Clone(rx.routers[1].StaticRoutes), r.UUID)
	return rx
}

// observed is the observation of the policy that rx holds for c.
func observed(rx *fakeReceiver, c NLBCandidate) *NLBPolicyObservation {
	return observedAs(rx, c, func(*ovn.NLBGraph) {})
}

// observedAs is the observation of the policy rows of rx after f edits a
// copy of them.
func observedAs(rx *fakeReceiver, c NLBCandidate, f func(*ovn.NLBGraph)) *NLBPolicyObservation {
	g := ovn.NLBGraph{ACLs: slices.Clone(rx.graph.ACLs), QoS: slices.Clone(rx.graph.QoS), Policies: slices.Clone(rx.graph.Policies)}
	f(&g)
	digest, err := NLBPolicyDigest(g)
	if err != nil {
		panic(err)
	}
	return &NLBPolicyObservation{Scope: nlbScope(c), AllocationToken: c.AllocationToken, OwnerRevision: c.OwnerRevision,
		Digest: c.Digest, Policy: digest}
}

func publisher(rx *fakeReceiver, o *NLBPolicyObservation) *GuardedNLBWriter {
	w := guardedWriter(rx)
	w.Observed = o
	return w
}

func TestGuardedNLBWriter_PublishesTheObservedPolicy(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	for name, tc := range map[string]struct {
		before, after string
		options       map[string]string
	}{
		"no proxy entry":      {"", "10.81.1.4", proxyOptions(c)},
		"another proxy entry": {"10.81.1.77", "10.81.1.77 10.81.1.4", proxyOptions(c, "10.81.1.77")},
	} {
		t.Run(name, func(t *testing.T) {
			rx := publishable(c, tc.options)
			require.NoError(t, publisher(rx, observed(rx, c)).WriteNLB(t.Context(), c, grant, noRecheck))
			writes := rx.writes()
			require.Len(t, writes, 1)
			wr := writes[0]
			require.NotNil(t, wr.Publish)
			assert.Nil(t, wr.Topology, "the topology is adopted")
			assert.Nil(t, wr.Policy, "the policy is adopted")
			require.NotNil(t, wr.Current)
			assert.Equal(t, "lb-1", wr.Current.UUID)
			assert.Equal(t, strconv.FormatUint(40, 10), wr.Stamp[nlbKeyGrantGeneration], "the publication records the grant")
			p := wr.Publish
			assert.Equal(t, nbdb.LogicalRouterStaticRoute{IPPrefix: "10.81.1.4/32", Nexthop: "169.254.250.2",
				ExternalIDs: map[string]string{nlbKeyScope: nlbScope(c), nlbKeyAllocation: c.AllocationToken, nlbKeyRole: nlbRoleVIP}}, p.Route)
			assert.Equal(t, tc.after, p.Proxy)
			assert.Equal(t, tc.before, p.MappedPort.Options[ovn.NLBProxyOption])
			assert.Equal(t, "mapped-switch", p.MappedSwitch.UUID)
			assert.Equal(t, "mapped-port", p.MappedPort.UUID)
			assert.Equal(t, "mapped-rport", p.MappedRouterPort.UUID)
			assert.Equal(t, rx.graph.ACLs, p.ACLs)
			assert.Equal(t, rx.graph.QoS, p.QoS)
			assert.Equal(t, rx.graph.Policies, p.Policies)
			assert.Equal(t, "tenant-uuid", wr.TenantRouter.UUID)
			assert.Equal(t, rx.graph.Switches[0].UUID, wr.Transit.UUID)
			assert.Equal(t, "group-uuid", wr.TargetGroup.UUID)
			assert.Equal(t, "eni-port", wr.TargetPort.UUID)
			assert.Equal(t, "tenant-port", wr.ReturnPort.UUID)
		})
	}
}

// noRecheck is a recheck that confirms the candidate and grant.
func noRecheck(context.Context) error { return nil }

func TestGuardedNLBWriter_PublicationDecisions(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	edit := func(rx *fakeReceiver, f func(*fakeReceiver)) *fakeReceiver {
		f(rx)
		return rx
	}
	plain := func() *fakeReceiver { return publishable(c, proxyOptions(c, "10.81.1.77")) }
	foreign := func(prefix, nexthop string, attached bool) *fakeReceiver {
		return edit(plain(), func(rx *fakeReceiver) {
			rx.routes = append(rx.routes, nbdb.LogicalRouterStaticRoute{UUID: "foreign-route", IPPrefix: prefix, Nexthop: nexthop})
			if attached {
				rx.routers[1].StaticRoutes = []string{"foreign-route"}
			}
		})
	}
	withPort := func(f func(*nbdb.LogicalSwitchPort)) *fakeReceiver {
		return edit(plain(), func(rx *fakeReceiver) { f(&rx.ports[len(rx.ports)-1]) })
	}
	stale := func(f func(*NLBPolicyObservation)) func(*fakeReceiver) *NLBPolicyObservation {
		return func(rx *fakeReceiver) *NLBPolicyObservation {
			o := observed(rx, c)
			f(o)
			return o
		}
	}
	current := func(rx *fakeReceiver) *NLBPolicyObservation { return observed(rx, c) }
	none := func(*fakeReceiver) *NLBPolicyObservation { return nil }

	tests := []struct {
		name    string
		rx      *fakeReceiver
		observe func(*fakeReceiver) *NLBPolicyObservation
		want    string
		write   bool
	}{
		{"no observation keeps the VIP closed", plain(), none, "", false},
		{"matching observation publishes", plain(), current, "", true},
		{"published VIP is not written again", published(publishable(c, proxyOptions(c, "10.81.1.77 10.81.1.4")), c), current, "", false},
		{"another mapping", plain(), stale(func(o *NLBPolicyObservation) { o.Scope += "-other" }), "another mapping", false},
		{"another allocation", plain(), stale(func(o *NLBPolicyObservation) { o.AllocationToken += "-reused" }), "another allocation", false},
		{"an earlier owner revision", plain(), stale(func(o *NLBPolicyObservation) { o.OwnerRevision-- }), "is for owner revision 2", false},
		{"another digest", plain(), stale(func(o *NLBPolicyObservation) { o.Digest = "other" }), "is for owner revision", false},
		{"no observed policy", plain(), stale(func(o *NLBPolicyObservation) { o.Policy = "" }), "names no installed policy", false},
		{"rows observed in another order", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { slices.Reverse(g.ACLs) })
		}, "", true},
		{"a newer policy on the same attachments", edit(plain(), func(rx *fakeReceiver) {
			rx.graph.Policies[0].UUID = "return-policy-2"
			rx.routers[1].Policies = []string{"tenant-policy", "return-policy-2"}
		}), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.Policies[0].UUID = "return-policy" })
		}, "not of the installed policy", false},
		{"a newer policy observed", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[0].UUID = "transit-acl-9" })
		}, "not of the installed policy", false},
		{"an earlier content of the same policy rows", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[1].Match += " && ip4.src == 10.81.1.0/24" })
		}, "not of the installed policy", false},
		{"an earlier tier of the same policy rows", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[2].Tier = 1 })
		}, "not of the installed policy", false},
		{"earlier options of the same policy rows", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[1].Options = map[string]string{"apply-after-lb": "true"} })
		}, "not of the installed policy", false},
		{"empty options observed as no options", edit(plain(), func(rx *fakeReceiver) { rx.graph.ACLs[0].Options = map[string]string{} }),
			func(rx *fakeReceiver) *NLBPolicyObservation {
				return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[0].Options = nil })
			}, "", true},
		{"a tier edit read before preparation", edit(plain(), func(rx *fakeReceiver) { rx.graph.ACLs[2].Tier = 1 }),
			func(rx *fakeReceiver) *NLBPolicyObservation {
				return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[2].Tier = 0 })
			}, "owned policy is partial or differs", false},
		{"an options edit read before preparation", edit(plain(), func(rx *fakeReceiver) {
			rx.graph.ACLs[1].Options = map[string]string{"apply-after-lb": "true"}
		}), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.ACLs[1].Options = nil })
		}, "owned policy is partial or differs", false},
		{"an earlier bandwidth of the same mark", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.QoS[0].Bandwidth = map[string]int{"rate": 1000} })
		}, "not of the installed policy", false},
		{"empty bandwidth observed as no bandwidth", edit(plain(), func(rx *fakeReceiver) { rx.graph.QoS[0].Bandwidth = map[string]int{} }),
			func(rx *fakeReceiver) *NLBPolicyObservation {
				return observedAs(rx, c, func(g *ovn.NLBGraph) { g.QoS[0].Bandwidth = nil })
			}, "", true},
		{"a bandwidth edit read before preparation", edit(plain(), func(rx *fakeReceiver) {
			rx.graph.QoS[0].Bandwidth = map[string]int{"rate": 1000}
		}), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.QoS[0].Bandwidth = nil })
		}, "owned policy is partial or differs", false},
		{"an earlier content of the same mark", plain(), func(rx *fakeReceiver) *NLBPolicyObservation {
			return observedAs(rx, c, func(g *ovn.NLBGraph) { g.QoS[0].Action = map[string]int{"mark": 9} })
		}, "not of the installed policy", false},
		{"foreign route to the VIP /32", foreign("10.81.1.4/32", "10.81.1.254", true), current, "foreign route to 10.81.1.4/32", false},
		{"foreign route to the bare VIP", foreign("10.81.1.4", "169.254.250.2", true), current, "foreign route to 10.81.1.4", false},
		{"unattached route to the VIP", foreign("10.81.1.4/32", "10.81.1.254", false), current, "", true},
		{"route without the responder", published(plain(), c), current, "publication is partial", false},
		{"responder without the route", publishable(c, proxyOptions(c, "10.81.1.4")), current, "publication is partial", false},
		{"owned VIP route without an observation", published(publishable(c, proxyOptions(c, "10.81.1.4")), c), none, "without a policy observation", false},
		{"owned VIP route not on the tenant router", edit(published(publishable(c, proxyOptions(c, "10.81.1.4")), c), func(rx *fakeReceiver) {
			rx.routers[1].StaticRoutes = nil
		}), current, "not exactly the tenant router's route", false},
		{"comma separated proxy", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options[ovn.NLBProxyOption] = "10.81.1.77,10.81.1.78" }), current, "ambiguous", false},
		{"double spaced proxy", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options[ovn.NLBProxyOption] = "10.81.1.77  10.81.1.78" }), current, "ambiguous", false},
		{"empty proxy", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options[ovn.NLBProxyOption] = "" }), current, "ambiguous", false},
		{"proxy with a MAC", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options[ovn.NLBProxyOption] = "0a:00:00:00:00:01 10.81.1.77" }), current, "unsupported", false},
		{"proxy with a prefix", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options[ovn.NLBProxyOption] = "10.81.1.0/24" }), current, "unsupported", false},
		{"proxy with a repeated address", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options[ovn.NLBProxyOption] = "10.81.1.77 10.81.1.77" }), current, "unsupported", false},
		{"two mapped switch ports", edit(plain(), func(rx *fakeReceiver) {
			second := rx.ports[len(rx.ports)-1]
			second.UUID = "mapped-port-2"
			rx.ports = append(rx.ports, second)
		}), current, "no single router switch port", false},
		{"mapped switch port on another switch", edit(plain(), func(rx *fakeReceiver) { rx.switches[1].Ports = nil }), current, "no single router switch port", false},
		{"disabled mapped switch port", withPort(func(p *nbdb.LogicalSwitchPort) { p.Enabled = new(bool) }), current, "no single router switch port", false},
		{"mapped switch port to another router port", withPort(func(p *nbdb.LogicalSwitchPort) { p.Options["router-port"] = "rtr-other" }), current, "no single router switch port", false},
		{"mapped switch port of another subnet", withPort(func(p *nbdb.LogicalSwitchPort) { p.ExternalIDs = map[string]string{keySubnetID: "other"} }), current, "no single router switch port", false},
		{"mapped router port off the tenant router", edit(plain(), func(rx *fakeReceiver) {
			rx.routers[1].Ports = slices.DeleteFunc(rx.routers[1].Ports, func(p string) bool { return p == "mapped-rport" })
		}), current, "no single tenant router port", false},
		{"mapped router port without the VIP network", edit(plain(), func(rx *fakeReceiver) {
			rx.rports[len(rx.rports)-1].Networks = []string{"10.81.9.1/24"}
		}), current, "does not hold the VIP's network", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := publisher(tc.rx, tc.observe(tc.rx))
			err := w.WriteNLB(t.Context(), c, grant, noRecheck)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrNLBEvidence)
				require.ErrorContains(t, err, tc.want)
			}
			if !tc.write {
				assert.Empty(t, tc.rx.writes())
				return
			}
			require.Len(t, tc.rx.writes(), 1)
			assert.NotNil(t, tc.rx.writes()[0].Publish)
		})
	}
}

// A stale observation, or one without a policy input, is refused before any
// receiver read.
func TestGuardedNLBWriter_StaleObservationReadsNothing(t *testing.T) {
	c := *nlbCandidate(3)
	rx := publishable(c, proxyOptions(c))
	o := observed(rx, c)
	o.OwnerRevision = 2
	err := publisher(rx, o).WriteNLB(t.Context(), c, NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}, noRecheck)
	require.ErrorIs(t, err, ErrNLBEvidence)
	assert.Zero(t, rx.reads)
	assert.Empty(t, rx.writes())

	w := publisher(rx, observed(rx, c))
	w.Policy = nil
	err = w.WriteNLB(t.Context(), c, NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}, noRecheck)
	require.ErrorIs(t, err, ErrNLBEvidence)
	require.ErrorContains(t, err, "without a policy input")
	assert.Zero(t, rx.reads)
}

// A pass that must repair the load balancer writes it without publishing,
// even with a matching observation.
func TestGuardedNLBWriter_RepairDoesNotPublish(t *testing.T) {
	c := *nlbCandidate(3)
	rx := publishable(c, proxyOptions(c))
	rx.lbs[0].Vips = map[string]string{c.VIP + ":80": "10.81.1.99:8080"}
	err := publisher(rx, observed(rx, c)).WriteNLB(t.Context(), c, NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}, noRecheck)
	require.NoError(t, err)
	require.Len(t, rx.writes(), 1)
	assert.Nil(t, rx.writes()[0].Publish)
	assert.NotNil(t, rx.writes()[0].Current)
}

// A topology or policy write first proves the exact VIP closed on the tenant
// router and the mapped port, and carries that read to the receiver. A route
// to the VIP elsewhere, or to another prefix, does not stop the write.
func TestGuardedNLBWriter_ShapingNeedsTheClosedVIP(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	scope := nlbScope(c)
	first := func() *fakeReceiver { return seededReceiver(c, testStream) }
	// policyOnTopology is a realized load balancer and topology without the policy.
	policyOnTopology := func() *fakeReceiver {
		tcp := "tcp"
		lb := ovn.NLBLoadBalancer{UUID: "lb-1", Name: scope, Vips: map[string]string{c.VIP + ":80": testBackend + ":8080"},
			Protocol: &tcp, ExternalIDs: map[string]string{nlbKeyScope: scope, nlbKeyDigest: c.Digest}}
		ids := nlbStamp(scope, c.AllocationToken, c.OwnerRevision, kvsync.Token{Holder: "node-1", Generation: 30}, testStream)
		return realizeTopology(withParents(&fakeReceiver{
			routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: scope, LoadBalancer: []string{lb.UUID}, ExternalIDs: ids}},
			lbs:     []ovn.NLBLoadBalancer{lb},
		}, c), c)
	}
	route := func(prefix, nexthop string, ids map[string]string) nbdb.LogicalRouterStaticRoute {
		return nbdb.LogicalRouterStaticRoute{UUID: "route-" + strconv.Itoa(len(prefix)) + nexthop, IPPrefix: prefix, Nexthop: nexthop, ExternalIDs: ids}
	}
	// attach puts r on the tenant router of rx, or only in the database.
	attach := func(r nbdb.LogicalRouterStaticRoute, tenant bool) func(*fakeReceiver) {
		return func(rx *fakeReceiver) {
			rx.routes = append(rx.routes, r)
			if r.ExternalIDs[nlbKeyScope] != "" {
				rx.graph.StaticRoutes = append(slices.Clone(rx.graph.StaticRoutes), r)
			}
			if tenant {
				rx.routers[1].StaticRoutes = append(slices.Clone(rx.routers[1].StaticRoutes), r.UUID)
			}
		}
	}
	proxy := func(value string) func(*fakeReceiver) {
		return func(rx *fakeReceiver) { rx.ports[len(rx.ports)-1].Options = proxyOptions(c, value) }
	}
	owned := publisher(nil, nil).vipRoute(scope, c)
	owned.UUID = "owned-vip"
	bare := owned
	bare.UUID, bare.ExternalIDs = "unstamped-vip", nil
	tests := []struct {
		name string
		edit func(*fakeReceiver)
		want string
	}{
		{"closed", func(*fakeReceiver) {}, ""},
		{"foreign route to the bare VIP", attach(route(c.VIP, "10.81.1.9", nil), true), "foreign route to " + c.VIP},
		{"foreign route to the VIP's /32", attach(route(c.VIP+"/32", "10.81.1.9", nil), true), "foreign route to " + c.VIP + "/32"},
		{"exact VIP route without the writer's stamps", attach(bare, true), "foreign route"},
		{"owned VIP route without an observation", attach(owned, true), "VIP route exists without a policy observation"},
		{"VIP already in the mapped proxy", proxy("10.81.1.77 " + c.VIP), "VIP is not closed before the topology or policy write"},
		{"mapped router port missing", func(rx *fakeReceiver) { rx.rports = rx.rports[:len(rx.rports)-1] }, "no single tenant router port"},
		{"two mapped switch ports", func(rx *fakeReceiver) {
			second := rx.ports[len(rx.ports)-1]
			second.UUID = "mapped-port-2"
			rx.ports = append(rx.ports, second)
		}, "no single router switch port"},
		{"ambiguous proxy value", proxy("10.81.1.77,10.81.1.78"), "ambiguous"},
		{"another VPC's route to the VIP", attach(route(c.VIP+"/32", "10.99.0.1", nil), false), ""},
		{"tenant route to another prefix", attach(route("10.81.9.0/24", "10.81.1.9", nil), true), ""},
		{"proxy for other addresses", proxy("10.81.1.77 10.81.1.78"), ""},
	}
	for base, build := range map[string]func() *fakeReceiver{"first topology write": first, "policy on a closed topology": policyOnTopology} {
		for _, tt := range tests {
			t.Run(base+"/"+tt.name, func(t *testing.T) {
				rx := build()
				tt.edit(rx)
				err := guardedWriter(rx).WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil })
				if tt.want != "" {
					require.ErrorIs(t, err, ErrNLBEvidence)
					assert.ErrorContains(t, err, tt.want)
					assert.Empty(t, rx.writes(), "a refused pass submits nothing")
					return
				}
				require.NoError(t, err)
				require.Len(t, rx.writes(), 1)
				wr := rx.writes()[0]
				assert.Nil(t, wr.Publish, "the closure check publishes nothing")
				require.NotNil(t, wr.Closed)
				assert.Equal(t, c.VIP+"/32", wr.Closed.Prefix)
				assert.Equal(t, rx.switches[len(rx.switches)-1], wr.Closed.MappedSwitch)
				assert.Equal(t, rx.ports[len(rx.ports)-1], wr.Closed.MappedPort, "the mapped port with its proxy options as read")
				assert.Equal(t, rx.rports[len(rx.rports)-1], wr.Closed.MappedRouterPort)
				assert.Equal(t, rx.routers[1], *wr.TenantRouter, "the tenant router with its routes as read")
				if base == "first topology write" {
					assert.NotNil(t, wr.Topology)
				} else {
					assert.Nil(t, wr.Topology)
					assert.NotNil(t, wr.Policy)
				}
			})
		}
	}
}

// A write that changes only the load balancer carries no closure, and an
// exact effect still skips the write without reading the mapped attachment.
func TestGuardedNLBWriter_LoadBalancerWriteCarriesNoClosure(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	rx := publishable(c, proxyOptions(c, "10.81.1.4"))
	require.NoError(t, guardedWriter(rx).WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil }),
		"an exact effect needs no closure, even with the VIP in the proxy")
	assert.Empty(t, rx.writes())

	rx = publishable(c, proxyOptions(c))
	rx.lbs[0].Vips = map[string]string{c.VIP + ":80": "10.81.1.99:8080"}
	require.NoError(t, guardedWriter(rx).WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil }))
	require.Len(t, rx.writes(), 1)
	assert.Nil(t, rx.writes()[0].Closed)
	assert.Nil(t, rx.writes()[0].Topology)
	assert.Nil(t, rx.writes()[0].Policy)
}
