package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/eks/addon"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/private/protocol/json/jsonutil"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/eks"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filteringK3sAMI applies its Filters against each image's tags, mirroring
// AWS server-side tag filtering. fakeK3sAMI ignores Filters and returns every
// image regardless, which cannot distinguish a GPU-tagged AMI from a plain one
// when both are present — needed to verify the worker-launch path actually
// threads the gpu-vendor filter through to DescribeImages.
type filteringK3sAMI struct {
	images []*ec2.Image
}

var _ k3sAMIResolver = (*filteringK3sAMI)(nil)

func (f *filteringK3sAMI) DescribeImages(_ context.Context, input *ec2.DescribeImagesInput, _ string) (*ec2.DescribeImagesOutput, error) {
	out := &ec2.DescribeImagesOutput{}
	for _, img := range f.images {
		if k3sImageMatchesFilters(img, input.Filters) {
			out.Images = append(out.Images, img)
		}
	}
	return out, nil
}

func k3sImageMatchesFilters(img *ec2.Image, filters []*ec2.Filter) bool {
	tagVals := map[string]string{}
	for _, t := range img.Tags {
		tagVals[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
	}
	for _, f := range filters {
		name := aws.StringValue(f.Name)
		const prefix = "tag:"
		if len(name) <= len(prefix) || name[:len(prefix)] != prefix {
			continue
		}
		val, ok := tagVals[name[len(prefix):]]
		if !ok {
			return false
		}
		matched := slices.Contains(aws.StringValueSlice(f.Values), val)
		if !matched {
			return false
		}
	}
	return true
}

// fakeWorkerLauncher records RunWorkerInstance / TerminateWorkerInstances calls
// and hands back sequential instance IDs so tests can assert on the IDs a
// nodegroup tracks. It is mutex-guarded so concurrent-reconcile tests exercise
// the production CAS path, not a race in the fake.
type fakeWorkerLauncher struct {
	mu             sync.Mutex
	runCalls       []*ec2.RunInstancesInput
	runNodes       []string
	terminateCalls [][]string

	nextID  int
	runErr  error
	termErr error
	// failNextN makes the next N RunWorkerInstanceOnNode calls fail with runErr
	// before subsequent calls succeed — simulates a transient launch failure
	// (QMP timeout, host pressure) that clears on retry.
	failNextN int
	// beforeRun, when set, runs at the start of every launch, before it is
	// recorded, so a test can inspect durable state at launch time.
	beforeRun func(*ec2.RunInstancesInput)
	// stillLive lists instances LiveWorkerInstances keeps reporting as live.
	stillLive []string
	liveErr   error
}

var _ WorkerLauncher = (*fakeWorkerLauncher)(nil)

func newFakeWorkerLauncher() *fakeWorkerLauncher {
	return &fakeWorkerLauncher{}
}

func (f *fakeWorkerLauncher) RunWorkerInstance(ctx context.Context, input *ec2.RunInstancesInput, accountID string) (*ec2.Reservation, error) {
	return f.RunWorkerInstanceOnNode(ctx, "", input, accountID)
}

func (f *fakeWorkerLauncher) RunWorkerInstanceOnNode(_ context.Context, nodeID string, input *ec2.RunInstancesInput, _ string) (*ec2.Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beforeRun != nil {
		f.beforeRun(input)
	}
	f.runCalls = append(f.runCalls, input)
	f.runNodes = append(f.runNodes, nodeID)
	if f.failNextN > 0 {
		f.failNextN--
		err := f.runErr
		if f.failNextN == 0 {
			// Transient window exhausted: clear runErr so later calls succeed
			// unless the test also wants a permanent failure (it wouldn't set
			// failNextN in that case).
			f.runErr = nil
		}
		return nil, err
	}
	if f.runErr != nil {
		return nil, f.runErr
	}
	f.nextID++
	id := "i-worker" + strconv.Itoa(f.nextID)
	return &ec2.Reservation{Instances: []*ec2.Instance{{InstanceId: aws.String(id)}}}, nil
}

func (f *fakeWorkerLauncher) TerminateWorkerInstances(_ context.Context, ids []string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminateCalls = append(f.terminateCalls, ids)
	return f.termErr
}

func (f *fakeWorkerLauncher) LiveWorkerInstances(_ context.Context, ids []string, _ string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	var live []string
	for _, id := range ids {
		if slices.Contains(f.stillLive, id) {
			live = append(live, id)
		}
	}
	return live, nil
}

// runCount / terminatedCount return the recorded call totals under the lock so
// concurrent tests can read them safely after joining.
func (f *fakeWorkerLauncher) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runCalls)
}

func (f *fakeWorkerLauncher) terminatedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int
	for _, ids := range f.terminateCalls {
		n += len(ids)
	}
	return n
}

// seedActiveClusterWithToken lays down an ACTIVE cluster meta with the control-
// plane ENI IP + VPC populated and an encrypted K3s join token, so the
// nodegroup path can run end-to-end.
func seedActiveClusterWithToken(t *testing.T, f *eksServiceFixture, cluster string) {
	t.Helper()
	meta := &ClusterMeta{
		Name:              cluster,
		Status:            ClusterStatusActive,
		Version:           "1.32",
		ControlPlaneENIIP: "10.0.1.42",
		Endpoint:          "https://10.254.0.9:443",
		ResourcesVpcConfig: &ClusterVpcConfig{
			SubnetIds: []string{"subnet-aaa"},
			VpcId:     "vpc-aaa",
		},
	}
	require.NoError(t, PutClusterMeta(t.Context(), f.kv, meta))

	ct, err := iamdomain.EncryptSecret("K10node-join-token::server:abc", bootstrapTestMasterKey)
	require.NoError(t, err)
	_, err = f.kv.Put(t.Context(), NodeTokenKey(cluster), []byte(ct))
	require.NoError(t, err)
}

// markWorkersReady simulates the cluster reconciler observing n Ready nodes,
// scoped to nodegroup ng's eks.amazonaws.com/nodegroup label, from the CP state
// report, so launchNodegroupInfra's Ready-gate (waitWorkersReady) can resolve.
// Seed clusters start at NodeCount/NodegroupNodeCounts 0, so n is the create
// baseline (0) plus the worker count the test expects Ready.
func markWorkersReady(t *testing.T, f *eksServiceFixture, cluster, ng string, n int) {
	t.Helper()
	require.NoError(t, SetClusterHealthState(t.Context(), f.kv, cluster, "", n, map[string]int{ng: n}))
}

func createNGInput(cluster, ng string, desired int64) *eks.CreateNodegroupInput {
	return &eks.CreateNodegroupInput{
		ClusterName:   aws.String(cluster),
		NodegroupName: aws.String(ng),
		NodeRole:      aws.String(fixtureNodeRoleARN),
		Subnets:       aws.StringSlice([]string{"subnet-aaa"}),
		ScalingConfig: &eks.NodegroupScalingConfig{
			MinSize:     aws.Int64(1),
			MaxSize:     aws.Int64(3),
			DesiredSize: aws.Int64(desired),
		},
	}
}

