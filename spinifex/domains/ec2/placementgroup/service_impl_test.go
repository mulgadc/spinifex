package placementgroup

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAccountID = "123456789012"

func setupTestService(t *testing.T) *PlacementGroupServiceImpl {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)

	svc, err := NewPlacementGroupServiceImplWithNATS(t.Context(), nil, nc)
	require.NoError(t, err)
	return svc
}

func createTestGroup(t *testing.T, svc *PlacementGroupServiceImpl, name, strategy string) *ec2.PlacementGroup {
	t.Helper()
	out, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String(name),
		Strategy:  aws.String(strategy),
	}, testAccountID)
	require.NoError(t, err)
	return out.PlacementGroup
}

// readRecord returns the stored record for assertions.
func readRecord(t *testing.T, svc *PlacementGroupServiceImpl, groupName string) *PlacementGroupRecord {
	t.Helper()
	entry, err := svc.kv.Get(t.Context(), kvstore.AccountKey(testAccountID, groupName))
	require.NoError(t, err)
	var record PlacementGroupRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &record))
	return &record
}

// seedRecord applies mutate to the stored record, for tests that need a
// starting state the public API cannot produce.
func seedRecord(t *testing.T, svc *PlacementGroupServiceImpl, groupName string, mutate func(*PlacementGroupRecord)) {
	t.Helper()
	_, err := kvstore.Update(t.Context(), svc.kv, kvstore.AccountKey(testAccountID, groupName), kvstore.CASConfig{},
		func(record *PlacementGroupRecord) (bool, error) {
			mutate(record)
			return true, nil
		})
	require.NoError(t, err)
}

// --- CreatePlacementGroup Tests ---

func TestCreatePlacementGroup_Spread(t *testing.T) {
	svc := setupTestService(t)
	pg := createTestGroup(t, svc, "my-spread-group", "spread")

	assert.Equal(t, "pg-", (*pg.GroupId)[:3])
	assert.Equal(t, "my-spread-group", *pg.GroupName)
	assert.Equal(t, "spread", *pg.Strategy)
	assert.Equal(t, "available", *pg.State)
	assert.Equal(t, "host", *pg.SpreadLevel)
}

func TestCreatePlacementGroup_Cluster(t *testing.T) {
	svc := setupTestService(t)
	pg := createTestGroup(t, svc, "my-cluster-group", "cluster")

	assert.Equal(t, "pg-", (*pg.GroupId)[:3])
	assert.Equal(t, "my-cluster-group", *pg.GroupName)
	assert.Equal(t, "cluster", *pg.Strategy)
	assert.Equal(t, "available", *pg.State)
	// SpreadLevel should be nil for cluster strategy
	assert.Nil(t, pg.SpreadLevel)
}

// AWS builds GroupArn from the group name, not its ID, on create and describe.
func TestPlacementGroup_GroupArnFromName(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	svc, err := NewPlacementGroupServiceImplWithNATS(t.Context(), &config.Config{Region: "ap-southeast-2"}, nc)
	require.NoError(t, err)

	for _, strategy := range []string{"cluster", "spread"} {
		name := "arn-" + strategy
		want := "arn:aws:ec2:ap-southeast-2:123456789012:placement-group/" + name

		pg := createTestGroup(t, svc, name, strategy)
		assert.Equal(t, want, aws.StringValue(pg.GroupArn))

		out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
			GroupNames: []*string{aws.String(name)},
		}, testAccountID)
		require.NoError(t, err)
		require.Len(t, out.PlacementGroups, 1)
		assert.Equal(t, want, aws.StringValue(out.PlacementGroups[0].GroupArn))
	}
}

func TestPlacementGroup_GroupArnDefaultRegion(t *testing.T) {
	svc := setupTestService(t)
	pg := createTestGroup(t, svc, "no-region", "spread")
	assert.Equal(t, "arn:aws:ec2:us-east-1:123456789012:placement-group/no-region", aws.StringValue(pg.GroupArn))
}

