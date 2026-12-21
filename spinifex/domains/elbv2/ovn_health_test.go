package elbv2

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const intentTG2Arn = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":targetgroup/tg-two/tg2"

func healthTG(mutate func(*TargetGroupRecord), targets ...Target) *TargetGroupRecord {
	tg := intentTG(intentTGArn, nil, targets...)
	if mutate != nil {
		mutate(tg)
	}
	return tg
}

func compileHealth(t *testing.T, lb *LoadBalancerRecord, tg *TargetGroupRecord, in nlbHealthInputs) []networkv1.NLBHealthTarget {
	t.Helper()
	out, err := compileNLBIntent(lb, []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn)},
		map[string]*TargetGroupRecord{tg.TargetGroupArn: tg}, intentSubnets, in)
	require.NoError(t, err)
	return out.HealthTargets
}

func noGroupsLB() *LoadBalancerRecord {
	lb := intentLB(nil)
	lb.SecurityGroups = nil
	return lb
}

func TestNLBHealthCompile_NativeOrProber(t *testing.T) {
	allowAll := []ec2vpc.SGRule{{IpProtocol: "-1", CidrIp: "0.0.0.0/0"}}
	cases := []struct {
		name   string
		lb     *LoadBalancerRecord
		mutate func(*TargetGroupRecord)
		in     nlbHealthInputs
		target Target
		want   networkv1.NLBHealthTarget
	}{
		{
			name: "tcp traffic-port with no groups is native at the target port", lb: noGroupsLB(),
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a"},
		},
		{
			name: "traffic-port falls back to the group port", lb: noGroupsLB(),
			target: intentTarget("10.0.1.5", 0),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 80, SubnetID: "subnet-a"},
		},
		{
			name: "explicit port wins over the target port", lb: noGroupsLB(),
			mutate: func(tg *TargetGroupRecord) { tg.HealthCheck.Port = "9000" },
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 9000, SubnetID: "subnet-a"},
		},
		{
			name: "unparsable port goes to the prober", lb: noGroupsLB(),
			mutate: func(tg *TargetGroupRecord) { tg.HealthCheck.Port = "http" },
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "http check goes to the prober", lb: noGroupsLB(),
			mutate: func(tg *TargetGroupRecord) { tg.HealthCheck.Protocol = ProtocolHTTP },
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "disabled check goes to the prober", lb: noGroupsLB(),
			mutate: func(tg *TargetGroupRecord) { tg.HealthCheck.Enabled = false },
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "target outside the VPC goes to the prober", lb: noGroupsLB(),
			target: intentTarget("192.0.2.9", 80),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "192.0.2.9", Port: 80, Prober: true},
		},
		{
			name: "shared endpoint goes to the prober", lb: noGroupsLB(),
			in:     nlbHealthInputs{conflicts: healthConflicts{{vpcID: "vpc-1", ip: "10.0.1.5", port: 8443}: true}},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "groups with no egress rule go to the prober", lb: intentLB(nil),
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "egress for another port goes to the prober", lb: intentLB(nil),
			in:     nlbHealthInputs{egress: []ec2vpc.SGRule{{IpProtocol: "tcp", FromPort: 443, ToPort: 443, CidrIp: "10.0.0.0/8"}}},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "egress for another range goes to the prober", lb: intentLB(nil),
			in:     nlbHealthInputs{egress: []ec2vpc.SGRule{{IpProtocol: "tcp", FromPort: 8443, ToPort: 8443, CidrIp: "10.9.0.0/16"}}},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "egress to a security group does not count", lb: intentLB(nil),
			in:     nlbHealthInputs{egress: []ec2vpc.SGRule{{IpProtocol: "-1", SourceSG: "sg-9"}, {IpProtocol: "tcp", FromPort: 0, ToPort: 65535, PrefixListId: "pl-63a5400a"}}},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "udp egress does not count", lb: intentLB(nil),
			in:     nlbHealthInputs{egress: []ec2vpc.SGRule{{IpProtocol: "udp", FromPort: 0, ToPort: 65535, CidrIp: "0.0.0.0/0"}}},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a", Prober: true},
		},
		{
			name: "allow-all egress is native", lb: intentLB(nil),
			in:     nlbHealthInputs{egress: allowAll},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a"},
		},
		{
			name: "tcp egress that covers the port is native", lb: intentLB(nil),
			in:     nlbHealthInputs{egress: []ec2vpc.SGRule{{IpProtocol: "6", FromPort: 8000, ToPort: 9000, CidrIp: "10.0.1.0/24"}}},
			target: intentTarget("10.0.1.5", 8443),
			want:   networkv1.NLBHealthTarget{TargetGroupID: "Arn", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tg := healthTG(c.mutate, c.target)
			c.want.TargetGroupID = tg.TargetGroupID
			assert.Equal(t, []networkv1.NLBHealthTarget{c.want}, compileHealth(t, c.lb, tg, c.in))
		})
	}
}

