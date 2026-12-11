package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	types "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	ec2placementgroup "github.com/mulgadc/spinifex/spinifex/domains/ec2/placementgroup"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestHostScheduler ends each node.status fan-out once every fake node has
// replied, so slow replies under load are not lost.
// The long window only bounds a test whose fakes never answer.
func newTestHostScheduler(nc *nats.Conn, nodes int) HostScheduler {
	return &natsHostScheduler{
		nc:            nc,
		fanoutTimeout: time.Minute,
		expectReplies: map[string]int{types.NodeStatusSubject: nodes},
	}
}

// serveNodeStatus replies to spinifex.node.status fan-outs with the given node
// snapshots so the NATS host scheduler can be exercised end-to-end.
func serveNodeStatus(t *testing.T, nc *nats.Conn, nodes []types.NodeStatusResponse) {
	t.Helper()
	sub, err := nc.Subscribe("spinifex.node.status", func(msg *nats.Msg) {
		for _, n := range nodes {
			data, _ := json.Marshal(n)
			_ = nc.Publish(msg.Reply, data)
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

// TestNATSHostScheduler_SchedulableHosts covers both fit paths: customer types
// fit on advertised per-type Available; system types fit on raw headroom.
func TestNATSHostScheduler_SchedulableHosts(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	serveNodeStatus(t, nc, []types.NodeStatusResponse{
		{
			Node: "nodeA", TotalVCPU: 32, TotalMemGB: 128,
			InstanceTypes: []types.InstanceTypeCap{{Name: "t3.medium", Available: 3}},
		},
		{
			Node: "nodeB", TotalVCPU: 0, TotalMemGB: 0,
			InstanceTypes: []types.InstanceTypeCap{{Name: "t3.medium", Available: 0}},
		},
	})
	sched := newTestHostScheduler(nc, 2)

	// Customer type: only the node advertising free capacity is schedulable.
	require.Equal(t, []string{"nodeA"}, sched.SchedulableHosts(context.Background(), "t3.medium"))

	// System type: fit is decided by raw headroom, so the drained node drops out.
	sysHosts := sched.SchedulableHosts(context.Background(), defaultK3sServerInstanceType)
	sort.Strings(sysHosts)
	require.Equal(t, []string{"nodeA"}, sysHosts)

	// Unknown system type yields no hosts.
	require.Empty(t, sched.SchedulableHosts(context.Background(), "sys.bogus"))
}

// TestSpreadHostsByAZ_DistinctAZs covers the common case: with at least as many
// AZs as hosts, round-robin visits every AZ once before repeating any of them,
// so a prefix of the result spans distinct AZs.
func TestSpreadHostsByAZ_DistinctAZs(t *testing.T) {
	t.Parallel()
	hosts := []azHost{
		{node: "node-1", az: "az-a"},
		{node: "node-2", az: "az-b"},
		{node: "node-3", az: "az-a"},
		{node: "node-4", az: "az-c"},
	}
	out := spreadHostsByAZ(hosts)
	require.Len(t, out, 4)

	// First 3 picks (one per AZ) must land on 3 distinct AZs.
	azOf := map[string]string{"node-1": "az-a", "node-2": "az-b", "node-3": "az-a", "node-4": "az-c"}
	seen := make(map[string]bool)
	for _, n := range out[:3] {
		seen[azOf[n]] = true
	}
	assert.Len(t, seen, 3, "first 3 hosts should span 3 distinct AZs, got %v", out[:3])
	// Every host still appears exactly once; nothing is dropped.
	assert.ElementsMatch(t, []string{"node-1", "node-2", "node-3", "node-4"}, out)
}

// TestSpreadHostsByAZ_FewerAZsThanHosts documents the degradation: with 2 AZs
// for a 3-way spread, every host is still returned and the first 2 picks land
// in distinct AZs, the third necessarily repeating one.
func TestSpreadHostsByAZ_FewerAZsThanHosts(t *testing.T) {
	t.Parallel()
	hosts := []azHost{
		{node: "node-1", az: "az-a"},
		{node: "node-2", az: "az-a"},
		{node: "node-3", az: "az-b"},
	}
	out := spreadHostsByAZ(hosts)
	require.Len(t, out, 3, "degraded spread must still place every host")
	assert.ElementsMatch(t, []string{"node-1", "node-2", "node-3"}, out)

	azOf := map[string]string{"node-1": "az-a", "node-2": "az-a", "node-3": "az-b"}
	assert.NotEqual(t, azOf[out[0]], azOf[out[1]], "first 2 picks should still land in distinct AZs")
}

// TestSpreadHostsByAZ_UniformAZDegradesToNodeOrder covers real deployments where
// every node reports the same AZ (or none at all): interleaving collapses to a
// single bucket, so the original arrival order is preserved and nothing breaks.
func TestSpreadHostsByAZ_UniformAZDegradesToNodeOrder(t *testing.T) {
	t.Parallel()
	hosts := []azHost{
		{node: "node-1", az: "ap-southeast-2a"},
		{node: "node-2", az: "ap-southeast-2a"},
		{node: "node-3", az: "ap-southeast-2a"},
	}
	assert.Equal(t, []string{"node-1", "node-2", "node-3"}, spreadHostsByAZ(hosts))
}

// TestNATSHostScheduler_SchedulableHosts_SpreadsByAZ exercises the fan-out path
// end-to-end: node.status responses carrying distinct AZs must come back
// ordered so the first haControlPlaneCount hosts span distinct AZs.
func TestNATSHostScheduler_SchedulableHosts_SpreadsByAZ(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	serveNodeStatus(t, nc, []types.NodeStatusResponse{
		{Node: "node-1", AZ: "az-a", InstanceTypes: []types.InstanceTypeCap{{Name: "t3.medium", Available: 1}}},
		{Node: "node-2", AZ: "az-a", InstanceTypes: []types.InstanceTypeCap{{Name: "t3.medium", Available: 1}}},
		{Node: "node-3", AZ: "az-b", InstanceTypes: []types.InstanceTypeCap{{Name: "t3.medium", Available: 1}}},
		{Node: "node-4", AZ: "az-c", InstanceTypes: []types.InstanceTypeCap{{Name: "t3.medium", Available: 1}}},
	})
	sched := newTestHostScheduler(nc, 4)

	hosts := sched.SchedulableHosts(context.Background(), "t3.medium")
	require.Len(t, hosts, 4)

	azOf := map[string]string{"node-1": "az-a", "node-2": "az-a", "node-3": "az-b", "node-4": "az-c"}
	seen := make(map[string]bool)
	for _, n := range hosts[:3] {
		seen[azOf[n]] = true
	}
	assert.Len(t, seen, 3, "first 3 schedulable hosts should span 3 distinct AZs, got %v", hosts[:3])
}

// --- HA control-plane orchestrator test doubles ---

// fakeHostScheduler fakes the capacity + placement fan-out. SchedulableHosts
// returns the configured hosts; InstanceHosts maps each instance ID back to its
// node by the "i-<node>" convention seqK3sInst launches with, unless overridden
// by notVisible (listing lag) or wrongHost (placement mismatch).
type fakeHostScheduler struct {
	hosts      []string
	notVisible map[string]bool
	wrongHost  map[string]string
}

var _ HostScheduler = (*fakeHostScheduler)(nil)

func (f *fakeHostScheduler) SchedulableHosts(context.Context, string) []string { return f.hosts }

func (f *fakeHostScheduler) InstanceHosts(_ context.Context, ids []string) map[string]string {
	out := make(map[string]string)
	for _, id := range ids {
		if f.notVisible[id] {
			continue
		}
		if h, ok := f.wrongHost[id]; ok {
			out[id] = h
			continue
		}
		out[id] = strings.TrimPrefix(id, "i-")
	}
	return out
}

// seqK3sVPC issues a distinct ENI per call so a 3-node spread yields 3 ENIs.
type seqK3sVPC struct {
	mu      sync.Mutex
	n       int
	deleted []string
}

var _ k3sVPCProvisioner = (*seqK3sVPC)(nil)

func (v *seqK3sVPC) CreateNetworkInterface(_ context.Context, in *ec2.CreateNetworkInterfaceInput, _ string) (*ec2.CreateNetworkInterfaceOutput, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.n++
	return &ec2.CreateNetworkInterfaceOutput{NetworkInterface: &ec2.NetworkInterface{
		NetworkInterfaceId: aws.String(fmt.Sprintf("eni-%03d", v.n)),
		PrivateIpAddress:   aws.String(fmt.Sprintf("10.0.1.%d", v.n+10)),
		SubnetId:           in.SubnetId,
	}}, nil
}

func (v *seqK3sVPC) DeleteNetworkInterface(_ context.Context, in *ec2.DeleteNetworkInterfaceInput, _ string) (*ec2.DeleteNetworkInterfaceOutput, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.deleted = append(v.deleted, aws.StringValue(in.NetworkInterfaceId))
	return &ec2.DeleteNetworkInterfaceOutput{}, nil
}

func (v *seqK3sVPC) DescribeNetworkInterfaces(context.Context, *ec2.DescribeNetworkInterfacesInput, string) (*ec2.DescribeNetworkInterfacesOutput, error) {
	return &ec2.DescribeNetworkInterfacesOutput{}, nil
}

func (v *seqK3sVPC) DetachENI(_ context.Context, _, _ string) error { return nil }

// seqK3sInst returns instance ID "i-<nodeID>" so launches map deterministically
// back to their target host. failNodes makes a node's launch return an error.
type seqK3sInst struct {
	mu         sync.Mutex
	nodes      []string
	terminated []string
	failNodes  map[string]bool
	userData   map[string]string // nodeID -> rendered cloud-init
	imageIDs   map[string]string // nodeID -> launched image
}

var _ k3sInstanceLauncher = (*seqK3sInst)(nil)

func (i *seqK3sInst) LaunchSystemInstance(in *systeminstance.SystemInstanceInput) (*systeminstance.SystemInstanceOutput, error) {
	return i.LaunchSystemInstanceOnNode("", in)
}

func (i *seqK3sInst) LaunchSystemInstanceOnNode(nodeID string, in *systeminstance.SystemInstanceInput) (*systeminstance.SystemInstanceOutput, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failNodes[nodeID] {
		return nil, errors.New("InsufficientInstanceCapacity")
	}
	if i.userData == nil {
		i.userData = map[string]string{}
	}
	i.userData[nodeID] = in.UserData
	if i.imageIDs == nil {
		i.imageIDs = map[string]string{}
	}
	i.imageIDs[nodeID] = in.ImageID
	i.nodes = append(i.nodes, nodeID)
	id := "i-" + nodeID
	if nodeID == "" {
		id = "i-local"
	}
	return &systeminstance.SystemInstanceOutput{InstanceID: id, MgmtIP: "10.255.0.9"}, nil
}

func (i *seqK3sInst) TerminateSystemInstance(instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.terminated = append(i.terminated, instanceID)
	return nil
}

// fakePlacer records every spread-placement call and returns configurable
// reservation/finalize outcomes. Reserve defaults to the first MaxCount eligible
// nodes when reserved is unset.
type fakePlacer struct {
	mu sync.Mutex

	createGroups   []string
	deleteGroups   []string
	reserveInputs  []*ec2placementgroup.ReserveSpreadNodesInput
	releaseInputs  []*ec2placementgroup.ReleaseSpreadNodesInput
	finalizeInputs []*ec2placementgroup.FinalizeSpreadInstancesInput
	removeInputs   []*ec2placementgroup.RemoveInstanceInput

	reserved    []string
	createErr   error
	reserveErr  error
	finalizeErr error
}

var _ controlPlanePlacer = (*fakePlacer)(nil)

func (p *fakePlacer) CreatePlacementGroup(_ context.Context, in *ec2.CreatePlacementGroupInput, _ string) (*ec2.CreatePlacementGroupOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.createGroups = append(p.createGroups, aws.StringValue(in.GroupName))
	if p.createErr != nil {
		return nil, p.createErr
	}
	return &ec2.CreatePlacementGroupOutput{}, nil
}

func (p *fakePlacer) DeletePlacementGroup(_ context.Context, in *ec2.DeletePlacementGroupInput, _ string) (*ec2.DeletePlacementGroupOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleteGroups = append(p.deleteGroups, aws.StringValue(in.GroupName))
	return &ec2.DeletePlacementGroupOutput{}, nil
}

func (p *fakePlacer) ReserveSpreadNodes(_ context.Context, in *ec2placementgroup.ReserveSpreadNodesInput, _ string) (*ec2placementgroup.ReserveSpreadNodesOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reserveInputs = append(p.reserveInputs, in)
	if p.reserveErr != nil {
		return nil, p.reserveErr
	}
	reserved := p.reserved
	if reserved == nil {
		n := min(in.MaxCount, len(in.EligibleNodes))
		reserved = append([]string(nil), in.EligibleNodes[:n]...)
	}
	return &ec2placementgroup.ReserveSpreadNodesOutput{ReservedNodes: reserved}, nil
}

func (p *fakePlacer) ReleaseSpreadNodes(_ context.Context, in *ec2placementgroup.ReleaseSpreadNodesInput, _ string) (*ec2placementgroup.ReleaseSpreadNodesOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseInputs = append(p.releaseInputs, in)
	return &ec2placementgroup.ReleaseSpreadNodesOutput{}, nil
}

func (p *fakePlacer) FinalizeSpreadInstances(_ context.Context, in *ec2placementgroup.FinalizeSpreadInstancesInput, _ string) (*ec2placementgroup.FinalizeSpreadInstancesOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finalizeInputs = append(p.finalizeInputs, in)
	if p.finalizeErr != nil {
		return nil, p.finalizeErr
	}
	return &ec2placementgroup.FinalizeSpreadInstancesOutput{}, nil
}

func (p *fakePlacer) RemoveInstance(_ context.Context, in *ec2placementgroup.RemoveInstanceInput, _ string) (*ec2placementgroup.RemoveInstanceOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeInputs = append(p.removeInputs, in)
	return &ec2placementgroup.RemoveInstanceOutput{}, nil
}

// seqK3sAMI resolves the eks-server AMI; concurrency-safe so the parallel
// spread launches can each call DescribeImages without racing.
type seqK3sAMI struct {
	mu    sync.Mutex
	inner fakeK3sAMI
}

var _ k3sAMIResolver = (*seqK3sAMI)(nil)

func (a *seqK3sAMI) DescribeImages(_ context.Context, in *ec2.DescribeImagesInput, accountID string) (*ec2.DescribeImagesOutput, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.DescribeImages(context.Background(), in, accountID)
}

func newPlacerService(sched HostScheduler, placer controlPlanePlacer, vpc k3sVPCProvisioner, inst k3sInstanceLauncher) *EKSServiceImpl {
	return &EKSServiceImpl{deps: EKSServiceDeps{
		VPCK3s:         vpc,
		Instance:       inst,
		Image:          &seqK3sAMI{},
		Scheduler:      sched,
		PlacementGroup: placer,
	}}
}

func nodeIDs(nodes []ControlPlaneNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.NodeID)
	}
	return out
}

const testHAAccountID = "111122223333"

func TestPlaceControlPlane_SpreadHappyPath(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c", "node-d"}}
	placer := &fakePlacer{reserved: []string{"node-a", "node-b", "node-c"}}
	vpc := &seqK3sVPC{}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, vpc, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.NoError(t, err)
	assert.Equal(t, "eks-cp-"+testHAAccountID+"-alpha", group)
	require.Len(t, nodes, 3)

	assert.ElementsMatch(t, []string{"node-a", "node-b", "node-c"}, nodeIDs(nodes))
	enis := map[string]bool{}
	for _, n := range nodes {
		assert.Equal(t, "i-"+n.NodeID, n.InstanceID)
		assert.NotEmpty(t, n.ENIID)
		enis[n.ENIID] = true
	}
	assert.Len(t, enis, 3, "each spread VM gets a distinct ENI")

	assert.Equal(t, []string{group}, placer.createGroups)
	require.Len(t, placer.reserveInputs, 1)
	assert.Equal(t, haControlPlaneCount, placer.reserveInputs[0].MinCount)
	assert.Equal(t, haControlPlaneCount, placer.reserveInputs[0].MaxCount)
	require.Len(t, placer.finalizeInputs, 1)
	assert.Len(t, placer.finalizeInputs[0].NodeInstances, 3)
	assert.Empty(t, placer.releaseInputs)
	assert.Empty(t, placer.deleteGroups)

	assert.ElementsMatch(t, []string{"node-a", "node-b", "node-c"}, inst.nodes)
	assert.Empty(t, inst.terminated)
}

// TestPlaceControlPlane_SpreadPrefersDistinctAZs runs placeControlPlane against
// the real NATS-backed HostScheduler with 4 nodes across 3 AZs, and a placer
// reserving what it is offered first, as ReserveSpreadNodes does.
func TestPlaceControlPlane_SpreadPrefersDistinctAZs(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	serveNodeStatus(t, nc, []types.NodeStatusResponse{
		{Node: "node-a", AZ: "az-1", TotalVCPU: 32, TotalMemGB: 128},
		{Node: "node-b", AZ: "az-1", TotalVCPU: 32, TotalMemGB: 128},
		{Node: "node-c", AZ: "az-2", TotalVCPU: 32, TotalMemGB: 128},
		{Node: "node-d", AZ: "az-3", TotalVCPU: 32, TotalMemGB: 128},
	})
	sched := newTestHostScheduler(nc, 4)
	placer := &fakePlacer{} // reserved unset: defaults to the first MaxCount EligibleNodes, like the real service.
	vpc := &seqK3sVPC{}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, vpc, inst)

	nodes, _, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.NoError(t, err)
	require.Len(t, nodes, 3)

	azOf := map[string]string{"node-a": "az-1", "node-b": "az-1", "node-c": "az-2", "node-d": "az-3"}
	seen := make(map[string]bool)
	for _, n := range nodeIDs(nodes) {
		seen[azOf[n]] = true
	}
	assert.Len(t, seen, 3, "the 3 control-plane members should land on 3 distinct AZs, got %v", nodeIDs(nodes))
}

func TestPlaceControlPlane_SpreadFirstInitsRestJoin(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c"}}
	placer := &fakePlacer{reserved: []string{"node-a", "node-b", "node-c"}}
	vpc := &seqK3sVPC{}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, vpc, inst)

	tmpl := validK3sInput()
	tmpl.JoinToken = "sharedtok123"
	_, _, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", tmpl)
	require.NoError(t, err)

	// node-a is reserved[0] → the first server: cluster-inits, no join URL.
	first := inst.userData["node-a"]
	assert.Contains(t, first, "cluster-init: true")
	assert.NotContains(t, first, "server: https://")
	assert.Contains(t, first, "SPINIFEX_K3S_ROLE=server\n")
	assert.Contains(t, first, "token: sharedtok123")

	// node-b/node-c join the first server's ENI IP (sequential first launch ⇒
	// the first ENI, 10.0.1.11) with the shared token, without cluster-init.
	for _, n := range []string{"node-b", "node-c"} {
		join := inst.userData[n]
		assert.Contains(t, join, "server: https://10.0.1.11:6443", n)
		assert.Contains(t, join, "token: sharedtok123", n)
		assert.NotContains(t, join, "cluster-init: true", n)
		assert.Contains(t, join, "SPINIFEX_K3S_ROLE=server-join", n)
	}
}

