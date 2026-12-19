package elbv2

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/dns"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteEnv runs the intent pass against the real address allocator, and plays
// the part of vpcd by writing applied records by hand.
type deleteEnv struct {
	*ovnCreateEnv

	lease error
	vips  nlbVIPAllocator
}

func newDeleteEnv(t *testing.T) *deleteEnv {
	t.Helper()
	e := &deleteEnv{ovnCreateEnv: newOVNCreateEnv(t)}
	e.vips = e.vpcSvc
	return e
}

// pass runs one intent pass with a fresh reconciler, as after a restart.
func (e *deleteEnv) pass(t *testing.T) {
	t.Helper()
	rc := &nlbIntentReconciler{
		svc: e.svc, subnets: e.vpcSvc, vips: e.vips, rules: e.vpcSvc,
		confirm: func(context.Context) error { return e.lease },
	}
	rc.pass(t.Context())
}

func (e *deleteEnv) cidr(t *testing.T, subnetID string) string {
	t.Helper()
	subnets, err := e.vpcSvc.ListVPCSubnets(t.Context(), testAccountID, e.vpcID)
	require.NoError(t, err)
	for _, sn := range subnets {
		if sn.SubnetId == subnetID {
			return sn.CidrBlock
		}
	}
	t.Fatalf("subnet %s not found", subnetID)
	return ""
}

// held returns the address the mapping token of the load balancer holds.
func (e *deleteEnv) held(t *testing.T, lbID, subnetID string) string {
	t.Helper()
	ip, err := e.vpcSvc.LookupVIP(t.Context(), subnetID, e.cidr(t, subnetID), nlbVIPToken(lbID, subnetID))
	require.NoError(t, err)
	return ip
}

func (e *deleteEnv) intent(t *testing.T, lbID string) (networkv1.NLBIntent, bool) {
	t.Helper()
	entry, err := e.svc.store.intentGet(t.Context(), lbID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return networkv1.NLBIntent{}, false
	}
	require.NoError(t, err)
	in, err := networkv1.DecodeNLBIntent(entry.Value())
	require.NoError(t, err)
	return in, true
}

func (e *deleteEnv) hasApplied(t *testing.T, lbID string) bool {
	t.Helper()
	_, err := e.svc.store.appliedGet(t.Context(), lbID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

func (e *deleteEnv) putApplied(t *testing.T, lbID string, gen uint64, absent bool) {
	t.Helper()
	data, err := json.Marshal(networkv1.NLBApplied{
		FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: lbID, VpcID: e.vpcID, Generation: gen, Absent: absent,
	})
	require.NoError(t, err)
	_, err = e.svc.store.appliedKV.Put(t.Context(), lbID, data)
	require.NoError(t, err)
}

func (e *deleteEnv) recordGone(t *testing.T, lbID string) bool {
	t.Helper()
	rec, err := e.svc.store.GetLoadBalancer(t.Context(), lbID)
	require.NoError(t, err)
	return rec == nil
}

func (e *deleteEnv) remove(t *testing.T, lb *elbv2.LoadBalancer) {
	t.Helper()
	_, err := e.svc.DeleteLoadBalancer(t.Context(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: lb.LoadBalancerArn}, testAccountID)
	require.NoError(t, err)
}

// createdWithVIP creates a load balancer and runs one pass, which reserves its
// address and stores its intent.
func (e *deleteEnv) createdWithVIP(t *testing.T, name string) (*LoadBalancerRecord, string) {
	t.Helper()
	rec := e.record(t, e.create(t, ovnInput(name, e.subnetA)))
	e.pass(t)
	vip := e.held(t, rec.LoadBalancerID, e.subnetA)
	require.NotEmpty(t, vip)
	return rec, vip
}

// Verifies: ADR-0020:S10
// A deleted OVN load balancer keeps its address until vpcd records that no OVN state remains at the current generation.
func TestADR0020S10_DeleteReadsBackAbsenceBeforeAddressRelease(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec, vip := e.createdWithVIP(t, "del-me")
	id := rec.LoadBalancerID
	live, _ := e.intent(t, id)

	_, err := e.svc.DeleteLoadBalancer(ctx, &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(rec.LoadBalancerArn)}, testAccountID)
	require.NoError(t, err)
	desc, err := e.svc.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, desc.LoadBalancers, "the load balancer is gone to its owner at once")
	assert.Equal(t, vip, e.held(t, id, e.subnetA), "the request releases nothing")

	e.pass(t)
	del, ok := e.intent(t, id)
	require.True(t, ok)
	assert.True(t, del.Deleting)
	assert.Greater(t, del.Generation, live.Generation)
	require.Len(t, del.Mappings, 1)
	assert.Equal(t, vip, del.Mappings[0].PrivateVIP, "the deleting intent names the address vpcd must check")
	assert.Empty(t, del.Mappings[0].Listeners)

	blocked := []struct {
		name string
		gen  uint64
		abs  bool
	}{
		{"nothing applied yet", 0, false},
		{"applied but not absent", del.Generation, false},
		{"absent at an older generation", live.Generation, true},
	}
	for _, b := range blocked {
		if b.gen != 0 {
			e.putApplied(t, id, b.gen, b.abs)
		}
		e.pass(t)
		e.pass(t)
		assert.Equal(t, vip, e.held(t, id, e.subnetA), b.name)
		_, ok := e.intent(t, id)
		assert.True(t, ok, b.name)
		assert.False(t, e.recordGone(t, id), b.name)
	}

	e.putApplied(t, id, del.Generation, true)
	e.pass(t)
	assert.Empty(t, e.held(t, id, e.subnetA), "the address is released after absence is recorded")
	_, ok = e.intent(t, id)
	assert.False(t, ok)
	assert.False(t, e.hasApplied(t, id))
	assert.True(t, e.recordGone(t, id))
}