func TestNLBHealthCompile_SkipsDrainingAndUnusedGroups(t *testing.T) {
	draining := intentTarget("10.0.1.6", 80)
	draining.HealthState = TargetHealthDraining
	tg := healthTG(nil, intentTarget("10.0.1.5", 80), draining, Target{Id: "i-1", Port: 80})
	got := compileHealth(t, noGroupsLB(), tg, nlbHealthInputs{})
	require.Len(t, got, 1)
	assert.Equal(t, "10.0.1.5", got[0].IP)

	out, err := compileNLBIntent(noGroupsLB(), []*ListenerRecord{intentListener("l1", ProtocolTLS, 443, intentTGArn)},
		map[string]*TargetGroupRecord{tg.TargetGroupArn: tg}, intentSubnets, nlbHealthInputs{})
	require.NoError(t, err)
	assert.Empty(t, out.HealthTargets, "a group behind no compiled listener has no health targets")
}

func TestNLBHealthCompile_NoTargetsEncodesWithoutHealthKeys(t *testing.T) {
	out := compileFor(t, intentLB(nil), nil)
	assert.Empty(t, out.HealthTargets)
	assert.Empty(t, out.HealthSources)
}

// addSecondNLB stores a second OVN load balancer whose group shares the target.
func (e *intentEnv) addSecondNLB(t *testing.T, mutate func(*TargetGroupRecord)) {
	t.Helper()
	ctx := context.Background()
	lb := intentLB(nil)
	lb.SecurityGroups = nil
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, lb))
	lb2 := *lb
	lb2.LoadBalancerArn = intentLBArn + "2"
	lb2.LoadBalancerID = "lb2"
	lb2.Name = "nlb2"
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, &lb2))
	tg2 := intentTG(intentTG2Arn, nil, intentTarget("10.0.1.5", 80))
	mutate(tg2)
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, tg2))
	l2 := intentListener("l2", ProtocolTCP, 443, intentTG2Arn)
	l2.LoadBalancerArn = lb2.LoadBalancerArn
	l2.ListenerArn = lb2.LoadBalancerArn + "/l2"
	require.NoError(t, e.svc.store.PutListener(ctx, l2))
}

func (e *intentEnv) storedFor(t *testing.T, lbID string) networkv1.NLBIntent {
	t.Helper()
	entry, err := e.svc.store.intentGet(context.Background(), lbID)
	require.NoError(t, err)
	in, err := networkv1.DecodeNLBIntent(entry.Value())
	require.NoError(t, err)
	return in
}

func TestNLBHealthPass_EndpointSharedByDifferentSettingsGoesToTheProber(t *testing.T) {
	e := newIntentEnv(t)
	e.addSecondNLB(t, func(tg *TargetGroupRecord) { tg.HealthCheck.UnhealthyThreshold = 5 })
	e.rec.pass(context.Background())

	for _, id := range []string{"lb1", "lb2"} {
		got := e.storedFor(t, id)
		require.Len(t, got.HealthTargets, 1, id)
		assert.True(t, got.HealthTargets[0].Prober, id)
		assert.Empty(t, got.HealthSources, "%s: a prober target needs no health source", id)
	}
}

