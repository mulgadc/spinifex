package ecs

import (
	"context"
	"encoding/json"
	"github.com/mulgadc/spinifex/spinifex/domains/ecs/taskdefinition"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ecs"
	ecsv1 "github.com/mulgadc/spinifex/contracts/ecs/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testRegion = "ap-southeast-2"

func newTestService(t *testing.T) (*Service, *nats.Conn) {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	return NewService(nc, testRegion, "internal"), nc
}

// subCount reads the subscription set under the lock the scheduler writes it
// with. Test-only, so the production struct keeps no accessor it does not need.
func (sc *Scheduler) subCount() int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return len(sc.subs)
}

func TestService_CreateCluster_Idempotent(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	out, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "ACTIVE", aws.StringValue(out.Cluster.Status))
	assert.Equal(t, ClusterARN(testRegion, testAccountID, "web"), aws.StringValue(out.Cluster.ClusterArn))

	// Recreate returns the same record, not a duplicate.
	_, err = svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)

	list, err := svc.ListClusters(context.Background(), &ecs.ListClustersInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, list.ClusterArns, 1)
}

func TestService_DescribeClusters_DefaultAndMissing(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{}, testAccountID) // implicit "default"
	require.NoError(t, err)

	out, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Clusters, 1)
	assert.Equal(t, defaultCluster, aws.StringValue(out.Clusters[0].ClusterName))

	miss, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{Clusters: []*string{aws.String("nope")}}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, miss.Clusters)
	require.Len(t, miss.Failures, 1)
	assert.Equal(t, ClusterARN(testRegion, testAccountID, "nope"), aws.StringValue(miss.Failures[0].Arn))
	assert.Equal(t, "MISSING", aws.StringValue(miss.Failures[0].Reason))
}

func TestService_CreateCluster_StoresSettings(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	setting := &ecs.ClusterSetting{Name: aws.String(ecs.ClusterSettingNameContainerInsights), Value: aws.String("enabled")}
	created, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{
		ClusterName: aws.String("web"), Settings: []*ecs.ClusterSetting{setting},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []*ecs.ClusterSetting{setting}, created.Cluster.Settings)

	withSettings, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")}, Include: []*string{aws.String(ecs.ClusterFieldSettings)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, withSettings.Clusters, 1)
	assert.Equal(t, []*ecs.ClusterSetting{setting}, withSettings.Clusters[0].Settings)

	plain, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{Clusters: []*string{aws.String("web")}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, plain.Clusters, 1)
	assert.Empty(t, plain.Clusters[0].Settings)
}

func TestService_CreateCluster_RejectsUnsupportedSetting(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	for _, st := range []*ecs.ClusterSetting{
		{Name: aws.String("unknownSetting"), Value: aws.String("enabled")},
		{Name: aws.String(ecs.ClusterSettingNameContainerInsights), Value: aws.String("sometimes")},
	} {
		_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{
			ClusterName: aws.String("web"), Settings: []*ecs.ClusterSetting{st},
		}, testAccountID)
		require.Error(t, err)
		assert.Equal(t, awserrors.ErrorECSInvalidParameter, err.Error())
	}
	list, err := svc.ListClusters(context.Background(), &ecs.ListClustersInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, list.ClusterArns)
}

func TestService_DescribeClusters_ReturnsTagsUnderInclude(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{
		ClusterName: aws.String("web"),
		Tags: []*ecs.Tag{
			{Key: aws.String("team"), Value: aws.String("infra")},
			{Key: aws.String("env"), Value: aws.String("prod")},
		},
	}, testAccountID)
	require.NoError(t, err)

	plain, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, plain.Clusters, 1)
	assert.NotNil(t, plain.Clusters[0].Tags)
	assert.Empty(t, plain.Clusters[0].Tags, "tags are only returned under Include=TAGS")

	out, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")}, Include: aws.StringSlice([]string{ecs.ClusterFieldTags}),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Clusters, 1)

	tags := out.Clusters[0].Tags
	require.Len(t, tags, 2)
	// Stable key order: sorted ascending.
	assert.Equal(t, "env", aws.StringValue(tags[0].Key))
	assert.Equal(t, "prod", aws.StringValue(tags[0].Value))
	assert.Equal(t, "team", aws.StringValue(tags[1].Key))
	assert.Equal(t, "infra", aws.StringValue(tags[1].Value))
}

func registerTaskDef(t *testing.T, svc *Service, family string, cpu, mem int) *ecs.RegisterTaskDefinitionOutput {
	t.Helper()
	out, err := svc.RegisterTaskDefinition(context.Background(), &ecs.RegisterTaskDefinitionInput{
		Family: aws.String(family),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name:      aws.String("app"),
			Image:     aws.String("registry/app:1"),
			Cpu:       aws.Int64(int64(cpu)),
			Memory:    aws.Int64(int64(mem)),
			Essential: aws.Bool(true),
		}},
	}, testAccountID)
	require.NoError(t, err)
	return out
}