func TestReclaimOrphanedNodegroups_TerminatesStrandedWorkers(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	const cluster = "toc"
	seedActiveClusterWithToken(t, f, cluster)

	// CREATING left behind by a crashed launcher, workers already recorded.
	require.NoError(t, PutNodegroupRecord(t.Context(), f.kv, &NodegroupRecord{
		ClusterName: cluster, Name: "ng-stuck",
		Status:      eks.NodegroupStatusCreating,
		InstanceIDs: []string{"i-worker1", "i-worker2"},
	}))
	// CREATE_FAILED that still holds a partially-launched worker.
	require.NoError(t, PutNodegroupRecord(t.Context(), f.kv, &NodegroupRecord{
		ClusterName: cluster, Name: "ng-failed",
		Status:      eks.NodegroupStatusCreateFailed,
		InstanceIDs: []string{"i-worker3"},
	}))
	// ACTIVE must be left untouched.
	require.NoError(t, PutNodegroupRecord(t.Context(), f.kv, &NodegroupRecord{
		ClusterName: cluster, Name: "ng-active",
		Status:      eks.NodegroupStatusActive,
		InstanceIDs: []string{"i-worker9"},
	}))

	f.svc.reclaimOrphanedNodegroups(context.Background(), testAccountID, f.kv, cluster)

	var terminated []string
	for _, call := range f.worker.terminateCalls {
		terminated = append(terminated, call...)
	}
	assert.ElementsMatch(t, []string{"i-worker1", "i-worker2", "i-worker3"}, terminated)

	for _, ng := range []string{"ng-stuck", "ng-failed"} {
		got, err := GetNodegroupRecord(t.Context(), f.kv, cluster, ng)
		require.NoError(t, err)
		assert.Equal(t, eks.NodegroupStatusCreateFailed, got.Status, ng)
		assert.Empty(t, got.InstanceIDs, ng)
	}

	got, err := GetNodegroupRecord(t.Context(), f.kv, cluster, "ng-active")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusActive, got.Status)
	assert.Equal(t, []string{"i-worker9"}, got.InstanceIDs)
}

func TestNodegroupRecord_CRUDRoundTrip(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)
	kv, err := GetOrCreateAccountBucket(t.Context(), js, testAccountID)
	require.NoError(t, err)

	rec := &NodegroupRecord{
		ClusterName:    "c1",
		Name:           "ng1",
		Arn:            "arn:aws:eks:us-east-1:111122223333:nodegroup/c1/ng1/abc",
		Status:         eks.NodegroupStatusActive,
		Subnets:        []string{"subnet-aaa"},
		InstanceTypes:  []string{"t3.medium"},
		ScalingMin:     1,
		ScalingMax:     3,
		ScalingDesired: 2,
		InstanceIDs:    []string{"i-1", "i-2"},
	}
	require.NoError(t, PutNodegroupRecord(t.Context(), kv, rec))

	got, err := GetNodegroupRecord(t.Context(), kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, rec.InstanceIDs, got.InstanceIDs)
	assert.Equal(t, int64(2), got.ScalingDesired)

	list, err := ListNodegroupRecords(t.Context(), kv, "c1")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "ng1", list[0].Name)

	require.NoError(t, DeleteNodegroupRecord(t.Context(), kv, "c1", "ng1"))
	_, err = GetNodegroupRecord(t.Context(), kv, "c1", "ng1")
	assert.ErrorIs(t, err, ErrNodegroupNotFound)

	// Delete of an absent record is idempotent.
	require.NoError(t, DeleteNodegroupRecord(t.Context(), kv, "c1", "ng1"))
}

func TestBuildAgentUserData_Shape(t *testing.T) {
	t.Parallel()
	ud := buildAgentUserData(agentUserDataInput{
		ClusterName:   "c1",
		NodegroupName: "ng1",
		ServerURL:     "https://10.254.0.9:443",
		JoinToken:     "K10secret::server:xyz",
		NodeName:      "c1-ng1-abc123de",
	})

	assert.True(t, strings.HasPrefix(ud, "#cloud-config\n"))
	assert.Contains(t, ud, "SPINIFEX_K3S_ROLE=agent")
	assert.Contains(t, ud, "K3S_URL=https://10.254.0.9:443")
	assert.Contains(t, ud, "K3S_TOKEN=K10secret::server:xyz")
	assert.Contains(t, ud, "K3S_NODE_NAME=c1-ng1-abc123de")
	assert.Contains(t, ud, "SPINIFEX_NODEGROUP=ng1")
	assert.Contains(t, ud, agentEnvPath)
	// IMDS is served at the host tap, so no in-guest on-link route is emitted.
	assert.NotContains(t, ud, "169.254.169.254")
	assert.NotContains(t, ud, "/etc/local.d/imds-onlink-route.start")
	// Exactly one write_files block (single "write_files:" key).
	assert.Equal(t, 1, strings.Count(ud, "write_files:"))
}

func TestEnsureNodegroupSGRules_AuthorizesExpectedRules(t *testing.T) {
	t.Parallel()
	sg := newFakeSGProvisioner()

	require.NoError(t, EnsureNodegroupSGRules(context.Background(), sg, testAccountID, "c1", "sg-cp", "sg-ng"))

	require.Len(t, sg.authorizeCalls, 6)

	// Verify the apiserver rule: 6443/tcp on cpSG sourced from ngSG.
	var found6443 bool
	for _, call := range sg.authorizeCalls {
		require.Len(t, call.IpPermissions, 1)
		perm := call.IpPermissions[0]
		if aws.StringValue(call.GroupId) == "sg-cp" &&
			aws.StringValue(perm.IpProtocol) == "tcp" &&
			aws.Int64Value(perm.FromPort) == 6443 {
			require.Len(t, perm.UserIdGroupPairs, 1)
			assert.Equal(t, "sg-ng", aws.StringValue(perm.UserIdGroupPairs[0].GroupId))
			assert.Empty(t, perm.IpRanges, "rules must be group-to-group, not CIDR")
			found6443 = true
		}
	}
	assert.True(t, found6443, "expected agent→apiserver 6443/tcp rule")
}

func TestEnsureNodegroupSGRules_DuplicateRuleTolerated(t *testing.T) {
	t.Parallel()
	sg := newFakeSGProvisioner()
	sg.authorizeErr = errors.New(awserrors.ErrorInvalidPermissionDuplicate)

	require.NoError(t, EnsureNodegroupSGRules(context.Background(), sg, testAccountID, "c1", "sg-cp", "sg-ng"),
		"duplicate-rule error must be treated as success")
}

// A cluster created before the cluster SG keeps launching workers into its
// nodegroup SG with the control-plane cross rules.
func TestCreateNodegroup_OldLayoutClusterKeepsNodegroupSG(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	f.sg.createIDs = []string{"sg-old-cp", "sg-old-ng"}
	seedActiveClusterWithToken(t, f, "c1")
	f.sg.existing[ClusterNodegroupSGName("c1")+"|vpc-aaa"] = "sg-old-ng"
	markWorkersReady(t, f, "c1", "ng1", 1)

	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	require.Len(t, f.worker.runCalls, 1)
	assert.Equal(t, []string{"sg-old-ng"}, aws.StringValueSlice(f.worker.runCalls[0].SecurityGroupIds))
	assert.Len(t, f.sg.authorizeCalls, 6, "the cp<->ng cross rules are still ensured")
}