func TestNLBHealthPass_EndpointSharedByTwoNLBsGoesToTheProberEvenWithEqualSettings(t *testing.T) {
	e := newIntentEnv(t)
	e.addSecondNLB(t, func(*TargetGroupRecord) {})
	e.rec.vips = &fakeVIPs{}
	e.rec.pass(context.Background())

	for _, id := range []string{"lb1", "lb2"} {
		got := e.storedFor(t, id)
		require.Len(t, got.HealthTargets, 1, id)
		assert.True(t, got.HealthTargets[0].Prober, id)
		assert.Empty(t, got.HealthSources, id)
	}
}

func TestNLBHealthPass_SameNLBWithTwoListenersIsNotAConflict(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	lb := noGroupsLB()
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, lb))
	require.NoError(t, e.svc.store.PutListener(ctx, intentListener("l9", ProtocolTCP, 8080, intentTGArn)))
	e.rec.vips = &fakeVIPs{}
	e.rec.pass(ctx)

	got := e.storedFor(t, "lb1")
	require.Len(t, got.HealthTargets, 1)
	assert.False(t, got.HealthTargets[0].Prober)
}

func TestNLBHealthPass_EgressRulesDecideAndAReadFailureKeepsTheIntent(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	e.rec.vips = &fakeVIPs{}
	rules := &fakeRules{egress: map[string][]ec2vpc.SGRule{
		"sg-1": {{IpProtocol: "tcp", FromPort: 22, ToPort: 22, CidrIp: "0.0.0.0/0"}},
		"sg-2": {{IpProtocol: "tcp", FromPort: 80, ToPort: 80, CidrIp: "10.0.1.0/24"}},
	}}
	e.rec.rules = rules
	e.rec.pass(ctx)
	got, rev1, _ := e.stored(t)
	require.Len(t, got.HealthTargets, 1)
	assert.False(t, got.HealthTargets[0].Prober)

	rules.egress["sg-2"] = nil
	e.rec.pass(ctx)
	got, rev2, _ := e.stored(t)
	assert.True(t, got.HealthTargets[0].Prober)
	assert.Greater(t, rev2, rev1)

	rules.egress["sg-2"] = []ec2vpc.SGRule{{IpProtocol: "-1", CidrIp: "0.0.0.0/0"}}
	rules.err = errors.New("kv down")
	e.rec.pass(ctx)
	_, rev3, _ := e.stored(t)
	assert.Equal(t, rev2, rev3, "a failed read keeps the stored intent")
}

// fullProbeVIPs reports a full subnet for every probe reserve while full is
// set, and probeErr while that is set.
type fullProbeVIPs struct {
	*fakeVIPs

	full     bool
	probeErr error
}

func (f *fullProbeVIPs) ReserveProbeSource(ctx context.Context, subnetID, cidr, token string) (string, error) {
	if f.full {
		return "", fmt.Errorf("subnet %s exhausted, %w", cidr, ec2vpc.ErrSubnetExhausted)
	}
	if f.probeErr != nil {
		return "", f.probeErr
	}
	return f.fakeVIPs.ReserveProbeSource(ctx, subnetID, cidr, token)
}

func TestNLBHealthPass_RevokedEgressDropsTheNativeMonitorWhenTheSubnetIsFull(t *testing.T) {
	e := newIntentEnv(t)
	ctx := context.Background()
	vips := &fullProbeVIPs{fakeVIPs: &fakeVIPs{}}
	e.rec.vips = vips
	rules := &fakeRules{egress: map[string][]ec2vpc.SGRule{
		"sg-2": {{IpProtocol: "tcp", FromPort: 80, ToPort: 80, CidrIp: "10.0.1.0/24"}},
	}}
	e.rec.rules = rules
	e.rec.pass(ctx)
	got, _, _ := e.stored(t)
	require.Len(t, got.HealthTargets, 1)
	require.False(t, got.HealthTargets[0].Prober)
	require.Len(t, got.HealthSources, 1)
	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets[0].HealthState = TargetHealthHealthy
		return true, nil
	})
	require.NoError(t, err)

	rules.egress["sg-2"] = nil
	vips.full = true
	e.rec.pass(ctx)
	got, _, _ = e.stored(t)
	assert.True(t, got.HealthTargets[0].Prober, "the native monitor leaves the intent")
	assert.Empty(t, got.HealthSources)
	assert.Empty(t, got.ProbeSources, "no probe port while the subnet is full")
	tg, err := e.svc.store.GetTargetGroup(ctx, "tg1")
	require.NoError(t, err)
	assert.Equal(t, TargetHealthHealthy, tg.Targets[0].HealthState, "an unchecked target keeps its last state")

	vips.full = false
	e.rec.pass(ctx)
	got, rev, _ := e.stored(t)
	require.Len(t, got.ProbeSources, 1, "the next pass reserves the probe source")
	assert.Equal(t, "subnet-a", got.ProbeSources[0].SubnetID)

	_, err = e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	vips.probeErr = errors.New("kv down")
	e.rec.pass(ctx)
	kept, rev2, _ := e.stored(t)
	assert.Equal(t, rev, rev2, "a transient reserve error keeps the stored intent")
	assert.Equal(t, got.ProbeSources, kept.ProbeSources, "the working probe source stays")
}

