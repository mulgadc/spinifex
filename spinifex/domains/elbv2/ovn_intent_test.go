package elbv2

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/dns"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	intentTGArn  = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":targetgroup/web/tg1"
	intentTGArn2 = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":targetgroup/db/tg2"
	intentLBArn  = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":loadbalancer/net/nlb/lb1"
)

var intentSubnets = []nlbSubnet{
	{ID: "subnet-a", CIDR: "10.0.1.0/24", AZ: "az-a"},
	{ID: "subnet-b", CIDR: "10.0.2.0/24", AZ: "az-b"},
}

func intentLB(attrs map[string]string) *LoadBalancerRecord {
	return &LoadBalancerRecord{
		LoadBalancerArn: intentLBArn, LoadBalancerID: "lb1", Type: LoadBalancerTypeNetwork,
		Realization: RealizationOVN, VpcId: "vpc-1", AccountID: testAccountID,
		SecurityGroups: []string{"sg-2", "sg-1"}, Attributes: attrs,
		AvailZones: []AvailZoneInfo{
			{ZoneName: "az-b", SubnetId: "subnet-b"},
			{ZoneName: "az-a", SubnetId: "subnet-a"},
		},
	}
}

func intentListener(id, proto string, port int64, tgArn string) *ListenerRecord {
	return &ListenerRecord{
		ListenerArn: intentLBArn + "/" + id, ListenerID: id, LoadBalancerArn: intentLBArn,
		Protocol: proto, Port: port, AccountID: testAccountID,
		DefaultActions: []ListenerAction{{Type: "forward", TargetGroupArn: tgArn}},
	}
}

func intentTG(arn string, attrs map[string]string, targets ...Target) *TargetGroupRecord {
	return &TargetGroupRecord{
		TargetGroupArn: arn, TargetGroupID: arn[len(arn)-3:], Protocol: ProtocolTCP, Port: 80,
		VpcId: "vpc-1", AccountID: testAccountID, Attributes: attrs, Targets: targets,
		HealthCheck: DefaultNLBHealthCheck(),
	}
}

func intentTarget(ip string, port int64) Target {
	return Target{Id: ip, Port: port, PrivateIP: ip, HealthState: TargetHealthHealthy}
}

func compileFor(t *testing.T, lb *LoadBalancerRecord, ls []*ListenerRecord, tgs ...*TargetGroupRecord) networkv1.NLBIntent {
	t.Helper()
	byArn := map[string]*TargetGroupRecord{}
	for _, tg := range tgs {
		byArn[tg.TargetGroupArn] = tg
	}
	out, err := compileNLBIntent(lb, ls, byArn, intentSubnets, nlbHealthInputs{})
	require.NoError(t, err)
	return out
}

func backendsOf(t *testing.T, in networkv1.NLBIntent, subnet, proto string, port int) []networkv1.NLBBackend {
	t.Helper()
	for _, m := range in.Mappings {
		if m.SubnetID != subnet {
			continue
		}
		for _, l := range m.Listeners {
			if l.Protocol == proto && l.Port == port {
				return l.Backends
			}
		}
	}
	t.Fatalf("no %s/%d listener in %s", proto, port, subnet)
	return nil
}

func TestADR0020S7_TCPUDPListenerWritesBothRows(t *testing.T) {
	tg := intentTG(intentTGArn, nil, intentTarget("10.0.1.5", 8080), intentTarget("10.0.1.6", 8080))
	in := compileFor(t, intentLB(map[string]string{AttrCrossZone: "true"}),
		[]*ListenerRecord{intentListener("l1", ProtocolTCPUDP, 53, intentTGArn)}, tg)

	require.Len(t, in.Mappings, 2)
	for _, m := range in.Mappings {
		require.Len(t, m.Listeners, 2)
		assert.Equal(t, "tcp", m.Listeners[0].Protocol)
		assert.Equal(t, "udp", m.Listeners[1].Protocol)
		assert.Equal(t, 53, m.Listeners[0].Port)
		assert.Equal(t, 53, m.Listeners[1].Port)
		assert.Equal(t, m.Listeners[0].Backends, m.Listeners[1].Backends)
		assert.Len(t, m.Listeners[0].Backends, 2)
	}
}