// Verifies: ADR-0003:S8
// Delete records the obligation and returns; the listeners go in the intent pass, and a blocked pass keeps them and the record.
func TestADR0003S8_OVNDeleteLeavesTheListenerCascadeToThePass(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	ctx := t.Context()
	rec, _ := e.createdWithVIP(t, "del-listeners")
	id := rec.LoadBalancerID
	tg := e.targetGroup(t, "del-listeners-tg", "TCP", "instance")
	l, err := e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(rec.LoadBalancerArn), Protocol: aws.String("TCP"), Port: aws.Int64(80), DefaultActions: forwardToGroup(tg),
	}, testAccountID)
	require.NoError(t, err)
	listenerArn := l.Listeners[0].ListenerArn

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	stored, err := e.svc.store.GetLoadBalancer(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, StateDeleting, stored.State, "the request records the obligation")
	kept, err := e.svc.store.ListListenersByLB(ctx, rec.LoadBalancerArn)
	require.NoError(t, err)
	assert.Len(t, kept, 1, "the request does not wait for the listener cascade")

	// The deleting load balancer and its listener are gone to the owner at once.
	_, err = e.svc.DescribeListeners(ctx, &elbv2.DescribeListenersInput{LoadBalancerArn: aws.String(rec.LoadBalancerArn)}, testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2LoadBalancerNotFound, code)
	_, err = e.svc.DescribeListeners(ctx, &elbv2.DescribeListenersInput{ListenerArns: []*string{listenerArn}}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2ListenerNotFound, code)
	_, err = e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(rec.LoadBalancerArn), Protocol: aws.String("TCP"), Port: aws.Int64(81), DefaultActions: forwardToGroup(tg),
	}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2LoadBalancerNotFound, code, "a deleting load balancer takes no new listener")

	e.pass(t)
	del, _ := e.intent(t, id)
	e.putApplied(t, id, del.Generation, true)
	e.lease = errors.New("lease lost")
	e.pass(t)
	kept, err = e.svc.store.ListListenersByLB(ctx, rec.LoadBalancerArn)
	require.NoError(t, err)
	assert.Len(t, kept, 1, "a blocked pass keeps the listener")
	assert.False(t, e.recordGone(t, id), "a blocked pass keeps the obligation")

	e.lease = nil
	e.pass(t)
	kept, err = e.svc.store.ListListenersByLB(ctx, rec.LoadBalancerArn)
	require.NoError(t, err)
	assert.Empty(t, kept)
	assert.True(t, e.recordGone(t, id))
}