func TestCreateNodegroup_HappyPath(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	// Both workers register Ready → the Ready-gate lets the nodegroup go ACTIVE.
	markWorkersReady(t, f, "c1", "ng1", 2)
	out, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 2), testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.Nodegroup)
	// The create accepts the request as CREATING; worker launch runs async.
	assert.Equal(t, eks.NodegroupStatusCreating, aws.StringValue(out.Nodegroup.Status))
	assert.Equal(t, int64(2), aws.Int64Value(out.Nodegroup.ScalingConfig.DesiredSize))
	assert.True(t, strings.HasPrefix(aws.StringValue(out.Nodegroup.NodegroupArn),
		arn.FormatEKSNodegroup(f.svc.deps.Region, testAccountID, "c1", "ng1", "")))

	f.svc.WaitLaunches()

	// The async launch transitions the record to ACTIVE once workers run.
	active, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusActive, active.Status)

	// Two workers launched and tracked.
	assert.Len(t, f.worker.runCalls, 2)
	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Len(t, rec.InstanceIDs, 2)

	// Workers go through the customer path: no ManagedBy tag, SG = nodegroup SG.
	for _, call := range f.worker.runCalls {
		require.NotEmpty(t, call.SecurityGroupIds)
		assert.Equal(t, "subnet-aaa", aws.StringValue(call.SubnetId))
		for _, ts := range call.TagSpecifications {
			for _, tg := range ts.Tags {
				assert.NotEqual(t, "spinifex:managed-by", aws.StringValue(tg.Key))
			}
		}
	}

	// A cluster with no SG yet gets the cluster SG, created once with its self
	// rule, and every worker carries it.
	require.Len(t, f.sg.createCalls, 1)
	clusterSG := f.sg.existing[aws.StringValue(f.sg.createCalls[0].GroupName)+"|vpc-aaa"]
	assert.NotEmpty(t, f.sg.authorizeCalls)
	for _, call := range f.worker.runCalls {
		assert.Equal(t, []string{clusterSG}, aws.StringValueSlice(call.SecurityGroupIds))
	}

	// Duplicate create → ResourceInUseException.
	_, err = f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 2), testAccountID)
	require.EqualError(t, err, awserrors.ErrorEKSResourceInUse)
}

// Omitting diskSize must fall back to the AWS default rather than 0. A 0 skips
// the block device mapping entirely, which drops the worker onto the AMI's own
// volume — sized to hold the image and nothing else.
func TestCreateNodegroup_OmittedDiskSizeUsesAWSDefault(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	markWorkersReady(t, f, "c1", "ng1", 1)
	// createNGInput leaves DiskSize nil, which is the case being covered.
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, int64(defaultNodegroupDiskSizeGiB), rec.DiskSize)

	f.svc.WaitLaunches()

	// The default has to reach the launch, not just the record.
	require.Len(t, f.worker.runCalls, 1)
	bdms := f.worker.runCalls[0].BlockDeviceMappings
	require.Len(t, bdms, 1, "a defaulted diskSize must still produce a block device mapping")
	assert.Equal(t, int64(defaultNodegroupDiskSizeGiB), aws.Int64Value(bdms[0].Ebs.VolumeSize))
}

// A group created without updateConfig reads back AWS's default of
// maxUnavailable 1, and carries no resources while it is still CREATING.
func TestCreateNodegroup_DefaultUpdateConfigAndNoResourcesWhileCreating(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	markWorkersReady(t, f, "c1", "ng1", 1)
	out, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusCreating, aws.StringValue(out.Nodegroup.Status))
	assert.Equal(t, &eks.NodegroupUpdateConfig{MaxUnavailable: aws.Int64(1)}, out.Nodegroup.UpdateConfig)
	assert.Nil(t, out.Nodegroup.Resources)

	f.svc.WaitLaunches()

	desc, err := f.svc.DescribeNodegroup(context.Background(), &eks.DescribeNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusActive, aws.StringValue(desc.Nodegroup.Status))
	assert.Equal(t, &eks.NodegroupUpdateConfig{MaxUnavailable: aws.Int64(1)}, desc.Nodegroup.UpdateConfig)
	assert.NotNil(t, desc.Nodegroup.Resources)
}

// A GPU instance type must mark the record GPUEnabled with the matching
// vendor, so the worker-launch path resolves the GPU node AMI instead of the
// default eks-node AMI.
func TestCreateNodegroup_GPUInstanceTypeSetsGPUFields(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	in := createNGInput("c1", "ng-gpu", 1)
	in.InstanceTypes = aws.StringSlice([]string{"g5.xlarge"})

	markWorkersReady(t, f, "c1", "ng-gpu", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng-gpu")
	require.NoError(t, err)
	assert.True(t, rec.GPUEnabled)
	assert.Equal(t, "nvidia", rec.GPUVendor)

	f.svc.WaitLaunches()
}

// A GPU nodegroup create must auto-stage the nvidia-device-plugin addon so
// GPU-tainted nodes get nvidia.com/gpu allocatable without a manual CreateAddon.
func TestCreateNodegroup_GPUNodegroupStagesDevicePluginAddon(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	in := createNGInput("c1", "ng-gpu", 1)
	in.InstanceTypes = aws.StringSlice([]string{"g5.xlarge"})

	markWorkersReady(t, f, "c1", "ng-gpu", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	f.svc.WaitLaunches()

	rec, err := addon.Get(t.Context(), f.kv, "c1", addon.NvidiaDevicePlugin)
	require.NoError(t, err, "nvidia-device-plugin must be staged for a GPU nodegroup")
	assert.Equal(t, "0.17.4", rec.AddonVersion)
}

// A non-GPU nodegroup create must not stage nvidia-device-plugin — it stays
// dormant on non-GPU clusters, and it isn't user-visible in the catalog.
func TestCreateNodegroup_NonGPUNodegroupDoesNotStageDevicePluginAddon(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)

	f.svc.WaitLaunches()

	_, err = addon.Get(t.Context(), f.kv, "c1", addon.NvidiaDevicePlugin)
	require.ErrorIs(t, err, addon.ErrNotFound)
}

// A non-GPU instance type must leave the record's GPU fields unset, so the
// worker-launch path keeps resolving the default eks-node AMI.
func TestCreateNodegroup_NonGPUInstanceTypeClearsGPUFields(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.False(t, rec.GPUEnabled)
	assert.Empty(t, rec.GPUVendor)

	f.svc.WaitLaunches()
}

// DescribeNodegroup must surface GPU-ness to API clients via amiType, the
// real AWS field EKS uses to signal a GPU-flavored node AMI — even though the
// caller requested the plain AL2_x86_64 default.
func TestCreateNodegroup_GPUInstanceTypeExposesGPUAmiTypeInDescribe(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	in := createNGInput("c1", "ng-gpu", 1)
	in.InstanceTypes = aws.StringSlice([]string{"g5.xlarge"})

	markWorkersReady(t, f, "c1", "ng-gpu", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	out, err := f.svc.DescribeNodegroup(context.Background(), &eks.DescribeNodegroupInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng-gpu"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, eks.AMITypesAl2X8664Gpu, aws.StringValue(out.Nodegroup.AmiType))

	f.svc.WaitLaunches()
}

// A non-GPU nodegroup's DescribeNodegroup response must keep the plain amiType
// so the UI does not mistake it for a GPU nodegroup.
func TestCreateNodegroup_NonGPUInstanceTypeKeepsPlainAmiTypeInDescribe(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)

	out, err := f.svc.DescribeNodegroup(context.Background(), &eks.DescribeNodegroupInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, eks.AMITypesAl2X8664, aws.StringValue(out.Nodegroup.AmiType))

	f.svc.WaitLaunches()
}

// End-to-end: a GPU nodegroup's worker launch must resolve the GPU-tagged AMI
// over a coexisting plain eks-node AMI, not merely set the record's GPU fields.
func TestCreateNodegroup_GPUWorkerLaunchUsesGPUAMI(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	f.svc.deps.Image = &filteringK3sAMI{images: []*ec2.Image{
		{ImageId: aws.String("ami-eks-plain"), CreationDate: aws.String("2026-01-01T00:00:00.000Z"),
			Tags: []*ec2.Tag{{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByEKS)}}},
		{ImageId: aws.String("ami-eks-gpu"), CreationDate: aws.String("2026-06-01T00:00:00.000Z"),
			Tags: []*ec2.Tag{
				{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByEKS)},
				{Key: aws.String(tags.GPUVendorKey), Value: aws.String(tags.GPUVendorNVIDIA)},
			}},
	}}

	in := createNGInput("c1", "ng-gpu", 1)
	in.InstanceTypes = aws.StringSlice([]string{"g5.xlarge"})
	markWorkersReady(t, f, "c1", "ng-gpu", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	f.svc.WaitLaunches()

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng-gpu")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusActive, rec.Status)

	require.Len(t, f.worker.runCalls, 1)
	assert.Equal(t, "ami-eks-gpu", aws.StringValue(f.worker.runCalls[0].ImageId))
}

// A GPU nodegroup with no matching GPU AMI must fail, never fall back to the
// plain eks-node AMI (running a GPU workload on a driverless image is worse
// than a clear failure).
func TestCreateNodegroup_GPUWorkerLaunchNoGPUAMINoFallback(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	f.svc.deps.Image = &filteringK3sAMI{images: []*ec2.Image{
		{ImageId: aws.String("ami-eks-plain"), CreationDate: aws.String("2026-01-01T00:00:00.000Z"),
			Tags: []*ec2.Tag{{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByEKS)}}},
	}}

	in := createNGInput("c1", "ng-gpu", 1)
	in.InstanceTypes = aws.StringSlice([]string{"g5.xlarge"})
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	f.svc.WaitLaunches()

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng-gpu")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusCreateFailed, rec.Status)
	assert.Contains(t, rec.StatusReason, "resolve eks-node AMI")
	assert.Empty(t, f.worker.runCalls, "no worker must launch on the driverless plain AMI")
}