func TestService_RegisterTaskDefinition_RevisionBump(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	r1 := registerTaskDef(t, svc, "nginx", 128, 256)
	assert.Equal(t, int64(1), aws.Int64Value(r1.TaskDefinition.Revision))
	r2 := registerTaskDef(t, svc, "nginx", 128, 256)
	assert.Equal(t, int64(2), aws.Int64Value(r2.TaskDefinition.Revision))

	// Bare family resolves to latest.
	d, err := svc.DescribeTaskDefinition(context.Background(), &ecs.DescribeTaskDefinitionInput{TaskDefinition: aws.String("nginx")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), aws.Int64Value(d.TaskDefinition.Revision))

	// family:rev resolves the pinned revision.
	d1, err := svc.DescribeTaskDefinition(context.Background(), &ecs.DescribeTaskDefinitionInput{TaskDefinition: aws.String("nginx:1")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), aws.Int64Value(d1.TaskDefinition.Revision))

	list, err := svc.ListTaskDefinitions(context.Background(), &ecs.ListTaskDefinitionsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, list.TaskDefinitionArns, 2)
}

func TestService_ListTaskDefinitions_StatusFilter(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	registerTaskDef(t, svc, "keep", 128, 256)
	registerTaskDef(t, svc, "gone", 128, 256)

	_, err := svc.DeregisterTaskDefinition(context.Background(), &ecs.DeregisterTaskDefinitionInput{
		TaskDefinition: aws.String("gone:1"),
	}, testAccountID)
	require.NoError(t, err)

	// Default (unset) status lists ACTIVE only; the deregistered revision drops.
	active, err := svc.ListTaskDefinitions(context.Background(), &ecs.ListTaskDefinitionsInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, active.TaskDefinitionArns, 1)
	assert.Contains(t, aws.StringValue(active.TaskDefinitionArns[0]), "keep:1")

	// Explicit ACTIVE matches the default.
	activeExplicit, err := svc.ListTaskDefinitions(context.Background(), &ecs.ListTaskDefinitionsInput{
		Status: aws.String(taskdefinition.StatusActive),
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, activeExplicit.TaskDefinitionArns, 1)

	// INACTIVE returns only the deregistered revision.
	inactive, err := svc.ListTaskDefinitions(context.Background(), &ecs.ListTaskDefinitionsInput{
		Status: aws.String(taskdefinition.StatusInactive),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, inactive.TaskDefinitionArns, 1)
	assert.Contains(t, aws.StringValue(inactive.TaskDefinitionArns[0]), "gone:1")
}

func TestService_RegisterTaskDefinition_NoFamily(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.RegisterTaskDefinition(context.Background(), &ecs.RegisterTaskDefinitionInput{}, testAccountID)
	require.Error(t, err)
}

func TestService_DescribeTaskDefinition_Unknown(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.DescribeTaskDefinition(context.Background(), &ecs.DescribeTaskDefinitionInput{TaskDefinition: aws.String("ghost")}, testAccountID)
	require.Error(t, err)
}

// registerInstance seeds an ACTIVE container instance with capacity via the bus
// register path (the way the agent registers in production).
func registerInstance(t *testing.T, svc *Service, cluster, id string, cpu, mem int) {
	t.Helper()
	require.NoError(t, svc.recordRegister(t.Context(), &ecsv1.RegisterInstance{
		AccountID:   testAccountID,
		ClusterName: cluster,
		InstanceID:  id,
		Capacity:    ecsv1.InstanceCapacity{CPU: cpu, MemoryMiB: mem},
	}))
}

func TestService_RunTask_PlacesAndAssigns(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "app", 128, 256)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)

	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{
		Cluster:        aws.String("web"),
		TaskDefinition: aws.String("app"),
		Count:          aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Tasks, 1)
	assert.Empty(t, out.Failures)
	assert.Equal(t, "PENDING", aws.StringValue(out.Tasks[0].LastStatus))

	// Assign written to the instance's KV inbox, drained by polling the gateway.
	poll, err := svc.PollAssignments(context.Background(), &PollAssignmentsInput{Cluster: "web", ContainerInstance: "i-1"}, testAccountID)
	require.NoError(t, err)
	require.Len(t, poll.Assignments, 1)
	as := poll.Assignments[0]
	assert.Equal(t, "i-1", as.InstanceID)
	require.Len(t, as.Containers, 1)
	assert.Equal(t, "registry/app:1", as.Containers[0].Image)

	// Capacity reserved on the instance.
	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, di.ContainerInstances, 1)
	// The task is PENDING until the agent reports it RUNNING, and the counts
	// say so rather than counting everything the instance owes capacity for.
	assert.Equal(t, int64(0), aws.Int64Value(di.ContainerInstances[0].RunningTasksCount))
	assert.Equal(t, int64(1), aws.Int64Value(di.ContainerInstances[0].PendingTasksCount))

	// Task visible via Describe/List.
	lt, err := svc.ListTasks(context.Background(), &ecs.ListTasksInput{Cluster: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, lt.TaskArns, 1)
	assert.Equal(t, as.TaskID, ContainerInstanceShortID(aws.StringValue(out.Tasks[0].TaskArn)))
}