func TestCreatePlacementGroup_DuplicateName(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "dup-group", "spread")

	_, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String("dup-group"),
		Strategy:  aws.String("spread"),
	}, testAccountID)
	require.Error(t, err)
	assertAWSError(t, err, awserrors.ErrorInvalidPlacementGroupDuplicate, "The placement group 'dup-group' already exists.")
}

func TestCreatePlacementGroup_PartitionRejected(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String("part-group"),
		Strategy:  aws.String("partition"),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, "The partition placement strategy is not supported; use cluster or spread.", msg)
}

func TestCreatePlacementGroup_PartitionCountOutOfRange(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName:      aws.String("part-group"),
		Strategy:       aws.String("partition"),
		PartitionCount: aws.Int64(99),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, "Invalid value '99' for partition-count, the value must be between 1 and 7.", msg)
}

func TestCreatePlacementGroup_InvalidStrategy(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String("bad-group"),
		Strategy:  aws.String("invalid"),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, "The placement strategy is invalid.", msg)
}

func TestCreatePlacementGroup_MissingName(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		Strategy: aws.String("spread"),
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorMissingParameter, err.Error())
}

func TestCreatePlacementGroup_MissingStrategyDefaultsToCluster(t *testing.T) {
	svc := setupTestService(t)
	out, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String("no-strategy"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "cluster", *out.PlacementGroup.Strategy)
}

func TestCreatePlacementGroup_EmptyStrategyDefaultsToCluster(t *testing.T) {
	svc := setupTestService(t)
	out, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String("empty-strategy"),
		Strategy:  aws.String(""),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "cluster", *out.PlacementGroup.Strategy)
}

func TestCreatePlacementGroup_SameNameDifferentAccounts(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "shared-name", "spread")

	// Different account should succeed
	out, err := svc.CreatePlacementGroup(context.Background(), &ec2.CreatePlacementGroupInput{
		GroupName: aws.String("shared-name"),
		Strategy:  aws.String("cluster"),
	}, "999999999999")
	require.NoError(t, err)
	assert.Equal(t, "shared-name", *out.PlacementGroup.GroupName)
}

// --- DeletePlacementGroup Tests ---

func TestDeletePlacementGroup_Success(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "del-group", "spread")

	_, err := svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("del-group"),
	}, testAccountID)
	require.NoError(t, err)

	// Verify it's gone
	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.PlacementGroups)
}

// AWS answers the ID of a deleted group with InvalidPlacementGroup.Unknown
// naming that ID, not an empty list.
func TestDescribePlacementGroups_DeletedGroupId(t *testing.T) {
	svc := setupTestService(t)
	kept := createTestGroup(t, svc, "kept", "spread")
	deleted := createTestGroup(t, svc, "deleted", "spread")
	_, err := svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{GroupName: deleted.GroupName}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		GroupIds: []*string{kept.GroupId, deleted.GroupId},
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidPlacementGroupUnknown, code)
	assert.Equal(t, "The Placement Group '"+*deleted.GroupId+"' is unknown.", msg)
}

func TestDeletePlacementGroup_NotFound(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("nonexistent"),
	}, testAccountID)
	require.Error(t, err)
	assertAWSError(t, err, awserrors.ErrorInvalidPlacementGroupUnknown, "The placement group 'nonexistent' is unknown.")
}

func TestDeletePlacementGroup_InUse(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "in-use-group", "spread")

	// Simulate instances by updating the record directly
	seedRecord(t, svc, "in-use-group", func(r *PlacementGroupRecord) { r.NodeInstances["node1"] = []string{"i-123"} })

	_, err := svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("in-use-group"),
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidPlacementGroupInUse, err.Error())
}

func TestDeletePlacementGroup_MissingName(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorMissingParameter, err.Error())
}

// --- DescribePlacementGroups Tests ---

func TestDescribePlacementGroups_All(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "group-a", "spread")
	createTestGroup(t, svc, "group-b", "cluster")

	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.PlacementGroups, 2)
}