// Workers that launch but never register Ready (no rise in the cluster's Ready-
// node count) must drive the nodegroup to CREATE_FAILED, not a falsely-ACTIVE
// record. Instance IDs are retained so the reclaim path tears the workers down.
func TestCreateNodegroup_WorkersNeverReady_CreateFailed(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 2), testAccountID)
	require.NoError(t, err)

	// No markWorkersReady → NodeCount stays at the baseline; the Ready-gate times out.
	f.svc.WaitLaunches()

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusCreateFailed, rec.Status)
	assert.Contains(t, rec.StatusReason, "did not become Ready")
	assert.Len(t, rec.InstanceIDs, 2, "launched workers retained for the reclaim path")
}

// The Ready-gate must be scoped to each nodegroup's OWN workers
// (eks.amazonaws.com/nodegroup=<name>), never a cluster-wide tally: one
// nodegroup's Ready nodes must never mask another nodegroup whose own workers
// never registered. Regresses a bug where waitWorkersReady compared against the
// global cluster Ready-node count, so ng-a's Ready worker could have falsely
// satisfied ng-b's gate too.
func TestCreateNodegroup_ReadyGateScopedPerNodegroupNotGlobal(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	// Only ng-a's worker registers Ready; ng-b's worker never does. If the
	// Ready-gate were still scoped globally, the cluster-wide count (1) would
	// wrongly satisfy ng-b's gate too. Marked before the launch so ng-a's gate
	// never races the fixture's short Ready timeout.
	markWorkersReady(t, f, "c1", "ng-a", 1)

	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng-a", 1), testAccountID)
	require.NoError(t, err)
	_, err = f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng-b", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	ngA, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng-a")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusActive, ngA.Status, "ng-a's own Ready worker must activate it")

	ngB, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng-b")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusCreateFailed, ngB.Status,
		"ng-b must not be marked ACTIVE by ng-a's Ready nodes — its own workers never registered")
	assert.Contains(t, ngB.StatusReason, "did not become Ready")
}

// A worker launch that fails transiently (QMP timeout / host pressure) must be
// retried, not abandon the nodegroup at its first failed RunInstances call —
// the relaunch converges to desired capacity within the retry budget.
func TestCreateNodegroup_RelaunchesOnWorkerLaunchFailure(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	// The first RunInstances call fails; the retry must relaunch the shortfall
	// and succeed on its next attempt instead of leaving the nodegroup stuck.
	f.worker.runErr = errors.New("qmp: timeout waiting for launch")
	f.worker.failNextN = 1
	// The failed attempt is slow, as on a loaded host; it must still be retried.
	slowFirst := true
	f.worker.beforeRun = func(*ec2.RunInstancesInput) {
		if slowFirst {
			slowFirst = false
			time.Sleep(50 * time.Millisecond)
		}
	}

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)

	f.svc.WaitLaunches()

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusActive, rec.Status,
		"the retried launch must converge to ACTIVE, not CREATE_FAILED")
	assert.Len(t, rec.InstanceIDs, 1)
	assert.GreaterOrEqual(t, len(f.worker.runCalls), 2, "must have retried after the first failed launch")
}

// A worker launch that keeps failing must still terminate (CREATE_FAILED) once
// the retry budget is exhausted — retrying must never hang the nodegroup
// forever — while having genuinely retried at least once before giving up.
func TestCreateNodegroup_WorkerLaunchFailureExhaustsRetryBudget(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	f.worker.runErr = errors.New("qmp: timeout waiting for launch")

	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, eks.NodegroupStatusCreateFailed, rec.Status)
	assert.Contains(t, rec.StatusReason, "worker launch shortfall after 3 attempt(s)")
	assert.Len(t, f.worker.runCalls, 3, "must spend the whole attempt budget before giving up")
}

func TestCreateNodegroup_DiskSizePropagatesToBlockDeviceMapping(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	in := createNGInput("c1", "ng1", 1)
	in.DiskSize = aws.Int64(30)
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	f.svc.WaitLaunches()

	require.Len(t, f.worker.runCalls, 1)
	bdm := f.worker.runCalls[0].BlockDeviceMappings
	require.Len(t, bdm, 1)
	require.NotNil(t, bdm[0].Ebs)
	assert.Equal(t, int64(30), aws.Int64Value(bdm[0].Ebs.VolumeSize))
}

func TestCreateNodegroup_ClusterNotActive(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	require.NoError(t, PutClusterMeta(t.Context(), f.kv, &ClusterMeta{
		Name:               "c1",
		Status:             ClusterStatusCreating,
		ControlPlaneENIIP:  "10.0.1.42",
		ResourcesVpcConfig: &ClusterVpcConfig{VpcId: "vpc-aaa"},
	}))

	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorEKSResourceInUse, code)
	assert.Equal(t, "Cluster: c1 is not in a valid state", msg)
}

func TestCreateNodegroup_UnknownCluster(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("ghost", "ng1", 1), testAccountID)
	require.Equal(t, awserrors.ErrorEKSResourceNotFound, awserrors.ValidErrorCodeFromError(err))
}

