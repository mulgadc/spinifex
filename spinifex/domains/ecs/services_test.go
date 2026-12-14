package ecs

import (
	"context"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ecs/taskdefinition"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/private/protocol/json/jsonutil"
	"github.com/aws/aws-sdk-go/service/ecs"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ecsv1 "github.com/mulgadc/spinifex/contracts/ecs/v1"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubRegistrar records ELBv2 target calls so the RUNNING/STOPPED hooks can be
// asserted without a live elbv2 daemon.
type stubRegistrar struct {
	registered   []string
	deregistered []string
	targetType   string // "" answers ip
}

func key(tg, ip string, port int) string { return fmt.Sprintf("%s|%s|%d", tg, ip, port) }

func (r *stubRegistrar) Register(_ context.Context, _, tg, ip string, port int) error {
	r.registered = append(r.registered, key(tg, ip, port))
	return nil
}

func (r *stubRegistrar) Deregister(_ context.Context, _, tg, ip string, port int) error {
	r.deregistered = append(r.deregistered, key(tg, ip, port))
	return nil
}

func (r *stubRegistrar) TargetType(_ context.Context, _, tg string) (string, error) {
	if tg == missingTGARN {
		return "", awserrors.Errorf(awserrors.ErrorELBv2TargetGroupNotFound, "One or more target groups not found")
	}
	if r.targetType == "" {
		return elbv2.TargetTypeEnumIp, nil
	}
	return r.targetType, nil
}

const (
	lbTGARN      = "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:targetgroup/web/abc"
	missingTGARN = "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:targetgroup/gone/def"
)

// registerLBTaskDef registers a family whose app container maps port 80 in
// the given network mode.
func registerLBTaskDef(t *testing.T, svc *Service, family, mode string) {
	t.Helper()
	_, err := svc.RegisterTaskDefinition(t.Context(), &ecs.RegisterTaskDefinitionInput{
		Family: aws.String(family), NetworkMode: aws.String(mode),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name: aws.String("app"), Image: aws.String("registry/app:1"),
			Cpu: aws.Int64(128), Memory: aws.Int64(256), Essential: aws.Bool(true),
			PortMappings: []*ecs.PortMapping{{ContainerPort: aws.Int64(80)}},
		}},
	}, testAccountID)
	require.NoError(t, err)
}

func lbInput(family, container string, port int64, tg string) *ecs.CreateServiceInput {
	return &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String(family),
		DesiredCount: aws.Int64(0),
		LoadBalancers: []*ecs.LoadBalancer{{
			TargetGroupArn: aws.String(tg), ContainerName: aws.String(container), ContainerPort: aws.Int64(port),
		}},
	}
}

// CreateService refuses a load balancer whose tasks could never be registered,
// instead of running tasks the target group never sees.
func TestService_CreateService_RefusesUnregistrableLoadBalancer(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mode, container string
		port            int64
		tg, targetType  string
		want            string
	}{
		"bridge":               {mode: NetworkModeBridge, container: "app", port: 80, tg: lbTGARN, want: "uses bridge"},
		"host":                 {mode: NetworkModeHost, container: "app", port: 80, tg: lbTGARN, want: "uses host"},
		"instance target":      {mode: NetworkModeAwsvpc, container: "app", port: 80, tg: lbTGARN, targetType: "instance", want: "has target type instance"},
		"unknown port":         {mode: NetworkModeAwsvpc, container: "app", port: 8080, tg: lbTGARN, want: "container port 8080"},
		"unknown container":    {mode: NetworkModeAwsvpc, container: "web", port: 80, tg: lbTGARN, want: "container web"},
		"missing target group": {mode: NetworkModeAwsvpc, container: "app", port: 80, tg: missingTGARN, want: "was not found"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, reg, kv := serviceTestRig(t)
			reg.targetType = tc.targetType
			registerLBTaskDef(t, svc, "lb", tc.mode)

			_, err := svc.CreateService(t.Context(), lbInput("lb", tc.container, tc.port, tc.tg), testAccountID)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorECSInvalidParameter), err.Error())
			assert.Contains(t, err.Error(), tc.want)
			found, gerr := taskdefinition.GetJSON(t.Context(), kv, ServiceKey("web", "web"), &ServiceRecord{})
			require.NoError(t, gerr)
			assert.False(t, found, "a refused service must not be persisted")
		})
	}
}

