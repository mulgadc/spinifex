package awsapi

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ecs"
	ecsdomain "github.com/mulgadc/spinifex/spinifex/domains/ecs"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
	"github.com/nats-io/nats.go"
)

// checkTaskDefinitionRoles enforces iam:PassRole on every role ARN a task
// definition names. A nil/empty ARN is skipped — there is nothing to pass,
// matching how the EC2 path treats a roleless instance profile.
func checkTaskDefinitionRoles(passRoleCheck PassRoleChecker, roleARNs ...*string) error {
	if passRoleCheck == nil {
		return nil
	}
	for _, arn := range roleARNs {
		if roleARN := aws.StringValue(arn); roleARN != "" {
			if err := passRoleCheck(roleARN); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkTaskLaunchRoles resolves taskDefinition's role ARNs and enforces
// iam:PassRole before a launch can start tasks under them, since RunTask,
// StartTask, CreateService and UpdateService only reference a task definition.
func checkTaskLaunchRoles(ctx context.Context, svc ecsdomain.ECSService, accountID string, taskDefinition *string, passRoleCheck PassRoleChecker) error {
	if passRoleCheck == nil || aws.StringValue(taskDefinition) == "" {
		return nil
	}
	out, err := svc.DescribeTaskDefinition(ctx, &ecs.DescribeTaskDefinitionInput{TaskDefinition: taskDefinition}, accountID)
	if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorECSClientException {
		// DescribeTaskDefinition's not-found message is not the one launches get.
		return ecsdomain.TaskDefinitionNotFound()
	}
	if err != nil {
		return err
	}
	if out == nil || out.TaskDefinition == nil {
		return nil
	}
	return checkTaskDefinitionRoles(passRoleCheck, out.TaskDefinition.TaskRoleArn, out.TaskDefinition.ExecutionRoleArn)
}

// --- Cluster ---

// CreateCluster implements the ECS CreateCluster action, creating a cluster. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func CreateCluster(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.CreateClusterInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkCreateCluster(input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).CreateCluster(ctx, input, accountID)
}

// DeleteCluster implements the ECS DeleteCluster action, deleting a cluster. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func DeleteCluster(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DeleteClusterInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DeleteCluster(ctx, input, accountID)
}

// DescribeClusters implements the ECS DescribeClusters action, describing clusters. The JSON body
// (empty means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func DescribeClusters(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DescribeClustersInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkDescribeClustersItems(input.Clusters); err != nil {
		return nil, err
	}
	if err := checkClustersInclude(input.Include); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DescribeClusters(ctx, input, accountID)
}

// ListClusters implements the ECS ListClusters action, listing cluster ARNs. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func ListClusters(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListClustersInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListClusters(ctx, input, accountID)
}

// --- Task definition ---

// RegisterTaskDefinition implements the ECS RegisterTaskDefinition action. It enforces
// iam:PassRole on the task and execution role ARNs before registering via NATS.
func RegisterTaskDefinition(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.RegisterTaskDefinitionInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkTaskDefinitionRoles(passRoleCheck, input.TaskRoleArn, input.ExecutionRoleArn); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).RegisterTaskDefinition(ctx, input, accountID)
}

// DeregisterTaskDefinition implements the ECS DeregisterTaskDefinition action, marking a task
// definition revision INACTIVE. The JSON body (empty means a zero input) is decoded and forwarded
// to the NATS ECS service for accountID.
func DeregisterTaskDefinition(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DeregisterTaskDefinitionInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DeregisterTaskDefinition(ctx, input, accountID)
}

// DescribeTaskDefinition implements the ECS DescribeTaskDefinition action, describing a task
// definition revision. The JSON body (empty means a zero input) is decoded and forwarded to the
// NATS ECS service for accountID.
func DescribeTaskDefinition(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DescribeTaskDefinitionInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DescribeTaskDefinition(ctx, input, accountID)
}

