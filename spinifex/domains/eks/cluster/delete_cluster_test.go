package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/eks"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSubnetResolver struct{}

var _ SubnetVPCResolver = (*fakeSubnetResolver)(nil)

func (fakeSubnetResolver) GetSubnetVPC(_ context.Context, _, _ string) (string, error) {
	return "vpc-aaa", nil
}
func (fakeSubnetResolver) GetVPCCIDR(_ context.Context, _, _ string) (string, error) {
	return "10.0.0.0/16", nil
}
func (fakeSubnetResolver) GetSubnetAZ(_ context.Context, _, _ string) (string, error) {
	return "spinifexz1", nil
}

func deleteInput(name string) *eks.DeleteClusterInput {
	return &eks.DeleteClusterInput{Name: aws.String(name)}
}

// eksServiceFixture stands up an EKSServiceImpl with fake orchestration deps
// and an embedded JetStream KV. Tests poke the fakes' *Err fields to force
// failures at specific lifecycle steps.
type eksServiceFixture struct {
	svc    *EKSServiceImpl
	kv     jetstream.KeyValue
	nlb    *fakeNLBProvisioner
	inst   *fakeK3sInst
	vpc    *fakeK3sVPC
	ami    *fakeK3sAMI
	eip    *fakeEIPProvisioner
	sg     *fakeSGProvisioner
	worker *fakeWorkerLauncher
	vpcMgr *fakeVPCProvisioner
	igw    *fakeIGWProvisioner
	ngw    *fakeNatGatewayProvisioner
	rt     *fakeRouteTableProvisioner
}

func newEKSServiceFixture(t *testing.T) *eksServiceFixture {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)
	kv, err := GetOrCreateAccountBucket(t.Context(), js, testAccountID)
	require.NoError(t, err)

	nlb := newFakeNLBProvisioner()
	inst := &fakeK3sInst{}
	vpc := &fakeK3sVPC{}
	ami := &fakeK3sAMI{}
	eip := newFakeEIPProvisioner()
	sg := newFakeSGProvisioner()
	worker := newFakeWorkerLauncher()
	vpcMgr := newFakeVPCProvisioner()
	igw := newFakeIGWProvisioner()
	ngw := newFakeNatGatewayProvisioner()
	rt := newFakeRouteTableProvisioner()

	svc, err := NewEKSServiceImpl(EKSServiceDeps{
		NATSConn:            nc,
		MasterKey:           bootstrapTestMasterKey,
		GatewayBaseURL:      "https://gw.local:9999",
		Region:              "us-east-1",
		HolderID:            "node-1",
		Leases:              NewClusterLeases(kvstore.OpenSyncBucket(js), "node-1"),
		SystemGatewayURL:    "https://gw.local:9999",
		SystemAccessKey:     "AKIAEXAMPLE",
		SystemSecretKey:     "s3cr3t-key",
		SystemPredastoreURL: "https://10.15.8.1:8443",
		GatewayCACert:       "-----BEGIN CERTIFICATE-----\nFAKECA\n-----END CERTIFICATE-----\n",
		VPCSG:               sg,
		VPCK3s:              vpc,
		VPCSubnet:           fakeSubnetResolver{},
		IAM:                 newEnsurerWithRole("eks-node", fixtureNodeRoleARN),
		NLB:                 nlb,
		Instance:            inst,
		Image:               ami,
		EIP:                 eip,
		Worker:              worker,
		VPCMgr:              vpcMgr,
		IGW:                 igw,
		NATGW:               ngw,
		RouteTable:          rt,
		PlacementGroup:      &fakePlacer{},
		Scheduler:           &fakeHostScheduler{},
	})
	require.NoError(t, err)
	// Tight Ready-gating knobs so nodegroup launches resolve in tests without the
	// production 10m timeout; tests drive meta.NodeCount to simulate the reconciler.
	svc.noDeleteKick = true
	svc.workersEndWait = 20 * time.Millisecond
	svc.workersEndPoll = time.Millisecond
	svc.nodegroupReadyTimeout = 50 * time.Millisecond
	svc.nodegroupReadyPoll = 2 * time.Millisecond
	// Bound worker-launch retries by attempt count, not elapsed time, so a slow
	// attempt on a loaded host never ends the retry loop early.
	svc.workerLaunchRetryTimeout = time.Hour
	svc.workerLaunchRetryBackoff = 2 * time.Millisecond
	svc.workerLaunchMaxAttempts = 3
	// Tight boot-scan re-scan backoff so the eventually-consistent JetStream
	// enumeration settles fast in tests instead of the production 100ms.
	svc.spawnScanRetryBackoff = 2 * time.Millisecond
	t.Cleanup(svc.Shutdown)

	return &eksServiceFixture{svc: svc, kv: kv, nlb: nlb, inst: inst, vpc: vpc, ami: ami, eip: eip, sg: sg, worker: worker, vpcMgr: vpcMgr, igw: igw, ngw: ngw, rt: rt}
}

