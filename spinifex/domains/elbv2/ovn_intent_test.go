package elbv2

import (
	"context"
	"errors"
	"testing"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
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
	out, err := compileNLBIntent(lb, ls, byArn, intentSubnets)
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

	assert.Equal(t, []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 80}, {IP: "10.0.1.7", Port: 80}}, backendsOf(t, in, "subnet-a", "tcp", 443))
	for _, m := range in.Mappings {
		assert.Len(t, m.Listeners, 1, "TLS listener and the unattached group add nothing")
	}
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
	_, err := compileNLBIntent(intentLB(nil), nil, nil, []nlbSubnet{{ID: "subnet-a", CIDR: "nope", AZ: "az-a"}})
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
