package elbv2

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var statusEpoch = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func initialTarget(ip string) Target {
	return Target{Id: ip, Port: 80, PrivateIP: ip, HealthState: TargetHealthInitial, HealthDesc: "Target registration is in progress"}
}

// newStatusEnv builds one OVN load balancer with no security groups, so every
// TCP target is checked by OVN, and one target group with the given targets.
func newStatusEnv(t *testing.T, targets ...Target) *intentEnv {
	t.Helper()
	e := newIntentEnv(t)
	ctx := context.Background()
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, noGroupsLB()))
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, intentTG(intentTGArn, map[string]string{AttrCrossZone: "true"}, targets...)))
	return e
}

func (e *intentEnv) putStatus(t *testing.T, at time.Time, statuses map[string]string) {
	t.Helper()
	rec := networkv1.NLBHealth{
		FormatVersion: networkv1.NLBHealthFormatVersion, LoadBalancerID: "lb1", VpcID: "vpc-1",
		Generation: uint64(at.Unix()), Targets: []networkv1.NLBTargetStatus{},
	}
	for ip, st := range statuses {
		rec.Targets = append(rec.Targets, networkv1.NLBTargetStatus{TargetGroupID: "tg1", IP: ip, Port: 80, Status: st, ObservedAt: at})
	}
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	_, err = e.svc.store.healthKV.Put(context.Background(), "lb1", data)
	require.NoError(t, err)
}

func (e *intentEnv) states(t *testing.T) map[string]string {
	t.Helper()
	out, err := e.svc.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(intentTGArn)}, testAccountID)
	require.NoError(t, err)
	got := map[string]string{}
	for _, d := range out.TargetHealthDescriptions {
		got[aws.StringValue(d.Target.Id)] = aws.StringValue(d.TargetHealth.State)
	}
	return got
}

func (e *intentEnv) backends(t *testing.T, port int) []string {
	t.Helper()
	in, _, _ := e.stored(t)
	var ips []string
	for _, b := range backendsOf(t, in, "subnet-a", "tcp", port) {
		ips = append(ips, b.IP)
	}
	return ips
}

// Verifies: ADR-0020:S9
// The OVN status of a target sets what DescribeTargetHealth reports, and an unhealthy target leaves the serving rows.
func TestADR0020S9_ServiceMonitorStatusDrivesDescribeTargetHealth(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"), initialTarget("10.0.1.7"))
	e.putStatus(t, statusEpoch, map[string]string{
		"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetUnknown,
	})
	e.rec.pass(context.Background())

	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthHealthy, "10.0.1.6": TargetHealthUnhealthy, "10.0.1.7": TargetHealthInitial}, e.states(t))
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 443))
}

// Verifies: ADR-0020:S9
// A group with no healthy target serves all its registered targets.
func TestADR0020S9_NoHealthyTargetFailsOpen(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"), initialTarget("10.0.1.7"))
	e.putStatus(t, statusEpoch, map[string]string{
		"10.0.1.5": networkv1.NLBTargetOffline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetOffline,
	})
	e.rec.pass(context.Background())

	for _, s := range e.states(t) {
		assert.Equal(t, TargetHealthUnhealthy, s)
	}
	assert.Equal(t, []string{"10.0.1.5", "10.0.1.6", "10.0.1.7"}, e.backends(t, 443))
}

// Verifies: ADR-0020:S9
// With cross-zone off, each zone fails open on its own targets; with it on, the group decides.
func TestADR0020S9_NoHealthyTargetInZoneFailsOpenInThatZone(t *testing.T) {
	unhealthy := func(ip string) Target {
		tg := intentTarget(ip, 80)
		tg.HealthState = TargetHealthUnhealthy
		return tg
	}
	targets := []Target{intentTarget("10.0.1.5", 80), unhealthy("10.0.1.6"), unhealthy("10.0.2.5"), unhealthy("10.0.2.6")}
	ls := []*ListenerRecord{intentListener("l1", ProtocolTCP, 443, intentTGArn)}
	ips := func(bs []networkv1.NLBBackend) []string {
		var out []string
		for _, b := range bs {
			out = append(out, b.IP)
		}
		return out
	}

	off := compileFor(t, noGroupsLB(), ls, intentTG(intentTGArn, nil, targets...))
	assert.Equal(t, []string{"10.0.1.5"}, ips(backendsOf(t, off, "subnet-a", "tcp", 443)))
	assert.Equal(t, []string{"10.0.2.5", "10.0.2.6"}, ips(backendsOf(t, off, "subnet-b", "tcp", 443)))

	on := compileFor(t, noGroupsLB(), ls, intentTG(intentTGArn, map[string]string{AttrCrossZone: "true"}, targets...))
	assert.Equal(t, []string{"10.0.1.5"}, ips(backendsOf(t, on, "subnet-a", "tcp", 443)))
	assert.Equal(t, []string{"10.0.1.5"}, ips(backendsOf(t, on, "subnet-b", "tcp", 443)))
}