func TestCompileNLBIntent_ListenerChangeKeepsOtherBackends(t *testing.T) {
	web := intentTG(intentTGArn, map[string]string{AttrCrossZone: "true"}, intentTarget("10.0.1.5", 8080), intentTarget("10.0.2.5", 8080))
	db := intentTG(intentTGArn2, map[string]string{AttrCrossZone: "true"}, intentTarget("10.0.1.9", 5432))
	lb := intentLB(nil)
	l443 := intentListener("l1", ProtocolTCP, 443, intentTGArn)

	before := compileFor(t, lb, []*ListenerRecord{l443}, web, db)
	after := compileFor(t, lb, []*ListenerRecord{l443, intentListener("l2", ProtocolTCP, 5432, intentTGArn2)}, web, db)
	moved := compileFor(t, lb, []*ListenerRecord{intentListener("l1", ProtocolTCP, 8443, intentTGArn)}, web, db)

	for _, subnet := range []string{"subnet-a", "subnet-b"} {
		assert.Equal(t, backendsOf(t, before, subnet, "tcp", 443), backendsOf(t, after, subnet, "tcp", 443))
		assert.Equal(t, backendsOf(t, before, subnet, "tcp", 443), backendsOf(t, moved, subnet, "tcp", 8443))
	}
	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.9", Port: 5432}}, backendsOf(t, after, "subnet-a", "tcp", 5432))
}

func TestCompileNLBIntent_CrossZoneOffListsSameZoneTargets(t *testing.T) {
	tg := intentTG(intentTGArn, nil, intentTarget("10.0.1.5", 8080), intentTarget("10.0.2.5", 8081))
	in := compileFor(t, intentLB(nil), []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn)}, tg)

	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 8080}}, backendsOf(t, in, "subnet-a", "tcp", 443))
	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.2.5", Port: 8081}}, backendsOf(t, in, "subnet-b", "tcp", 443))
}

func TestCompileNLBIntent_TargetGroupCrossZoneOverridesLoadBalancer(t *testing.T) {
	targets := []Target{intentTarget("10.0.1.5", 80), intentTarget("10.0.2.5", 80)}
	ls := []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn)}

	on := compileFor(t, intentLB(nil), ls, intentTG(intentTGArn, map[string]string{AttrCrossZone: "true"}, targets...))
	assert.Len(t, backendsOf(t, on, "subnet-a", "tcp", 443), 2)
	assert.Len(t, backendsOf(t, on, "subnet-b", "tcp", 443), 2)

	off := compileFor(t, intentLB(map[string]string{AttrCrossZone: "true"}), ls,
		intentTG(intentTGArn, map[string]string{AttrCrossZone: "false"}, targets...))
	assert.Len(t, backendsOf(t, off, "subnet-a", "tcp", 443), 1)
	assert.Len(t, backendsOf(t, off, "subnet-b", "tcp", 443), 1)

	defer_ := compileFor(t, intentLB(map[string]string{AttrCrossZone: "true"}), ls,
		intentTG(intentTGArn, map[string]string{AttrCrossZone: crossZoneUseLB}, targets...))
	assert.Len(t, backendsOf(t, defer_, "subnet-a", "tcp", 443), 2)
}

func TestCompileNLBIntent_OutsideVPCTargetServedInEveryZone(t *testing.T) {
	tg := intentTG(intentTGArn, nil, intentTarget("192.168.50.7", 80), intentTarget("10.0.1.5", 80))
	in := compileFor(t, intentLB(nil), []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn)}, tg)

	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 80}, {IP: "192.168.50.7", Port: 80}}, backendsOf(t, in, "subnet-a", "tcp", 443))
	assert.Equal(t, []networkv1.NLBBackend{{IP: "192.168.50.7", Port: 80}}, backendsOf(t, in, "subnet-b", "tcp", 443))
}

func TestCompileNLBIntent_FiltersTargetsListenersAndGroups(t *testing.T) {
	draining := intentTarget("10.0.1.6", 80)
	draining.HealthState = TargetHealthDraining
	noIP := Target{Id: "i-1", Port: 80, HealthState: TargetHealthHealthy}
	unhealthy := intentTarget("10.0.1.7", 0)
	unhealthy.HealthState = TargetHealthUnhealthy
	tg := intentTG(intentTGArn, nil, intentTarget("10.0.1.5", 80), draining, noIP, unhealthy)
	orphan := intentTG(intentTGArn2, nil, intentTarget("10.0.1.9", 80))

	in := compileFor(t, intentLB(nil), []*ListenerRecord{
		intentListener("l1", ProtocolTCP, 443, intentTGArn),
		intentListener("l2", ProtocolTLS, 8443, intentTGArn),
	}, tg, orphan)

	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 80}}, backendsOf(t, in, "subnet-a", "tcp", 443), "an unhealthy target is not served while a healthy one is")
	for _, m := range in.Mappings {
		assert.Len(t, m.Listeners, 1, "TLS listener and the unattached group add nothing")
	}
}