func TestService_RunTask_AssignCarriesTaskRole(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	roleARN := "arn:aws:iam::123456789012:role/task-app"
	_, err = svc.RegisterTaskDefinition(context.Background(), &ecs.RegisterTaskDefinitionInput{
		Family:      aws.String("app"),
		TaskRoleArn: aws.String(roleARN),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name: aws.String("app"), Image: aws.String("registry/app:1"),
			Cpu: aws.Int64(128), Memory: aws.Int64(256), Essential: aws.Bool(true),
		}},
	}, testAccountID)
	require.NoError(t, err)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)

	// Round-trips through DescribeTaskDefinition.
	d, err := svc.DescribeTaskDefinition(context.Background(), &ecs.DescribeTaskDefinitionInput{TaskDefinition: aws.String("app")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, roleARN, aws.StringValue(d.TaskDefinition.TaskRoleArn))

	_, err = svc.RunTask(context.Background(), &ecs.RunTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("app"), Count: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)

	poll, err := svc.PollAssignments(context.Background(), &PollAssignmentsInput{Cluster: "web", ContainerInstance: "i-1"}, testAccountID)
	require.NoError(t, err)
	require.Len(t, poll.Assignments, 1)
	assert.Equal(t, roleARN, poll.Assignments[0].TaskRoleARN)
}

// A role task's credential ID is a scheduler-minted secret: not the public task
// ID, distinct per task, stable on re-delivery, persisted on the task record and
// absent from every API response. A role-less task gets none.
func TestService_TaskCredIDIsMintedSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(ctx, &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	_, err = svc.RegisterTaskDefinition(ctx, &ecs.RegisterTaskDefinitionInput{
		Family:      aws.String("victim"),
		TaskRoleArn: aws.String("arn:aws:iam::123456789012:role/task-high"),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name: aws.String("app"), Image: aws.String("registry/app:1"),
			Cpu: aws.Int64(128), Memory: aws.Int64(256), Essential: aws.Bool(true),
		}},
	}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "attacker", 128, 256)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)

	run, err := svc.RunTask(ctx, &ecs.RunTaskInput{Cluster: aws.String("web"), TaskDefinition: aws.String("victim")}, testAccountID)
	require.NoError(t, err)
	start, err := svc.StartTask(ctx, &ecs.StartTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("victim"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	_, err = svc.StartTask(ctx, &ecs.StartTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("attacker"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)

	poll := func() map[string]ecsv1.Assign {
		p, perr := svc.PollAssignments(ctx, &PollAssignmentsInput{Cluster: "web", ContainerInstance: "i-1"}, testAccountID)
		require.NoError(t, perr)
		byTask := map[string]ecsv1.Assign{}
		for _, as := range p.Assignments {
			byTask[as.TaskID] = as
		}
		return byTask
	}
	first, second := poll(), poll()
	require.Len(t, first, 3)

	kv, err := svc.bucket(ctx, testAccountID)
	require.NoError(t, err)
	var apiJSON []byte
	for _, out := range []any{run, start} {
		b, merr := json.Marshal(out)
		require.NoError(t, merr)
		apiJSON = append(apiJSON, b...)
	}
	var taskARNs []*string
	for as := range maps.Values(first) {
		taskARNs = append(taskARNs, aws.String(as.TaskARN))
	}
	desc, err := svc.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String("web"), Tasks: taskARNs}, testAccountID)
	require.NoError(t, err)
	b, err := json.Marshal(desc)
	require.NoError(t, err)
	apiJSON = append(apiJSON, b...)

	seen := map[string]bool{}
	for taskID, as := range first {
		if as.TaskRoleARN == "" {
			assert.Empty(t, as.CredID, "role-less task got a credential ID")
			continue
		}
		require.NotEmpty(t, as.CredID)
		assert.NotEqual(t, taskID, as.CredID)
		assert.False(t, seen[as.CredID], "credential ID reused across tasks")
		seen[as.CredID] = true
		assert.Equal(t, as.CredID, second[taskID].CredID, "re-delivered assign changed credential ID")

		var rec TaskRecord
		found, gerr := taskdefinition.GetJSON(ctx, kv, TaskKey("web", taskID), &rec)
		require.NoError(t, gerr)
		require.True(t, found)
		assert.Equal(t, as.CredID, rec.CredID)
		assert.NotContains(t, string(apiJSON), as.CredID, "credential ID leaked in an API response")
	}
	assert.Len(t, seen, 2)
}

// PollAssignments is at-least-once: re-poll without ack re-delivers the assign;
// acking it (then STOPPED) drains the inbox so it is never re-delivered.
func TestService_PollAssignments_AckAndReclaim(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "app", 128, 256)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)
	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{Cluster: aws.String("web"), TaskDefinition: aws.String("app")}, testAccountID)
	require.NoError(t, err)
	taskID := ContainerInstanceShortID(aws.StringValue(out.Tasks[0].TaskArn))

	// Unacked re-poll re-delivers.
	p1, err := svc.PollAssignments(context.Background(), &PollAssignmentsInput{Cluster: "web", ContainerInstance: "i-1"}, testAccountID)
	require.NoError(t, err)
	require.Len(t, p1.Assignments, 1)
	p2, err := svc.PollAssignments(context.Background(), &PollAssignmentsInput{Cluster: "web", ContainerInstance: "i-1"}, testAccountID)
	require.NoError(t, err)
	require.Len(t, p2.Assignments, 1)

	// Ack drains the inbox.
	p3, err := svc.PollAssignments(context.Background(), &PollAssignmentsInput{
		Cluster: "web", ContainerInstance: "i-1", AckTaskIDs: []string{taskID},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, p3.Assignments)

	// A fresh RunTask + STOPPED reclaims its inbox entry without an explicit ack.
	out2, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{Cluster: aws.String("web"), TaskDefinition: aws.String("app")}, testAccountID)
	require.NoError(t, err)
	task2 := ContainerInstanceShortID(aws.StringValue(out2.Tasks[0].TaskArn))
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", TaskID: task2,
		LastStatus: ecsv1.TaskStatusStopped,
	}))
	p4, err := svc.PollAssignments(context.Background(), &PollAssignmentsInput{Cluster: "web", ContainerInstance: "i-1"}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, p4.Assignments)
}