// Verifies: ADR-0020:S9
// Health lives on the target group, so a listener change does not send a target back to initial.
func TestADR0020S9_ListenerChangeKeepsTargetHealth(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline})
	e.rec.pass(ctx)
	want := map[string]string{"10.0.1.5": TargetHealthHealthy, "10.0.1.6": TargetHealthUnhealthy}
	require.Equal(t, want, e.states(t))

	require.NoError(t, e.svc.store.PutListener(ctx, intentListener("l1", ProtocolTCP, 8443, intentTGArn)))
	e.rec.pass(ctx)
	assert.Equal(t, want, e.states(t), "a changed listener port")
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 8443))

	require.NoError(t, e.svc.store.PutListener(ctx, intentListener("l2", ProtocolTCP, 9443, intentTGArn)))
	e.rec.pass(ctx)
	assert.Equal(t, want, e.states(t), "a second listener on the group")
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 8443))
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 9443))
}

func TestNLBTargetHealth_UnknownAndMissingStatusKeepLastKnownState(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline})
	e.rec.pass(ctx)
	want := map[string]string{"10.0.1.5": TargetHealthHealthy, "10.0.1.6": TargetHealthUnhealthy}
	require.Equal(t, want, e.states(t))

	e.putStatus(t, statusEpoch.Add(time.Minute), map[string]string{"10.0.1.5": networkv1.NLBTargetUnknown, "10.0.1.6": networkv1.NLBTargetUnknown})
	e.rec.pass(ctx)
	assert.Equal(t, want, e.states(t), "unknown keeps the state")

	require.NoError(t, e.svc.store.healthKV.Delete(ctx, "lb1"))
	e.rec.pass(ctx)
	assert.Equal(t, want, e.states(t), "a missing record keeps the state")
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 443))
}

func TestNLBTargetHealth_NoStatusStaysInitialAndServed(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"))
	e.rec.pass(context.Background())

	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthInitial, "10.0.1.6": TargetHealthInitial}, e.states(t))
	assert.Equal(t, []string{"10.0.1.5", "10.0.1.6"}, e.backends(t, 443))
}

func TestNLBTargetHealth_RecordOfAnotherVPCIsIgnored(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"))
	rec := networkv1.NLBHealth{
		FormatVersion: networkv1.NLBHealthFormatVersion, LoadBalancerID: "lb1", VpcID: "vpc-other",
		Targets: []networkv1.NLBTargetStatus{{TargetGroupID: "tg1", IP: "10.0.1.5", Port: 80, Status: networkv1.NLBTargetOffline, ObservedAt: statusEpoch}},
	}
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	_, err = e.svc.store.healthKV.Put(context.Background(), "lb1", data)
	require.NoError(t, err)
	e.rec.pass(context.Background())

	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthInitial}, e.states(t))
}

func TestNLBTargetHealth_UndecodableRecordIsIgnored(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"))
	_, err := e.svc.store.healthKV.Put(context.Background(), "lb1", []byte("{not json"))
	require.NoError(t, err)
	e.rec.pass(context.Background())

	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthInitial}, e.states(t))
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 443))
}