func TestPlaceControlPlane_FirstServerFailureRollsBackNoJoins(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c"}}
	placer := &fakePlacer{reserved: []string{"node-a", "node-b", "node-c"}}
	inst := &seqK3sInst{failNodes: map[string]bool{"node-a": true}}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.Error(t, err)
	assert.Nil(t, nodes)
	assert.Empty(t, group)

	// The first server never came up, so no join servers were launched and there
	// is nothing to terminate; the reservation + group are still cleaned up.
	assert.Empty(t, inst.terminated)
	assert.NotContains(t, inst.nodes, "node-b")
	assert.NotContains(t, inst.nodes, "node-c")
	require.Len(t, placer.releaseInputs, 1)
	assert.Len(t, placer.deleteGroups, 1)
	assert.Empty(t, placer.finalizeInputs)
}

func TestPlaceControlPlane_FallbackUnderThreeHosts(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b"}}
	placer := &fakePlacer{}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.NoError(t, err)
	assert.Empty(t, group)
	require.Len(t, nodes, 1)
	assert.Empty(t, nodes[0].NodeID)
	assert.Equal(t, "i-local", nodes[0].InstanceID)

	assert.Empty(t, placer.createGroups)
	assert.Empty(t, placer.reserveInputs)
	assert.Equal(t, []string{""}, inst.nodes)
}