// ListTaskDefinitions implements the ECS ListTaskDefinitions action, listing task definition
// ARNs. The JSON body (empty means a zero input) is decoded and forwarded to the NATS ECS service
// for accountID.
func ListTaskDefinitions(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListTaskDefinitionsInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkListTaskDefinitions(input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListTaskDefinitions(ctx, input, accountID)
}

// ListTaskDefinitionFamilies implements the ECS ListTaskDefinitionFamilies action, listing
// task definition family names. The JSON body (empty means a zero input) is decoded and
// forwarded to the NATS ECS service for accountID.
func ListTaskDefinitionFamilies(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListTaskDefinitionFamiliesInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkListEnum(input.Status, "Status", listTaskDefinitionFamilyStatuses); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListTaskDefinitionFamilies(ctx, input, accountID)
}

// --- Container instance ---

// RegisterContainerInstance implements the ECS RegisterContainerInstance action, registering an
// EC2 instance into a cluster. The JSON body (empty means a zero input) is decoded and forwarded
// to the NATS ECS service for accountID.
func RegisterContainerInstance(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.RegisterContainerInstanceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).RegisterContainerInstance(ctx, input, accountID)
}

// ProvisionCapacity launches container-instance EC2 capacity into a cluster.
// Input/output are the custom domains/ecs types, not aws-sdk-go ecs shapes.
func ProvisionCapacity(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecsdomain.ProvisionCapacityInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ProvisionCapacity(ctx, input, accountID)
}

// DeregisterContainerInstance implements the ECS DeregisterContainerInstance action, removing a
// container instance from a cluster. The JSON body (empty means a zero input) is decoded and
// forwarded to the NATS ECS service for accountID.
func DeregisterContainerInstance(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DeregisterContainerInstanceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DeregisterContainerInstance(ctx, input, accountID)
}

// UpdateContainerInstancesState implements the ECS UpdateContainerInstancesState action, setting
// container instances ACTIVE or DRAINING. The JSON body (empty means a zero input) is decoded and
// forwarded to the NATS ECS service for accountID.
func UpdateContainerInstancesState(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.UpdateContainerInstancesStateInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).UpdateContainerInstancesState(ctx, input, accountID)
}

// DescribeContainerInstances implements the ECS DescribeContainerInstances action, describing
// container instances. The JSON body (empty means a zero input) is decoded and forwarded to the
// NATS ECS service for accountID.
func DescribeContainerInstances(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DescribeContainerInstancesInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkContainerInstancesInclude(input.Include); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DescribeContainerInstances(ctx, input, accountID)
}

// ListContainerInstances implements the ECS ListContainerInstances action, listing container
// instance ARNs. The JSON body (empty means a zero input) is decoded and forwarded to the NATS
// ECS service for accountID.
func ListContainerInstances(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListContainerInstancesInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListContainerInstances(ctx, input, accountID)
}

// --- Task ---

// RunTask honours ClientToken: a placement reserves capacity, hot-plugs an ENI
// in awsvpc mode and starts containers, so a retried request would double all
// three rather than leave one stray resource behind.
func RunTask(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.RunTaskInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	out, err := runTaskIdempotent(ctx, ecsdomain.NewNATSECSService(nc), accountID, input, passRoleCheck,
		func() (*runTaskStore, error) { return getRunTaskStore(ctx, nc) })
	if err != nil {
		// Returned as a typed nil otherwise, which is a non-nil any.
		return nil, err
	}
	return out, nil
}