func TestNLBTargetHealth_GenerationFollowsTheEligibleSetOnly(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"), initialTarget("10.0.1.7"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{
		"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetUnknown,
	})
	e.rec.pass(ctx)
	first, rev1, _ := e.stored(t)

	e.putStatus(t, statusEpoch.Add(time.Hour), map[string]string{
		"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetUnknown,
	})
	e.rec.pass(ctx)
	same, rev2, _ := e.stored(t)
	assert.Equal(t, first.Generation, same.Generation, "only the observation time changed")
	assert.Equal(t, rev1, rev2)

	e.putStatus(t, statusEpoch.Add(2*time.Hour), map[string]string{
		"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetOffline,
	})
	e.rec.pass(ctx)
	require.Equal(t, TargetHealthUnhealthy, e.states(t)["10.0.1.7"])
	still, rev3, _ := e.stored(t)
	assert.Equal(t, first.Generation, still.Generation, "a state changed but the eligible set did not")
	assert.Equal(t, rev1, rev3)

	e.putStatus(t, statusEpoch.Add(3*time.Hour), map[string]string{
		"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline, "10.0.1.7": networkv1.NLBTargetOnline,
	})
	e.rec.pass(ctx)
	grown, _, _ := e.stored(t)
	assert.Equal(t, first.Generation+1, grown.Generation, "the eligible set changed")
	assert.Equal(t, []string{"10.0.1.5", "10.0.1.7"}, e.backends(t, 443))
}

// Verifies: ADR-0020:S9
// The prober status of an HTTP-checked target sets what DescribeTargetHealth
// reports, and an unhealthy target leaves the serving rows.
func TestADR0020S9_ProberStatusDrivesDescribeTargetHealth(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"), initialTarget("10.0.1.6"), initialTarget("10.0.1.7"))
	ctx := context.Background()
	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.HealthCheck.Protocol = ProtocolHTTP
		return true, nil
	})
	require.NoError(t, err)
	e.putStatus(t, statusEpoch, map[string]string{
		"10.0.1.5": networkv1.NLBTargetOffline, "10.0.1.6": networkv1.NLBTargetOnline, "10.0.1.7": networkv1.NLBTargetUnknown,
	})
	e.rec.pass(ctx)

	in, _, _ := e.stored(t)
	require.Len(t, in.HealthTargets, 3)
	for _, ht := range in.HealthTargets {
		require.True(t, ht.Prober)
	}
	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthUnhealthy, "10.0.1.6": TargetHealthHealthy, "10.0.1.7": TargetHealthInitial}, e.states(t))
	assert.Equal(t, []string{"10.0.1.6"}, e.backends(t, 443))
}

func TestNLBTargetHealth_DrainingTargetIsNeverChanged(t *testing.T) {
	draining := initialTarget("10.0.1.6")
	draining.HealthState, draining.DeregisteredAt = TargetHealthDraining, time.Now().UTC()
	e := newStatusEnv(t, initialTarget("10.0.1.5"), draining)
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOnline})
	e.rec.pass(context.Background())

	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthHealthy, "10.0.1.6": TargetHealthDraining}, e.states(t))
	assert.Equal(t, []string{"10.0.1.5"}, e.backends(t, 443))
}

// A status seen before the target registered again does not describe the new registration.
func TestNLBTargetHealth_ReRegisteredTargetStartsAtInitial(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"))
	ctx := context.Background()
	e.putStatus(t, statusEpoch, map[string]string{"10.0.1.5": networkv1.NLBTargetOnline})
	e.rec.pass(ctx)
	require.Equal(t, TargetHealthHealthy, e.states(t)["10.0.1.5"])

	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets[0] = initialTarget("10.0.1.5")
		tg.Targets[0].RegisteredAt = statusEpoch.Add(time.Hour)
		return true, nil
	})
	require.NoError(t, err)
	e.rec.pass(ctx)
	assert.Equal(t, TargetHealthInitial, e.states(t)["10.0.1.5"], "the old record is not applied")

	e.putStatus(t, statusEpoch.Add(2*time.Hour), map[string]string{"10.0.1.5": networkv1.NLBTargetOnline})
	e.rec.pass(ctx)
	assert.Equal(t, TargetHealthHealthy, e.states(t)["10.0.1.5"])
}