func TestNLBHealthPass_IndexFailureWritesNothing(t *testing.T) {
	e := newIntentEnv(t)
	e.rec.vips = &fakeVIPs{}
	e.rec.pass(context.Background())
	_, rev1, _ := e.stored(t)

	_, err := e.svc.store.UpdateTargetGroup(context.Background(), "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets = append(tg.Targets, intentTarget("10.0.1.8", 80))
		return true, nil
	})
	require.NoError(t, err)
	e.subnets.err = errors.New("subnet service down")
	e.rec.pass(context.Background())
	_, rev2, _ := e.stored(t)
	assert.Equal(t, rev1, rev2)
}

// Verifies: ADR-0020:S9
// The health check source is an address the load balancer owns, never its VIP.
func TestADR0020S9_HealthCheckUsesTheOwnedSourceNotTheVIP(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec := e.record(t, e.create(t, ovnInput("health-src", e.subnetA)))
	cidr := e.cidr(t, e.subnetA)
	require.True(t, strings.HasSuffix(cidr, "0/24"))
	ip := strings.TrimSuffix(cidr, "0/24") + "50"
	tg := intentTG(intentTGArn, nil, intentTarget(ip, 80))
	tg.VpcId = e.vpcID
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, tg))
	l := intentListener("l1", ProtocolTCP, 443, intentTGArn)
	l.LoadBalancerArn = rec.LoadBalancerArn
	require.NoError(t, e.svc.store.PutListener(ctx, l))
	e.pass(t)

	got, ok := e.intent(t, rec.LoadBalancerID)
	require.True(t, ok)
	require.Len(t, got.Mappings, 1)
	require.Len(t, got.HealthSources, 1)
	src := got.HealthSources[0]
	assert.Equal(t, e.subnetA, src.SubnetID)
	assert.NotEqual(t, got.Mappings[0].PrivateVIP, src.IP, "the source is not the VIP of the same subnet")
	held, err := e.vpcSvc.LookupHealthSource(ctx, e.subnetA, cidr, nlbHealthToken(rec.LoadBalancerID, e.subnetA))
	require.NoError(t, err)
	assert.Equal(t, held, src.IP)
	require.Len(t, got.HealthTargets, 1)
	assert.False(t, got.HealthTargets[0].Prober)

	e.pass(t)
	again, _ := e.intent(t, rec.LoadBalancerID)
	assert.Equal(t, got.Generation, again.Generation, "a second pass keeps the same source and writes nothing")
}

func TestNLBHealthDelete_ReleasesTheSourceAfterAbsence(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec, _ := e.createdWithVIP(t, "health-del")
	id := rec.LoadBalancerID
	cidr := e.cidr(t, e.subnetA)
	token := nlbHealthToken(id, e.subnetA)
	_, err := e.vpcSvc.ReserveHealthSource(ctx, e.subnetA, cidr, token)
	require.NoError(t, err, "a reservation that no stored intent names")

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, ok := e.intent(t, id)
	require.True(t, ok)
	assert.Empty(t, del.HealthSources)
	assert.Empty(t, del.HealthTargets)
	held, err := e.vpcSvc.LookupHealthSource(ctx, e.subnetA, cidr, token)
	require.NoError(t, err)
	assert.NotEmpty(t, held, "the source stays until absence is recorded")

	e.putApplied(t, id, del.Generation, true)
	e.pass(t)
	held, err = e.vpcSvc.LookupHealthSource(ctx, e.subnetA, cidr, token)
	require.NoError(t, err)
	assert.Empty(t, held)
	assert.True(t, e.recordGone(t, id))
}