// runTaskIdempotent is RunTask's token layer, split from the NATS binding the
// way runTask is. openStore is a function so an untokened request never pays
// the bind, and so a test can supply a store without a live connection.
func runTaskIdempotent(
	ctx context.Context,
	svc ecsdomain.ECSService,
	accountID string,
	input *ecs.RunTaskInput,
	passRoleCheck PassRoleChecker,
	openStore func() (*runTaskStore, error),
) (*ecs.RunTaskOutput, error) {
	// No token means the caller did not ask for idempotency, as on AWS.
	token := aws.StringValue(input.ClientToken)
	if token == "" {
		return runTask(ctx, svc, accountID, input, passRoleCheck)
	}

	store, serr := openStore()
	if serr != nil {
		// Launching anyway would place the duplicate tasks the token was sent to
		// prevent, so this fails rather than degrading to no idempotency.
		slog.ErrorContext(ctx, "ECS RunTask: client-token store unavailable", "err", serr)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// Hashed before the launch, so a handler that mutates its input cannot change
	// what a retry of the same token hashes to.
	paramHash := runTaskParamHash(input)
	out, err := runTaskWithClientToken(ctx, store, accountID, token, paramHash, func() (ecs.RunTaskOutput, error) {
		res, rerr := runTask(ctx, svc, accountID, input, passRoleCheck)
		if rerr != nil {
			return ecs.RunTaskOutput{}, rerr
		}
		return *res, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// runTask is RunTask's core, split out so tests can inject a fake ECSService
// instead of a live NATS connection.
func runTask(ctx context.Context, svc ecsdomain.ECSService, accountID string, input *ecs.RunTaskInput, passRoleCheck PassRoleChecker) (*ecs.RunTaskOutput, error) {
	if err := checkTaskLaunchRoles(ctx, svc, accountID, input.TaskDefinition, passRoleCheck); err != nil {
		return nil, err
	}
	if err := checkCapacityProviderStrategy(input.CapacityProviderStrategy); err != nil {
		return nil, err
	}
	if input.Overrides != nil {
		if err := checkTaskDefinitionRoles(overrideRoleCheck(ctx), input.Overrides.TaskRoleArn, input.Overrides.ExecutionRoleArn); err != nil {
			return nil, err
		}
	}
	return svc.RunTask(ctx, input, accountID)
}

// StartTask implements the ECS StartTask action, placing a task on named container instances
// after enforcing iam:PassRole on the task definition's roles.
func StartTask(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.StartTaskInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return startTask(ctx, ecsdomain.NewNATSECSService(nc), accountID, input, passRoleCheck)
}

// startTask is StartTask's core, split out so tests can inject a fake
// ECSService instead of a live NATS connection.
func startTask(ctx context.Context, svc ecsdomain.ECSService, accountID string, input *ecs.StartTaskInput, passRoleCheck PassRoleChecker) (any, error) {
	if err := checkTaskLaunchRoles(ctx, svc, accountID, input.TaskDefinition, passRoleCheck); err != nil {
		return nil, err
	}
	return svc.StartTask(ctx, input, accountID)
}

// StopTask implements the ECS StopTask action, stopping a running task. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func StopTask(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.StopTaskInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).StopTask(ctx, input, accountID)
}

// DescribeTasks implements the ECS DescribeTasks action, describing tasks. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func DescribeTasks(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DescribeTasksInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkDescribeTasksItems(input.Tasks); err != nil {
		return nil, err
	}
	if err := checkTasksInclude(input.Include); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DescribeTasks(ctx, input, accountID)
}

// ListTasks implements the ECS ListTasks action, listing task ARNs. The JSON body (empty means a
// zero input) is decoded and forwarded to the NATS ECS service for accountID.
func ListTasks(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListTasksInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkListTasks(input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListTasks(ctx, input, accountID)
}

// --- Service ---

// CreateService and UpdateService select a task definition and reconcile
// tasks under it entirely daemon-side, bypassing RunTask/StartTask, so
// iam:PassRole must be enforced here instead.
func CreateService(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.CreateServiceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkAZRebalancing(body); err != nil {
		return nil, err
	}
	return createService(ctx, ecsdomain.NewNATSECSService(nc), accountID, input, passRoleCheck)
}

// createService is CreateService's core, split out so tests can inject a fake
// ECSService instead of a live NATS connection.
func createService(ctx context.Context, svc ecsdomain.ECSService, accountID string, input *ecs.CreateServiceInput, passRoleCheck PassRoleChecker) (any, error) {
	if err := checkTaskLaunchRoles(ctx, svc, accountID, input.TaskDefinition, passRoleCheck); err != nil {
		return nil, err
	}
	if err := checkCapacityProviderStrategy(input.CapacityProviderStrategy); err != nil {
		return nil, err
	}
	return svc.CreateService(ctx, input, accountID)
}

// UpdateService implements the ECS UpdateService action. It refuses AZ rebalancing and enforces
// iam:PassRole on a new task definition's roles before calling NATS.
func UpdateService(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.UpdateServiceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkAZRebalancing(body); err != nil {
		return nil, err
	}
	return updateService(ctx, ecsdomain.NewNATSECSService(nc), accountID, input, passRoleCheck)
}

// updateService is UpdateService's core, split out so tests can inject a fake
// ECSService instead of a live NATS connection. A nil/empty TaskDefinition
// (desiredCount-only update) skips the check — nothing new to pass.
func updateService(ctx context.Context, svc ecsdomain.ECSService, accountID string, input *ecs.UpdateServiceInput, passRoleCheck PassRoleChecker) (any, error) {
	if err := checkTaskLaunchRoles(ctx, svc, accountID, input.TaskDefinition, passRoleCheck); err != nil {
		return nil, err
	}
	return svc.UpdateService(ctx, input, accountID)
}

// DeleteService implements the ECS DeleteService action, deleting a service. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func DeleteService(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DeleteServiceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DeleteService(ctx, input, accountID)
}

// DescribeServices implements the ECS DescribeServices action, describing services. The JSON body
// (empty means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func DescribeServices(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DescribeServicesInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkDescribeServicesItems(input.Services); err != nil {
		return nil, err
	}
	if err := checkServicesInclude(input.Include); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DescribeServices(ctx, input, accountID)
}