func TestService_RunTask_ClusterNotFound(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	registerTaskDef(t, svc, "app", 1, 1)
	_, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{Cluster: aws.String("ghost"), TaskDefinition: aws.String("app")}, testAccountID)
	require.Error(t, err)
}

func TestService_RunTask_NoCapacityFails(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "big", 100, 100000) // 100GB memory, won't fit
	registerInstance(t, svc, "web", "i-1", 1024, 2048)

	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("big"), Count: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Tasks)
	require.Len(t, out.Failures, 1)
}

// Task-state RUNNING then STOPPED updates the task and releases capacity.
func TestService_RecordTaskState_ReleasesCapacityOnStop(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "app", 128, 256)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)
	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{Cluster: aws.String("web"), TaskDefinition: aws.String("app")}, testAccountID)
	require.NoError(t, err)
	taskID := ContainerInstanceShortID(aws.StringValue(out.Tasks[0].TaskArn))

	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", TaskID: taskID,
		LastStatus: ecsv1.TaskStatusRunning,
	}))
	exit := 0
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", TaskID: taskID,
		LastStatus: ecsv1.TaskStatusStopped, Reason: "exited",
		Containers: []ecsv1.ContainerStatus{{Name: "app", Status: ecsv1.TaskStatusStopped, ExitCode: &exit}},
	}))

	dt, err := svc.DescribeTasks(context.Background(), &ecs.DescribeTasksInput{Cluster: aws.String("web"), Tasks: []*string{aws.String(taskID)}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, dt.Tasks, 1)
	assert.Equal(t, "STOPPED", aws.StringValue(dt.Tasks[0].LastStatus))

	// Capacity fully released: remaining == total.
	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), aws.Int64Value(di.ContainerInstances[0].RunningTasksCount))
	for _, r := range di.ContainerInstances[0].RemainingResources {
		switch aws.StringValue(r.Name) {
		case "CPU":
			assert.Equal(t, int64(1024), aws.Int64Value(r.IntegerValue))
		case "MEMORY":
			assert.Equal(t, int64(2048), aws.Int64Value(r.IntegerValue))
		}
	}
}

// The AWS-API SubmitTaskStateChange path (gateway-routed agent) converges on the
// same task record + capacity release as the bus path, and resolves a task ARN.
func TestService_SubmitTaskStateChange_StopsTask(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "app", 128, 256)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)
	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{Cluster: aws.String("web"), TaskDefinition: aws.String("app")}, testAccountID)
	require.NoError(t, err)
	taskARN := aws.StringValue(out.Tasks[0].TaskArn) // full ARN exercises TaskShortID

	exit := int64(0)
	ack, err := svc.SubmitTaskStateChange(context.Background(), &ecs.SubmitTaskStateChangeInput{
		Cluster: aws.String("web"), Task: aws.String(taskARN),
		Status: aws.String(ecsv1.TaskStatusStopped), Reason: aws.String("exited"),
		Containers: []*ecs.ContainerStateChange{
			{ContainerName: aws.String("app"), Status: aws.String(ecsv1.TaskStatusStopped),
				ExitCode: &exit, RuntimeId: aws.String("ctr-1")},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, ack.Acknowledgment)

	dt, err := svc.DescribeTasks(context.Background(), &ecs.DescribeTasksInput{
		Cluster: aws.String("web"), Tasks: []*string{aws.String(taskARN)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, dt.Tasks, 1)
	assert.Equal(t, "STOPPED", aws.StringValue(dt.Tasks[0].LastStatus))

	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), aws.Int64Value(di.ContainerInstances[0].RunningTasksCount))
}

func TestService_RecordHeartbeat_UpdatesStatus(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)
	require.NoError(t, svc.recordHeartbeat(t.Context(), &ecsv1.Heartbeat{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", Status: ecsv1.StatusDraining,
	}))
	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "DRAINING", aws.StringValue(di.ContainerInstances[0].Status))
}

// The reaper marks a stale instance DRAINING and stops its tasks.
func TestScheduler_ReapBucket_StopsStaleInstanceTasks(t *testing.T) {
	t.Parallel()
	svc, nc := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "app", 128, 256)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)
	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{Cluster: aws.String("web"), TaskDefinition: aws.String("app")}, testAccountID)
	require.NoError(t, err)
	taskID := ContainerInstanceShortID(aws.StringValue(out.Tasks[0].TaskArn))

	// Backdate LastSeen beyond the heartbeat timeout.
	kv, err := svc.bucket(t.Context(), testAccountID)
	require.NoError(t, err)
	var rec InstanceRecord
	_, err = taskdefinition.GetJSON(t.Context(), kv, InstanceKey("web", "i-1"), &rec)
	require.NoError(t, err)
	rec.LastSeen = time.Now().UTC().Add(-2 * heartbeatTimeout)
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, InstanceKey("web", "i-1"), &rec))

	sc := testScheduler(t, nc, svc, "test-holder")
	sc.reapBucket(context.Background(), kv, testAccountID, time.Now().UTC())

	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "DRAINING", aws.StringValue(di.ContainerInstances[0].Status))

	dt, err := svc.DescribeTasks(context.Background(), &ecs.DescribeTasksInput{Cluster: aws.String("web"), Tasks: []*string{aws.String(taskID)}}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "STOPPED", aws.StringValue(dt.Tasks[0].LastStatus))
	assert.Equal(t, stoppedReasonReaped, aws.StringValue(dt.Tasks[0].StoppedReason))
}