// deleteClusterFixture is an eksServiceFixture pre-seeded with a CREATING
// cluster meta whose NLB/VM/SG resource references are all populated so
// DeleteCluster exercises every teardown branch.
type deleteClusterFixture struct {
	svc  *EKSServiceImpl
	kv   jetstream.KeyValue
	nlb  *fakeNLBProvisioner
	inst *fakeK3sInst
	vpc  *fakeK3sVPC
	eip  *fakeEIPProvisioner
	sg   *fakeSGProvisioner
}

func newDeleteClusterFixture(t *testing.T, clusterName string) *deleteClusterFixture {
	t.Helper()
	f := newEKSServiceFixture(t)
	kv := f.kv

	meta := sampleClusterMeta(clusterName)
	meta.NLBArn = "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/net/" + ClusterNLBName(testAccountID, clusterName) + "/lb-001"
	meta.NLBTargetGroupArn = "arn:aws:elasticloadbalancing:us-east-1:111122223333:targetgroup/" + ClusterTargetGroupName(testAccountID, clusterName) + "/tg-001"
	meta.ControlPlaneENIIP = "10.0.1.42"
	meta.ControlPlaneInstanceID = "i-aaa111"
	meta.ControlPlaneENIID = "eni-aaa111"
	meta.ResourcesVpcConfig.VpcId = "vpc-aaa"
	meta.EgressEIPPublicIP = "203.0.113.50"
	meta.EgressEIPAllocationID = "eipalloc-fake01"
	require.NoError(t, PutClusterMeta(t.Context(), kv, meta))

	// Real OIDC key so ZeroizeClusterOIDCKey has material to wipe.
	_, _, err := GenerateClusterOIDCKeypair(t.Context(), kv, clusterName, bootstrapTestMasterKey)
	require.NoError(t, err)

	return &deleteClusterFixture{svc: f.svc, kv: kv, nlb: f.nlb, inst: f.inst, vpc: f.vpc, eip: f.eip, sg: f.sg}
}

// deleteAndSettle issues DeleteCluster, which must accept the delete with
// DELETING, then waits for the teardown that the request started to return.
func deleteAndSettle(t *testing.T, svc *EKSServiceImpl, name string) *eks.DeleteClusterOutput {
	t.Helper()
	out, err := svc.DeleteCluster(context.Background(), deleteInput(name), testAccountID)
	require.NoError(t, err, "DeleteCluster records the delete and returns; the teardown's outcome is not its answer")
	require.NotNil(t, out.Cluster)
	require.Equal(t, string(ClusterStatusDeleting), aws.StringValue(out.Cluster.Status))
	svc.WaitTeardowns()
	return out
}

// redrive runs the deleting reaper once with no backoff and waits for the
// teardown it hands off.
func redrive(t *testing.T, svc *EKSServiceImpl) {
	t.Helper()
	_, err := (&EKSDeletingReaper{svc: svc}).Sweep(t.Context())
	require.NoError(t, err)
	svc.WaitTeardowns()
}

// requireTeardownRetained asserts a failed teardown kept the record DELETING
// with its failure recorded for the next pass.
func requireTeardownRetained(t *testing.T, kv jetstream.KeyValue, name string) *ClusterMeta {
	t.Helper()
	meta, err := GetClusterMeta(t.Context(), kv, name)
	require.NoError(t, err, "a failed teardown must keep the record that owns the stranded resources")
	require.Equal(t, ClusterStatusDeleting, meta.Status)
	require.NotEmpty(t, meta.LastDeleteReapError, "the failure must be recorded, not swallowed")
	require.NotEmpty(t, meta.DeleteFailedStep)
	return meta
}