// A draining or unhealthy target stays in the registered targets, so its
// replies keep their path until the drain ends and the target is removed.
func TestCompileNLBIntent_RegisteredKeepsDrainingTargetsUntilRemoved(t *testing.T) {
	draining := intentTarget("10.0.1.6", 80)
	draining.HealthState = TargetHealthDraining
	unhealthy := intentTarget("10.0.1.7", 0)
	unhealthy.HealthState = TargetHealthUnhealthy
	tg := intentTG(intentTGArn, nil, intentTarget("10.0.1.5", 80), draining, unhealthy)
	ls := []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn)}

	listener := func(in networkv1.NLBIntent) networkv1.NLBListener {
		for _, m := range in.Mappings {
			if m.SubnetID == "subnet-a" {
				return m.Listeners[0]
			}
		}
		t.Fatal("no subnet-a mapping")
		return networkv1.NLBListener{}
	}
	l := listener(compileFor(t, intentLB(nil), ls, tg))
	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 80}}, l.Backends)
	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 80}, {IP: "10.0.1.6", Port: 80}, {IP: "10.0.1.7", Port: 80}}, l.Registered)

	tg.Targets = slices.DeleteFunc(tg.Targets, func(x Target) bool { return x.HealthState == TargetHealthDraining })
	l = listener(compileFor(t, intentLB(nil), ls, tg))
	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 80}, {IP: "10.0.1.7", Port: 80}}, l.Registered)
}

func TestCompileNLBIntent_IsDeterministic(t *testing.T) {
	tg := intentTG(intentTGArn, map[string]string{AttrCrossZone: "true"}, intentTarget("10.0.2.5", 80), intentTarget("10.0.1.5", 80), intentTarget("10.0.1.5", 80))
	a := compileFor(t, intentLB(nil), []*ListenerRecord{intentListener("l2", ProtocolUDP, 53, intentTGArn), intentListener("l1", ProtocolTCP, 443, intentTGArn)}, tg)
	b := compileFor(t, intentLB(nil), []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn), intentListener("l2", ProtocolUDP, 53, intentTGArn)}, tg)
	assert.Equal(t, a, b)
	assert.Equal(t, []string{"sg-1", "sg-2"}, a.SecurityGroupIDs)
	assert.Equal(t, "subnet-a", a.Mappings[0].SubnetID)
	assert.Len(t, a.Mappings[0].Listeners[0].Backends, 2, "duplicate backend is dropped")
}

func TestCompileNLBIntent_BadSubnetCIDRFails(t *testing.T) {
	_, err := compileNLBIntent(intentLB(nil), nil, nil, []nlbSubnet{{ID: "subnet-a", CIDR: "nope", AZ: "az-a"}}, nlbHealthInputs{})
	require.Error(t, err)
}

// --- pass ---

type fakeSubnets struct {
	subnets []*ec2vpc.SubnetRecord
	err     error
	calls   int
}

func (f *fakeSubnets) ListVPCSubnets(context.Context, string, string) ([]*ec2vpc.SubnetRecord, error) {
	f.calls++
	return f.subnets, f.err
}

type intentEnv struct {
	svc     *ELBv2ServiceImpl
	rec     *nlbIntentReconciler
	subnets *fakeSubnets
	lease   error
}

func newIntentEnv(t *testing.T) *intentEnv {
	t.Helper()
	e := &intentEnv{svc: setupTestService(t), subnets: &fakeSubnets{subnets: []*ec2vpc.SubnetRecord{
		{SubnetId: "subnet-a", VpcId: "vpc-1", CidrBlock: "10.0.1.0/24", AvailabilityZone: "az-a"},
		{SubnetId: "subnet-b", VpcId: "vpc-1", CidrBlock: "10.0.2.0/24", AvailabilityZone: "az-b"},
	}}}
	e.rec = &nlbIntentReconciler{svc: e.svc, subnets: e.subnets, confirm: func(context.Context) error { return e.lease }}

	ctx := context.Background()
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, intentLB(nil)))
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, intentTG(intentTGArn, nil, intentTarget("10.0.1.5", 80))))
	require.NoError(t, e.svc.store.PutListener(ctx, intentListener("l1", ProtocolTCP, 443, intentTGArn)))
	return e
}