func TestDescribePlacementGroups_FilterByName(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "alpha", "spread")
	createTestGroup(t, svc, "beta", "cluster")

	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		GroupNames: []*string{aws.String("alpha")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.PlacementGroups, 1)
	assert.Equal(t, "alpha", *out.PlacementGroups[0].GroupName)
}

func TestDescribePlacementGroups_FilterByGroupId(t *testing.T) {
	svc := setupTestService(t)
	pg := createTestGroup(t, svc, "id-filter", "spread")

	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		GroupIds: []*string{pg.GroupId},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.PlacementGroups, 1)
	assert.Equal(t, *pg.GroupId, *out.PlacementGroups[0].GroupId)
}

func TestDescribePlacementGroups_FilterByGroupIdFilter(t *testing.T) {
	svc := setupTestService(t)
	pg := createTestGroup(t, svc, "gid-filter", "spread")
	createTestGroup(t, svc, "other-group", "cluster")

	// Exact match
	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("group-id"), Values: []*string{pg.GroupId}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.PlacementGroups, 1)
	assert.Equal(t, *pg.GroupId, *out.PlacementGroups[0].GroupId)

	// Non-match
	out, err = svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("group-id"), Values: []*string{aws.String("pg-000000")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.PlacementGroups)

	// Wildcard
	out, err = svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("group-id"), Values: []*string{aws.String("pg-*")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.PlacementGroups, 2)
}

func TestDescribePlacementGroups_FilterByStrategy(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "spread1", "spread")
	createTestGroup(t, svc, "cluster1", "cluster")

	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("strategy"), Values: []*string{aws.String("spread")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.PlacementGroups, 1)
	assert.Equal(t, "spread1", *out.PlacementGroups[0].GroupName)
}

func TestDescribePlacementGroups_FilterByState(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "avail-group", "spread")

	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("state"), Values: []*string{aws.String("available")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.PlacementGroups, 1)

	out, err = svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("state"), Values: []*string{aws.String("deleting")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.PlacementGroups)
}

func TestDescribePlacementGroups_NameNotFound(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{
		GroupNames: []*string{aws.String("ghost")},
	}, testAccountID)
	require.Error(t, err)
	assertAWSError(t, err, awserrors.ErrorInvalidPlacementGroupUnknown, "The Placement Group 'ghost' is unknown.")
}

func TestDescribePlacementGroups_AccountScoped(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "acct-group", "spread")

	// Different account should see nothing
	out, err := svc.DescribePlacementGroups(context.Background(), &ec2.DescribePlacementGroupsInput{}, "999999999999")
	require.NoError(t, err)
	assert.Empty(t, out.PlacementGroups)
}

// --- ReserveSpreadNodes Tests ---

func TestReserveSpreadNodes_Success(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "reserve-group", "spread")

	out, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "reserve-group",
		EligibleNodes: []string{"node-a", "node-b", "node-c"},
		MinCount:      2,
		MaxCount:      3,
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.ReservedNodes, 3)

	// Verify placeholders in record
	record := readRecord(t, svc, "reserve-group")
	require.NoError(t, err)
	assert.Len(t, record.NodeInstances, 3)
	for _, node := range out.ReservedNodes {
		_, ok := record.NodeInstances[node]
		assert.True(t, ok, "node %s should be in NodeInstances", node)
	}
}

func TestReserveSpreadNodes_ExcludesOccupiedNodes(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "occupied-group", "spread")

	// Pre-occupy node-a
	seedRecord(t, svc, "occupied-group", func(r *PlacementGroupRecord) { r.NodeInstances["node-a"] = []string{"i-existing"} })

	out, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "occupied-group",
		EligibleNodes: []string{"node-a", "node-b", "node-c"},
		MinCount:      1,
		MaxCount:      2,
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.ReservedNodes, 2)
	// node-a should NOT be in reserved nodes
	for _, n := range out.ReservedNodes {
		assert.NotEqual(t, "node-a", n)
	}
}