func TestDescribeAndListNodegroups(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	desc, err := f.svc.DescribeNodegroup(context.Background(), &eks.DescribeNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "ng1", aws.StringValue(desc.Nodegroup.NodegroupName))
	assert.Equal(t, "c1", aws.StringValue(desc.Nodegroup.ClusterName))

	list, err := f.svc.ListNodegroups(context.Background(), &eks.ListNodegroupsInput{ClusterName: aws.String("c1")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []string{"ng1"}, aws.StringValueSlice(list.Nodegroups))

	_, err = f.svc.DescribeNodegroup(context.Background(), &eks.DescribeNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ghost"),
	}, testAccountID)
	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorEKSResourceNotFound, code)
}

func TestUpdateNodegroupConfig_ScaleUpAndDown(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()
	require.Len(t, f.worker.runCalls, 1)

	// Scale up 1 → 3: two new workers launched.
	upOut, err := f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
		ScalingConfig: &eks.NodegroupScalingConfig{DesiredSize: aws.Int64(3)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, eks.UpdateStatusSuccessful, aws.StringValue(upOut.Update.Status))
	assert.Len(t, f.worker.runCalls, 3)
	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Len(t, rec.InstanceIDs, 3)

	// Scale down 3 → 1: surplus (last two) terminated.
	_, err = f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
		ScalingConfig: &eks.NodegroupScalingConfig{DesiredSize: aws.Int64(1)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, f.worker.terminateCalls, 1)
	assert.Len(t, f.worker.terminateCalls[0], 2)
	rec, err = GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Len(t, rec.InstanceIDs, 1)
}

// A minimum above the desired size is refused before the reconcile acts, so the
// only worker survives and the record keeps its sizes.
func TestUpdateNodegroupConfig_MinAboveDesiredRefusedWithoutTerminate(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	_, err = f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
		ScalingConfig: &eks.NodegroupScalingConfig{MinSize: aws.Int64(1), MaxSize: aws.Int64(1), DesiredSize: aws.Int64(0)},
	}, testAccountID)
	assert.Equal(t, awserrors.ErrorEKSInvalidParameter, awserrors.ValidErrorCodeFromError(err))
	assert.ErrorContains(t, err, "Minimum capacity 1 can't be greater than desired size 0")
	assert.Empty(t, f.worker.terminateCalls)
	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, int64(1), rec.ScalingDesired)
	assert.Equal(t, int64(3), rec.ScalingMax)
	assert.Len(t, rec.InstanceIDs, 1)
}

func TestCreateNodegroup_MinAboveDesiredRefusedWithoutLaunch(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	in := createNGInput("c1", "ng1", 1)
	in.ScalingConfig.MinSize = aws.Int64(2)

	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	assert.Equal(t, awserrors.ErrorEKSInvalidParameter, awserrors.ValidErrorCodeFromError(err))
	assert.ErrorContains(t, err, "Minimum capacity 2 can't be greater than desired size 1")
	f.svc.WaitLaunches()
	assert.Empty(t, f.worker.runCalls)
	_, err = GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.ErrorIs(t, err, ErrNodegroupNotFound)
}

// TestUpdateNodegroupConfig_ConcurrentScaleUpConverges proves the CAS reconcile
// fixes the lost-update overshoot: two overlapping scale-up requests (UI +
// terraform retry) must converge to exactly desired, not double-launch. Pre-fix
// each read current=1 and launched desired-current=2, yielding 5 live workers.
func TestUpdateNodegroupConfig_ConcurrentScaleUpConverges(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()
	require.Len(t, f.worker.runCalls, 1)

	const goroutines = 2
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, goroutines)
	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
				ClusterName:   aws.String("c1"),
				NodegroupName: aws.String("ng1"),
				ScalingConfig: &eks.NodegroupScalingConfig{DesiredSize: aws.Int64(3)},
			}, testAccountID)
		}(i)
	}
	close(start)
	wg.Wait()
	for _, e := range errs {
		require.NoError(t, e)
	}

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Len(t, rec.InstanceIDs, 3, "record must converge to desired=3, not overshoot")

	// Net live workers (Run − Terminate) must equal desired: a surplus VM launched
	// under the exact-boundary race is terminated, never left running.
	assert.Equal(t, 3, f.worker.runCount()-f.worker.terminatedCount(),
		"net live workers must equal desired=3")
}

// TestUpdateNodegroupConfig_CapacityErrorSurfacesCode proves an out-of-capacity
// scale returns the bare InsufficientInstanceCapacity code (gateway maps to 503),
// not a wrapped string the gateway sanitizes to 500. A generic launcher failure
// still wraps, staying an opaque 500.
func TestUpdateNodegroupConfig_CapacityErrorSurfacesCode(t *testing.T) {
	t.Parallel()
	scaleUpWithRunErr := func(t *testing.T, runErr error) error {
		f := newEKSServiceFixture(t)
		seedActiveClusterWithToken(t, f, "c1")
		markWorkersReady(t, f, "c1", "ng1", 1)
		_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
		require.NoError(t, err)
		f.svc.WaitLaunches()

		f.worker.runErr = runErr
		_, err = f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
			ClusterName:   aws.String("c1"),
			NodegroupName: aws.String("ng1"),
			ScalingConfig: &eks.NodegroupScalingConfig{DesiredSize: aws.Int64(3)},
		}, testAccountID)
		return err
	}

	t.Run("capacity code preserved", func(t *testing.T) {
		t.Parallel()
		err := scaleUpWithRunErr(t, errors.New(awserrors.ErrorInsufficientInstanceCapacity))
		require.EqualError(t, err, awserrors.ErrorInsufficientInstanceCapacity)
	})

	t.Run("wrapped capacity code preserved", func(t *testing.T) {
		t.Parallel()
		wrapped := fmt.Errorf("launch on node-1: %w", errors.New(awserrors.ErrorInsufficientInstanceCapacity))
		err := scaleUpWithRunErr(t, wrapped)
		require.EqualError(t, err, wrapped.Error())
		code, ok := awserrors.ResolveErrorCode(err)
		assert.True(t, ok)
		assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, code)
	})

	t.Run("opaque error wrapped", func(t *testing.T) {
		t.Parallel()
		err := scaleUpWithRunErr(t, errors.New("kvm: out of host memory"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "launch workers:")
	})
}

func TestDeleteNodegroup_ReapedGroupIsGoneAndRepeatDeleteIsNotFound(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	markWorkersReady(t, f, "c1", "ng1", 2)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 2), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	_, err = f.svc.DeleteNodegroup(context.Background(), &eks.DeleteNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.NoError(t, err)
	_, err = f.svc.NewNodegroupDeletingReaper().Sweep(context.Background())
	require.NoError(t, err)
	f.svc.WaitNodegroupDeletes()
	require.Len(t, f.worker.terminateCalls, 1)
	assert.Len(t, f.worker.terminateCalls[0], 2)

	_, err = GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	assert.ErrorIs(t, err, ErrNodegroupNotFound)

	// Once the reaper has finished the group is gone: ResourceNotFoundException.
	_, err = f.svc.DeleteNodegroup(context.Background(), &eks.DeleteNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorEKSResourceNotFound, code)
}