// A lost lease stops the pass before it releases or removes anything.
func TestNLBDelete_LostLeaseReleasesNothing(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	rec, vip := e.createdWithVIP(t, "no-lease")
	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)

	e.lease = errors.New("lease lost")
	e.pass(t)

	assert.Equal(t, vip, e.held(t, rec.LoadBalancerID, e.subnetA))
	assert.False(t, e.recordGone(t, rec.LoadBalancerID))
}

func TestNLBDelete_RepeatedDeleteIsSuccess(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	rec, _ := e.createdWithVIP(t, "twice")
	arn := &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(rec.LoadBalancerArn)}

	_, err := e.svc.DeleteLoadBalancer(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	before, err := e.svc.store.GetLoadBalancer(t.Context(), rec.LoadBalancerID)
	require.NoError(t, err)
	_, err = e.svc.DeleteLoadBalancer(t.Context(), arn, testAccountID)
	require.NoError(t, err, "a repeat while the cleanup runs")
	after, err := e.svc.store.GetLoadBalancer(t.Context(), rec.LoadBalancerID)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a repeat changes nothing")

	e.pass(t)
	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	require.True(t, e.recordGone(t, rec.LoadBalancerID))
	_, err = e.svc.DeleteLoadBalancer(t.Context(), arn, testAccountID)
	require.NoError(t, err, "a repeat after the cleanup finished")
}

func TestNLBDelete_NameIsFreeAtOnceAndOldCleanupLeavesTheNewLoadBalancerAlone(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	old, oldVIP := e.createdWithVIP(t, "reuse")
	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(old.LoadBalancerArn)})

	fresh := e.record(t, e.create(t, ovnInput("reuse", e.subnetA)))
	require.NotEqual(t, old.LoadBalancerID, fresh.LoadBalancerID)
	e.pass(t)
	freshVIP := e.held(t, fresh.LoadBalancerID, e.subnetA)
	require.NotEmpty(t, freshVIP)
	require.NotEqual(t, oldVIP, freshVIP)

	e.pass(t)
	del, _ := e.intent(t, old.LoadBalancerID)
	e.putApplied(t, old.LoadBalancerID, del.Generation, true)
	e.pass(t)

	require.True(t, e.recordGone(t, old.LoadBalancerID))
	assert.Equal(t, freshVIP, e.held(t, fresh.LoadBalancerID, e.subnetA), "the new load balancer keeps its address")
	live, ok := e.intent(t, fresh.LoadBalancerID)
	require.True(t, ok)
	assert.False(t, live.Deleting)
}

func TestNLBDelete_ReplayedReleaseLeavesAnotherOwnersAddress(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	rec, vip := e.createdWithVIP(t, "replay")
	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	require.Empty(t, e.held(t, rec.LoadBalancerID, e.subnetA))

	cidr := e.cidr(t, e.subnetA)
	_, err := e.vpcSvc.ReserveVIPAt(t.Context(), e.subnetA, cidr, "other/owner", vip)
	require.NoError(t, err)
	require.NoError(t, e.vpcSvc.ReleaseVIP(t.Context(), e.subnetA, vip, nlbVIPToken(rec.LoadBalancerID, e.subnetA)))

	got, err := e.vpcSvc.LookupVIP(t.Context(), e.subnetA, cidr, "other/owner")
	require.NoError(t, err)
	assert.Equal(t, vip, got, "a replayed release does not free the new allocation")
}

// stepFailure makes one named step of the delete fail once, as a restart would
// stop it there.
type stepFailure struct {
	nlbVIPAllocator

	failRelease bool
}

func (s *stepFailure) ReleaseVIP(ctx context.Context, subnetID, ip, token string) error {
	if s.failRelease {
		return errors.New("stopped")
	}
	return s.nlbVIPAllocator.ReleaseVIP(ctx, subnetID, ip, token)
}