func TestPlaceControlPlane_BoundaryExactlyThree(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c"}}
	placer := &fakePlacer{}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.NoError(t, err)
	assert.Equal(t, "eks-cp-"+testHAAccountID+"-alpha", group)
	require.Len(t, nodes, 3)
	require.Len(t, placer.finalizeInputs, 1)
	assert.ElementsMatch(t, []string{"node-a", "node-b", "node-c"}, inst.nodes)
}

func TestPlaceControlPlane_PartialLaunchRollsBack(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c"}}
	placer := &fakePlacer{reserved: []string{"node-a", "node-b", "node-c"}}
	inst := &seqK3sInst{failNodes: map[string]bool{"node-c": true}}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.Error(t, err)
	assert.Nil(t, nodes)
	assert.Empty(t, group)

	assert.Len(t, inst.terminated, 2, "the two VMs that launched are terminated")
	require.Len(t, placer.releaseInputs, 1)
	assert.ElementsMatch(t, []string{"node-a", "node-b", "node-c"}, placer.releaseInputs[0].Nodes)
	assert.Empty(t, placer.finalizeInputs)
	assert.Len(t, placer.deleteGroups, 1)
}

func TestPlaceControlPlane_ReserveFailureFallsBackToSingle(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c"}}
	placer := &fakePlacer{reserveErr: errors.New(awserrors.ErrorInsufficientInstanceCapacity)}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.NoError(t, err)
	assert.Empty(t, group)
	require.Len(t, nodes, 1)
	assert.Empty(t, nodes[0].NodeID)

	assert.Len(t, placer.createGroups, 1)
	require.Len(t, placer.reserveInputs, 1)
	assert.Len(t, placer.deleteGroups, 1, "the reserved-but-empty group is dropped")
	assert.Equal(t, []string{""}, inst.nodes)
}