// TestSelectWorkerHost_NoSchedulerOrCapacity returns "" so the caller falls back
// to a local launch when no scheduler is wired or no host has free capacity.
func TestSelectWorkerHost_NoSchedulerOrCapacity(t *testing.T) {
	t.Parallel()
	s := &EKSServiceImpl{deps: EKSServiceDeps{}}
	require.Empty(t, s.selectWorkerHost(context.Background(), "t3.medium", nil))

	s = &EKSServiceImpl{deps: EKSServiceDeps{Scheduler: &fakeHostScheduler{}}}
	require.Empty(t, s.selectWorkerHost(context.Background(), "t3.medium", nil))
}

// mapHostScheduler is a HostScheduler stub with an explicit instance->host map,
// so a test can give every worker a distinct ID (which the fakeHostScheduler's
// "i-<node>" convention cannot, collapsing same-host workers).
type mapHostScheduler struct {
	hosts     []string
	placement map[string]string
}

var _ HostScheduler = (*mapHostScheduler)(nil)

func (m *mapHostScheduler) SchedulableHosts(context.Context, string) []string { return m.hosts }

func (m *mapHostScheduler) InstanceHosts(_ context.Context, ids []string) map[string]string {
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		if h, ok := m.placement[id]; ok {
			out[id] = h
		}
	}
	return out
}

// TestSelectWorkerHost_SpreadsThenPacks confirms sequential single-worker
// launches fan out one-per-host before doubling up, the fix for all workers
// landing on a single node.
func TestSelectWorkerHost_SpreadsThenPacks(t *testing.T) {
	t.Parallel()
	hosts := []string{"nodeA", "nodeB", "nodeC"}
	sched := &mapHostScheduler{hosts: hosts, placement: map[string]string{}}
	s := &EKSServiceImpl{deps: EKSServiceDeps{Scheduler: sched}}

	placed := map[string]int{}
	var workerIDs []string
	for i := range 6 {
		host := s.selectWorkerHost(context.Background(), "t3.medium", workerIDs)
		require.Contains(t, hosts, host)
		placed[host]++
		id := "i-w" + strconv.Itoa(i)
		sched.placement[id] = host
		workerIDs = append(workerIDs, id)
	}

	// 6 workers across 3 hosts spread evenly: exactly 2 per host, none starved.
	for _, h := range hosts {
		require.Equal(t, 2, placed[h], "host %s should hold 2 of 6 workers", h)
	}
}

// TestNodegroupRecordToAWS_LaunchTemplateCapacityTypeReleaseVersion pins bead
// B: launchTemplate/capacityType/releaseVersion must round-trip through the
// projection, and a record from before these fields existed must project
// exactly as it always has (no field, not a synthesised value).
func TestNodegroupRecordToAWS_LaunchTemplateCapacityTypeReleaseVersion(t *testing.T) {
	cases := []struct {
		name               string
		rec                *NodegroupRecord
		wantLaunchTemplate *eks.LaunchTemplateSpecification
		wantCapacityType   *string
		wantReleaseVersion *string
	}{
		{
			name: "fields set at create are echoed back",
			rec: &NodegroupRecord{
				ClusterName:    "c1",
				Name:           "ng1",
				Status:         eks.NodegroupStatusActive,
				LaunchTemplate: &NodegroupLaunchTemplate{ID: "lt-123", Name: "my-lt", Version: "3"},
				CapacityType:   eks.CapacityTypesSpot,
				ReleaseVersion: "1.32.0-20240307",
			},
			wantLaunchTemplate: &eks.LaunchTemplateSpecification{
				Id: aws.String("lt-123"), Name: aws.String("my-lt"), Version: aws.String("3"),
			},
			wantCapacityType:   aws.String(eks.CapacityTypesSpot),
			wantReleaseVersion: aws.String("1.32.0-20240307"),
		},
		{
			name:               "zero-value record predating the fields projects unchanged",
			rec:                &NodegroupRecord{ClusterName: "c1", Name: "ng1", Status: eks.NodegroupStatusActive},
			wantLaunchTemplate: nil,
			wantCapacityType:   nil,
			wantReleaseVersion: nil,
		},
		{
			// Spinifex does no id/name resolution the way real AWS does, so a
			// caller who supplied only name must not get id back as "" — that
			// contradicts the provider's Optional+Computed launch_template.id.
			name: "only name set projects id and version as nil, not empty strings",
			rec: &NodegroupRecord{
				ClusterName:    "c1",
				Name:           "ng1",
				Status:         eks.NodegroupStatusActive,
				LaunchTemplate: &NodegroupLaunchTemplate{Name: "my-lt"},
			},
			wantLaunchTemplate: &eks.LaunchTemplateSpecification{Name: aws.String("my-lt")},
			wantCapacityType:   nil,
			wantReleaseVersion: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := nodegroupRecordToAWS(tc.rec)
			require.NotNil(t, out)
			// assert.Equal on the struct pointer already fails if an unset
			// subfield comes back as aws.String("") instead of a nil pointer.
			assert.Equal(t, tc.wantLaunchTemplate, out.LaunchTemplate)
			assert.Equal(t, tc.wantCapacityType, out.CapacityType)
			assert.Equal(t, tc.wantReleaseVersion, out.ReleaseVersion)
		})
	}
}