// Verifies: ADR-0020:S9
// An OVN status of a new registration applies only after the threshold of
// checks fits since the registration: the healthy count for online, the
// unhealthy count for offline. Until then the target stays initial.
func TestADR0020S9_OVNStatusWaitsForAThresholdOfChecksAfterRegistration(t *testing.T) {
	reg := statusEpoch.Add(time.Hour)
	registered := func(ip string) Target {
		tt := initialTarget(ip)
		tt.RegisteredAt = reg
		return tt
	}
	e := newStatusEnv(t, registered("10.0.1.5"), registered("10.0.1.6"))
	ctx := context.Background()
	now := reg
	e.svc.clock = func() time.Time { return now }
	hc := DefaultNLBHealthCheck()
	interval := time.Duration(hc.IntervalSeconds) * time.Second
	healthyWindow := time.Duration(hc.HealthyThreshold) * interval
	unhealthyWindow := time.Duration(hc.UnhealthyThreshold) * interval
	e.putStatus(t, reg.Add(time.Second), map[string]string{"10.0.1.5": networkv1.NLBTargetOnline, "10.0.1.6": networkv1.NLBTargetOffline})

	require.Less(t, unhealthyWindow, healthyWindow)

	now = reg.Add(unhealthyWindow - time.Second)
	e.rec.pass(ctx)
	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthInitial, "10.0.1.6": TargetHealthInitial}, e.states(t))

	now = reg.Add(unhealthyWindow)
	e.rec.pass(ctx)
	assert.Equal(t, map[string]string{"10.0.1.5": TargetHealthInitial, "10.0.1.6": TargetHealthUnhealthy}, e.states(t),
		"offline applies after the unhealthy threshold of intervals; online still waits")

	now = reg.Add(healthyWindow - time.Second)
	e.rec.pass(ctx)
	assert.Equal(t, TargetHealthInitial, e.states(t)["10.0.1.5"])
	now = reg.Add(healthyWindow)
	e.rec.pass(ctx)
	assert.Equal(t, TargetHealthHealthy, e.states(t)["10.0.1.5"], "online applies after the healthy threshold of intervals")
}

func TestRegisterTargets_StampsRegistrationTimeOfNewTargetsOnly(t *testing.T) {
	e := newStatusEnv(t)
	ctx := context.Background()
	_, err := e.svc.store.UpdateTargetGroup(ctx, "tg1", func(tg *TargetGroupRecord) (bool, error) {
		tg.TargetType = TargetTypeIP
		return true, nil
	})
	require.NoError(t, err)
	in := &elbv2.RegisterTargetsInput{TargetGroupArn: aws.String(intentTGArn), Targets: []*elbv2.TargetDescription{{Id: aws.String("10.0.1.5")}}}
	_, err = e.svc.RegisterTargets(ctx, in, testAccountID)
	require.NoError(t, err)
	tg, err := e.svc.store.GetTargetGroup(ctx, "tg1")
	require.NoError(t, err)
	require.Len(t, tg.Targets, 1)
	first := tg.Targets[0].RegisteredAt
	assert.False(t, first.IsZero())

	_, err = e.svc.RegisterTargets(ctx, in, testAccountID)
	require.NoError(t, err)
	tg, err = e.svc.store.GetTargetGroup(ctx, "tg1")
	require.NoError(t, err)
	assert.True(t, first.Equal(tg.Targets[0].RegisteredAt), "a repeat registration changes nothing")
}

// --- one writer of target state ---

func vmServedTG(t *testing.T, e *intentEnv) *TargetGroupRecord {
	t.Helper()
	ctx := context.Background()
	arn := "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":targetgroup/vm/vm1"
	tg := intentTG(arn, nil, initialTarget("10.0.1.9"))
	tg.TargetGroupID = "vm1"
	require.NoError(t, e.svc.store.PutTargetGroup(ctx, tg))
	lbArn := "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":loadbalancer/app/vm/lbvm"
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, &LoadBalancerRecord{
		LoadBalancerArn: lbArn, LoadBalancerID: "lbvm", Type: LoadBalancerTypeApplication, VpcId: "vpc-1", AccountID: testAccountID, State: StateActive,
	}))
	require.NoError(t, e.svc.store.PutListener(ctx, &ListenerRecord{
		ListenerArn: lbArn + "/l", ListenerID: "lvm", LoadBalancerArn: lbArn, Protocol: ProtocolHTTP, Port: 80, AccountID: testAccountID,
		DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: arn}},
	}))
	return tg
}