// TestDeleteCluster_LeakedSGKeepsClusterDeleting guards the customer-VPC SG
// no-orphan contract: the cluster SGs live in the customer VPC,
// so a DeleteClusterSGs failure must surface and leave the cluster DELETING — its
// meta intact for a retry — never complete deletion with an SG stranded that pins
// the VPC on DependencyViolation. All other teardown steps succeed, isolating the
// SG failure as the sole cause.
func TestDeleteCluster_LeakedSGKeepsClusterDeleting(t *testing.T) {
	origBudget, origInterval := sgDeleteWaitBudget, sgDeleteWaitInterval
	sgDeleteWaitBudget, sgDeleteWaitInterval = 10*time.Millisecond, time.Millisecond
	t.Cleanup(func() { sgDeleteWaitBudget, sgDeleteWaitInterval = origBudget, origInterval })

	f := newDeleteClusterFixture(t, "alpha")
	f.sg.existing["eks-cluster-alpha-control-plane-sg|vpc-aaa"] = "sg-cp"
	f.sg.existing["eks-cluster-alpha-nodegroup-sg|vpc-aaa"] = "sg-ng"
	// A worker ENI never detaches — the SG delete keeps returning DependencyViolation.
	f.sg.deleteErr = errors.New("DependencyViolation: resource has a dependent object")

	deleteAndSettle(t, f.svc, "alpha")

	meta := requireTeardownRetained(t, f.kv, "alpha")
	assert.Contains(t, meta.DeleteFailedStep, stepSecurityGroups)
}

// TestRLC5_DeleteClusterCPVPCReleasesNATGWEIPAfterRoutes locks the
// teardown order: route tables must be torn down before the NAT gateway, because
// the NAT GW delete is guarded against live route forwards (rule #3). Deleting it
// while the private route table still routes to it fails with DependencyViolation
// and strands the billable NAT-GW EIP.
func TestRLC5_DeleteClusterCPVPCReleasesNATGWEIPAfterRoutes(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	f.ngw.routeGuard = f.rt
	f.ngw.gws = []*fakeCPNatGateway{{
		id:    "nat-cp",
		tags:  map[string]string{clusterEKSClusterTagKey: "alpha", clusterEKSRoleTagKey: cpVPCRoles.NatGW},
		state: "available",
		addrs: []*ec2.NatGatewayAddress{{AllocationId: aws.String("eipalloc-cp")}},
	}}
	f.rt.tables = []*fakeCPRouteTable{{
		id:   "rtb-cp",
		vpc:  "vpc-cp",
		tags: map[string]string{clusterEKSClusterTagKey: "alpha", clusterEKSRoleTagKey: cpVPCRoles.PrivateRT},
	}}

	require.NoError(t, DeleteClusterCPVPC(context.Background(), f.svc.cpVPCDeps(), testAccountID, "alpha", nil))

	require.Len(t, f.ngw.gws, 1)
	assert.Equal(t, "deleted", f.ngw.gws[0].state, "NAT GW must delete after routes are cleared (rule #3 guard not tripped)")
	require.Len(t, f.eip.releaseCalls, 1, "the NAT-GW EIP must be released, not stranded")
	assert.Equal(t, "eipalloc-cp", aws.StringValue(f.eip.releaseCalls[0].AllocationId))
}