func TestPlaceControlPlane_VerifyMismatchRollsBack(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{
		hosts:     []string{"node-a", "node-b", "node-c"},
		wrongHost: map[string]string{"i-node-c": "node-x"},
	}
	placer := &fakePlacer{reserved: []string{"node-a", "node-b", "node-c"}}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.Error(t, err)
	assert.Nil(t, nodes)
	assert.Empty(t, group)

	assert.Len(t, inst.terminated, 3)
	require.Len(t, placer.releaseInputs, 1)
	assert.Empty(t, placer.finalizeInputs)
	assert.Len(t, placer.deleteGroups, 1)
}

func TestPlaceControlPlane_VerifyToleratesNotYetVisible(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{
		hosts:      []string{"node-a", "node-b", "node-c"},
		notVisible: map[string]bool{"i-node-b": true},
	}
	placer := &fakePlacer{reserved: []string{"node-a", "node-b", "node-c"}}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.NoError(t, err)
	assert.Equal(t, "eks-cp-"+testHAAccountID+"-alpha", group)
	require.Len(t, nodes, 3)
	require.Len(t, placer.finalizeInputs, 1)
	assert.Empty(t, placer.releaseInputs)
	assert.Empty(t, inst.terminated)
}

func TestPlaceControlPlane_FinalizeFailureRollsBack(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b", "node-c"}}
	placer := &fakePlacer{
		reserved:    []string{"node-a", "node-b", "node-c"},
		finalizeErr: errors.New("kv write failed"),
	}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, placer, &seqK3sVPC{}, inst)

	nodes, group, err := svc.placeControlPlane(context.Background(), testHAAccountID, "alpha", validK3sInput())
	require.Error(t, err)
	assert.Nil(t, nodes)
	assert.Empty(t, group)

	assert.Len(t, inst.terminated, 3)
	require.Len(t, placer.finalizeInputs, 1)
	require.Len(t, placer.releaseInputs, 1)
	assert.Len(t, placer.deleteGroups, 1)
}