func TestReserveSpreadNodes_InsufficientNodes(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "insufficient-group", "spread")

	// Pre-occupy node-a and node-b
	seedRecord(t, svc, "insufficient-group", func(r *PlacementGroupRecord) {
		r.NodeInstances["node-a"] = []string{"i-1"}
		r.NodeInstances["node-b"] = []string{"i-2"}
	})

	_, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "insufficient-group",
		EligibleNodes: []string{"node-a", "node-b", "node-c"},
		MinCount:      2,
		MaxCount:      2,
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, err.Error())
}

func TestReserveSpreadNodes_WrongStrategy(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-group", "cluster")

	_, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "cluster-group",
		EligibleNodes: []string{"node-a"},
		MinCount:      1,
		MaxCount:      1,
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, err.Error())
}

func TestReserveSpreadNodes_GroupNotFound(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "ghost-group",
		EligibleNodes: []string{"node-a"},
		MinCount:      1,
		MaxCount:      1,
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidPlacementGroupUnknown, err.Error())
}

// --- FinalizeSpreadInstances Tests ---

func TestFinalizeSpreadInstances_Success(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "finalize-group", "spread")

	// Reserve nodes first
	_, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "finalize-group",
		EligibleNodes: []string{"node-a", "node-b"},
		MinCount:      2,
		MaxCount:      2,
	}, testAccountID)
	require.NoError(t, err)

	// Finalize with instance IDs
	_, err = svc.FinalizeSpreadInstances(context.Background(), &FinalizeSpreadInstancesInput{
		GroupName: "finalize-group",
		NodeInstances: map[string][]string{
			"node-a": {"i-aaa"},
			"node-b": {"i-bbb"},
		},
	}, testAccountID)
	require.NoError(t, err)

	// Verify
	record := readRecord(t, svc, "finalize-group")
	require.NoError(t, err)
	assert.Equal(t, []string{"i-aaa"}, record.NodeInstances["node-a"])
	assert.Equal(t, []string{"i-bbb"}, record.NodeInstances["node-b"])
}

// --- ReleaseSpreadNodes Tests ---

func TestReleaseSpreadNodes_Success(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "release-group", "spread")

	// Reserve nodes
	_, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "release-group",
		EligibleNodes: []string{"node-a", "node-b"},
		MinCount:      2,
		MaxCount:      2,
	}, testAccountID)
	require.NoError(t, err)

	// Release node-b
	_, err = svc.ReleaseSpreadNodes(context.Background(), &ReleaseSpreadNodesInput{
		GroupName: "release-group",
		Nodes:     []string{"node-b"},
	}, testAccountID)
	require.NoError(t, err)

	// Verify only node-a remains
	record := readRecord(t, svc, "release-group")
	require.NoError(t, err)
	assert.Len(t, record.NodeInstances, 1)
	_, ok := record.NodeInstances["node-a"]
	assert.True(t, ok)
}

func TestReleaseSpreadNodes_AllNodes(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "release-all-group", "spread")

	// Reserve nodes
	_, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "release-all-group",
		EligibleNodes: []string{"node-a", "node-b"},
		MinCount:      2,
		MaxCount:      2,
	}, testAccountID)
	require.NoError(t, err)

	// Release all
	_, err = svc.ReleaseSpreadNodes(context.Background(), &ReleaseSpreadNodesInput{
		GroupName: "release-all-group",
		Nodes:     []string{"node-a", "node-b"},
	}, testAccountID)
	require.NoError(t, err)

	// Verify empty
	record := readRecord(t, svc, "release-all-group")
	require.NoError(t, err)
	assert.Empty(t, record.NodeInstances)
}

// --- RemoveInstance Tests ---