func (e *intentEnv) stored(t *testing.T) (networkv1.NLBIntent, uint64, []byte) {
	t.Helper()
	entry, err := e.svc.store.intentGet(context.Background(), "lb1")
	require.NoError(t, err)
	in, err := networkv1.DecodeNLBIntent(entry.Value())
	require.NoError(t, err)
	return in, entry.Revision(), entry.Value()
}

func TestNLBIntentPass_GenerationRisesOnlyOnChange(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()

	e.rec.pass(ctx)
	first, rev1, _ := e.stored(t)
	assert.Equal(t, uint64(1), first.Generation)

	e.rec.pass(ctx)
	same, rev2, _ := e.stored(t)
	assert.Equal(t, uint64(1), same.Generation)
	assert.Equal(t, rev1, rev2, "unchanged input writes nothing")

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	e.rec.pass(ctx)
	changed, _, _ := e.stored(t)
	assert.Equal(t, uint64(2), changed.Generation)
	assert.Len(t, backendsOf(t, changed, "subnet-a", "tcp", 443), 2)
}

func TestNLBIntentPass_SubnetLookupFailureKeepsStoredRecord(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.rec.pass(ctx)
	_, rev, raw := e.stored(t)

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	e.subnets.err = errors.New("kv unavailable")
	e.rec.pass(ctx)

	got, gotRev, gotRaw := e.stored(t)
	assert.Equal(t, uint64(1), got.Generation)
	assert.Equal(t, rev, gotRev)
	assert.Equal(t, raw, gotRaw)
}

func TestNLBIntentPass_SkipsWhenLeaseNotConfirmed(t *testing.T) {
	e := newIntentEnv(t)
	e.lease = errors.New("lease lost")
	e.rec.pass(context.Background())

	_, err := e.svc.store.intentGet(context.Background(), "lb1")
	require.Error(t, err, "no intent is written without confirmed leadership")
	assert.Zero(t, e.subnets.calls)
}

func TestNLBIntentPass_IgnoresLoadBalancersWithoutOVNRealization(t *testing.T) {
	e := newIntentEnv(t)
	_, err := e.svc.store.UpdateLoadBalancer(context.Background(), "lb1", func(lb *LoadBalancerRecord) (bool, error) {
		lb.Realization = ""
		return true, nil
	})
	require.NoError(t, err)
	e.rec.pass(context.Background())

	_, err = e.svc.store.intentGet(context.Background(), "lb1")
	require.Error(t, err)
}

func TestNLBIntentPass_ReadsSubnetsOncePerVPC(t *testing.T) {
	e := newIntentEnv(t)
	second := intentLB(nil)
	second.LoadBalancerID, second.LoadBalancerArn = "lb2", intentLBArn+"2"
	require.NoError(t, e.svc.store.PutLoadBalancer(context.Background(), second))
	e.rec.pass(context.Background())
	assert.Equal(t, 1, e.subnets.calls)
}

func TestCompileNLBIntent_CarriesTargetGroupAndStickiness(t *testing.T) {
	const stickyArn = "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:targetgroup/sticky/f00"
	plain := intentTG(intentTGArn, nil, intentTarget("10.0.1.5", 8080))
	sticky := intentTG(stickyArn, map[string]string{AttrStickinessEnabled: "true"}, intentTarget("10.0.1.6", 8080))
	in := compileFor(t, intentLB(map[string]string{AttrCrossZone: "true"}), []*ListenerRecord{
		intentListener("l1", ProtocolTCP, 80, intentTGArn),
		intentListener("l2", ProtocolTCP, 81, stickyArn),
	}, plain, sticky)

	ls := in.Mappings[0].Listeners
	require.Len(t, ls, 2)
	assert.Equal(t, plain.TargetGroupID, ls[0].TargetGroupID)
	assert.Equal(t, networkv1.NLBStickiness{Enabled: false, Type: "source_ip"}, ls[0].Stickiness)
	assert.False(t, ls[0].Stickiness.SourceIP(), "a default group has type source_ip but is not sticky")
	assert.Equal(t, sticky.TargetGroupID, ls[1].TargetGroupID)
	assert.True(t, ls[1].Stickiness.SourceIP())
}