// Verifies: ADR-0020:S9
// An HTTP check goes to the prober, which gets an owned probe address in the
// target subnet, and the intent carries the NLB default success codes.
func TestADR0020S9_HTTPCheckReservesAProbeSourceInTheTargetSubnet(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec := e.record(t, e.create(t, ovnInput("probe-src", e.subnetA)))
	cidr := e.cidr(t, e.subnetA)
	ip := strings.TrimSuffix(cidr, "0/24") + "50"
	tg := intentTG(intentTGArn, nil, intentTarget(ip, 80))
	tg.VpcId = e.vpcID
	tg.HealthCheck.Protocol, tg.HealthCheck.Path, tg.HealthCheck.Matcher = ProtocolHTTP, "/healthz", ""
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, tg))
	l := intentListener("l1", ProtocolTCP, 443, intentTGArn)
	l.LoadBalancerArn = rec.LoadBalancerArn
	require.NoError(t, e.svc.store.PutListener(ctx, l))
	e.pass(t)

	got, ok := e.intent(t, rec.LoadBalancerID)
	require.True(t, ok)
	require.Len(t, got.HealthTargets, 1)
	assert.True(t, got.HealthTargets[0].Prober)
	assert.Empty(t, got.HealthSources, "a prober target needs no native source")
	require.Len(t, got.ProbeSources, 1)
	probe := got.ProbeSources[0]
	assert.Equal(t, e.subnetA, probe.SubnetID)
	assert.NotEqual(t, got.Mappings[0].PrivateVIP, probe.IP)
	held, err := e.vpcSvc.LookupProbeSource(ctx, e.subnetA, cidr, nlbProbeToken(rec.LoadBalancerID, e.subnetA))
	require.NoError(t, err)
	assert.Equal(t, held, probe.IP)
	hc := got.Mappings[0].Listeners[0].HealthCheck
	assert.Equal(t, "/healthz", hc.Path)
	assert.Equal(t, "200-399", hc.Matcher)

	e.pass(t)
	again, _ := e.intent(t, rec.LoadBalancerID)
	assert.Equal(t, got.Generation, again.Generation, "a second pass keeps the same probe source")
}

func TestNLBHealthDelete_ReleasesTheProbeSourceAfterAbsence(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec, _ := e.createdWithVIP(t, "probe-del")
	id := rec.LoadBalancerID
	cidr := e.cidr(t, e.subnetA)
	token := nlbProbeToken(id, e.subnetA)
	_, err := e.vpcSvc.ReserveProbeSource(ctx, e.subnetA, cidr, token)
	require.NoError(t, err, "a reservation that no stored intent names")

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, ok := e.intent(t, id)
	require.True(t, ok)
	assert.Empty(t, del.ProbeSources)
	held, err := e.vpcSvc.LookupProbeSource(ctx, e.subnetA, cidr, token)
	require.NoError(t, err)
	assert.NotEmpty(t, held, "the probe source stays until absence is recorded")

	e.putApplied(t, id, del.Generation, true)
	e.pass(t)
	held, err = e.vpcSvc.LookupProbeSource(ctx, e.subnetA, cidr, token)
	require.NoError(t, err)
	assert.Empty(t, held)
	assert.True(t, e.recordGone(t, id))
}

func TestNLBHealthMatcher(t *testing.T) {
	for _, tc := range []struct {
		hc   HealthCheckConfig
		want string
	}{
		{HealthCheckConfig{Protocol: ProtocolHTTP}, "200-399"},
		{HealthCheckConfig{Protocol: ProtocolHTTPS, Matcher: "200,204"}, "200,204"},
		{HealthCheckConfig{Protocol: ProtocolTCP, Matcher: "200"}, ""},
	} {
		assert.Equal(t, tc.want, nlbHealthMatcher(tc.hc), tc.hc.Protocol)
	}
}