// UpdateService refuses a task definition that would stop the service's
// existing load balancer from registering, and keeps the current deployment.
func TestService_UpdateService_RefusesTaskDefThatBreaksLoadBalancer(t *testing.T) {
	t.Parallel()
	svc, reg, kv := serviceTestRig(t)
	registerLBTaskDef(t, svc, "lb", NetworkModeAwsvpc)
	registerLBTaskDef(t, svc, "lb-bridge", NetworkModeBridge)
	_, err := svc.CreateService(t.Context(), lbInput("lb", "app", 80, lbTGARN), testAccountID)
	require.NoError(t, err)

	_, err = svc.UpdateService(t.Context(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), TaskDefinition: aws.String("lb-bridge"),
	}, testAccountID)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorECSInvalidParameter), err.Error())

	// Re-applying the current task definition starts no deployment, so it is not checked.
	reg.targetType = elbv2.TargetTypeEnumInstance
	_, err = svc.UpdateService(t.Context(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), TaskDefinition: aws.String("lb"),
	}, testAccountID)
	require.NoError(t, err)

	var rec ServiceRecord
	_, err = taskdefinition.GetJSON(t.Context(), kv, ServiceKey("web", "web"), &rec)
	require.NoError(t, err)
	assert.Equal(t, "lb", rec.primaryDeployment().TaskDefFamily)
}

// serviceTestRig wires a Service with a stub registrar and a seeded cluster +
// task definition + one fat container instance.
func serviceTestRig(t *testing.T) (*Service, *stubRegistrar, jetstream.KeyValue) {
	t.Helper()
	svc, _ := newTestService(t)
	reg := &stubRegistrar{}
	svc.targets = reg
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerTaskDef(t, svc, "app", 128, 256)
	registerInstance(t, svc, "web", "i-1", 4096, 8192)
	kv, err := svc.bucket(t.Context(), testAccountID)
	require.NoError(t, err)
	return svc, reg, kv
}

func TestService_CreateService_LaunchesReplicas(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)

	out, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster:        aws.String("web"),
		ServiceName:    aws.String("web"),
		TaskDefinition: aws.String("app"),
		DesiredCount:   aws.Int64(2),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, ServiceStatusActive, aws.StringValue(out.Service.Status))
	assert.Equal(t, ServiceARN(testRegion, testAccountID, "web", "web"), aws.StringValue(out.Service.ServiceArn))
	assert.Equal(t, int64(2), aws.Int64Value(out.Service.PendingCount))

	tasks, err := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	for _, task := range tasks {
		assert.Equal(t, serviceTaskGroup("web"), task.Group)
		assert.Equal(t, TaskStatusPending, task.LastStatus)
	}
}

func TestService_CreateService_RejectsDaemonAndRegistries(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)

	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("d"), TaskDefinition: aws.String("app"),
		SchedulingStrategy: aws.String(SchedulingStrategyDaemon),
	}, testAccountID)
	assert.EqualError(t, err, "schedulingStrategy DAEMON is not supported.: InvalidParameterException")

	_, err = svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("r"), TaskDefinition: aws.String("app"),
		ServiceRegistries: []*ecs.ServiceRegistry{{RegistryArn: aws.String("arn:aws:servicediscovery:::service/x")}},
	}, testAccountID)
	assert.EqualError(t, err, "serviceRegistries are not supported.: InvalidParameterException")

	_, err = svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("app"),
	}, testAccountID)
	assert.EqualError(t, err, "serviceName is required.: InvalidParameterException")
}

func TestService_CreateService_UnknownCluster(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	registerTaskDef(t, svc, "app", 1, 1)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("ghost"), ServiceName: aws.String("s"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(1),
	}, testAccountID)
	require.Error(t, err)
}

// Reconcile relaunches the desired count after a task STOPs.
func TestService_Reconcile_ReplacesStoppedTask(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(2),
	}, testAccountID)
	require.NoError(t, err)

	tasks, err := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	require.Len(t, tasks, 2)

	// One task stops (agent report).
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1",
		TaskID: tasks[0].TaskID, LastStatus: ecsv1.TaskStatusStopped,
	}))
	live, err := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	require.Len(t, live, 1) // STOPPED task drops out of the active set

	// Reconcile launches a replacement back to desired=2.
	require.NoError(t, dropRevisit(svc.reconcileAllServices)(t.Context()))
	live, err = svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	assert.Len(t, live, 2)
}