func TestRemoveInstance_Success(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "remove-inst-group", "spread")

	// Add instances to two nodes
	seedRecord(t, svc, "remove-inst-group", func(r *PlacementGroupRecord) {
		r.NodeInstances["node-a"] = []string{"i-aaa"}
		r.NodeInstances["node-b"] = []string{"i-bbb"}
	})

	// Remove i-aaa from node-a
	_, err := svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName:  "remove-inst-group",
		NodeName:   "node-a",
		InstanceID: "i-aaa",
	}, testAccountID)
	require.NoError(t, err)

	// Verify node-a is removed (was the only instance), node-b remains
	record := readRecord(t, svc, "remove-inst-group")
	require.NoError(t, err)
	assert.Len(t, record.NodeInstances, 1)
	_, hasA := record.NodeInstances["node-a"]
	assert.False(t, hasA)
	assert.Equal(t, []string{"i-bbb"}, record.NodeInstances["node-b"])
}

// TestRemoveInstance_NodeNotFound / _GroupNotFound pin the idempotency contract:
// RemoveInstance must succeed when the node or group is missing (callers may race
// with group deletion or have already moved the instance off the node).

func TestRemoveInstance_NodeNotFound(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "remove-nonode-group", "spread")

	_, err := svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName:  "remove-nonode-group",
		NodeName:   "ghost-node",
		InstanceID: "i-xxx",
	}, testAccountID)
	require.NoError(t, err)
}

func TestRemoveInstance_GroupNotFound(t *testing.T) {
	svc := setupTestService(t)

	_, err := svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName:  "deleted-group",
		NodeName:   "node-a",
		InstanceID: "i-xxx",
	}, testAccountID)
	require.NoError(t, err)
}

func TestRemoveInstance_MultipleInstancesOnNode(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "multi-inst-group", "cluster")

	// Add multiple instances to same node (cluster scenario)
	seedRecord(t, svc, "multi-inst-group", func(r *PlacementGroupRecord) { r.NodeInstances["node-a"] = []string{"i-111", "i-222", "i-333"} })

	// Remove i-222
	_, err := svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName:  "multi-inst-group",
		NodeName:   "node-a",
		InstanceID: "i-222",
	}, testAccountID)
	require.NoError(t, err)

	// Verify i-111 and i-333 remain
	record := readRecord(t, svc, "multi-inst-group")
	require.NoError(t, err)
	assert.Equal(t, []string{"i-111", "i-333"}, record.NodeInstances["node-a"])
}

// --- ReserveClusterNode Tests ---

func TestReserveClusterNode_EmptyGroup(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-empty", "cluster")

	out, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "cluster-empty",
		EligibleNodes: []string{"node-a", "node-b", "node-c"},
	}, testAccountID)
	require.NoError(t, err)
	// Should pick first eligible node (highest capacity, sorted by caller)
	assert.Equal(t, "node-a", out.TargetNode)

	// Verify placeholder written
	record := readRecord(t, svc, "cluster-empty")
	require.NoError(t, err)
	assert.Len(t, record.NodeInstances, 1)
	_, ok := record.NodeInstances["node-a"]
	assert.True(t, ok)
}

func TestReserveClusterNode_ExistingNode(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-existing", "cluster")

	// Pre-populate with instances on node-b
	seedRecord(t, svc, "cluster-existing", func(r *PlacementGroupRecord) { r.NodeInstances["node-b"] = []string{"i-existing"} })

	// Even though node-a is in eligible list, should return existing node-b
	out, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "cluster-existing",
		EligibleNodes: []string{"node-a", "node-c"},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "node-b", out.TargetNode)
}

func TestReserveClusterNode_NoEligibleNodes(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-noelig", "cluster")

	_, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "cluster-noelig",
		EligibleNodes: []string{},
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, err.Error())
}

func TestReserveClusterNode_WrongStrategy(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "spread-for-cluster", "spread")

	_, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "spread-for-cluster",
		EligibleNodes: []string{"node-a"},
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, err.Error())
}

func TestReserveClusterNode_GroupNotFound(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "ghost-cluster",
		EligibleNodes: []string{"node-a"},
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidPlacementGroupUnknown, err.Error())
}