// TestRLC1_DeleteClusterCPVPCToleratesAbsentVPC enforces the destroy-side half
// of the Common Resource Lifecycle Contract rule #1 (AWS-faithful delete): the
// EC2 DeleteVpc API now returns InvalidVpcID.NotFound for an absent VPC, so the
// teardown orchestrator must converge by tolerating that NotFound (a concurrent
// GC or a retried delete-cluster already removed it) — while a real failure
// still surfaces so the backstop retries.
func TestRLC1_DeleteClusterCPVPCToleratesAbsentVPC(t *testing.T) {
	t.Parallel()
	cpVPC := []*fakeCPVPC{{
		id:   "vpc-cp",
		cidr: "10.0.0.0/16",
		tags: map[string]string{clusterEKSClusterTagKey: "alpha", clusterEKSRoleTagKey: cpVPCRoles.VPC},
	}}

	t.Run("absent VPC (NotFound) converges to success", func(t *testing.T) {
		t.Parallel()
		f := newEKSServiceFixture(t)
		f.vpcMgr.vpcs = slices.Clone(cpVPC)
		f.vpcMgr.deleteVpcErr = errors.New(awserrors.ErrorInvalidVpcIDNotFound)

		require.NoErrorf(t, DeleteClusterCPVPC(context.Background(), f.svc.cpVPCDeps(), testAccountID, "alpha", nil),
			"RLC rule #1: teardown must tolerate DeleteVpc NotFound (resource already gone), not abort")
	})

	t.Run("a real DeleteVpc failure still surfaces", func(t *testing.T) {
		t.Parallel()
		f := newEKSServiceFixture(t)
		f.vpcMgr.vpcs = slices.Clone(cpVPC)
		f.vpcMgr.deleteVpcErr = errors.New(awserrors.ErrorDependencyViolation)

		err := DeleteClusterCPVPC(context.Background(), f.svc.cpVPCDeps(), testAccountID, "alpha", nil)
		require.Error(t, err, "a non-NotFound DeleteVpc failure must surface so the teardown backstop retries")
		assert.Contains(t, err.Error(), awserrors.ErrorDependencyViolation)
	})
}

func TestDeleteCluster_AllTeardownSucceedsSweepsKV(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	deleteAndSettle(t, f.svc, "alpha")

	_, err := GetClusterMeta(t.Context(), f.kv, "alpha")
	assert.ErrorIs(t, err, ErrClusterNotFound, "meta must be swept after successful teardown")
	assert.Len(t, f.inst.terminateCalls, 1)
	assert.Len(t, f.vpc.deleteCalls, 1)
}

// TestDeleteCluster_DetachesPrivateEndpointENIBeforeDelete locks the
// teardown fix: the Set A private-endpoint ENI is an extra NIC on the cluster NLB's
// LB VM, not that VM's primary ENI, so the instance-terminate cascade never reclaims
// it. purgeClusterInfra must detach (store-clear) the stale attachment before
// deleting, or DeleteNetworkInterface loops on the in-use InvalidParameterValue and the
// cluster wedges in DELETING. The fake models that in-use-until-detached semantics,
// so the teardown only completes if detach precedes delete.
func TestDeleteCluster_DetachesPrivateEndpointENIBeforeDelete(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	meta, err := GetClusterMeta(t.Context(), f.kv, "alpha")
	require.NoError(t, err)
	meta.PrivateEndpointENIID = "eni-pe-001"
	require.NoError(t, PutClusterMeta(t.Context(), f.kv, meta))
	f.vpc.inUseUntilDetached = map[string]bool{"eni-pe-001": true}

	deleteAndSettle(t, f.svc, "alpha")

	assert.Contains(t, f.vpc.detachCalls, "eni-pe-001", "private-endpoint ENI must be detached before delete")
	_, getErr := GetClusterMeta(t.Context(), f.kv, "alpha")
	assert.ErrorIs(t, getErr, ErrClusterNotFound, "successful teardown must sweep the meta")
}

func TestDeleteCluster_NLBFailureLeavesMetaAndDELETING(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	// Seed the LB so delete is attempted, then force it to fail.
	lbName := ClusterNLBName(testAccountID, "alpha")
	f.nlb.lbByName[lbName] = &elbv2.LoadBalancer{
		LoadBalancerArn:  aws.String("arn:lb"),
		LoadBalancerName: aws.String(lbName),
	}
	f.nlb.deleteLBErr = errors.New("elbv2 unavailable")

	deleteAndSettle(t, f.svc, "alpha")

	meta := requireTeardownRetained(t, f.kv, "alpha")
	assert.NotEmpty(t, meta.NLBArn, "NLB ARN must remain recorded for retry")
}

func TestDeleteCluster_VMTerminateFailureLeavesMeta(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	f.inst.terminateErr = errors.New("hypervisor unreachable")

	deleteAndSettle(t, f.svc, "alpha")

	meta := requireTeardownRetained(t, f.kv, "alpha")
	assert.Equal(t, stepControlPlane, meta.DeleteFailedStep)
}