// Leader election: the first holder wins; a second node, and a second attempt
// in the same process, are both refused while it leads.
func TestScheduler_AcquireLease_SingleLeader(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: newStubIAM()})
	a := testScheduler(t, nc, svc, "holder-a")
	b := testScheduler(t, nc, svc, "holder-b")
	tok, err := a.lease.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { a.lease.Unlock(context.Background(), tok) })

	_, err = b.lease.TryLock(t.Context())
	assert.ErrorAs(t, err, new(*kvsync.HeldError))
	_, err = a.lease.TryLock(t.Context())
	assert.ErrorAs(t, err, new(*kvsync.HeldError), "a second attempt in the leading process is refused")
	assert.True(t, a.lease.Held(), "a refused second attempt keeps leadership")
}

// Leadership owns the Layer-2 bus subscriptions. This pins the wiring: gaining
// the lease subscribes, losing it unsubscribes.
func TestScheduler_LeadershipWiresBusSubscriptions(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: newStubIAM()})
	sc := testScheduler(t, nc, svc, "holder-a")

	require.Zero(t, sc.subCount(), "subscriptions must not exist before election")

	stop, err := electOnce(t, sc)
	require.NoError(t, err)
	assert.Equal(t, 4, sc.subCount(), "leader must own the register, heartbeat, task-state and reconcile-wake subscriptions")

	stop()
	assert.Zero(t, sc.subCount(), "a released leader must drop its subscriptions")
}

// A node that loses the election must not hold bus subscriptions: both leader
// and loser writing the same KV records is the split-brain this lease prevents.
func TestScheduler_LoserHoldsNoSubscriptions(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: newStubIAM()})
	a := testScheduler(t, nc, svc, "holder-a")
	b := testScheduler(t, nc, svc, "holder-b")

	_, err := electOnce(t, a)
	require.NoError(t, err)
	_, err = b.lease.TryLock(t.Context())
	require.ErrorAs(t, err, new(*kvsync.HeldError))
	assert.Zero(t, b.subCount())
	assert.Equal(t, 4, a.subCount())
}

func TestScheduler_RunReleasesLeaseOnShutdown(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: newStubIAM()})
	sc := testScheduler(t, nc, svc, "holder-a")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); sc.Run(ctx) }()
	require.Eventually(t, sc.lease.Held, 2*time.Second, 20*time.Millisecond)

	cancel()
	<-done

	requireLeaseKeyAbsent(t, nc, "Run returned with the lease key still present")
}

// --- GPU placement dimension (Epic C2) ---

// registerTaskDefGPU registers a single-container task def requesting gpu
// whole-GPUs via resourceRequirements (AWS ECS GPU semantics).
func registerTaskDefGPU(t *testing.T, svc *Service, family string, cpu, mem, gpu int) *ecs.RegisterTaskDefinitionOutput {
	t.Helper()
	out, err := svc.RegisterTaskDefinition(context.Background(), &ecs.RegisterTaskDefinitionInput{
		Family: aws.String(family),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name:      aws.String("app"),
			Image:     aws.String("registry/app:1"),
			Cpu:       aws.Int64(int64(cpu)),
			Memory:    aws.Int64(int64(mem)),
			Essential: aws.Bool(true),
			ResourceRequirements: []*ecs.ResourceRequirement{
				{Type: aws.String(ecs.ResourceTypeGpu), Value: aws.String(strconv.Itoa(gpu))},
			},
		}},
	}, testAccountID)
	require.NoError(t, err)
	return out
}

// registerInstanceGPU seeds an ACTIVE container instance with CPU/memory/GPU
// capacity via the bus register path.
func registerInstanceGPU(t *testing.T, svc *Service, cluster, id string, cpu, mem, gpu int) {
	t.Helper()
	require.NoError(t, svc.recordRegister(t.Context(), &ecsv1.RegisterInstance{
		AccountID:   testAccountID,
		ClusterName: cluster,
		InstanceID:  id,
		Capacity:    ecsv1.InstanceCapacity{CPU: cpu, MemoryMiB: mem, GPU: gpu},
	}))
}