func TestReserveClusterNode_MissingGroupName(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		EligibleNodes: []string{"node-a"},
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorMissingParameter, err.Error())
}

// --- FinalizeClusterInstances Tests ---

func TestFinalizeClusterInstances_Success(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-finalize", "cluster")

	// Reserve a node first
	_, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "cluster-finalize",
		EligibleNodes: []string{"node-a"},
	}, testAccountID)
	require.NoError(t, err)

	// Finalize with instance IDs
	_, err = svc.FinalizeClusterInstances(context.Background(), &FinalizeClusterInstancesInput{
		GroupName: "cluster-finalize",
		NodeInstances: map[string][]string{
			"node-a": {"i-c1", "i-c2", "i-c3"},
		},
	}, testAccountID)
	require.NoError(t, err)

	// Verify instances recorded
	record := readRecord(t, svc, "cluster-finalize")
	require.NoError(t, err)
	assert.Equal(t, []string{"i-c1", "i-c2", "i-c3"}, record.NodeInstances["node-a"])
}

func TestFinalizeClusterInstances_AppendsToExisting(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-append", "cluster")

	// Pre-populate with existing instances
	seedRecord(t, svc, "cluster-append", func(r *PlacementGroupRecord) { r.NodeInstances["node-a"] = []string{"i-existing1", "i-existing2"} })

	// Finalize with new instances (should append, not overwrite)
	_, err := svc.FinalizeClusterInstances(context.Background(), &FinalizeClusterInstancesInput{
		GroupName: "cluster-append",
		NodeInstances: map[string][]string{
			"node-a": {"i-new1", "i-new2"},
		},
	}, testAccountID)
	require.NoError(t, err)

	// Verify all instances present
	record := readRecord(t, svc, "cluster-append")
	require.NoError(t, err)
	assert.Equal(t, []string{"i-existing1", "i-existing2", "i-new1", "i-new2"}, record.NodeInstances["node-a"])
}

func TestFinalizeClusterInstances_MissingGroupName(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.FinalizeClusterInstances(context.Background(), &FinalizeClusterInstancesInput{
		NodeInstances: map[string][]string{"node-a": {"i-1"}},
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorMissingParameter, err.Error())
}

// --- Cluster Lifecycle Test ---

func TestClusterLifecycle_ReserveFinalizeRemoveDelete(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "cluster-lifecycle", "cluster")

	// Reserve node
	reserveOut, err := svc.ReserveClusterNode(context.Background(), &ReserveClusterNodeInput{
		GroupName:     "cluster-lifecycle",
		EligibleNodes: []string{"node-1"},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "node-1", reserveOut.TargetNode)

	// Finalize with instances
	_, err = svc.FinalizeClusterInstances(context.Background(), &FinalizeClusterInstancesInput{
		GroupName: "cluster-lifecycle",
		NodeInstances: map[string][]string{
			"node-1": {"i-c1", "i-c2"},
		},
	}, testAccountID)
	require.NoError(t, err)

	// Can't delete — instances present
	_, err = svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("cluster-lifecycle"),
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidPlacementGroupInUse, err.Error())

	// Remove instances via RemoveInstance (simulating terminate)
	_, err = svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName: "cluster-lifecycle", NodeName: "node-1", InstanceID: "i-c1",
	}, testAccountID)
	require.NoError(t, err)
	_, err = svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName: "cluster-lifecycle", NodeName: "node-1", InstanceID: "i-c2",
	}, testAccountID)
	require.NoError(t, err)

	// Now delete succeeds
	_, err = svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("cluster-lifecycle"),
	}, testAccountID)
	require.NoError(t, err)
}

// --- End-to-End Spread Lifecycle Test ---