func (e *intentEnv) setState(t *testing.T, state string) {
	t.Helper()
	_, err := e.svc.store.UpdateLoadBalancer(context.Background(), "lb1", func(lb *LoadBalancerRecord) (bool, error) {
		lb.State = state
		lb.DNSName = "nlb-lb1.us-east-1.elb.spx3.net"
		return true, nil
	})
	require.NoError(t, err)
}

func (e *intentEnv) putApplied(t *testing.T, gen uint64) {
	t.Helper()
	kv, err := e.svc.store.js.KeyValue(context.Background(), networkv1.NLBAppliedBucket)
	require.NoError(t, err)
	data, err := json.Marshal(networkv1.NLBApplied{
		FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: "lb1", VpcID: "vpc-1", Generation: gen,
	})
	require.NoError(t, err)
	_, err = kv.Put(context.Background(), "lb1", data)
	require.NoError(t, err)
}

func (e *intentEnv) state(t *testing.T) string {
	t.Helper()
	lb, err := e.svc.store.GetLoadBalancer(context.Background(), "lb1")
	require.NoError(t, err)
	return lb.State
}

func TestNLBIntentPass_ActiveOnlyWhenAppliedEqualsCurrent(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.setState(t, StateProvisioning)

	e.rec.pass(ctx)
	assert.Equal(t, StateProvisioning, e.state(t), "nothing applied yet")

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	e.putApplied(t, 1)
	e.rec.pass(ctx)
	current, _, _ := e.stored(t)
	require.Equal(t, uint64(2), current.Generation)
	assert.Equal(t, StateProvisioning, e.state(t), "applied lags the current generation")

	e.putApplied(t, 2)
	e.rec.pass(ctx)
	assert.Equal(t, StateActive, e.state(t))
}

func TestNLBIntentPass_LaterGenerationDoesNotDemoteActive(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.setState(t, StateProvisioning)
	e.rec.pass(ctx)
	e.putApplied(t, 1)
	e.rec.pass(ctx)
	require.Equal(t, StateActive, e.state(t))

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	e.rec.pass(ctx)

	current, _, _ := e.stored(t)
	assert.Equal(t, uint64(2), current.Generation)
	assert.Equal(t, StateActive, e.state(t))
}

// Verifies: ADR-0020:S10
// The name of an OVN load balancer resolves only while it is active and has a VIP.
func TestADR0020S10_DNSNameResolvesOnlyWhileActive(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.svc.dnsBaseDomain = "spx3.net"
	e.setState(t, StateProvisioning)
	e.rec.pass(ctx)

	// Stored intent with a VIP at generation 1, as the VIP step will write it.
	in, _, _ := e.stored(t)
	in.Mappings[0].PrivateVIP = "10.0.1.10"
	data, err := json.Marshal(in)
	require.NoError(t, err)
	_, err = e.svc.store.intentKV.Put(ctx, "lb1", data)
	require.NoError(t, err)

	vm := newTestLB("vmlb12345678", "vmlb")
	vm.VPCIP = "10.0.0.12"
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, vm))

	names := func() map[string][]string {
		changes, ok := e.svc.DesiredDNSChanges()
		require.True(t, ok)
		got := map[string][]string{}
		for _, c := range changes {
			if c.Action == dns.ActionUpsertSet {
				got[c.Name] = c.Values
			} else {
				got[c.Name] = []string{c.Value}
			}
		}
		return got
	}
	ovnName := "nlb-lb1.us-east-1.elb.spx3.net"

	assert.Equal(t, map[string][]string{vm.DNSName: {"10.0.0.12"}}, names(), "provisioning: no record")

	e.putApplied(t, 1)
	lb, err := e.svc.store.GetLoadBalancer(ctx, "lb1")
	require.NoError(t, err)
	require.NoError(t, e.rec.activate(ctx, lb, 1))
	require.Equal(t, StateActive, e.state(t))
	assert.Equal(t, map[string][]string{vm.DNSName: {"10.0.0.12"}, ovnName: {"10.0.1.10"}}, names(), "active: record with the VIP")

	in.Mappings[0].PrivateVIP = ""
	data, err = json.Marshal(in)
	require.NoError(t, err)
	_, err = e.svc.store.intentKV.Put(ctx, "lb1", data)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{vm.DNSName: {"10.0.0.12"}}, names(), "active with no VIP: no record")
}