func TestControlPlaneTeardownNodes(t *testing.T) {
	t.Parallel()
	multi := &ClusterMeta{ControlPlaneNodes: []ControlPlaneNode{
		{NodeID: "n1", InstanceID: "i-1", ENIID: "eni-1"},
		{NodeID: "n2", InstanceID: "i-2", ENIID: "eni-2"},
	}}
	assert.Len(t, controlPlaneTeardownNodes(multi), 2)

	scalar := &ClusterMeta{
		ControlPlaneInstanceID: "i-old",
		ControlPlaneENIID:      "eni-old",
		ControlPlaneENIIP:      "10.0.0.5",
		ControlPlaneMgmtIP:     "10.255.0.5",
	}
	got := controlPlaneTeardownNodes(scalar)
	require.Len(t, got, 1)
	assert.Equal(t, "i-old", got[0].InstanceID)
	assert.Equal(t, "eni-old", got[0].ENIID)
	assert.Equal(t, "10.0.0.5", got[0].ENIIP)

	assert.Nil(t, controlPlaneTeardownNodes(&ClusterMeta{}))
}

func TestTeardownSpreadGroup(t *testing.T) {
	t.Parallel()
	placer := &fakePlacer{}
	svc := &EKSServiceImpl{deps: EKSServiceDeps{PlacementGroup: placer}}
	meta := &ClusterMeta{
		ControlPlaneSpreadGroup: "eks-cp-" + testHAAccountID + "-alpha",
		ControlPlaneNodes: []ControlPlaneNode{
			{NodeID: "n1", InstanceID: "i-1"},
			{NodeID: "n2", InstanceID: "i-2"},
			{NodeID: "n3", InstanceID: "i-3"},
		},
	}
	svc.teardownSpreadGroup(context.Background(), meta)
	assert.Len(t, placer.removeInputs, 3)
	assert.Equal(t, []string{meta.ControlPlaneSpreadGroup}, placer.deleteGroups)

	noGroup := &fakePlacer{}
	svc2 := &EKSServiceImpl{deps: EKSServiceDeps{PlacementGroup: noGroup}}
	svc2.teardownSpreadGroup(context.Background(), &ClusterMeta{})
	assert.Empty(t, noGroup.removeInputs)
	assert.Empty(t, noGroup.deleteGroups)
}