// UpdateService desiredCount=1 stops the surplus task.
func TestService_UpdateService_ScalesIn(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(3),
	}, testAccountID)
	require.NoError(t, err)
	live, _ := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.Len(t, live, 3)

	out, err := svc.UpdateService(context.Background(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), DesiredCount: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), aws.Int64Value(out.Service.DesiredCount))

	live, err = svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	assert.Len(t, live, 1)
}

func TestService_DeleteService_DrainsAndInactivates(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(2),
	}, testAccountID)
	require.NoError(t, err)
	var rec ServiceRecord
	_, err = taskdefinition.GetJSON(t.Context(), kv, ServiceKey("web", "web"), &rec)
	require.NoError(t, err)
	rec.Deployments[0].RunningCount = 2
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, ServiceKey("web", "web"), &rec))

	out, err := svc.DeleteService(context.Background(), &ecs.DeleteServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), Force: aws.Bool(true),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, ServiceStatusInactive, aws.StringValue(out.Service.Status))
	require.NotEmpty(t, out.Service.Deployments)
	for _, d := range out.Service.Deployments {
		assert.Zero(t, aws.Int64Value(d.DesiredCount), "deployment desiredCount")
		assert.Zero(t, aws.Int64Value(d.RunningCount), "deployment runningCount")
		assert.Zero(t, aws.Int64Value(d.PendingCount), "deployment pendingCount")
	}

	live, err := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	assert.Empty(t, live)

	// INACTIVE service still describes; reconcile leaves it alone.
	desc, err := svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Services, 1)
	require.NoError(t, dropRevisit(svc.reconcileAllServices)(t.Context()))
	live, _ = svc.listServiceTasks(t.Context(), kv, "web", "web")
	assert.Empty(t, live)
}

// A deleted service is still known, so UpdateService answers not-active;
// only a name that never existed answers not-found.
func TestService_UpdateService_DeletedAndUnknown(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(0),
	}, testAccountID)
	require.NoError(t, err)
	_, err = svc.DeleteService(context.Background(), &ecs.DeleteServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"),
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.UpdateService(context.Background(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), DesiredCount: aws.Int64(1),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorECSServiceNotActive)

	_, err = svc.UpdateService(context.Background(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("ghost"), DesiredCount: aws.Int64(1),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorECSServiceNotFound)
}

// A DeleteService without force on a service scaled above 0 is refused and
// stops none of the customer's tasks, as AWS refuses it.
// Verifies: ADR-0003:S7.
func TestS7_DeleteServiceWithoutForceLeavesAScaledServiceRunning(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(2),
	}, testAccountID)
	require.NoError(t, err)
	before, err := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	require.Len(t, before, 2)

	_, err = svc.DeleteService(context.Background(), &ecs.DeleteServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), Force: aws.Bool(false),
	}, testAccountID)
	require.EqualError(t, err, "The service cannot be stopped while it is scaled above 0.: InvalidParameterException")

	after, err := svc.listServiceTasks(t.Context(), kv, "web", "web")
	require.NoError(t, err)
	assert.ElementsMatch(t, taskIDs(before), taskIDs(after), "no task may be stopped")
	desc, err := svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Services, 1)
	assert.Equal(t, ServiceStatusActive, aws.StringValue(desc.Services[0].Status))
	assert.Equal(t, int64(2), aws.Int64Value(desc.Services[0].DesiredCount))

	// Scaled to 0, the same call without force succeeds.
	_, err = svc.UpdateService(context.Background(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), DesiredCount: aws.Int64(0),
	}, testAccountID)
	require.NoError(t, err)
	out, err := svc.DeleteService(context.Background(), &ecs.DeleteServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, ServiceStatusInactive, aws.StringValue(out.Service.Status))
}

func taskIDs(tasks []TaskRecord) []string {
	ids := make([]string, 0, len(tasks))
	for i := range tasks {
		ids = append(ids, tasks[i].TaskID)
	}
	return ids
}

func TestService_DescribeAndList(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	for _, name := range []string{"a", "b"} {
		_, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
			Cluster: aws.String("web"), ServiceName: aws.String(name), TaskDefinition: aws.String("app"),
			DesiredCount: aws.Int64(0),
		}, testAccountID)
		require.NoError(t, err)
	}
	list, err := svc.ListServices(context.Background(), &ecs.ListServicesInput{Cluster: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, list.ServiceArns, 2)

	miss, err := svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("nope")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, miss.Services)
	assert.Len(t, miss.Failures, 1)
}