// Verifies: ADR-0020:S10
// An internet-facing name resolves to the public VIPs and an internal name to
// the private VIPs. A mapping with no VIP of the scheme adds no address.
func TestADR0020S10_DNSNameResolvesToTheVIPsOfTheScheme(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.svc.dnsBaseDomain = "spx3.net"
	e.setState(t, StateProvisioning)
	e.rec.pass(ctx)

	in, _, _ := e.stored(t)
	require.Len(t, in.Mappings, 2)
	in.Mappings[0].PrivateVIP, in.Mappings[0].PublicVIP = "10.0.1.10", "198.51.100.10"
	in.Mappings[1].PrivateVIP = "10.0.2.10"
	data, err := json.Marshal(in)
	require.NoError(t, err)
	_, err = e.svc.store.intentKV.Put(ctx, "lb1", data)
	require.NoError(t, err)

	e.putApplied(t, 1)
	lb, err := e.svc.store.GetLoadBalancer(ctx, "lb1")
	require.NoError(t, err)
	require.NoError(t, e.rec.activate(ctx, lb, 1))
	require.Equal(t, StateActive, e.state(t))

	values := func(scheme string) []string {
		lb, err := e.svc.store.GetLoadBalancer(ctx, "lb1")
		require.NoError(t, err)
		lb.Scheme = scheme
		require.NoError(t, e.svc.store.PutLoadBalancer(ctx, lb))
		changes, ok := e.svc.DesiredDNSChanges()
		require.True(t, ok)
		require.Len(t, changes, 1)
		assert.Equal(t, dns.ActionUpsertSet, changes[0].Action)
		assert.Equal(t, "nlb-lb1.us-east-1.elb.spx3.net", changes[0].Name)
		return changes[0].Values
	}
	assert.Equal(t, []string{"198.51.100.10"}, values(SchemeInternetFacing), "internet-facing: public VIPs only")
	assert.Equal(t, []string{"10.0.1.10", "10.0.2.10"}, values(SchemeInternal), "internal: private VIPs")
}

type fakeVIPs struct {
	byToken map[string]string
	next    int
	err     error
	calls   []string
	others  []string // lookups and releases
}

func (f *fakeVIPs) ReserveVIP(_ context.Context, subnetID, cidr, token string) (string, error) {
	f.calls = append(f.calls, token+"@"+subnetID+" "+cidr)
	if f.err != nil {
		return "", f.err
	}
	if f.byToken == nil {
		f.byToken = map[string]string{}
	}
	if ip, ok := f.byToken[token]; ok {
		return ip, nil
	}
	f.next++
	prefix := cidr[:len(cidr)-len("0/24")]
	f.byToken[token] = prefix + strconv.Itoa(3+f.next)
	return f.byToken[token], nil
}

func (f *fakeVIPs) LookupVIP(_ context.Context, subnetID, cidr, token string) (string, error) {
	f.others = append(f.others, "LookupVIP "+token+"@"+subnetID)
	return f.byToken[token], f.err
}

func (f *fakeVIPs) ReleaseVIP(_ context.Context, subnetID, ip, token string) error {
	f.others = append(f.others, "ReleaseVIP "+token+"@"+subnetID+" "+ip)
	if f.err == nil && f.byToken[token] == ip {
		delete(f.byToken, token)
	}
	return f.err
}

func (f *fakeVIPs) ReserveVIPAt(_ context.Context, subnetID, cidr, token, requested string) (string, error) {
	f.calls = append(f.calls, token+"@"+subnetID+" "+cidr+" at "+requested)
	if f.err != nil {
		return "", f.err
	}
	if f.byToken == nil {
		f.byToken = map[string]string{}
	}
	f.byToken[token] = requested
	return requested, nil
}

func (f *fakeVIPs) ReserveHealthSource(_ context.Context, subnetID, cidr, token string) (string, error) {
	f.calls = append(f.calls, "health "+token+"@"+subnetID+" "+cidr)
	if f.err != nil {
		return "", f.err
	}
	if f.byToken == nil {
		f.byToken = map[string]string{}
	}
	if ip, ok := f.byToken[token]; ok {
		return ip, nil
	}
	f.next++
	f.byToken[token] = cidr[:len(cidr)-len("0/24")] + strconv.Itoa(100+f.next)
	return f.byToken[token], nil
}