func TestNodeFitsSystemInstance(t *testing.T) {
	// sys.medium = 2 vCPU / 4 GB.
	vcpu, memGB, ok := instancetypes.SpecForSystemType("sys.medium")
	require.True(t, ok)
	require.Equal(t, 2, vcpu)
	require.Equal(t, 4.0, memGB)

	tests := []struct {
		name string
		st   types.NodeStatusResponse
		want bool
	}{
		{
			name: "ample headroom",
			st:   types.NodeStatusResponse{TotalVCPU: 16, TotalMemGB: 64},
			want: true,
		},
		{
			name: "exact fit after reserve+alloc",
			st:   types.NodeStatusResponse{TotalVCPU: 8, ReservedVCPU: 2, AllocVCPU: 4, TotalMemGB: 12, ReservedMemGB: 4, AllocMemGB: 4},
			want: true, // remain 2 vCPU / 4 GB == footprint
		},
		{
			name: "vcpu exhausted",
			st:   types.NodeStatusResponse{TotalVCPU: 8, AllocVCPU: 7, TotalMemGB: 64},
			want: false, // remain 1 vCPU < 2
		},
		{
			name: "memory exhausted",
			st:   types.NodeStatusResponse{TotalVCPU: 16, TotalMemGB: 8, AllocMemGB: 5},
			want: false, // remain 3 GB < 4
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, nodeFitsSystemInstance(tt.st, vcpu, memGB))
		})
	}
}