func TestSpreadLifecycle_ReserveFinalizeDelete(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "lifecycle-group", "spread")

	// Reserve 2 nodes
	reserveOut, err := svc.ReserveSpreadNodes(context.Background(), &ReserveSpreadNodesInput{
		GroupName:     "lifecycle-group",
		EligibleNodes: []string{"node-1", "node-2", "node-3"},
		MinCount:      2,
		MaxCount:      2,
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, reserveOut.ReservedNodes, 2)

	// Finalize with instance IDs
	nodeInstances := make(map[string][]string)
	for _, n := range reserveOut.ReservedNodes {
		nodeInstances[n] = []string{"i-" + n}
	}
	_, err = svc.FinalizeSpreadInstances(context.Background(), &FinalizeSpreadInstancesInput{
		GroupName:     "lifecycle-group",
		NodeInstances: nodeInstances,
	}, testAccountID)
	require.NoError(t, err)

	// Can't delete — instances present
	_, err = svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("lifecycle-group"),
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidPlacementGroupInUse, err.Error())

	// Remove instances via RemoveInstance (simulating terminate)
	for _, n := range reserveOut.ReservedNodes {
		_, err = svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
			GroupName:  "lifecycle-group",
			NodeName:   n,
			InstanceID: "i-" + n,
		}, testAccountID)
		require.NoError(t, err)
	}

	// Now delete succeeds
	_, err = svc.DeletePlacementGroup(context.Background(), &ec2.DeletePlacementGroupInput{
		GroupName: aws.String("lifecycle-group"),
	}, testAccountID)
	require.NoError(t, err)
}

func TestRemoveInstance_ReadFailureIsNotSuccess(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	svc, err := NewPlacementGroupServiceImplWithNATS(t.Context(), nil, nc)
	require.NoError(t, err)

	createTestGroup(t, svc, "pg-readfail", "spread")

	// A closed connection fails the read for a reason other than a missing key.
	nc.Close()

	_, err = svc.RemoveInstance(context.Background(), &RemoveInstanceInput{
		GroupName:  "pg-readfail",
		InstanceID: "i-readfail01",
		NodeName:   "node-1",
	}, testAccountID)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorServerInternal), "got %v", err)
}

// assertAWSError checks the code a client receives and the message with it.
func assertAWSError(t *testing.T, err error, wantCode, wantMessage string) {
	t.Helper()
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unresolvable error: %v", err)
	assert.Equal(t, wantCode, code)
	assert.Equal(t, wantMessage, msg)
}

// A recovered instance leaves the node it ran on and occupies the node it now
// runs on, so a later spread launch sees the failed node as free.
func TestMoveInstance_FollowsTheInstanceToItsNewNode(t *testing.T) {
	svc := setupTestService(t)
	createTestGroup(t, svc, "move-group", "spread")
	seedRecord(t, svc, "move-group", func(r *PlacementGroupRecord) {
		r.NodeInstances["node-a"] = []string{"i-aaa"}
		r.NodeInstances["node-b"] = []string{"i-bbb"}
	})

	require.NoError(t, svc.MoveInstance(t.Context(), &MoveInstanceInput{
		GroupName: "move-group", FromNode: "node-a", ToNode: "node-c", InstanceID: "i-aaa",
	}, testAccountID))

	assert.Equal(t, map[string][]string{"node-b": {"i-bbb"}, "node-c": {"i-aaa"}},
		readRecord(t, svc, "move-group").NodeInstances)

	out, err := svc.ReserveSpreadNodes(t.Context(), &ReserveSpreadNodesInput{
		GroupName: "move-group", EligibleNodes: []string{"node-a", "node-b", "node-c"}, MinCount: 1, MaxCount: 3,
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []string{"node-a"}, out.ReservedNodes)

	// A member terminated before the move is not added back.
	require.NoError(t, svc.MoveInstance(t.Context(), &MoveInstanceInput{
		GroupName: "move-group", FromNode: "node-a", ToNode: "node-c", InstanceID: "i-gone",
	}, testAccountID))
	assert.NotContains(t, readRecord(t, svc, "move-group").NodeInstances["node-c"], "i-gone")
}