func TestService_RunTask_GPU_ReservesOnPlacement(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDefGPU(t, svc, "gpu-app", 128, 256, 1)
	registerInstanceGPU(t, svc, "web", "i-1", 1024, 2048, 2)

	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("gpu-app"), Count: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Tasks, 1)
	assert.Empty(t, out.Failures)
	taskID := ContainerInstanceShortID(aws.StringValue(out.Tasks[0].TaskArn))

	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, di.ContainerInstances, 1)

	// Registered GPU capacity is reported; remaining reflects the 1-GPU reservation.
	var registeredGPU, remainingGPU *ecs.Resource
	for _, r := range di.ContainerInstances[0].RegisteredResources {
		if aws.StringValue(r.Name) == "GPU" {
			registeredGPU = r
		}
	}
	for _, r := range di.ContainerInstances[0].RemainingResources {
		if aws.StringValue(r.Name) == "GPU" {
			remainingGPU = r
		}
	}
	require.NotNil(t, registeredGPU)
	require.NotNil(t, remainingGPU)
	assert.Equal(t, "STRINGSET", aws.StringValue(registeredGPU.Type))
	assert.Equal(t, "STRINGSET", aws.StringValue(remainingGPU.Type))
	// No agent-reported UUIDs yet (Epic C3): both stringSets are placeholder-empty,
	// but the underlying instance record's counts prove the reservation happened.
	assert.Empty(t, registeredGPU.StringSetValue)
	assert.Empty(t, remainingGPU.StringSetValue)

	kv, err := svc.bucket(t.Context(), testAccountID)
	require.NoError(t, err)
	var rec InstanceRecord
	found, err := taskdefinition.GetJSON(t.Context(), kv, InstanceKey("web", "i-1"), &rec)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, 2, rec.TotalGPU)
	assert.Equal(t, 1, rec.ReservedGPU)

	// Stopping the task releases the GPU reservation.
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", TaskID: taskID,
		LastStatus: ecsv1.TaskStatusStopped, Reason: "exited",
	}))
	found, err = taskdefinition.GetJSON(t.Context(), kv, InstanceKey("web", "i-1"), &rec)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, 0, rec.ReservedGPU)
}

func TestService_RunTask_GPU_NoCapacityFails(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDefGPU(t, svc, "gpu-app", 128, 256, 2)
	registerInstanceGPU(t, svc, "web", "i-1", 1024, 2048, 1) // only 1 GPU available, task needs 2

	out, err := svc.RunTask(context.Background(), &ecs.RunTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("gpu-app"), Count: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Tasks)
	require.Len(t, out.Failures, 1)
}

func TestService_DescribeContainerInstances_NoGPUOmitsResource(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)

	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, di.ContainerInstances, 1)
	for _, r := range di.ContainerInstances[0].RegisteredResources {
		assert.NotEqual(t, "GPU", aws.StringValue(r.Name))
	}
	for _, r := range di.ContainerInstances[0].RemainingResources {
		assert.NotEqual(t, "GPU", aws.StringValue(r.Name))
	}
}

// RegisterContainerInstance (the AWS-API path) reports GPU as a STRINGSET of
// device UUIDs, matching real ECS's TotalResources shape; the count becomes the
// instance's placement capacity.
func TestRegisterContainerInstance_GPU_StringSetResource(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)

	_, err = svc.RegisterContainerInstance(context.Background(), &ecs.RegisterContainerInstanceInput{
		Cluster:                  aws.String("web"),
		InstanceIdentityDocument: aws.String("i-gpu"),
		TotalResources: []*ecs.Resource{
			{Name: aws.String("CPU"), Type: aws.String("INTEGER"), IntegerValue: aws.Int64(1024)},
			{Name: aws.String("MEMORY"), Type: aws.String("INTEGER"), IntegerValue: aws.Int64(2048)},
			{Name: aws.String("GPU"), Type: aws.String("STRINGSET"), StringSetValue: aws.StringSlice([]string{"GPU-aaa", "GPU-bbb"})},
		},
	}, testAccountID)
	require.NoError(t, err)

	rec := instanceStatus(t, svc, "web", "i-gpu")
	assert.Equal(t, 2, rec.TotalGPU)
	assert.Equal(t, []string{"GPU-aaa", "GPU-bbb"}, rec.GPUIDs)

	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-gpu")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, di.ContainerInstances, 1)
	var gpuRes *ecs.Resource
	for _, r := range di.ContainerInstances[0].RegisteredResources {
		if aws.StringValue(r.Name) == "GPU" {
			gpuRes = r
		}
	}
	require.NotNil(t, gpuRes)
	assert.Equal(t, "STRINGSET", aws.StringValue(gpuRes.Type))
	assert.ElementsMatch(t, []string{"GPU-aaa", "GPU-bbb"}, aws.StringValueSlice(gpuRes.StringSetValue))
}

// The Layer-2 bus register path (recordRegister) also carries the agent's
// discovered device UUIDs, mirroring the AWS-API RegisterContainerInstance
// path (Epic C3 register report-back).
func TestRecordRegister_GPU_CarriesDeviceUUIDs(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	require.NoError(t, svc.recordRegister(t.Context(), &ecsv1.RegisterInstance{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1",
		Capacity: ecsv1.InstanceCapacity{CPU: 1024, MemoryMiB: 2048, GPU: 2, GPUIDs: []string{"GPU-aaa", "GPU-bbb"}},
	}))

	rec := instanceStatus(t, svc, "web", "i-1")
	assert.Equal(t, 2, rec.TotalGPU)
	assert.Equal(t, []string{"GPU-aaa", "GPU-bbb"}, rec.GPUIDs)
}