func TestSpecForSystemType_RejectsNonSystem(t *testing.T) {
	t.Parallel()
	_, _, ok := instancetypes.SpecForSystemType("t3.medium")
	assert.False(t, ok, "customer types are not system types")
	_, _, ok = instancetypes.SpecForSystemType("sys.nonexistent")
	assert.False(t, ok, "unknown system size has no spec")
}

func TestProvisionFreshControlPlane_ClusterInitNoJoin(t *testing.T) {
	t.Parallel()
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b"}}
	inst := &seqK3sInst{}
	svc := newPlacerService(sched, &fakePlacer{}, &seqK3sVPC{}, inst)
	// IAM is unwired here, so the launch re-derives static system creds from
	// deps (as ProvisionReplacementCP/CreateCluster do).
	svc.deps.SystemAccessKey = "AKIATEST"
	svc.deps.SystemSecretKey = "secret"
	tmpl := validK3sInput()

	node, err := svc.ProvisionFreshControlPlane(context.Background(), FreshCPRequest{
		ClusterName:  "alpha",
		Template:     &tmpl,
		ExcludeHosts: []string{"node-a"},
	})

	require.NoError(t, err)
	assert.Equal(t, "node-b", node.NodeID, "placed on the one non-excluded host")
	assert.Equal(t, "i-node-b", node.InstanceID)
	assert.NotEmpty(t, node.ENIID, "fresh CP carries a fresh ENI")
	ud := inst.userData["node-b"]
	assert.Contains(t, ud, "cluster-init: true", "fresh CP seeds a new single-member etcd, not a join")
	assert.NotContains(t, ud, "server: https://", "must not join a (nonexistent) survivor")
	assert.Contains(t, ud, "EKS_ACCESS_KEY=AKIATEST", "re-derives system creds like ProvisionReplacementCP")
	assert.Contains(t, ud, "SPINIFEX_PREDASTORE_AKID=AKIATEST", "re-derives predastore creds too")
}