func (f *fakeVIPs) LookupHealthSource(_ context.Context, subnetID, _, token string) (string, error) {
	f.others = append(f.others, "LookupHealthSource "+token+"@"+subnetID)
	return f.byToken[token], f.err
}

func (f *fakeVIPs) ReleaseHealthSource(_ context.Context, subnetID, ip, token string) error {
	f.others = append(f.others, "ReleaseHealthSource "+token+"@"+subnetID+" "+ip)
	if f.err == nil && f.byToken[token] == ip {
		delete(f.byToken, token)
	}
	return f.err
}

func (f *fakeVIPs) ReserveProbeSource(_ context.Context, subnetID, cidr, token string) (string, error) {
	f.calls = append(f.calls, "probe "+token+"@"+subnetID+" "+cidr)
	if f.err != nil {
		return "", f.err
	}
	if f.byToken == nil {
		f.byToken = map[string]string{}
	}
	if ip, ok := f.byToken[token]; ok {
		return ip, nil
	}
	f.next++
	f.byToken[token] = cidr[:len(cidr)-len("0/24")] + strconv.Itoa(200+f.next)
	return f.byToken[token], nil
}

func (f *fakeVIPs) LookupProbeSource(_ context.Context, subnetID, _, token string) (string, error) {
	f.others = append(f.others, "LookupProbeSource "+token+"@"+subnetID)
	return f.byToken[token], f.err
}

func (f *fakeVIPs) ReleaseProbeSource(_ context.Context, subnetID, ip, token string) error {
	f.others = append(f.others, "ReleaseProbeSource "+token+"@"+subnetID+" "+ip)
	if f.err == nil && f.byToken[token] == ip {
		delete(f.byToken, token)
	}
	return f.err
}

// Verifies: ADR-0020:S7
// The intent pass gives each mapping one private address, and a second pass keeps it.
func TestADR0020S7_IntentPassReservesOneVIPPerMapping(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	vips := &fakeVIPs{}
	e.rec.vips = vips

	e.rec.pass(ctx)
	first, rev1, _ := e.stored(t)
	require.Len(t, first.Mappings, 2)
	assert.Equal(t, "10.0.1.4", first.Mappings[0].PrivateVIP)
	assert.Equal(t, "10.0.2.5", first.Mappings[1].PrivateVIP)
	// The fixture gives no health inputs, so its targets go to the prober.
	assert.Equal(t, []string{"lb1/subnet-a@subnet-a 10.0.1.0/24", "lb1/subnet-b@subnet-b 10.0.2.0/24", "probe lb1/subnet-a/probe@subnet-a 10.0.1.0/24"}, vips.calls)

	e.rec.pass(ctx)
	second, rev2, _ := e.stored(t)
	assert.Equal(t, first.Mappings[0].PrivateVIP, second.Mappings[0].PrivateVIP)
	assert.Equal(t, uint64(1), second.Generation)
	assert.Equal(t, rev1, rev2, "same addresses write no new generation")
}

func TestNLBIntentPass_VIPReserveFailureKeepsStoredIntent(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	vips := &fakeVIPs{}
	e.rec.vips = vips
	e.rec.pass(ctx)
	_, rev1, _ := e.stored(t)

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	vips.err = errors.New("ipam down")
	e.rec.pass(ctx)
	kept, rev2, _ := e.stored(t)
	assert.Equal(t, rev1, rev2)
	assert.Equal(t, uint64(1), kept.Generation)
	assert.NotEmpty(t, kept.Mappings[0].PrivateVIP, "the stored address stays")
}

func TestDescribeLoadBalancers_OVNReportsVIPAndDNSName(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.rec.vips = &fakeVIPs{}
	e.rec.pass(ctx)

	rec, err := e.svc.store.GetLoadBalancer(ctx, "lb1")
	require.NoError(t, err)
	rec.DNSName = "nlb-lb1.us-east-1.elb.spx3.net"
	got := e.svc.lbRecordToSDK(ctx, rec)
	assert.Equal(t, rec.DNSName, *got.DNSName)
	addrs := map[string][]string{}
	for _, az := range got.AvailabilityZones {
		for _, a := range az.LoadBalancerAddresses {
			addrs[*az.SubnetId] = append(addrs[*az.SubnetId], *a.PrivateIPv4Address)
		}
	}
	assert.Equal(t, map[string][]string{"subnet-a": {"10.0.1.4"}, "subnet-b": {"10.0.2.5"}}, addrs)

	vm := newTestLB("vmlb12345678", "vmlb")
	vm.AvailZones = rec.AvailZones
	for _, az := range e.svc.lbRecordToSDK(ctx, vm).AvailabilityZones {
		assert.Empty(t, az.LoadBalancerAddresses, "a VM load balancer reports nothing from an intent")
	}
}