// A prior retry (or the egress-delete cascade) already released the allocation,
// so ReleaseAddress returns InvalidAllocationID.NotFound. That is idempotent
// success — teardown must complete and sweep the KV, not wedge in DELETING.
func TestDeleteCluster_EgressEIPAlreadyReleasedSweepsKV(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	f.eip.releaseErr = errors.New(awserrors.ErrorInvalidAllocationIDNotFound)

	deleteAndSettle(t, f.svc, "alpha")

	require.Len(t, f.eip.releaseCalls, 1, "release must still be attempted")
	_, getErr := GetClusterMeta(t.Context(), f.kv, "alpha")
	assert.ErrorIs(t, getErr, ErrClusterNotFound, "NotFound release must not block the KV sweep")
}

// A genuine release failure (not a NotFound) is retryable and must still wedge
// the cluster in DELETING so the billable EIP is not orphaned.
func TestDeleteCluster_EgressEIPReleaseRealErrorLeavesMeta(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	f.eip.releaseErr = errors.New("AddressLimitExceeded")

	deleteAndSettle(t, f.svc, "alpha")

	meta := requireTeardownRetained(t, f.kv, "alpha")
	assert.NotEmpty(t, meta.EgressEIPAllocationID, "alloc ID must remain for retry")
}

// otherNodeLeases is the cluster lease group as another node holding holder
// sees it, on its own sync bucket over the same JetStream as svc.
func otherNodeLeases(t *testing.T, svc *EKSServiceImpl, holder string) *kvsync.LeaseGroup {
	t.Helper()
	return NewClusterLeases(kvstore.OpenSyncBucket(testutil.NewJetStream(t, svc.deps.NATSConn)), holder)
}

// holdElsewhere has another node take the named lease until the test ends.
func holdElsewhere(t *testing.T, svc *EKSServiceImpl, name string) {
	t.Helper()
	lease := otherNodeLeases(t, svc, "node-2").Get(name)
	tok, err := lease.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { lease.Unlock(context.Background(), tok) })
}