func TestProvisionFreshControlPlane_NoFreeHostErrors(t *testing.T) {
	t.Parallel()
	// Two hosts, both excluded: genuinely nothing schedulable. A single
	// excluded host is covered separately since that falls back to it
	// (single-node topology).
	sched := &fakeHostScheduler{hosts: []string{"node-a", "node-b"}}
	svc := newPlacerService(sched, &fakePlacer{}, &seqK3sVPC{}, &seqK3sInst{})
	svc.deps.SystemAccessKey = "AKIATEST"
	svc.deps.SystemSecretKey = "secret"
	tmpl := validK3sInput()

	_, err := svc.ProvisionFreshControlPlane(context.Background(), FreshCPRequest{
		ClusterName:  "alpha",
		Template:     &tmpl,
		ExcludeHosts: []string{"node-a", "node-b"},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no schedulable host")
}

func TestProvisionFreshControlPlane_SingleHostFallsBack(t *testing.T) {
	t.Parallel()
	// Single-node deployment: the only schedulable host is also the excluded
	// (old CP) host. pickReplacementHost falls back to it rather than erroring.
	sched := &fakeHostScheduler{hosts: []string{"node-a"}}
	svc := newPlacerService(sched, &fakePlacer{}, &seqK3sVPC{}, &seqK3sInst{})
	svc.deps.SystemAccessKey = "AKIATEST"
	svc.deps.SystemSecretKey = "secret"
	tmpl := validK3sInput()

	node, err := svc.ProvisionFreshControlPlane(context.Background(), FreshCPRequest{
		ClusterName:  "alpha",
		Template:     &tmpl,
		ExcludeHosts: []string{"node-a"},
	})

	require.NoError(t, err)
	assert.Equal(t, "node-a", node.NodeID)
}

func TestProvisionFreshControlPlane_NilTemplateRejected(t *testing.T) {
	t.Parallel()
	svc := newPlacerService(&fakeHostScheduler{}, &fakePlacer{}, &seqK3sVPC{}, &seqK3sInst{})
	_, err := svc.ProvisionFreshControlPlane(context.Background(), FreshCPRequest{ClusterName: "alpha"})
	require.Error(t, err, "nil template rejected")
}