func TestNLBDelete_RestartAtEachStepConverges(t *testing.T) {
	t.Parallel()
	steps := map[string]func(t *testing.T, e *deleteEnv, rec *LoadBalancerRecord, vip string){
		"before the release": func(t *testing.T, e *deleteEnv, rec *LoadBalancerRecord, _ string) {
			stop := &stepFailure{nlbVIPAllocator: e.vpcSvc, failRelease: true}
			e.vips = stop
			e.pass(t)
			assert.NotEmpty(t, e.held(t, rec.LoadBalancerID, e.subnetA))
			e.vips = e.vpcSvc
		},
		"after the release": func(t *testing.T, e *deleteEnv, rec *LoadBalancerRecord, vip string) {
			require.NoError(t, e.vpcSvc.ReleaseVIP(t.Context(), e.subnetA, vip, nlbVIPToken(rec.LoadBalancerID, e.subnetA)))
		},
		"after the intent delete": func(t *testing.T, e *deleteEnv, rec *LoadBalancerRecord, vip string) {
			require.NoError(t, e.vpcSvc.ReleaseVIP(t.Context(), e.subnetA, vip, nlbVIPToken(rec.LoadBalancerID, e.subnetA)))
			require.NoError(t, e.svc.store.intentKV.Delete(t.Context(), rec.LoadBalancerID))
		},
		"after the applied delete": func(t *testing.T, e *deleteEnv, rec *LoadBalancerRecord, vip string) {
			require.NoError(t, e.vpcSvc.ReleaseVIP(t.Context(), e.subnetA, vip, nlbVIPToken(rec.LoadBalancerID, e.subnetA)))
			require.NoError(t, e.svc.store.intentKV.Delete(t.Context(), rec.LoadBalancerID))
			require.NoError(t, e.svc.store.appliedKV.Delete(t.Context(), rec.LoadBalancerID))
		},
	}
	for name, stop := range steps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newDeleteEnv(t)
			rec, vip := e.createdWithVIP(t, "restart")
			e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
			e.pass(t)
			del, _ := e.intent(t, rec.LoadBalancerID)
			e.putApplied(t, rec.LoadBalancerID, del.Generation, true)

			stop(t, e, rec, vip)

			for range 4 {
				e.pass(t)
				if in, ok := e.intent(t, rec.LoadBalancerID); ok {
					e.putApplied(t, rec.LoadBalancerID, in.Generation, true)
				}
			}
			assert.Empty(t, e.held(t, rec.LoadBalancerID, e.subnetA))
			_, ok := e.intent(t, rec.LoadBalancerID)
			assert.False(t, ok)
			assert.False(t, e.hasApplied(t, rec.LoadBalancerID))
			assert.True(t, e.recordGone(t, rec.LoadBalancerID))
		})
	}
}

// lateReserve reserves the address again right after a release, as a stale pass
// that read the load balancer earlier would.
type lateReserve struct {
	nlbVIPAllocator

	cidr string
	once bool
}

func (l *lateReserve) ReleaseVIP(ctx context.Context, subnetID, ip, token string) error {
	if err := l.nlbVIPAllocator.ReleaseVIP(ctx, subnetID, ip, token); err != nil {
		return err
	}
	if !l.once {
		l.once = true
		_, err := l.ReserveVIP(ctx, subnetID, l.cidr, token)
		return err
	}
	return nil
}

func TestNLBDelete_LateReserveKeepsTheRecordUntilTheNextPassReleasesIt(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	rec, _ := e.createdWithVIP(t, "late")
	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)

	e.vips = &lateReserve{nlbVIPAllocator: e.vpcSvc, cidr: e.cidr(t, e.subnetA)}
	e.pass(t)
	assert.NotEmpty(t, e.held(t, rec.LoadBalancerID, e.subnetA), "the late address is held again")
	assert.False(t, e.recordGone(t, rec.LoadBalancerID), "the record stays while an address is held")
	_, ok := e.intent(t, rec.LoadBalancerID)
	assert.True(t, ok)

	for range 3 {
		e.pass(t)
		if in, ok := e.intent(t, rec.LoadBalancerID); ok {
			e.putApplied(t, rec.LoadBalancerID, in.Generation, true)
		}
	}
	assert.Empty(t, e.held(t, rec.LoadBalancerID, e.subnetA))
	assert.True(t, e.recordGone(t, rec.LoadBalancerID))
}