// leaseKeyHeld reports whether any node holds the named lease's key.
func leaseKeyHeld(t *testing.T, svc *EKSServiceImpl, name string) bool {
	t.Helper()
	_, _, err := kvstore.OpenSyncBucket(testutil.NewJetStream(t, svc.deps.NATSConn)).Load(t.Context(), KeyPrefixCluster+name)
	if errors.Is(err, kvsync.ErrNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

// TestDeleteClusterLeaseHeldElsewhereLeavesTeardownToTheHolder: when another
// node holds the teardown lease, DeleteCluster still records DELETING and
// returns it, but runs no teardown of its own and leaves the record for the
// holder (or the reaper) to finish.
func TestDeleteClusterLeaseHeldElsewhereLeavesTeardownToTheHolder(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	holdElsewhere(t, f.svc, teardownLeaseName(testAccountID, "alpha"))

	deleteAndSettle(t, f.svc, "alpha")

	assert.Empty(t, f.inst.terminated(), "the lease holder owns the teardown")
	assert.Empty(t, f.eip.releaseCalls, "no second release of the billable EIP")
	meta, getErr := GetClusterMeta(t.Context(), f.kv, "alpha")
	require.NoError(t, getErr, "the record stays for the lease holder to sweep")
	assert.Equal(t, ClusterStatusDeleting, meta.Status, "the delete is recorded even though another node tears it down")
}

// TestDeleteClusterTeardownReleasesItsLease: a completed teardown must release
// the lease so a later delete or the reaper can re-acquire it.
func TestDeleteClusterTeardownReleasesItsLease(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	deleteAndSettle(t, f.svc, "alpha")

	assert.False(t, leaseKeyHeld(t, f.svc, teardownLeaseName(testAccountID, "alpha")),
		"the teardown lease must be released after the teardown")
}

// TestDeleteClusterForgetsTheClusterLeases: a deleted cluster's reconciler and
// teardown leases leave the group, so a cluster recreated under the same name
// starts from fresh ones.
func TestDeleteClusterForgetsTheClusterLeases(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	names := []string{clusterLeaseName(testAccountID, "alpha"), teardownLeaseName(testAccountID, "alpha")}
	before := make([]*kvsync.Lease, len(names))
	for i, name := range names {
		before[i] = f.svc.leases.Get(name)
	}

	deleteAndSettle(t, f.svc, "alpha")

	_, err := GetClusterMeta(t.Context(), f.kv, "alpha")
	require.ErrorIs(t, err, ErrClusterNotFound, "the teardown must have completed")
	for i, name := range names {
		assert.NotSame(t, before[i], f.svc.leases.Get(name), "%s must be forgotten", name)
	}
}

// releaseGatedStore holds the first delete of key until release closes, and
// closes entered once a delete of key has reached it.
type releaseGatedStore struct {
	kvsync.KVStore

	key     string
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *releaseGatedStore) CompareAndDelete(ctx context.Context, key string, rev uint64) error {
	if key == g.key {
		g.once.Do(func() { close(g.entered); <-g.release })
	}
	return g.KVStore.CompareAndDelete(ctx, key, rev)
}

// TestDeleteClusterCleanupLeavesARecreatedClustersLease: once the record is
// gone a same-name cluster may lead, and the old teardown's cleanup, run after
// the recreated cluster took its lease, must not release that lease.
func TestDeleteClusterCleanupLeavesARecreatedClustersLease(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	// The old teardown's cleanup starts by releasing its teardown lease, so
	// parking that release parks the whole cleanup after the record is gone.
	gated := &releaseGatedStore{
		KVStore: kvstore.OpenSyncBucket(testutil.NewJetStream(t, f.svc.deps.NATSConn)),
		key:     KeyPrefixCluster + teardownLeaseName(testAccountID, "alpha"),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(gated.release) })
	t.Cleanup(release)
	f.svc.leases = NewClusterLeases(gated, "node-1")

	_, err := f.svc.DeleteCluster(context.Background(), deleteInput("alpha"), testAccountID)
	require.NoError(t, err)
	select {
	case <-gated.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the old teardown never reached its cleanup")
	}
	_, err = GetClusterMeta(t.Context(), f.kv, "alpha")
	require.ErrorIs(t, err, ErrClusterNotFound, "the old teardown removes the record before its cleanup")

	replacement := f.svc.leases.Get(clusterLeaseName(testAccountID, "alpha"))
	tok, err := replacement.TryLock(t.Context())
	require.NoError(t, err, "the recreated cluster's reconciler takes the free lease")
	release()
	f.svc.WaitTeardowns()

	assert.True(t, replacement.Held(), "the old teardown's cleanup released the recreated cluster's lease")
	assert.True(t, leaseKeyHeld(t, f.svc, clusterLeaseName(testAccountID, "alpha")),
		"the old teardown's cleanup deleted the recreated cluster's lease key")
	replacement.Unlock(t.Context(), tok)
}

// TestDeleteClusterKeepsTheLeasesOfAnIncompleteTeardown: a teardown that
// fails leaves the record DELETING for retry, so its leases stay in the group.
func TestDeleteClusterKeepsTheLeasesOfAnIncompleteTeardown(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	f.eip.releaseErr = errors.New("AddressLimitExceeded")
	name := teardownLeaseName(testAccountID, "alpha")
	before := f.svc.leases.Get(name)

	deleteAndSettle(t, f.svc, "alpha")

	requireTeardownRetained(t, f.kv, "alpha")
	assert.Same(t, before, f.svc.leases.Get(name))
}

func TestTeardownLeaseReleaseSurvivesCallerCancellation(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")
	ctx, cancel := context.WithCancel(t.Context())

	lease, acquired := f.svc.acquireTeardownLease(ctx, testAccountID, "alpha")
	require.True(t, acquired)
	cancel()
	lease.release()

	assert.False(t, leaseKeyHeld(t, f.svc, teardownLeaseName(testAccountID, "alpha")))
}

// TestDeleteCluster_ManagedCPVPCReclaimsCustomerVPCSGs guards the contract: in
// the managed control-plane VPC topology the nodegroup's worker-side security
// groups are created by launchNodegroupInfra in the CUSTOMER VPC
// (ResourcesVpcConfig.VpcId), not the managed CP VPC. Teardown must reclaim them
// there too, or they orphan — cross-referencing each other — and pin the
// customer VPC with DependencyViolation, hanging tofu destroy of the VPC.
func TestDeleteCluster_ManagedCPVPCReclaimsCustomerVPCSGs(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	meta, err := GetClusterMeta(t.Context(), f.kv, "alpha")
	require.NoError(t, err)
	meta.ManagedCPVPC = &ManagedCPVPC{VpcId: "vpc-cp"}
	require.NoError(t, PutClusterMeta(t.Context(), f.kv, meta))

	// Worker-side SGs created in the customer VPC (vpc-aaa) by launchNodegroupInfra.
	f.sg.existing["eks-cluster-alpha-control-plane-sg|vpc-aaa"] = "sg-cust-cp"
	f.sg.existing["eks-cluster-alpha-nodegroup-sg|vpc-aaa"] = "sg-cust-ng"

	deleteAndSettle(t, f.svc, "alpha")

	var deleted []string
	for _, c := range f.sg.deleteCalls {
		deleted = append(deleted, aws.StringValue(c.GroupId))
	}
	assert.Contains(t, deleted, "sg-cust-cp", "customer-VPC control-plane SG must be reclaimed on teardown")
	assert.Contains(t, deleted, "sg-cust-ng", "customer-VPC nodegroup SG must be reclaimed on teardown")
}

// TestDeleteCluster_ManagedCPVPCAlreadyGoneClearsStateRecord locks the
// Teardown is idempotent when the managed CP VPC is already
// gone (its tag-indexed EC2 record is absent — the "InvalidVpcID.NotFound"
// case confirmed live), DeleteClusterCPVPC converges to success, and the
// internal cp-vpc state record (meta.ManagedCPVPC) must be cleared right away —
// even while an unrelated step (here, the NLB delete) keeps failing and the
// overall teardown still surfaces an error. Without this, every re-drive keeps
// retrying SG/VPC API calls against the stale VpcId, which is what turns a
// single failure into the reaper's permanent "DependencyViolation" loop. A
// later re-drive, once the unrelated failure clears, must then fully converge.
func TestDeleteCluster_ManagedCPVPCAlreadyGoneClearsStateRecord(t *testing.T) {
	t.Parallel()
	f := newDeleteClusterFixture(t, "alpha")

	meta, err := GetClusterMeta(t.Context(), f.kv, "alpha")
	require.NoError(t, err)
	meta.ManagedCPVPC = &ManagedCPVPC{VpcId: "vpc-cp-gone", PublicSubnetId: "subnet-cp-pub"}
	require.NoError(t, PutClusterMeta(t.Context(), f.kv, meta))

	// The CP VPC's own EC2 record is already gone: f.vpcMgr has nothing tagged
	// for "alpha", so DeleteClusterCPVPC's describe-by-tag finds zero VPCs and
	// converges to success. An unrelated NLB failure must still surface.
	lbName := ClusterNLBName(testAccountID, "alpha")
	f.nlb.lbByName[lbName] = &elbv2.LoadBalancer{
		LoadBalancerArn:  aws.String("arn:lb"),
		LoadBalancerName: aws.String(lbName),
	}
	f.nlb.deleteLBErr = errors.New("elbv2 unavailable")

	deleteAndSettle(t, f.svc, "alpha")

	stuck := requireTeardownRetained(t, f.kv, "alpha")
	assert.Nil(t, stuck.ManagedCPVPC,
		"the internal cp-vpc state record must be cleared once its VPC converges to deleted, independent of the NLB failure")

	// Re-drive: the NLB failure clears, teardown must now fully converge —
	// and must NOT re-attempt any CP-VPC/SG calls against the stale VpcId,
	// since the state record is already cleared.
	f.nlb.deleteLBErr = nil
	redrive(t, f.svc)

	_, getErr := GetClusterMeta(t.Context(), f.kv, "alpha")
	assert.ErrorIs(t, getErr, ErrClusterNotFound, "meta must be swept once teardown converges")
}

// subscribeVPCDelete subscribes to the vpc.delete OVN-GC signal and returns a
// getter that blocks for (and unmarshals) the next message's vpc_id.
func subscribeVPCDelete(t *testing.T, nc *nats.Conn) func() string {
	t.Helper()
	sub, err := nc.SubscribeSync("vpc.delete")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return func() string {
		t.Helper()
		msg, err := sub.NextMsg(2 * time.Second)
		require.NoError(t, err, "expected a vpc.delete OVN-GC event")
		var evt struct {
			VpcId string `json:"vpc_id"`
		}
		require.NoError(t, json.Unmarshal(msg.Data, &evt))
		return evt.VpcId
	}
}

// TestDeleteClusterCPVPC_OVNGCSelection locks the OVN-GC half of the
// DeleteClusterCPVPC must republish vpc.delete for the CP
// VPC so vpcd's topology manager gets another chance to remove the orphaned
// logical router/subnets/egress-drop policies — both when the EC2 VPC is
// actually deleted this call, and when it was already gone, where the only
// surviving reference to its identity is the caller's persisted ManagedCPVPC
// record (knownRefs). With no known record at all, there is nothing to GC.
func TestDeleteClusterCPVPC_OVNGCSelection(t *testing.T) {
	t.Parallel()
	t.Run("VPC deleted this call: GC targets the live vpc id", func(t *testing.T) {
		t.Parallel()
		f := newEKSServiceFixture(t)
		f.vpcMgr.vpcs = []*fakeCPVPC{{
			id:   "vpc-cp-live",
			cidr: "10.0.0.0/16",
			tags: map[string]string{clusterEKSClusterTagKey: "alpha", clusterEKSRoleTagKey: cpVPCRoles.VPC},
		}}
		nextVPCID := subscribeVPCDelete(t, f.svc.deps.NATSConn)

		require.NoError(t, DeleteClusterCPVPC(context.Background(), f.svc.cpVPCDeps(), testAccountID, "alpha", nil))
		assert.Equal(t, "vpc-cp-live", nextVPCID())
	})

	t.Run("VPC already gone: GC falls back to the persisted state record", func(t *testing.T) {
		t.Parallel()
		f := newEKSServiceFixture(t) // vpcMgr has nothing tagged — already gone
		nextVPCID := subscribeVPCDelete(t, f.svc.deps.NATSConn)

		knownRefs := &ManagedCPVPC{VpcId: "vpc-cp-orphaned"}
		require.NoError(t, DeleteClusterCPVPC(context.Background(), f.svc.cpVPCDeps(), testAccountID, "alpha", knownRefs))
		assert.Equal(t, "vpc-cp-orphaned", nextVPCID())
	})

	t.Run("VPC already gone, no known record: nothing to GC, no event published", func(t *testing.T) {
		t.Parallel()
		f := newEKSServiceFixture(t)
		sub, err := f.svc.deps.NATSConn.SubscribeSync("vpc.delete")
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })

		require.NoError(t, DeleteClusterCPVPC(context.Background(), f.svc.cpVPCDeps(), testAccountID, "alpha", nil))
		require.NoError(t, f.svc.deps.NATSConn.Flush())

		_, err = sub.NextMsg(50 * time.Millisecond)
		assert.ErrorIs(t, err, nats.ErrTimeout, "no known vpc id: nothing to GC, must not publish")
	})
}