// TestService_DescribeServices_EventsIsListNotNull covers clause A of the ECS
// service-events plan: a service with no events must project events:[] on the
// wire, not a missing/null key. The struct field alone cannot prove this — a
// nil Go slice marshals identically to an empty one via encoding/json — so
// this asserts on the bytes the SDK's own jsonutil marshaler produces, the
// same marshaler the gateway uses to write the HTTP response body.
func TestService_DescribeServices_EventsIsListNotNull(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	// DesiredCount>0 with no task driven to RUNNING: the rollout stays
	// IN_PROGRESS, so no steady-state event has fired yet and Events is empty.
	out, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"),
		TaskDefinition: aws.String("app"), DesiredCount: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Service.Events)

	desc, err := svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Services, 1)

	body, err := jsonutil.BuildJSON(desc.Services[0])
	require.NoError(t, err)
	assert.Contains(t, string(body), `"events":[]`)
	assert.NotContains(t, string(body), `"events":null`)
}

// TestService_DescribeServices_ProjectsCreatedAt covers a plain read-back
// omission: ServiceRecord.CreatedAt and Deployment.CreatedAt/UpdatedAt were
// already computed and persisted at creation, but serviceToAWS never echoed
// them, so DescribeServices always answered "when was this written?" with
// nothing — the one field a caller needs to tell a stale record from a fresh
// one apart.
func TestService_DescribeServices_ProjectsCreatedAt(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	before := time.Now().UTC()
	out, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"),
		TaskDefinition: aws.String("app"), DesiredCount: aws.Int64(1),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.Service.CreatedAt)
	assert.False(t, out.Service.CreatedAt.Before(before))
	require.Len(t, out.Service.Deployments, 1)
	assert.NotNil(t, out.Service.Deployments[0].CreatedAt)
	assert.NotNil(t, out.Service.Deployments[0].UpdatedAt)

	// Persisted, not just echoed back from the call that wrote it.
	desc, err := svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Services, 1)
	require.NotNil(t, desc.Services[0].CreatedAt)
	assert.Equal(t, out.Service.CreatedAt.Unix(), desc.Services[0].CreatedAt.Unix())
}

// TestService_ServiceToAWS_ZeroTimeProjectsAsAbsentKey guards the easy mistake
// flagged alongside the createdAt request: a legacy record persisted before
// these timestamp fields existed decodes with a zero time.Time, and must
// project as an absent key. A non-nil zero time would marshal to the
// 1970-01-01 epoch, which is worse than the omission it replaces — it reads
// as a real (wrong) timestamp instead of "unknown".
func TestService_ServiceToAWS_ZeroTimeProjectsAsAbsentKey(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	rec := &ServiceRecord{
		Name:               "legacy",
		ARN:                ServiceARN(testRegion, testAccountID, "web", "legacy"),
		Cluster:            "web",
		Status:             ServiceStatusActive,
		SchedulingStrategy: SchedulingStrategyReplica,
		Deployments: []Deployment{{
			ID: "d-1", Status: DeploymentStatusPrimary, RolloutState: RolloutStateInProgress,
		}},
	}
	// CreatedAt/UpdatedAt intentionally left zero on both the record and its
	// deployment, as a pre-existing KV entry would decode.
	out := svc.serviceToAWS(testAccountID, rec)
	assert.Nil(t, out.CreatedAt)
	require.Len(t, out.Deployments, 1)
	assert.Nil(t, out.Deployments[0].CreatedAt)
	assert.Nil(t, out.Deployments[0].UpdatedAt)

	body, err := jsonutil.BuildJSON(out)
	require.NoError(t, err)
	assert.NotContains(t, string(body), `"createdAt"`)
	assert.NotContains(t, string(body), `"updatedAt"`)
}