func TestNLBDelete_DeletionProtectionRefusesAndChangesNothing(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	rec, vip := e.createdWithVIP(t, "protected")
	_, err := e.svc.ModifyLoadBalancerAttributes(t.Context(), &elbv2.ModifyLoadBalancerAttributesInput{
		LoadBalancerArn: aws.String(rec.LoadBalancerArn),
		Attributes:      []*elbv2.LoadBalancerAttribute{{Key: aws.String(AttrDeletionProtection), Value: aws.String("true")}},
	}, testAccountID)
	require.NoError(t, err)
	before, _ := e.intent(t, rec.LoadBalancerID)

	_, err = e.svc.DeleteLoadBalancer(t.Context(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(rec.LoadBalancerArn)}, testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorOperationNotPermitted, code)

	cur, err := e.svc.store.GetLoadBalancer(t.Context(), rec.LoadBalancerID)
	require.NoError(t, err)
	assert.NotEqual(t, StateDeleting, cur.State)
	after, ok := e.intent(t, rec.LoadBalancerID)
	require.True(t, ok)
	assert.Equal(t, before, after)
	assert.Equal(t, vip, e.held(t, rec.LoadBalancerID, e.subnetA))
}

func TestNLBDelete_FailedCreateIsReapedByTheSamePath(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	tiny := e.subnet(t, "10.0.9.0/28", "us-east-1b")
	e.fillSubnet(t, tiny, "10.0.9.0/28")
	_, err := e.svc.CreateLoadBalancer(t.Context(), ovnInput("fails", e.subnetA, tiny), testAccountID)
	require.Error(t, err)
	all, err := e.svc.store.ListLoadBalancers(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 1)
	failed := all[0]
	require.Equal(t, StateDeleting, failed.State)
	require.NotEmpty(t, e.held(t, failed.LoadBalancerID, e.subnetA))

	e.pass(t)
	in, ok := e.intent(t, failed.LoadBalancerID)
	require.True(t, ok, "an intent is built from the record")
	assert.True(t, in.Deleting)
	e.pass(t)
	assert.NotEmpty(t, e.held(t, failed.LoadBalancerID, e.subnetA), "nothing is released before absence is recorded")

	e.putApplied(t, failed.LoadBalancerID, in.Generation, true)
	e.pass(t)
	assert.Empty(t, e.held(t, failed.LoadBalancerID, e.subnetA))
	assert.True(t, e.recordGone(t, failed.LoadBalancerID))
}

func TestNLBDelete_AppliedRecordWithoutIntentIsRemoved(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	rec, _ := e.createdWithVIP(t, "leak")
	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	require.True(t, e.recordGone(t, rec.LoadBalancerID))

	e.putApplied(t, rec.LoadBalancerID, del.Generation, true) // vpcd pass that started before the intent went
	require.True(t, e.hasApplied(t, rec.LoadBalancerID))
	e.pass(t)
	assert.False(t, e.hasApplied(t, rec.LoadBalancerID))
}

func TestNLBDelete_DNSNameIsWithdrawn(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	e.svc.dnsBaseDomain = "spx3.net"
	rec, vip := e.createdWithVIP(t, "named")
	in, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, in.Generation, false)
	e.pass(t)
	rec, err := e.svc.store.GetLoadBalancer(t.Context(), rec.LoadBalancerID)
	require.NoError(t, err)
	require.Equal(t, StateActive, rec.State)
	require.NotEmpty(t, rec.DNSName)

	published := func() bool {
		changes, ok := e.svc.DesiredDNSChanges()
		require.True(t, ok)
		for _, c := range changes {
			if c.Name == rec.DNSName && c.Action == dns.ActionUpsertSet {
				assert.Equal(t, []string{vip}, c.Values)
				return true
			}
		}
		return false
	}
	require.True(t, published())

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	assert.False(t, published(), "the name is withdrawn when the delete is accepted")
	e.pass(t)
	assert.False(t, published())
}

func (e *deleteEnv) deleteSubnet(subnetID string) error {
	_, err := e.vpcSvc.DeleteSubnet(context.Background(), &ec2.DeleteSubnetInput{SubnetId: aws.String(subnetID)}, testAccountID)
	return err
}