// A control-plane VM that may still be running, or is not a system VM at all,
// must stop the whole teardown: the egress address, ENIs and network it leans on
// stay for the retry. An ordinary terminate failure keeps going, as before.
func TestDeleteCluster_RefusedControlPlaneTerminateStopsTeardown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		stop bool
	}{
		{"ownership unknown", fmt.Errorf("%w: i-cp", systeminstance.ErrSystemInstanceOwnershipUnknown), true},
		{"not a system instance", fmt.Errorf("%w: i-cp", systeminstance.ErrSystemInstanceNotSystem), true},
		{"ordinary failure", errors.New("hypervisor unreachable"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDeleteClusterFixture(t, "alpha")
			f.inst.terminateErr = tc.err

			deleteAndSettle(t, f.svc, "alpha")

			meta := requireTeardownRetained(t, f.kv, "alpha")
			assert.Equal(t, stepControlPlane, meta.DeleteFailedStep)
			if tc.stop {
				assert.Empty(t, f.eip.releaseCalls, "egress address must be left alone")
				assert.Empty(t, f.vpc.deleteCalls, "no ENI may be deleted under a VM that may be running")
				assert.Empty(t, f.vpc.detachCalls)
				return
			}
			assert.NotEmpty(t, f.eip.releaseCalls, "an ordinary failure still runs the later steps")
		})
	}
}