type fakeRules struct {
	byGroup map[string][]ec2vpc.SGRule
	egress  map[string][]ec2vpc.SGRule
	err     error
}

func (f *fakeRules) SecurityGroupEgressRules(_ context.Context, _, groupID string) ([]ec2vpc.SGRule, error) {
	return f.egress[groupID], f.err
}

func (f *fakeRules) SecurityGroupIngressRules(_ context.Context, _, groupID string) ([]ec2vpc.SGRule, error) {
	return f.byGroup[groupID], f.err
}

func TestNLBIntentPass_CopiesGroupRulesExpandedAndSorted(t *testing.T) {
	e := newIntentEnv(t)
	e.rec.rules = &fakeRules{byGroup: map[string][]ec2vpc.SGRule{
		"sg-1": {
			{IpProtocol: "tcp", FromPort: 443, ToPort: 443, CidrIp: "10.9.0.0/16", SourceSG: "sg-3"},
			{IpProtocol: "17", FromPort: 53, ToPort: 53, PrefixListId: "pl-63a5400a"},
			{IpProtocol: "tcp", FromPort: 80, ToPort: 80, CidrIpv6: "::/0"},
			{IpProtocol: "icmpv6", FromPort: -1, ToPort: -1, CidrIp: "0.0.0.0/0"},
		},
		"sg-2": {
			{IpProtocol: "-1", CidrIp: "0.0.0.0/0"},
			{IpProtocol: "tcp", FromPort: 443, ToPort: 443, CidrIp: "10.9.0.0/16"},
		},
	}}
	e.rec.pass(context.Background())

	got, _, _ := e.stored(t)
	assert.Equal(t, []networkv1.NLBRule{
		{Protocol: "-1", CIDR: "0.0.0.0/0"},
		{Protocol: "tcp", FromPort: 443, ToPort: 443, SourceSecurityGroupID: "sg-3"},
		{Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "10.9.0.0/16"},
		{Protocol: "udp", FromPort: 53, ToPort: 53, PrefixListID: "pl-63a5400a"},
	}, got.InboundRules, "one rule for each source, sorted, duplicates joined, IPv6 and ICMPv6 left out")
}

func TestNLBIntentPass_RuleChangeRaisesTheGeneration(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	rules := &fakeRules{byGroup: map[string][]ec2vpc.SGRule{"sg-1": {{IpProtocol: "tcp", FromPort: 443, ToPort: 443, CidrIp: "10.9.0.0/16"}}}}
	e.rec.rules = rules

	e.rec.pass(ctx)
	first, rev1, _ := e.stored(t)
	e.rec.pass(ctx)
	_, rev2, _ := e.stored(t)
	assert.Equal(t, rev1, rev2, "the same rules write nothing")

	rules.byGroup["sg-1"] = append(rules.byGroup["sg-1"], ec2vpc.SGRule{IpProtocol: "tcp", FromPort: 443, ToPort: 443, CidrIp: "10.8.0.0/16"})
	e.rec.pass(ctx)
	second, _, _ := e.stored(t)
	assert.Equal(t, first.Generation+1, second.Generation)
	assert.Len(t, second.InboundRules, 2)

	rules.byGroup["sg-1"] = nil
	e.rec.pass(ctx)
	third, _, _ := e.stored(t)
	assert.Equal(t, second.Generation+1, third.Generation)
	assert.Empty(t, third.InboundRules)
}

func TestNLBIntentPass_RuleReadFailureKeepsStoredIntent(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	rules := &fakeRules{}
	e.rec.rules = rules
	e.rec.pass(ctx)
	_, rev, raw := e.stored(t)

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	rules.err = errors.New("kv unavailable")
	e.rec.pass(ctx)

	got, gotRev, gotRaw := e.stored(t)
	assert.Equal(t, uint64(1), got.Generation)
	assert.Equal(t, rev, gotRev)
	assert.Equal(t, raw, gotRaw)
}
