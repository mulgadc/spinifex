package elbv2

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countRecordReads wraps the point read and counts reads of load balancer records.
func countRecordReads(e *deleteEnv) *atomic.Int64 {
	var n atomic.Int64
	get := e.svc.store.pointGet
	e.svc.store.pointGet = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		if strings.HasPrefix(key, KeyPrefixLB) {
			n.Add(1)
		}
		return get(ctx, key)
	}
	return &n
}

// setClock makes the store clock read now plus the returned offset.
func setClock(e *deleteEnv) *time.Duration {
	var offset time.Duration
	e.svc.store.now = func() time.Time { return time.Now().Add(offset) }
	return &offset
}

func (e *deleteEnv) dependents(t *testing.T, kind, subject string) []string {
	t.Helper()
	ids, err := e.svc.store.dependents(t.Context(), kind, subject)
	require.NoError(t, err)
	return ids
}

func TestNLBDependencyCheckReadsOnlyTheRecordsThatNameTheSubject(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	used, unused := e.securityGroup(t, "dep-used"), e.securityGroup(t, "dep-unused")
	for _, name := range []string{"dep-a", "dep-b", "dep-c"} {
		in := ovnInput(name, e.subnetA)
		in.SecurityGroups = aws.StringSlice([]string{used})
		e.create(t, in)
	}
	reads := countRecordReads(e)

	blocked, err := e.svc.SecurityGroupBlocksDeletion(t.Context(), testAccountID, unused)
	require.NoError(t, err)
	assert.False(t, blocked)
	assert.Zero(t, reads.Load(), "a group that no load balancer names reads no record")

	blocked, err = e.svc.SecurityGroupBlocksDeletion(t.Context(), testAccountID, used)
	require.NoError(t, err)
	assert.True(t, blocked)
	assert.Equal(t, int64(1), reads.Load(), "the check stops at the first record that names the group")
}

func TestNLBDependencyKeyWithoutRecordBlocksOnlyUntilTheTTL(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	offset := setClock(e)
	g := e.securityGroup(t, "dep-inflight")
	require.NoError(t, e.svc.store.PutDependencyKeys(t.Context(), "lb-inflight", dependencySecurityGroup, []string{g}))
	require.NoError(t, e.svc.store.PutDependencyKeys(t.Context(), "lb-inflight", dependencySubnet, []string{e.subnetA}))

	blocked, err := e.svc.SecurityGroupBlocksDeletion(t.Context(), testAccountID, g)
	require.NoError(t, err)
	assert.True(t, blocked, "a create that marked the group but has no record yet holds it")
	blocked, err = e.svc.SubnetBlocksDeletion(t.Context(), testAccountID, e.subnetA)
	require.NoError(t, err)
	assert.True(t, blocked)

	e.pass(t)
	assert.Len(t, e.dependents(t, dependencySecurityGroup, g), 1, "the sweep keeps a young key")

	*offset = dependencyMarkTTL + time.Second
	blocked, err = e.svc.SecurityGroupBlocksDeletion(t.Context(), testAccountID, g)
	require.NoError(t, err)
	assert.False(t, blocked, "an old key with no record does not hold the group")
	require.NoError(t, e.deleteGroup(g))

	e.pass(t)
	assert.Empty(t, e.dependents(t, dependencySecurityGroup, g), "the sweep removes the old key")
	assert.Empty(t, e.dependents(t, dependencySubnet, e.subnetA))
}

func TestNLBDependencyKeyOfADroppedGroupIsSweptAfterTheTTL(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	offset := setClock(e)
	a, b := e.securityGroup(t, "dep-drop-a"), e.securityGroup(t, "dep-drop-b")
	in := ovnInput("dep-drop", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{a})
	lb := e.create(t, in)
	require.NoError(t, e.setGroups(lb, b))

	blocked, err := e.svc.SecurityGroupBlocksDeletion(t.Context(), testAccountID, a)
	require.NoError(t, err)
	assert.False(t, blocked, "the record no longer names the group")
	e.pass(t)
	assert.Len(t, e.dependents(t, dependencySecurityGroup, a), 1, "the sweep keeps a young key")

	*offset = dependencyMarkTTL + time.Second
	e.pass(t)
	assert.Empty(t, e.dependents(t, dependencySecurityGroup, a))
	rec := e.record(t, lb)
	assert.Equal(t, []string{rec.LoadBalancerID}, e.dependents(t, dependencySecurityGroup, b), "a key the record names stays")
}