func (e *intentEnv) targetState(t *testing.T, tgID string) string {
	t.Helper()
	tg, err := e.svc.store.GetTargetGroup(context.Background(), tgID)
	require.NoError(t, err)
	return tg.Targets[0].HealthState
}

func upReport(lbID string, tgs ...*TargetGroupRecord) lbagent.HealthReport {
	r := lbagent.HealthReport{LBID: lbID}
	for _, tg := range tgs {
		r.Servers = append(r.Servers, lbagent.ServerStatus{Server: targetServerName(tg, tg.Targets[0]), Status: "UP"})
	}
	return r
}

func TestNLBTargetHealth_VMHealthCheckerSkipsOVNTargetGroups(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"))
	ctx := context.Background()
	vm := vmServedTG(t, e)
	ovn, err := e.svc.store.GetTargetGroup(ctx, "tg1")
	require.NoError(t, err)

	e.svc.hc.handleHealthReportDirect(ctx, upReport("lb1", ovn))
	assert.Equal(t, TargetHealthInitial, e.targetState(t, "tg1"), "a report for the OVN load balancer")

	e.svc.hc.handleHealthReportDirect(ctx, upReport("", ovn, vm))
	assert.Equal(t, TargetHealthInitial, e.targetState(t, "tg1"), "a report with no load balancer ID")
	assert.Equal(t, TargetHealthHealthy, e.targetState(t, "vm1"), "a VM target group still takes its report")
}

func TestNLBTargetHealth_VMHealthCheckerStillServesVMTargetGroupsByLB(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"))
	vm := vmServedTG(t, e)
	e.svc.hc.handleHealthReportDirect(context.Background(), upReport("lbvm", vm))

	assert.Equal(t, TargetHealthHealthy, e.targetState(t, "vm1"))
}

func TestNLBTargetHealth_StartupResetSkipsOVNTargetGroups(t *testing.T) {
	healthy := initialTarget("10.0.1.5")
	healthy.HealthState = TargetHealthHealthy
	e := newStatusEnv(t, healthy)
	vm := vmServedTG(t, e)
	_, err := e.svc.store.UpdateTargetGroup(context.Background(), vm.TargetGroupID, func(tg *TargetGroupRecord) (bool, error) {
		tg.Targets[0].HealthState = TargetHealthHealthy
		return true, nil
	})
	require.NoError(t, err)

	require.NoError(t, e.svc.ResetTargetHealthOnStartup(context.Background()))
	assert.Equal(t, TargetHealthHealthy, e.targetState(t, "tg1"), "the data-path leader owns this state")
	assert.Equal(t, TargetHealthInitial, e.targetState(t, "vm1"))
}

func TestNLBTargetHealth_TargetGroupOfADeletingOVNLoadBalancerIsNotSkipped(t *testing.T) {
	e := newStatusEnv(t, initialTarget("10.0.1.5"))
	ctx := context.Background()
	got, err := e.svc.store.ovnServedTargetGroups(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"tg1": true}, got)

	_, err = e.svc.store.UpdateLoadBalancer(ctx, "lb1", func(lb *LoadBalancerRecord) (bool, error) {
		lb.State = StateDeleting
		return true, nil
	})
	require.NoError(t, err)
	got, err = e.svc.store.ovnServedTargetGroups(ctx)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Verifies: ADR-0020:S10
// Delete removes the target status record of vpcd together with the applied record.
func TestADR0020S10_DeleteRemovesTheTargetStatusRecord(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec, _ := e.createdWithVIP(t, "del-status")
	id := rec.LoadBalancerID
	data, err := json.Marshal(networkv1.NLBHealth{
		FormatVersion: networkv1.NLBHealthFormatVersion, LoadBalancerID: id, VpcID: e.vpcID, Targets: []networkv1.NLBTargetStatus{},
	})
	require.NoError(t, err)
	_, err = e.svc.store.healthKV.Put(ctx, id, data)
	require.NoError(t, err)

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, ok := e.intent(t, id)
	require.True(t, ok)
	e.putApplied(t, id, del.Generation, true)
	e.pass(t)

	require.True(t, e.recordGone(t, id))
	_, err = e.svc.store.healthGet(ctx, id)
	require.Error(t, err, "the status record is gone")
}