// TestService_DescribeClusters_CountsAlwaysPresent verifies the four count
// fields come back on every DescribeClusters, not only under
// Include=STATISTICS, and that they are tallied from the live
// instance/task/service records rather than any persisted counter. AWS returns
// them unconditionally; Include=STATISTICS adds a separate key/value list.
func TestService_DescribeClusters_CountsAlwaysPresent(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)

	assertCounts := func(t *testing.T, c *ecs.Cluster) {
		t.Helper()
		assert.Equal(t, int64(1), aws.Int64Value(c.RegisteredContainerInstancesCount))
		assert.Equal(t, int64(1), aws.Int64Value(c.ActiveServicesCount))
		assert.Equal(t, int64(1), aws.Int64Value(c.PendingTasksCount))
		assert.Equal(t, int64(0), aws.Int64Value(c.RunningTasksCount))
	}

	// No Include at all: this is what the Terraform data source sends, and the
	// counts must still be populated.
	out, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Clusters, 1)
	assertCounts(t, out.Clusters[0])

	stats, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")},
		Include:  aws.StringSlice([]string{ecs.ClusterFieldStatistics}),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, stats.Clusters, 1)
	assertCounts(t, stats.Clusters[0])
}

// TestService_DescribeClusters_IncludeStatisticsAndAttachments checks the
// sixteen string pairs AWS returns under Include=STATISTICS, in AWS's order,
// and that ATTACHMENTS adds an empty attachments list.
func TestService_DescribeClusters_IncludeStatisticsAndAttachments(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)

	plain, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, plain.Clusters, 1)
	assert.NotNil(t, plain.Clusters[0].Statistics)
	assert.Empty(t, plain.Clusters[0].Statistics)
	assert.Nil(t, plain.Clusters[0].Attachments)

	out, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{
		Clusters: []*string{aws.String("web")},
		Include:  aws.StringSlice([]string{ecs.ClusterFieldStatistics, ecs.ClusterFieldAttachments}),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Clusters, 1)
	c := out.Clusters[0]
	assert.NotNil(t, c.Attachments)
	assert.Empty(t, c.Attachments)

	want := [][2]string{
		{"runningEC2TasksCount", "0"},
		{"runningFargateTasksCount", "0"},
		{"pendingEC2TasksCount", "1"},
		{"pendingFargateTasksCount", "0"},
		{"runningExternalTasksCount", "0"},
		{"pendingExternalTasksCount", "0"},
		{"runningManagedInstancesTasksCount", "0"},
		{"pendingManagedInstancesTasksCount", "0"},
		{"activeEC2ServiceCount", "1"},
		{"activeFargateServiceCount", "0"},
		{"drainingEC2ServiceCount", "0"},
		{"drainingFargateServiceCount", "0"},
		{"activeExternalServiceCount", "0"},
		{"drainingExternalServiceCount", "0"},
		{"activeManagedInstancesServiceCount", "0"},
		{"drainingManagedInstancesServiceCount", "0"},
	}
	got := make([][2]string, 0, len(c.Statistics))
	for _, kv := range c.Statistics {
		got = append(got, [2]string{aws.StringValue(kv.Name), aws.StringValue(kv.Value)})
	}
	assert.Equal(t, want, got)
}