func TestNLBDependencyCheckIgnoresAnotherAccount(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	g := e.securityGroup(t, "dep-account")
	in := ovnInput("dep-account", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{g})
	e.create(t, in)

	blocked, err := e.svc.SecurityGroupBlocksDeletion(t.Context(), "210987654321", g)
	require.NoError(t, err)
	assert.False(t, blocked)
}

func TestNLBDependencyCheckReadErrorRefusesTheDelete(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	e.vpcSvc.SetSecurityGroupDependencyCheck("load-balancer", e.svc.SecurityGroupBlocksDeletion)
	g := e.securityGroup(t, "dep-read-error")
	in := ovnInput("dep-read-error", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{g})
	e.create(t, in)
	e.svc.store.pointGet = func(context.Context, string) (jetstream.KeyValueEntry, error) {
		return nil, errors.New("leader unavailable")
	}

	_, err := e.svc.SecurityGroupBlocksDeletion(t.Context(), testAccountID, g)
	require.Error(t, err)
	code, _ := awsErrCode(t, e.deleteGroup(g))
	assert.Equal(t, awserrors.ErrorServerInternal, code)
}

func TestNLBDependencyKeysAreBackfilledAndRemovedWithTheRecord(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	g := e.securityGroup(t, "dep-backfill")
	in := ovnInput("dep-backfill", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{g})
	lb := e.create(t, in)
	rec := e.record(t, lb)
	require.Equal(t, []string{rec.LoadBalancerID}, e.dependents(t, dependencySubnet, e.subnetA), "create marks the subnet")

	require.NoError(t, e.svc.store.DeleteDependencyKeys(t.Context(), rec))
	e.pass(t)
	assert.Equal(t, []string{rec.LoadBalancerID}, e.dependents(t, dependencySubnet, e.subnetA), "the pass writes a lost key again")
	assert.Equal(t, []string{rec.LoadBalancerID}, e.dependents(t, dependencySecurityGroup, g))

	e.remove(t, &elbv2.LoadBalancer{LoadBalancerArn: aws.String(rec.LoadBalancerArn)})
	e.pass(t)
	del, _ := e.intent(t, rec.LoadBalancerID)
	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	require.True(t, e.recordGone(t, rec.LoadBalancerID))
	assert.Empty(t, e.dependents(t, dependencySubnet, e.subnetA), "the reap removes the keys after the record")
	assert.Empty(t, e.dependents(t, dependencySecurityGroup, g))
}

func TestNLBDependencySweepKeepsTheKeyOfALoadBalancerMissingFromAReplicaInventory(t *testing.T) {
	t.Parallel()
	e := newDeleteEnv(t)
	offset := setClock(e)
	g := e.securityGroup(t, "dep-lagging")
	in := ovnInput("dep-lagging", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{g})
	rec := e.record(t, e.create(t, in))
	rc := &nlbIntentReconciler{svc: e.svc, confirm: func(context.Context) error { return nil }}

	*offset = dependencyMarkTTL + time.Second
	rc.sweepDependencyKeys(t.Context(), nil)
	assert.Equal(t, []string{rec.LoadBalancerID}, e.dependents(t, dependencySecurityGroup, g), "the leader still has the record")
	assert.Equal(t, []string{rec.LoadBalancerID}, e.dependents(t, dependencySubnet, e.subnetA))

	e.svc.store.pointGet = func(context.Context, string) (jetstream.KeyValueEntry, error) {
		return nil, errors.New("leader unavailable")
	}
	rc.sweepDependencyKeys(t.Context(), nil)
	assert.Len(t, e.dependents(t, dependencySecurityGroup, g), 1, "a read error keeps the key")
}