func TestNLBDelete_SubnetIsInUseUntilTheLoadBalancerIsGone(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	e.vpcSvc.SetSubnetDependencyCheck("load-balancer", e.svc.SubnetBlocksDeletion)
	rec, _ := e.createdWithVIP(t, "subnet-in-use")

	code, _ := awsErrCode(t, e.deleteSubnet(e.subnetA))
	assert.Equal(t, awserrors.ErrorDependencyViolation, code, "an active load balancer maps the subnet")

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	code, _ = awsErrCode(t, e.deleteSubnet(e.subnetA))
	assert.Equal(t, awserrors.ErrorDependencyViolation, code, "the delete has not removed the address yet")

	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	require.True(t, e.recordGone(t, rec.LoadBalancerID))
	require.NoError(t, e.deleteSubnet(e.subnetA))
}

func TestNLBDelete_SubnetOfAnotherLoadBalancerIsNotBlocked(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	e.vpcSvc.SetSubnetDependencyCheck("load-balancer", e.svc.SubnetBlocksDeletion)
	e.createdWithVIP(t, "other-subnet")
	free := e.subnet(t, "10.0.9.0/24", "us-east-1a")

	require.NoError(t, e.deleteSubnet(free))
}

func (e *deleteEnv) deleteGroup(groupID string) error {
	_, err := e.vpcSvc.DeleteSecurityGroup(context.Background(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String(groupID)}, testAccountID)
	return err
}

// A group that an OVN load balancer uses cannot be deleted until the load
// balancer is gone, as on AWS. It has no interface, so only the injected check
// sees the use.
func TestNLBSecurityGroupIsInUseUntilTheLoadBalancerDropsIt(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	e.vpcSvc.SetSecurityGroupDependencyCheck("load-balancer", e.svc.SecurityGroupBlocksDeletion)
	a, b := e.securityGroup(t, "nlb-sg-a"), e.securityGroup(t, "nlb-sg-b")
	in := ovnInput("sg-in-use", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{a, b})
	lb := e.create(t, in)

	for _, g := range []string{a, b} {
		err := e.deleteGroup(g)
		code, _ := awsErrCode(t, err)
		assert.Equal(t, awserrors.ErrorDependencyViolation, code, g)
		assert.Contains(t, err.Error(), "has a dependent object", g)
	}

	require.NoError(t, e.setGroups(lb, b))
	require.NoError(t, e.deleteGroup(a), "a group the load balancer no longer lists can go")

	rec := e.record(t, lb)
	e.pass(t)
	e.remove(t, lb)
	e.pass(t)
	code, _ := awsErrCode(t, e.deleteGroup(b))
	assert.Equal(t, awserrors.ErrorDependencyViolation, code, "a deleting load balancer still uses its groups")

	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	require.True(t, e.recordGone(t, rec.LoadBalancerID))
	require.NoError(t, e.deleteGroup(b), "the group is free once the load balancer is gone")
}

func TestNLBSecurityGroupCheckFailureRefusesTheDelete(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	e.vpcSvc.SetSecurityGroupDependencyCheck("load-balancer", func(context.Context, string, string) (bool, error) {
		return false, errors.New("store unavailable")
	})
	g := e.securityGroup(t, "nlb-sg-err")

	code, _ := awsErrCode(t, e.deleteGroup(g))
	assert.Equal(t, awserrors.ErrorServerInternal, code)
}

func TestDescribeListenersReadsOnlyTheParentOfTheNamedListener(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	tg := e.targetGroup(t, "describe-one-tg", "TCP", "instance")
	var arns []string
	var lbs []*elbv2.LoadBalancer
	for _, name := range []string{"describe-one-a", "describe-one-b", "describe-one-c"} {
		lb := e.create(t, ovnInput(name, e.subnetA))
		lbs = append(lbs, lb)
		arns = append(arns, e.listener(t, lb, 80, tg))
	}
	reads := countRecordReads(e)

	out, err := e.svc.DescribeListeners(t.Context(), &elbv2.DescribeListenersInput{ListenerArns: []*string{aws.String(arns[1])}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Listeners, 1)
	assert.Equal(t, arns[1], aws.StringValue(out.Listeners[0].ListenerArn))
	assert.Equal(t, int64(1), reads.Load(), "one ARN reads one load balancer record")

	reads.Store(0)
	out, err = e.svc.DescribeListeners(t.Context(), &elbv2.DescribeListenersInput{LoadBalancerArn: lbs[2].LoadBalancerArn}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Listeners, 1)
	assert.Equal(t, int64(1), reads.Load(), "the named load balancer is read once")
}