// TestNodegroupRecordToAWS_TaintsAndUpdateConfig pins bead G's projection half:
// taints/updateConfig must round-trip, and a zero-value record predating them
// must project with both fields absent, exactly as it does today.
func TestNodegroupRecordToAWS_TaintsAndUpdateConfig(t *testing.T) {
	cases := []struct {
		name             string
		rec              *NodegroupRecord
		wantTaints       []*eks.Taint
		wantUpdateConfig *eks.NodegroupUpdateConfig
	}{
		{
			name: "fields set are echoed back",
			rec: &NodegroupRecord{
				ClusterName: "c1",
				Name:        "ng1",
				Status:      eks.NodegroupStatusActive,
				Taints: []NodegroupTaint{
					{Key: "dedicated", Value: "gpu", Effect: eks.TaintEffectNoSchedule},
				},
				UpdateConfig: &NodegroupUpdateConfig{MaxUnavailable: 1},
			},
			wantTaints: []*eks.Taint{
				{Key: aws.String("dedicated"), Value: aws.String("gpu"), Effect: aws.String(eks.TaintEffectNoSchedule)},
			},
			wantUpdateConfig: &eks.NodegroupUpdateConfig{MaxUnavailable: aws.Int64(1)},
		},
		{
			name:             "zero-value record predating the fields projects unchanged",
			rec:              &NodegroupRecord{ClusterName: "c1", Name: "ng1", Status: eks.NodegroupStatusActive},
			wantTaints:       nil,
			wantUpdateConfig: nil,
		},
		{
			// Value is optional on a real taint; an unset one must come back nil,
			// not aws.String(""), mirroring the launch template subfield guard.
			name: "taint with no value projects value as nil, not empty string",
			rec: &NodegroupRecord{
				ClusterName: "c1",
				Name:        "ng1",
				Status:      eks.NodegroupStatusActive,
				Taints:      []NodegroupTaint{{Key: "dedicated", Effect: eks.TaintEffectNoSchedule}},
			},
			wantTaints: []*eks.Taint{
				{Key: aws.String("dedicated"), Effect: aws.String(eks.TaintEffectNoSchedule)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := nodegroupRecordToAWS(tc.rec)
			require.NotNil(t, out)
			assert.Equal(t, tc.wantTaints, out.Taints)
			assert.Equal(t, tc.wantUpdateConfig, out.UpdateConfig)
		})
	}
}

// TestNodegroupRecordToAWS_LabelsAlwaysPresent pins labels as a map even when
// the node group has none. AWS always returns the field, and the provider reads
// it as Optional+Computed, so a nil reads as a contradicted computed value.
func TestNodegroupRecordToAWS_LabelsAlwaysPresent(t *testing.T) {
	t.Parallel()
	out := nodegroupRecordToAWS(&NodegroupRecord{
		ClusterName: "c1", Name: "ng1", Status: eks.NodegroupStatusActive,
	})
	require.NotNil(t, out)
	assert.NotNil(t, out.Labels)
	assert.Empty(t, out.Labels)

	withLabels := nodegroupRecordToAWS(&NodegroupRecord{
		ClusterName: "c1", Name: "ng1", Status: eks.NodegroupStatusActive,
		Labels: map[string]string{"team": "core"},
	})
	require.NotNil(t, withLabels)
	assert.Equal(t, map[string]*string{"team": aws.String("core")}, withLabels.Labels)
}

// TestNodegroupRecordToAWS_HealthAlwaysPresent pins Health as a non-nil object
// with a zero-length issues list when healthy, and the NodeCreationFailure
// issue when set, via jsonutil.BuildJSON so a dropped nil-slice key is caught.
func TestNodegroupRecordToAWS_HealthAlwaysPresent(t *testing.T) {
	t.Parallel()
	healthy := nodegroupRecordToAWS(&NodegroupRecord{
		ClusterName: "c1", Name: "ng1", Status: eks.NodegroupStatusActive,
	})
	require.NotNil(t, healthy)
	require.NotNil(t, healthy.Health)
	assert.NotNil(t, healthy.Health.Issues)
	assert.Empty(t, healthy.Health.Issues)

	healthyJSON, err := jsonutil.BuildJSON(healthy)
	require.NoError(t, err)
	var healthyDecoded map[string]any
	require.NoError(t, json.Unmarshal(healthyJSON, &healthyDecoded))
	health, ok := healthyDecoded["health"].(map[string]any)
	require.True(t, ok, "health key must survive marshalling for a healthy node group")
	issues, ok := health["issues"].([]any)
	require.True(t, ok, "issues key must survive marshalling as an empty list, not be dropped")
	assert.Empty(t, issues)

	unhealthy := nodegroupRecordToAWS(&NodegroupRecord{
		ClusterName: "c1", Name: "ng1", Status: eks.NodegroupStatusCreateFailed,
		StatusReason: "capacity unavailable", InstanceIDs: []string{"i-aaa"},
	})
	require.NotNil(t, unhealthy)
	require.NotNil(t, unhealthy.Health)
	require.Len(t, unhealthy.Health.Issues, 1)
	assert.Equal(t, eks.NodegroupIssueCodeNodeCreationFailure, aws.StringValue(unhealthy.Health.Issues[0].Code))
	assert.Equal(t, "capacity unavailable", aws.StringValue(unhealthy.Health.Issues[0].Message))
	assert.Equal(t, []string{"i-aaa"}, aws.StringValueSlice(unhealthy.Health.Issues[0].ResourceIds))

	unhealthyJSON, err := jsonutil.BuildJSON(unhealthy)
	require.NoError(t, err)
	var unhealthyDecoded map[string]any
	require.NoError(t, json.Unmarshal(unhealthyJSON, &unhealthyDecoded))
	uHealth, ok := unhealthyDecoded["health"].(map[string]any)
	require.True(t, ok)
	uIssues, ok := uHealth["issues"].([]any)
	require.True(t, ok)
	require.Len(t, uIssues, 1)
}

// TestCreateNodegroup_CapturesLaunchTemplateCapacityTypeReleaseVersion proves
// the create path stores exactly what the caller asked for, not a value
// resolved at describe time — launchTemplate is force-new, so a mismatch here
// would replace the node group on the very next plan.
func TestCreateNodegroup_CapturesLaunchTemplateCapacityTypeReleaseVersion(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	in := createNGInput("c1", "ng1", 1)
	in.LaunchTemplate = &eks.LaunchTemplateSpecification{Id: aws.String("lt-abc"), Version: aws.String("2")}
	in.CapacityType = aws.String(eks.CapacityTypesSpot)
	in.ReleaseVersion = aws.String("1.32.0-20240307")

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	require.NotNil(t, rec.LaunchTemplate)
	assert.Equal(t, "lt-abc", rec.LaunchTemplate.ID)
	assert.Equal(t, "2", rec.LaunchTemplate.Version)
	assert.Equal(t, eks.CapacityTypesSpot, rec.CapacityType)
	assert.Equal(t, "1.32.0-20240307", rec.ReleaseVersion)

	f.svc.WaitLaunches()
}

// TestCreateNodegroup_OmittedCapacityTypeAndReleaseVersionUseDefaults proves an
// omitted capacityType/releaseVersion falls back to a fixed value (AWS's own
// ON_DEMAND default, and a named placeholder) rather than staying empty, which
// would omit the field from every future DescribeNodegroup.
func TestCreateNodegroup_OmittedCapacityTypeAndReleaseVersionUseDefaults(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Equal(t, eks.CapacityTypesOnDemand, rec.CapacityType)
	assert.Equal(t, defaultNodegroupReleaseVersion, rec.ReleaseVersion)
	assert.Nil(t, rec.LaunchTemplate)

	f.svc.WaitLaunches()
}

// TestCreateNodegroup_CapturesTaints proves taints supplied to CreateNodegroup
// land on the record, the other missing half of bead G alongside updateConfig.
func TestCreateNodegroup_CapturesTaints(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")

	in := createNGInput("c1", "ng1", 1)
	in.Taints = []*eks.Taint{
		{Key: aws.String("dedicated"), Value: aws.String("gpu"), Effect: aws.String(eks.TaintEffectNoSchedule)},
	}

	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	require.Len(t, rec.Taints, 1)
	assert.Equal(t, "dedicated", rec.Taints[0].Key)
	assert.Equal(t, eks.TaintEffectNoSchedule, rec.Taints[0].Effect)

	f.svc.WaitLaunches()
}

// TestApplyTaintUpdate exercises the keying rule directly: upsert matches on
// (key, effect) so a same-key different-effect taint is never clobbered, and
// remove deletes only the matching pair.
func TestApplyTaintUpdate(t *testing.T) {
	t.Parallel()
	existing := []NodegroupTaint{
		{Key: "a", Value: "1", Effect: eks.TaintEffectNoSchedule},
		{Key: "b", Value: "1", Effect: eks.TaintEffectPreferNoSchedule},
	}

	updated := applyTaintUpdate(existing, &eks.UpdateTaintsPayload{
		AddOrUpdateTaints: []*eks.Taint{
			{Key: aws.String("a"), Value: aws.String("2"), Effect: aws.String(eks.TaintEffectNoSchedule)},
			{Key: aws.String("c"), Value: aws.String("1"), Effect: aws.String(eks.TaintEffectNoExecute)},
		},
	})
	require.Len(t, updated, 3)
	assert.Contains(t, updated, NodegroupTaint{Key: "a", Value: "2", Effect: eks.TaintEffectNoSchedule})
	assert.Contains(t, updated, NodegroupTaint{Key: "c", Value: "1", Effect: eks.TaintEffectNoExecute})

	removed := applyTaintUpdate(updated, &eks.UpdateTaintsPayload{
		RemoveTaints: []*eks.Taint{{Key: aws.String("a"), Effect: aws.String(eks.TaintEffectNoSchedule)}},
	})
	assert.NotContains(t, removed, NodegroupTaint{Key: "a", Value: "2", Effect: eks.TaintEffectNoSchedule})
	assert.Contains(t, removed, NodegroupTaint{Key: "b", Value: "1", Effect: eks.TaintEffectPreferNoSchedule})

	assert.Equal(t, removed, applyTaintUpdate(removed, nil))
}

// TestUpdateNodegroupConfig_HonoursTaintsAndUpdateConfig pins the fix for the
// convergence trap: updateNodegroupConfig used to accept Taints/UpdateConfig,
// silently drop both, and still report SUCCESSFUL, so a caller's plan never
// converged and never errored either. It must now record what was asked for
// and hand it back on the next Describe.
func TestUpdateNodegroupConfig_HonoursTaintsAndUpdateConfig(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	out, err := f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
		Taints: &eks.UpdateTaintsPayload{
			AddOrUpdateTaints: []*eks.Taint{
				{Key: aws.String("dedicated"), Value: aws.String("gpu"), Effect: aws.String(eks.TaintEffectNoSchedule)},
			},
		},
		UpdateConfig: &eks.NodegroupUpdateConfig{MaxUnavailable: aws.Int64(2)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, eks.UpdateStatusSuccessful, aws.StringValue(out.Update.Status))

	rec, err := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	require.Len(t, rec.Taints, 1)
	assert.Equal(t, "dedicated", rec.Taints[0].Key)
	require.NotNil(t, rec.UpdateConfig)
	assert.Equal(t, int64(2), rec.UpdateConfig.MaxUnavailable)

	// A repeat DescribeNodegroup must read the applied update back, so a plan
	// converges instead of asking for the same change on every apply.
	desc, err := f.svc.DescribeNodegroup(context.Background(), &eks.DescribeNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Nodegroup.Taints, 1)
	assert.Equal(t, "dedicated", aws.StringValue(desc.Nodegroup.Taints[0].Key))
	require.NotNil(t, desc.Nodegroup.UpdateConfig)
	assert.Equal(t, int64(2), aws.Int64Value(desc.Nodegroup.UpdateConfig.MaxUnavailable))

	// Removing the taint must delete it from the record too, by (key, effect).
	_, err = f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
		Taints: &eks.UpdateTaintsPayload{
			RemoveTaints: []*eks.Taint{{Key: aws.String("dedicated"), Effect: aws.String(eks.TaintEffectNoSchedule)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	rec, err = GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	assert.Empty(t, rec.Taints)
}

func TestNodegroupCalls_MissingNodegroupVsMissingCluster(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	ctx := context.Background()

	calls := map[string]func(cluster string) error{
		"DescribeNodegroup": func(cluster string) error {
			_, err := f.svc.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{
				ClusterName: aws.String(cluster), NodegroupName: aws.String("ghost"),
			}, testAccountID)
			return err
		},
		"UpdateNodegroupConfig": func(cluster string) error {
			_, err := f.svc.UpdateNodegroupConfig(ctx, &eks.UpdateNodegroupConfigInput{
				ClusterName: aws.String(cluster), NodegroupName: aws.String("ghost"),
				ScalingConfig: &eks.NodegroupScalingConfig{DesiredSize: aws.Int64(1)},
			}, testAccountID)
			return err
		},
		"DeleteNodegroup": func(cluster string) error {
			_, err := f.svc.DeleteNodegroup(ctx, &eks.DeleteNodegroupInput{
				ClusterName: aws.String(cluster), NodegroupName: aws.String("ghost"),
			}, testAccountID)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name+"/missing nodegroup", func(t *testing.T) {
			t.Parallel()
			code, msg, ok := awserrors.ResolveErrorDetail(call("c1"))
			require.True(t, ok)
			assert.Equal(t, awserrors.ErrorEKSResourceNotFound, code)
			assert.Equal(t, "The requested resource does not exist.", msg)
		})
		t.Run(name+"/missing cluster", func(t *testing.T) {
			t.Parallel()
			code, msg, ok := awserrors.ResolveErrorDetail(call("nope"))
			require.True(t, ok)
			assert.Equal(t, awserrors.ErrorEKSResourceNotFound, code)
			assert.Equal(t, "No cluster found for name: nope.", msg)
		})
	}
}

func TestNodegroupCalls_UnreadableClusterSurfacesError(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	ctx := t.Context()
	_, err := f.kv.Put(ctx, ClusterMetaKey("c1"), []byte("{not json"))
	require.NoError(t, err)
	require.NoError(t, PutNodegroupRecord(ctx, f.kv, &NodegroupRecord{ClusterName: "c1", Name: "ng1"}))

	_, err = f.svc.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.ErrorContains(t, err, "unmarshal cluster meta")

	_, err = f.svc.DeleteNodegroup(ctx, &eks.DeleteNodegroupInput{
		ClusterName: aws.String("c1"), NodegroupName: aws.String("ng1"),
	}, testAccountID)
	require.ErrorContains(t, err, "unmarshal cluster meta")
	_, err = GetNodegroupRecord(ctx, f.kv, "c1", "ng1")
	require.NoError(t, err, "a failed cluster read must not delete the node group")
}

// With GPU images of both architectures imported, a node group boots the
// image of its type's architecture and reports the matching GPU AMI type.
func TestCreateNodegroup_GPUImageMatchesTypeArchitecture(t *testing.T) {
	t.Parallel()
	gpuImage := func(id, arch, created string) *ec2.Image {
		return &ec2.Image{ImageId: aws.String(id), Architecture: aws.String(arch), CreationDate: aws.String(created),
			Tags: []*ec2.Tag{
				{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByEKS)},
				{Key: aws.String(tags.GPUVendorKey), Value: aws.String(tags.GPUVendorNVIDIA)},
			}}
	}
	cases := []struct{ typ, ami, amiType string }{
		{"gb10.small", "ami-gpu-arm", amiTypeAL2023ARM64NVIDIA},
		{"g5.xlarge", "ami-gpu-x86", eks.AMITypesAl2X8664Gpu},
	}
	for _, tc := range cases {
		f := newEKSServiceFixture(t)
		seedActiveClusterWithToken(t, f, "c1")
		f.svc.deps.Image = &filteringK3sAMI{images: []*ec2.Image{
			gpuImage("ami-gpu-x86", "x86_64", "2026-06-01T00:00:00.000Z"),
			gpuImage("ami-gpu-arm", "arm64", "2026-01-01T00:00:00.000Z"),
		}}
		in := createNGInput("c1", "ng-gpu", 1)
		in.InstanceTypes = aws.StringSlice([]string{tc.typ})
		markWorkersReady(t, f, "c1", "ng-gpu", 1)
		out, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
		require.NoError(t, err, tc.typ)
		assert.Equal(t, tc.amiType, aws.StringValue(out.Nodegroup.AmiType), tc.typ)
		f.svc.WaitLaunches()

		require.Len(t, f.worker.runCalls, 1, tc.typ)
		assert.Equal(t, tc.ami, aws.StringValue(f.worker.runCalls[0].ImageId), tc.typ)
	}
}