// ListServices implements the ECS ListServices action, listing service ARNs. The JSON body (empty
// means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func ListServices(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListServicesInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkListServices(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListServices(ctx, input, accountID)
}

// SubmitTaskStateChange is the agent's task-state report path over the gateway
// (replaces the Layer-2 bus publish). The account is the SigV4 caller, so an
// instance cannot report state for another account's task.
func SubmitTaskStateChange(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.SubmitTaskStateChangeInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).SubmitTaskStateChange(ctx, input, accountID)
}

// PollAssignments drains the calling instance's assignment inbox (replaces the
// Layer-2 assign subscribe). Internal agent↔gateway action, not an AWS SDK
// shape; the response carries ecsv1.Assign with an RFC3339 time, so the gateway
// encodes it with encoding/json (RawJSONActions), not the jsonutil marshaler.
func PollAssignments(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecsdomain.PollAssignmentsInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).PollAssignments(ctx, input, accountID)
}

// ReportTaskGPU carries the agent's local ledger's per-task GPU device
// assignment (agent → gateway). Internal action, not an AWS SDK shape: real
// AWS's SubmitTaskStateChange has no gpuIds field.
func ReportTaskGPU(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecsdomain.ReportTaskGPUInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ReportTaskGPU(ctx, input, accountID)
}

// --- Tags ---

// TagResource implements the ECS TagResource action, adding tags to an ECS resource. The JSON
// body (empty means a zero input) is decoded and forwarded to the NATS ECS service for accountID.
func TagResource(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.TagResourceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).TagResource(ctx, input, accountID)
}

// UntagResource implements the ECS UntagResource action, removing tags from an ECS resource. The
// JSON body (empty means a zero input) is decoded and forwarded to the NATS ECS service for
// accountID.
func UntagResource(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.UntagResourceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).UntagResource(ctx, input, accountID)
}

// ListTagsForResource implements the ECS ListTagsForResource action, listing an ECS resource's
// tags. The JSON body (empty means a zero input) is decoded and forwarded to the NATS ECS service
// for accountID.
func ListTagsForResource(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.ListTagsForResourceInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).ListTagsForResource(ctx, input, accountID)
}

// --- Capacity providers ---

// PutClusterCapacityProviders implements the ECS PutClusterCapacityProviders action, setting a
// cluster's capacity providers and default strategy. The JSON body (empty means a zero input) is
// decoded and forwarded to the NATS ECS service for accountID.
func PutClusterCapacityProviders(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.PutClusterCapacityProvidersInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkCapacityProviderStrategy(input.DefaultCapacityProviderStrategy); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).PutClusterCapacityProviders(ctx, input, accountID)
}

// CreateCapacityProvider implements the ECS CreateCapacityProvider action, creating a capacity
// provider. The JSON body (empty means a zero input) is decoded and forwarded to the NATS ECS
// service for accountID.
func CreateCapacityProvider(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.CreateCapacityProviderInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkAutoScalingGroupProvider(input.AutoScalingGroupProvider); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).CreateCapacityProvider(ctx, input, accountID)
}

// DescribeCapacityProviders implements the ECS DescribeCapacityProviders action, describing
// capacity providers. The JSON body (empty means a zero input) is decoded and forwarded to the
// NATS ECS service for accountID.
func DescribeCapacityProviders(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DescribeCapacityProvidersInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	if err := checkCapacityProvidersInclude(input.Include); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DescribeCapacityProviders(ctx, input, accountID)
}

// DeleteCapacityProvider implements the ECS DeleteCapacityProvider action, deleting a capacity
// provider. The JSON body (empty means a zero input) is decoded and forwarded to the NATS ECS
// service for accountID.
func DeleteCapacityProvider(ctx context.Context, nc *nats.Conn, accountID string, body []byte, passRoleCheck PassRoleChecker) (any, error) {
	input := new(ecs.DeleteCapacityProviderInput)
	if err := envelope.UnmarshalJSONBody(body, input); err != nil {
		return nil, err
	}
	return ecsdomain.NewNATSECSService(nc).DeleteCapacityProvider(ctx, input, accountID)
}