// TestService_ListServices_EmptyIsPresentNotAbsent covers the ARN-list D-fix
// for ListServices: the key must marshal as an empty list, not vanish.
func TestService_ListServices_EmptyIsPresentNotAbsent(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	out, err := svc.ListServices(context.Background(), &ecs.ListServicesInput{Cluster: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	assert.NotNil(t, out.ServiceArns)
	assert.Empty(t, out.ServiceArns)
}

// TestService_CreateService_ProjectsNetworkConfigurationAndManagedTags covers
// the two DescribeServices projection gaps: networkConfiguration is already
// stored and used internally to place tasks, but serviceToAWS never echoed
// it; enableECSManagedTags was not stored at all.
func TestService_CreateService_ProjectsNetworkConfigurationAndManagedTags(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	_, err = svc.RegisterTaskDefinition(context.Background(), &ecs.RegisterTaskDefinitionInput{
		Family:      aws.String("app"),
		NetworkMode: aws.String(NetworkModeAwsvpc),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name: aws.String("app"), Image: aws.String("registry/app:1"), Essential: aws.Bool(true), Memory: aws.Int64(256),
		}},
	}, testAccountID)
	require.NoError(t, err)

	out, err := svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount:         aws.Int64(0),
		EnableECSManagedTags: aws.Bool(true),
		NetworkConfiguration: &ecs.NetworkConfiguration{
			AwsvpcConfiguration: &ecs.AwsVpcConfiguration{
				Subnets:        aws.StringSlice([]string{"subnet-1", "subnet-2"}),
				SecurityGroups: aws.StringSlice([]string{"sg-1"}),
				AssignPublicIp: aws.String("ENABLED"),
			},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.True(t, aws.BoolValue(out.Service.EnableECSManagedTags))
	require.NotNil(t, out.Service.NetworkConfiguration)
	nc := out.Service.NetworkConfiguration.AwsvpcConfiguration
	require.NotNil(t, nc)
	assert.ElementsMatch(t, []string{"subnet-1", "subnet-2"}, aws.StringValueSlice(nc.Subnets))
	assert.ElementsMatch(t, []string{"sg-1"}, aws.StringValueSlice(nc.SecurityGroups))
	assert.Equal(t, "ENABLED", aws.StringValue(nc.AssignPublicIp))
}

// TestService_UpdateService_ChangesNetworkConfiguration covers the
// cross-cutting constraint: once networkConfiguration is echoed back,
// UpdateService must actually persist a changed value, or a caller changing
// subnets would see a diff no apply could ever converge.
func TestService_UpdateService_ChangesNetworkConfiguration(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	_, err = svc.RegisterTaskDefinition(context.Background(), &ecs.RegisterTaskDefinitionInput{
		Family:      aws.String("app"),
		NetworkMode: aws.String(NetworkModeAwsvpc),
		ContainerDefinitions: []*ecs.ContainerDefinition{{
			Name: aws.String("app"), Image: aws.String("registry/app:1"), Essential: aws.Bool(true), Memory: aws.Int64(256),
		}},
	}, testAccountID)
	require.NoError(t, err)
	_, err = svc.CreateService(context.Background(), &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("web"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(0),
		NetworkConfiguration: &ecs.NetworkConfiguration{
			AwsvpcConfiguration: &ecs.AwsVpcConfiguration{Subnets: aws.StringSlice([]string{"subnet-1"})},
		},
	}, testAccountID)
	require.NoError(t, err)

	out, err := svc.UpdateService(context.Background(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"),
		NetworkConfiguration: &ecs.NetworkConfiguration{
			AwsvpcConfiguration: &ecs.AwsVpcConfiguration{Subnets: aws.StringSlice([]string{"subnet-2"})},
		},
		EnableECSManagedTags: aws.Bool(true),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.Service.NetworkConfiguration)
	assert.Equal(t, []string{"subnet-2"},
		aws.StringValueSlice(out.Service.NetworkConfiguration.AwsvpcConfiguration.Subnets))
	assert.True(t, aws.BoolValue(out.Service.EnableECSManagedTags))

	// The change persisted, not just the response of this one call.
	desc, err := svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Services, 1)
	assert.Equal(t, []string{"subnet-2"},
		aws.StringValueSlice(desc.Services[0].NetworkConfiguration.AwsvpcConfiguration.Subnets))
	assert.True(t, aws.BoolValue(desc.Services[0].EnableECSManagedTags))

	// An update naming neither field leaves both alone rather than resetting
	// them to their zero values.
	_, err = svc.UpdateService(context.Background(), &ecs.UpdateServiceInput{
		Cluster: aws.String("web"), Service: aws.String("web"), DesiredCount: aws.Int64(0),
	}, testAccountID)
	require.NoError(t, err)
	desc, err = svc.DescribeServices(context.Background(), &ecs.DescribeServicesInput{
		Cluster: aws.String("web"), Services: []*string{aws.String("web")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Services, 1)
	assert.Equal(t, []string{"subnet-2"},
		aws.StringValueSlice(desc.Services[0].NetworkConfiguration.AwsvpcConfiguration.Subnets))
	assert.True(t, aws.BoolValue(desc.Services[0].EnableECSManagedTags))
}

// StartTask places one task per named container instance and assigns it.
func TestService_StartTask_PlacesPerInstance(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)

	out, err := svc.StartTask(context.Background(), &ecs.StartTaskInput{
		Cluster:            aws.String("web"),
		TaskDefinition:     aws.String("app"),
		ContainerInstances: []*string{aws.String("i-1")},
		Group:              aws.String("custom"),
		StartedBy:          aws.String("operator"),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Tasks, 1)
	assert.Empty(t, out.Failures)
	assert.Equal(t, TaskStatusPending, aws.StringValue(out.Tasks[0].LastStatus))

	tasks, err := svc.listTaskRecords(t.Context(), kv, "web")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, "custom", tasks[0].Group)
	assert.Equal(t, "operator", tasks[0].StartedBy)
	assert.Equal(t, "i-1", tasks[0].ContainerInstanceID)
}

// StartTask onto an unknown / too-small instance returns a placement Failure,
// not a hard error, and onto an unknown cluster a ClusterNotFound error.
func TestService_StartTask_Failures(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)

	out, err := svc.StartTask(context.Background(), &ecs.StartTaskInput{
		Cluster: aws.String("web"), TaskDefinition: aws.String("app"),
		ContainerInstances: []*string{aws.String("i-absent")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Tasks)
	require.Len(t, out.Failures, 1)

	_, err = svc.StartTask(context.Background(), &ecs.StartTaskInput{
		Cluster: aws.String("ghost"), TaskDefinition: aws.String("app"),
		ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.Error(t, err)
}

// StopTask transitions a running service task to STOPPED, releases its
// reservation, and deregisters its ELBv2 targets.
func TestService_StopTask_StopsAndDeregisters(t *testing.T) {
	t.Parallel()
	svc, reg, kv := serviceTestRig(t)
	const tgARN = "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:targetgroup/web/abc"

	registerLBTaskDef(t, svc, "lb", NetworkModeAwsvpc)
	_, err := svc.CreateService(context.Background(), lbInput("lb", "app", 80, tgARN), testAccountID)
	require.NoError(t, err)

	task := &TaskRecord{
		TaskID: "t-9", Cluster: "web", Group: serviceTaskGroup("web"),
		ContainerInstanceID: "i-1", LastStatus: TaskStatusRunning, DesiredStatus: TaskStatusRunning,
		NetworkMode: NetworkModeAwsvpc, ENIPrivateIP: "10.0.1.9",
		ReservedCPU: 64, ReservedMemoryMiB: 64,
	}
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, TaskKey("web", "t-9"), task))

	// Cooperative stop: the task stays RUNNING with desiredStatus=STOPPED and a
	// stop directive lands in the instance inbox; nothing is deregistered until the
	// agent reaps the container and reports STOPPED.
	out, err := svc.StopTask(context.Background(), &ecs.StopTaskInput{
		Cluster: aws.String("web"), Task: aws.String("t-9"), Reason: aws.String("bye"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, TaskStatusRunning, aws.StringValue(out.Task.LastStatus))
	assert.Equal(t, TaskStatusStopped, aws.StringValue(out.Task.DesiredStatus))
	assert.Empty(t, reg.deregistered)

	var sd ecsv1.StopDirective
	found, err := taskdefinition.GetJSON(t.Context(), kv, StopKey("web", "i-1", "t-9"), &sd)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "bye", sd.Reason)

	// Agent reports STOPPED → deregister + stop-inbox reclaimed.
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1",
		TaskID: "t-9", LastStatus: ecsv1.TaskStatusStopped,
	}))
	assert.Equal(t, []string{key(tgARN, "10.0.1.9", 80)}, reg.deregistered)
	found, err = taskdefinition.GetJSON(t.Context(), kv, StopKey("web", "i-1", "t-9"), &sd)
	require.NoError(t, err)
	assert.False(t, found)

	// Idempotent: a second stop is a no-op (already STOPPED).
	_, err = svc.StopTask(context.Background(), &ecs.StopTaskInput{Cluster: aws.String("web"), Task: aws.String("t-9")}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, reg.deregistered, 1)
}

// StopTask records AWS's stop fields when it accepts the stop, and they survive
// both agent reports: the exit-wait report carrying the exit code and the stop
// reap's report that carries none.
func TestService_StopTask_RecordsStopFieldsAndExitCode(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	task := &TaskRecord{
		TaskID: "t-5", Cluster: "web", ContainerInstanceID: "i-1",
		LastStatus: TaskStatusRunning, DesiredStatus: TaskStatusRunning,
		Tags:       map[string]string{"env": "prod"},
		Containers: []ContainerState{{Name: "app", Status: TaskStatusRunning}},
	}
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, TaskKey("web", "t-5"), task))

	out, err := svc.StopTask(t.Context(), &ecs.StopTaskInput{
		Cluster: aws.String("web"), Task: aws.String("t-5"), Reason: aws.String("bye"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "bye", aws.StringValue(out.Task.StoppedReason))
	assert.Equal(t, ecs.TaskStopCodeUserInitiated, aws.StringValue(out.Task.StopCode))
	require.NotNil(t, out.Task.StoppingAt)
	stoppingAt := *out.Task.StoppingAt
	assert.Nil(t, out.Task.ExecutionStoppedAt)
	assert.NotNil(t, out.Task.Tags)
	assert.Empty(t, out.Task.Tags)

	exit := 0
	require.NoError(t, svc.recordTaskState(t.Context(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", TaskID: "t-5",
		LastStatus: ecsv1.TaskStatusStopped, Reason: "container app exited (0)",
		Containers: []ecsv1.ContainerStatus{{Name: "app", Status: ecsv1.TaskStatusStopped, ExitCode: &exit}},
	}))
	require.NoError(t, svc.recordTaskState(t.Context(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1", TaskID: "t-5",
		LastStatus: ecsv1.TaskStatusStopped, Reason: "bye",
		Containers: []ecsv1.ContainerStatus{{Name: "app", Status: ecsv1.TaskStatusStopped}},
	}))

	dt, err := svc.DescribeTasks(t.Context(), &ecs.DescribeTasksInput{
		Cluster: aws.String("web"), Tasks: []*string{aws.String("t-5")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, dt.Tasks, 1)
	got := dt.Tasks[0]
	assert.Equal(t, "bye", aws.StringValue(got.StoppedReason))
	assert.Equal(t, ecs.TaskStopCodeUserInitiated, aws.StringValue(got.StopCode))
	assert.Equal(t, stoppingAt, aws.TimeValue(got.StoppingAt))
	require.NotNil(t, got.ExecutionStoppedAt)
	assert.False(t, got.ExecutionStoppedAt.Before(stoppingAt))
	require.Len(t, got.Containers, 1)
	assert.Equal(t, int64(0), aws.Int64Value(got.Containers[0].ExitCode))
	assert.NotNil(t, got.Containers[0].ExitCode)
}

func TestService_StopTask_NotFound(t *testing.T) {
	t.Parallel()
	svc, _, _ := serviceTestRig(t)
	_, err := svc.StopTask(context.Background(), &ecs.StopTaskInput{Cluster: aws.String("web"), Task: aws.String("ghost")}, testAccountID)
	assert.EqualError(t, err, "The referenced task was not found.: InvalidParameterException")
}

// StopTask on a never-placed task (no container instance) force-stops it directly:
// no agent can reap it, so the control plane transitions it to STOPPED immediately.
func TestService_StopTask_UnplacedForceStops(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	task := &TaskRecord{
		TaskID: "t-np", Cluster: "web",
		LastStatus: TaskStatusPending, DesiredStatus: TaskStatusRunning,
	}
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, TaskKey("web", "t-np"), task))

	out, err := svc.StopTask(context.Background(), &ecs.StopTaskInput{
		Cluster: aws.String("web"), Task: aws.String("t-np"), Reason: aws.String("cancel"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, TaskStatusStopped, aws.StringValue(out.Task.LastStatus))
	assert.Equal(t, TaskStatusStopped, aws.StringValue(out.Task.DesiredStatus))
	assert.Equal(t, "cancel", aws.StringValue(out.Task.StoppedReason))
}

// A service with a target group registers each task's ENI IP on RUNNING and
// deregisters it on STOPPED (ecs-v1.md Q8, single-writer).
func TestService_TargetGroup_RegisterOnRunningDeregisterOnStopped(t *testing.T) {
	t.Parallel()
	svc, reg, kv := serviceTestRig(t)
	const tgARN = "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:targetgroup/web/abc"

	registerLBTaskDef(t, svc, "lb", NetworkModeAwsvpc)
	_, err := svc.CreateService(context.Background(), lbInput("lb", "app", 80, tgARN), testAccountID)
	require.NoError(t, err)

	// Seed an awsvpc service task with an ENI IP (bypasses live ENI provisioning).
	task := &TaskRecord{
		TaskID: "t-1", Cluster: "web", Group: serviceTaskGroup("web"),
		ContainerInstanceID: "i-1", LastStatus: TaskStatusPending,
		NetworkMode: NetworkModeAwsvpc, ENIPrivateIP: "10.0.1.5",
	}
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, TaskKey("web", "t-1"), task))

	// RUNNING → register.
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1",
		TaskID: "t-1", LastStatus: ecsv1.TaskStatusRunning,
	}))
	require.Equal(t, []string{key(tgARN, "10.0.1.5", 80)}, reg.registered)
	assert.Empty(t, reg.deregistered)

	// STOPPED → deregister.
	require.NoError(t, svc.recordTaskState(context.Background(), &ecsv1.TaskState{
		AccountID: testAccountID, ClusterName: "web", InstanceID: "i-1",
		TaskID: "t-1", LastStatus: ecsv1.TaskStatusStopped,
	}))
	assert.Equal(t, []string{key(tgARN, "10.0.1.5", 80)}, reg.deregistered)
}