// TestService_ClusterResponses_AlwaysCarryCountsAndLists checks every cluster
// response carries the four counts and the statistics and capacity-provider
// lists as present empty lists, as AWS does, so they marshal as [].
func TestService_ClusterResponses_AlwaysCarryCountsAndLists(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	ctx := context.Background()
	assertShape := func(t *testing.T, op string, c *ecs.Cluster) {
		t.Helper()
		for name, v := range map[string]*int64{
			"registeredContainerInstancesCount": c.RegisteredContainerInstancesCount,
			"runningTasksCount":                 c.RunningTasksCount,
			"pendingTasksCount":                 c.PendingTasksCount,
			"activeServicesCount":               c.ActiveServicesCount,
		} {
			assert.NotNil(t, v, "%s: %s", op, name)
		}
		assert.NotNil(t, c.Statistics, "%s: statistics", op)
		assert.NotNil(t, c.CapacityProviders, "%s: capacityProviders", op)
		assert.NotNil(t, c.DefaultCapacityProviderStrategy, "%s: defaultCapacityProviderStrategy", op)
		assert.NotNil(t, c.Tags, "%s: tags", op)
	}

	created, err := svc.CreateCluster(ctx, &ecs.CreateClusterInput{
		ClusterName: aws.String("web"), Tags: []*ecs.Tag{{Key: aws.String("team"), Value: aws.String("infra")}},
	}, testAccountID)
	require.NoError(t, err)
	assertShape(t, "CreateCluster", created.Cluster)
	assert.Len(t, created.Cluster.Tags, 1, "CreateCluster echoes the tags")

	described, err := svc.DescribeClusters(ctx, &ecs.DescribeClustersInput{Clusters: aws.StringSlice([]string{"web"})}, testAccountID)
	require.NoError(t, err)
	require.Len(t, described.Clusters, 1)
	assertShape(t, "DescribeClusters", described.Clusters[0])

	put, err := svc.PutClusterCapacityProviders(ctx, &ecs.PutClusterCapacityProvidersInput{
		Cluster: aws.String("web"), CapacityProviders: []*string{}, DefaultCapacityProviderStrategy: []*ecs.CapacityProviderStrategyItem{},
	}, testAccountID)
	require.NoError(t, err)
	assertShape(t, "PutClusterCapacityProviders", put.Cluster)
	assert.Empty(t, put.Cluster.Tags)
	assert.NotNil(t, put.Cluster.Attachments)

	deleted, err := svc.DeleteCluster(ctx, &ecs.DeleteClusterInput{Cluster: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assertShape(t, "DeleteCluster", deleted.Cluster)
	assert.Empty(t, deleted.Cluster.Tags)
}

// The following cover the ECS list operations that must return the ARNs key
// as a present, empty list rather than omit it: the SDK's JSON marshaller
// drops a nil slice unconditionally, regardless of the "omitempty" AWS itself
// documents for these fields, so this must build the slice with make(..., 0,
// n) rather than append into a nil field.

func TestService_ListClusters_EmptyIsPresentNotAbsent(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	out, err := svc.ListClusters(context.Background(), &ecs.ListClustersInput{}, testAccountID)
	require.NoError(t, err)
	assert.NotNil(t, out.ClusterArns)
	assert.Empty(t, out.ClusterArns)
}

func TestService_ListTaskDefinitions_EmptyIsPresentNotAbsent(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	out, err := svc.ListTaskDefinitions(context.Background(), &ecs.ListTaskDefinitionsInput{}, testAccountID)
	require.NoError(t, err)
	assert.NotNil(t, out.TaskDefinitionArns)
	assert.Empty(t, out.TaskDefinitionArns)
}

func TestService_ListTasks_EmptyIsPresentNotAbsent(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	out, err := svc.ListTasks(context.Background(), &ecs.ListTasksInput{Cluster: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assert.NotNil(t, out.TaskArns)
	assert.Empty(t, out.TaskArns)
}

func TestService_ListTasks_ClusterNotFound(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.ListTasks(context.Background(), &ecs.ListTasksInput{Cluster: aws.String("ghost")}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorECSClusterNotFound)
}

func TestService_ListContainerInstances_EmptyIsPresentNotAbsent(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	out, err := svc.ListContainerInstances(context.Background(), &ecs.ListContainerInstancesInput{Cluster: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assert.NotNil(t, out.ContainerInstanceArns)
	assert.Empty(t, out.ContainerInstanceArns)
}

func TestAccountIDFromBucket(t *testing.T) {
	t.Parallel()
	id, ok := accountIDFromBucket(AccountBucketName(testAccountID))
	assert.True(t, ok)
	assert.Equal(t, testAccountID, id)
	_, ok = accountIDFromBucket("some-other-bucket")
	assert.False(t, ok)
}

func TestService_DescribeClusters_ListsAlwaysPresent(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)

	found, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{Clusters: []*string{aws.String("web")}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, found.Clusters, 1)
	assert.NotNil(t, found.Failures)
	assert.Empty(t, found.Failures)

	miss, err := svc.DescribeClusters(context.Background(), &ecs.DescribeClustersInput{Clusters: []*string{aws.String("nope")}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, miss.Failures, 1)
	assert.NotNil(t, miss.Clusters)
	assert.Empty(t, miss.Clusters)
}

// app-b sorts inside the first page but has no ACTIVE revision, so a page cut
// before the status filter would leave the first page short.
func TestService_ListTaskDefinitionFamilies_PageWalk(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	for _, f := range []string{"db", "app-c", "app-b", "app-a"} {
		registerTaskDef(t, svc, f, 128, 256)
	}
	_, err := svc.DeregisterTaskDefinition(context.Background(), &ecs.DeregisterTaskDefinitionInput{TaskDefinition: aws.String("app-b:1")}, testAccountID)
	require.NoError(t, err)

	var pages [][]string
	in := &ecs.ListTaskDefinitionFamiliesInput{Status: aws.String("ACTIVE"), MaxResults: aws.Int64(2)}
	for range 5 {
		out, err := svc.ListTaskDefinitionFamilies(context.Background(), in, testAccountID)
		require.NoError(t, err)
		pages = append(pages, aws.StringValueSlice(out.Families))
		if out.NextToken == nil {
			break
		}
		in.NextToken = out.NextToken
	}
	assert.Equal(t, [][]string{{"app-a", "app-c"}, {"db"}}, pages)

	all, err := svc.ListTaskDefinitionFamilies(context.Background(), &ecs.ListTaskDefinitionFamiliesInput{}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []string{"app-a", "app-b", "app-c", "db"}, aws.StringValueSlice(all.Families))
	assert.Nil(t, all.NextToken)
}

func TestService_ListTaskDefinitionFamilies_RefusesATokenFromAnotherOperation(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	for _, f := range []string{"app-a", "app-b"} {
		registerTaskDef(t, svc, f, 128, 256)
	}
	defs, err := svc.ListTaskDefinitions(context.Background(), &ecs.ListTaskDefinitionsInput{MaxResults: aws.Int64(1)}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, defs.NextToken)

	_, err = svc.ListTaskDefinitionFamilies(context.Background(), &ecs.ListTaskDefinitionFamiliesInput{NextToken: defs.NextToken}, testAccountID)
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorECSInvalidParameter, code)
}

func TestService_ListTaskDefinitionFamilies_RefusesBadPaging(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	for name, in := range map[string]*ecs.ListTaskDefinitionFamiliesInput{
		"maxResults 0":   {MaxResults: aws.Int64(0)},
		"maxResults 101": {MaxResults: aws.Int64(101)},
		"foreign token":  {NextToken: aws.String("not-a-token")},
	} {
		_, err := svc.ListTaskDefinitionFamilies(context.Background(), in, testAccountID)
		code, _ := awserrors.ResolveErrorCode(err)
		assert.Equal(t, awserrors.ErrorECSInvalidParameter, code, name)
	}
}