func TestService_CreateService_RepeatWithDifferentParametersRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*ecs.CreateServiceInput){
		"desiredCount":   func(in *ecs.CreateServiceInput) { in.DesiredCount = aws.Int64(3) },
		"taskDefinition": func(in *ecs.CreateServiceInput) { in.TaskDefinition = aws.String("other") },
		"tags":           func(in *ecs.CreateServiceInput) { in.Tags = nil },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _, kv := serviceTestRig(t)
			registerTaskDef(t, svc, "other", 128, 256)
			input := func() *ecs.CreateServiceInput {
				return &ecs.CreateServiceInput{
					Cluster: aws.String("web"), ServiceName: aws.String("s"), TaskDefinition: aws.String("app"),
					DesiredCount: aws.Int64(1), ClientToken: aws.String("tok-1"),
					Tags: []*ecs.Tag{{Key: aws.String("env"), Value: aws.String("prod")}},
				}
			}
			_, err := svc.CreateService(t.Context(), input(), testAccountID)
			require.NoError(t, err)
			var before ServiceRecord
			_, err = taskdefinition.GetJSON(t.Context(), kv, ServiceKey("web", "s"), &before)
			require.NoError(t, err)

			repeat := input()
			change(repeat)
			_, err = svc.CreateService(t.Context(), repeat, testAccountID)
			assert.EqualError(t, err, "Creation of service was not idempotent.: InvalidParameterException")

			var after ServiceRecord
			_, err = taskdefinition.GetJSON(t.Context(), kv, ServiceKey("web", "s"), &after)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestService_CreateService_SameTokenAndParametersReplays(t *testing.T) {
	t.Parallel()
	svc, _, kv := serviceTestRig(t)
	input := &ecs.CreateServiceInput{
		Cluster: aws.String("web"), ServiceName: aws.String("s"), TaskDefinition: aws.String("app"),
		DesiredCount: aws.Int64(1), ClientToken: aws.String("tok-1"),
	}
	first, err := svc.CreateService(t.Context(), input, testAccountID)
	require.NoError(t, err)

	again, err := svc.CreateService(t.Context(), input, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, aws.StringValue(first.Service.ServiceArn), aws.StringValue(again.Service.ServiceArn))
	tasks, err := svc.listServiceTasks(t.Context(), kv, "web", "s")
	require.NoError(t, err)
	assert.Len(t, tasks, 1, "a replay launches no further tasks")

	// The same parameters under another token are a different request.
	input.ClientToken = aws.String("tok-2")
	_, err = svc.CreateService(t.Context(), input, testAccountID)
	assert.EqualError(t, err, "Creation of service was not idempotent.: InvalidParameterException")
}
