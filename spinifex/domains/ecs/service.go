// Package ecs is the ECS control plane: the ECSService contract, its
// daemon-side JetStream KV implementation and NATS client, and the leader-elected
// scheduler that converges services and drains silent container instances.
package ecs

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/ecs"
	"github.com/mulgadc/spinifex/spinifex/domains/ecs/taskdefinition"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ECSService is the ECS control-plane contract implemented by the daemon and
// adapted onto NATS by NATSECSService. One method per wired AWS ECS action; the
// remaining actions stay NotImplemented at the gateway.
type ECSService interface {
	CreateCluster(ctx context.Context, input *ecs.CreateClusterInput, accountID string) (*ecs.CreateClusterOutput, error)
	DeleteCluster(ctx context.Context, input *ecs.DeleteClusterInput, accountID string) (*ecs.DeleteClusterOutput, error)
	DescribeClusters(ctx context.Context, input *ecs.DescribeClustersInput, accountID string) (*ecs.DescribeClustersOutput, error)
	ListClusters(ctx context.Context, input *ecs.ListClustersInput, accountID string) (*ecs.ListClustersOutput, error)

	RegisterTaskDefinition(ctx context.Context, input *ecs.RegisterTaskDefinitionInput, accountID string) (*ecs.RegisterTaskDefinitionOutput, error)
	DeregisterTaskDefinition(ctx context.Context, input *ecs.DeregisterTaskDefinitionInput, accountID string) (*ecs.DeregisterTaskDefinitionOutput, error)
	DescribeTaskDefinition(ctx context.Context, input *ecs.DescribeTaskDefinitionInput, accountID string) (*ecs.DescribeTaskDefinitionOutput, error)
	ListTaskDefinitions(ctx context.Context, input *ecs.ListTaskDefinitionsInput, accountID string) (*ecs.ListTaskDefinitionsOutput, error)
	ListTaskDefinitionFamilies(ctx context.Context, input *ecs.ListTaskDefinitionFamiliesInput, accountID string) (*ecs.ListTaskDefinitionFamiliesOutput, error)

	RegisterContainerInstance(ctx context.Context, input *ecs.RegisterContainerInstanceInput, accountID string) (*ecs.RegisterContainerInstanceOutput, error)
	DeregisterContainerInstance(ctx context.Context, input *ecs.DeregisterContainerInstanceInput, accountID string) (*ecs.DeregisterContainerInstanceOutput, error)
	UpdateContainerInstancesState(ctx context.Context, input *ecs.UpdateContainerInstancesStateInput, accountID string) (*ecs.UpdateContainerInstancesStateOutput, error)
	DescribeContainerInstances(ctx context.Context, input *ecs.DescribeContainerInstancesInput, accountID string) (*ecs.DescribeContainerInstancesOutput, error)
	ListContainerInstances(ctx context.Context, input *ecs.ListContainerInstancesInput, accountID string) (*ecs.ListContainerInstancesOutput, error)

	RunTask(ctx context.Context, input *ecs.RunTaskInput, accountID string) (*ecs.RunTaskOutput, error)
	StartTask(ctx context.Context, input *ecs.StartTaskInput, accountID string) (*ecs.StartTaskOutput, error)
	StopTask(ctx context.Context, input *ecs.StopTaskInput, accountID string) (*ecs.StopTaskOutput, error)
	DescribeTasks(ctx context.Context, input *ecs.DescribeTasksInput, accountID string) (*ecs.DescribeTasksOutput, error)
	ListTasks(ctx context.Context, input *ecs.ListTasksInput, accountID string) (*ecs.ListTasksOutput, error)

	CreateService(ctx context.Context, input *ecs.CreateServiceInput, accountID string) (*ecs.CreateServiceOutput, error)
	UpdateService(ctx context.Context, input *ecs.UpdateServiceInput, accountID string) (*ecs.UpdateServiceOutput, error)
	DeleteService(ctx context.Context, input *ecs.DeleteServiceInput, accountID string) (*ecs.DeleteServiceOutput, error)
	DescribeServices(ctx context.Context, input *ecs.DescribeServicesInput, accountID string) (*ecs.DescribeServicesOutput, error)
	ListServices(ctx context.Context, input *ecs.ListServicesInput, accountID string) (*ecs.ListServicesOutput, error)

	SubmitTaskStateChange(ctx context.Context, input *ecs.SubmitTaskStateChangeInput, accountID string) (*ecs.SubmitTaskStateChangeOutput, error)

	// PollAssignments drains an instance's task-assignment inbox (agent → gateway).
	PollAssignments(ctx context.Context, input *PollAssignmentsInput, accountID string) (*PollAssignmentsOutput, error)

	// ReportTaskGPU records the agent's local ledger's pinned device UUIDs for
	// a task's containers (agent → gateway); not an AWS SDK shape.
	ReportTaskGPU(ctx context.Context, input *ReportTaskGPUInput, accountID string) (*ReportTaskGPUOutput, error)

	// ProvisionCapacity launches container-instance EC2 capacity into a cluster.
	ProvisionCapacity(ctx context.Context, input *ProvisionCapacityInput, accountID string) (*ProvisionCapacityOutput, error)

	// Tags. Dispatched on the resourceArn shape (ecs-v1.md §1); the ACM inline-tags
	// pattern (map stored on the record, mutated in place).
	ListTagsForResource(ctx context.Context, input *ecs.ListTagsForResourceInput, accountID string) (*ecs.ListTagsForResourceOutput, error)
	TagResource(ctx context.Context, input *ecs.TagResourceInput, accountID string) (*ecs.TagResourceOutput, error)
	UntagResource(ctx context.Context, input *ecs.UntagResourceInput, accountID string) (*ecs.UntagResourceOutput, error)

	// Capacity providers. Strategy is accepted and persisted but inert: no
	// scheduler coupling, no scale loop (a separate follow-on binds this to an
	// ASG primitive).
	PutClusterCapacityProviders(ctx context.Context, input *ecs.PutClusterCapacityProvidersInput, accountID string) (*ecs.PutClusterCapacityProvidersOutput, error)
	CreateCapacityProvider(ctx context.Context, input *ecs.CreateCapacityProviderInput, accountID string) (*ecs.CreateCapacityProviderOutput, error)
	DescribeCapacityProviders(ctx context.Context, input *ecs.DescribeCapacityProvidersInput, accountID string) (*ecs.DescribeCapacityProvidersOutput, error)
	DeleteCapacityProvider(ctx context.Context, input *ecs.DeleteCapacityProviderInput, accountID string) (*ecs.DeleteCapacityProviderOutput, error)
}

// ecsImageResolver is the narrow AMI surface for resolving the spinifex-ecs-node
// AMI by tag.
type ecsImageResolver interface {
	DescribeImages(ctx context.Context, input *ec2.DescribeImagesInput, accountID string) (*ec2.DescribeImagesOutput, error)
}

// ecsIAM is the narrow IAM surface ProvisionCapacity needs to find-or-create the
// ecsInstanceRole, its inline policy, and the instance profile workers expose
// over IMDS. It is the same shape the ELBv2 and EKS system roles use.
type ecsIAM = iamdomain.SystemInstanceRoleEnsurer

// Deps are the collaborators ProvisionCapacity needs: the gateway endpoint/CA to
// seed the agent's config, the IAM service to back the instance profile, the
// image resolver for the AMI, and the customer RunInstances path. Nil deps
// disable capacity provisioning; the wired actions stay usable.
type Deps struct {
	GatewayBaseURL string
	GatewayCACert  string
	IAM            ecsIAM
	Images         ecsImageResolver
	RunInstances   func(context.Context, *ec2.RunInstancesInput, string) (*ec2.Reservation, error)
	// HostArchitecture is this node's ("arm64" or "x86_64"); it picks the
	// default capacity type. Empty is x86_64.
	HostArchitecture string
}

// Service is the daemon-side ECS control-plane implementation, backed by the
// per-account JetStream KV bucket. It publishes task assignments on the Layer-2
// bus; the scheduler goroutine consumes instance/task-state events.
type Service struct {
	nc     *nats.Conn
	region string
	suffix string
	// taskDefs owns task definition revisions; launches reach them only through
	// launchDefs.
	taskDefs   *taskdefinition.Owner
	launchDefs taskDefinitionResolver
	// eni owns the awsvpc task-ENI control-plane (create/attach/detach/delete).
	// Defaults to the NATS-backed controller; tests substitute a stub.
	eni eniController
	// targets registers/deregisters service tasks with ELBv2 target groups.
	// Defaults to the NATS-backed registrar; tests substitute a stub.
	targets targetRegistrar
	// eips allocates/associates and releases an Elastic IP for awsvpc tasks whose
	// service has AssignPublicIp=ENABLED. Defaults to the NATS-backed manager;
	// tests substitute a stub.
	eips eipManager
	// deps carries the collaborators ProvisionCapacity needs (gateway endpoint/CA,
	// IAM service, image resolver, customer RunInstances path). Wired via WithDeps.
	deps Deps
}

var _ ECSService = (*Service)(nil)

// WithDeps attaches the ProvisionCapacity collaborators and returns the Service
// for chaining. Non-breaking: NewService stays usable without deps.
func (s *Service) WithDeps(d Deps) *Service {
	s.deps = d
	return s
}

// NewService constructs a Service bound to a NATS connection. region scopes the
// ARNs it mints; suffix is the AWS-parity internal DNS suffix (reserved for ECR
// endpoint composition).
func NewService(nc *nats.Conn, region, suffix string) *Service {
	taskDefs := taskdefinition.New(region)
	return &Service{nc: nc, region: region, suffix: suffix, taskDefs: taskDefs, launchDefs: taskDefs, eni: newNATSENIController(nc), targets: newNATSTargetRegistrar(nc), eips: newNATSEIPManager(nc)}
}

// defaultCluster is the implicit cluster name when a request omits one.
const defaultCluster = "default"

func (s *Service) js() (jetstream.JetStream, error) {
	if s.nc == nil {
		return nil, errors.New("ecs service: nil nats connection")
	}
	return jetstream.New(s.nc)
}

// bucket returns the per-account KV handle, creating it on first use.
func (s *Service) bucket(ctx context.Context, accountID string) (jetstream.KeyValue, error) {
	js, err := s.js()
	if err != nil {
		return nil, err
	}
	return GetOrCreateAccountBucket(ctx, js, accountID)
}

// deleteKeysWithPrefix deletes every KV key under prefix. Used by DeleteCluster
// to sweep a cluster's whole key subtree (meta/instances/tasks/services/
// assignments) after its tasks are stopped. Best-effort per key; the first
// delete error is returned after attempting the rest.
func deleteKeysWithPrefix(ctx context.Context, kv jetstream.KeyValue, prefix string) error {
	keys, err := taskdefinition.KeysWithPrefix(ctx, kv, prefix)
	if err != nil {
		return err
	}
	var firstErr error
	for _, k := range keys {
		if derr := kv.Delete(ctx, k); derr != nil && firstErr == nil {
			firstErr = derr
		}
	}
	return firstErr
}

// --- Cluster ---

// CreateCluster persists a cluster meta record. Idempotent: re-creating an
// existing cluster returns the existing ACTIVE record.
func (s *Service) CreateCluster(ctx context.Context, input *ecs.CreateClusterInput, accountID string) (*ecs.CreateClusterOutput, error) {
	if err := validateTags(input.Tags); err != nil {
		return nil, err
	}
	name := aws.StringValue(input.ClusterName)
	if name == "" {
		name = defaultCluster
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}

	var rec ClusterRecord
	found, err := taskdefinition.GetJSON(ctx, kv, ClusterMetaKey(name), &rec)
	if err != nil {
		return nil, err
	}
	if !found {
		rec = ClusterRecord{
			Name:      name,
			ARN:       ClusterARN(s.region, accountID, name),
			Status:    ClusterStatusActive,
			CreatedAt: time.Now().UTC(),
		}
		settings, err := clusterSettingsFromAWS(input.Settings)
		if err != nil {
			return nil, err
		}
		rec.Settings = settings
		rec.Tags = tagsToMap(input.Tags)
		if err := taskdefinition.PutJSON(ctx, kv, ClusterMetaKey(name), &rec); err != nil {
			return nil, err
		}
	}
	c := rec.toAWS()
	if found {
		if _, err := s.applyClusterCounts(ctx, kv, name, c); err != nil {
			return nil, err
		}
	}
	return &ecs.CreateClusterOutput{Cluster: c}, nil
}

// DescribeClusters returns meta for the named clusters; unknown names surface
// as MISSING failures. Settings, tags, statistics and attachments are only
// filled under the matching Include value.
func (s *Service) DescribeClusters(ctx context.Context, input *ecs.DescribeClustersInput, accountID string) (*ecs.DescribeClustersOutput, error) {
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	names := awsStringSlice(input.Clusters)
	if len(names) == 0 {
		names = []string{defaultCluster}
	}
	include := awsStringSlice(input.Include)
	out := &ecs.DescribeClustersOutput{Clusters: []*ecs.Cluster{}, Failures: []*ecs.Failure{}}
	for _, name := range names {
		name = ClusterShortName(name)
		var rec ClusterRecord
		found, err := taskdefinition.GetJSON(ctx, kv, ClusterMetaKey(name), &rec)
		if err != nil {
			return nil, err
		}
		if !found {
			out.Failures = append(out.Failures, &ecs.Failure{Arn: aws.String(ClusterARN(s.region, accountID, name)), Reason: aws.String("MISSING")})
			continue
		}
		c := rec.toAWS()
		if !slices.Contains(include, ecs.ClusterFieldSettings) {
			c.Settings = nil
		}
		if !slices.Contains(include, ecs.ClusterFieldTags) {
			c.Tags = []*ecs.Tag{}
		}
		if slices.Contains(include, ecs.ClusterFieldAttachments) {
			c.Attachments = []*ecs.Attachment{}
		}
		counts, err := s.applyClusterCounts(ctx, kv, name, c)
		if err != nil {
			return nil, err
		}
		if slices.Contains(include, ecs.ClusterFieldStatistics) {
			c.Statistics = counts.statistics()
		}
		out.Clusters = append(out.Clusters, c)
	}
	return out, nil
}

// clusterCounts are a cluster's tallies, all EC2 launch type.
type clusterCounts struct {
	running, pending, activeServices int64
}

// statistics renders the Include=STATISTICS pairs in the order AWS returns
// them; Spinifex runs no Fargate, External or ManagedInstances work.
func (c clusterCounts) statistics() []*ecs.KeyValuePair {
	pairs := []struct {
		name  string
		value int64
	}{
		{"runningEC2TasksCount", c.running},
		{"runningFargateTasksCount", 0},
		{"pendingEC2TasksCount", c.pending},
		{"pendingFargateTasksCount", 0},
		{"runningExternalTasksCount", 0},
		{"pendingExternalTasksCount", 0},
		{"runningManagedInstancesTasksCount", 0},
		{"pendingManagedInstancesTasksCount", 0},
		{"activeEC2ServiceCount", c.activeServices},
		{"activeFargateServiceCount", 0},
		{"drainingEC2ServiceCount", 0},
		{"drainingFargateServiceCount", 0},
		{"activeExternalServiceCount", 0},
		{"drainingExternalServiceCount", 0},
		{"activeManagedInstancesServiceCount", 0},
		{"drainingManagedInstancesServiceCount", 0},
	}
	out := make([]*ecs.KeyValuePair, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, &ecs.KeyValuePair{Name: aws.String(p.name), Value: aws.String(strconv.FormatInt(p.value, 10))})
	}
	return out
}

// applyClusterCounts fills the four count fields AWS always returns on a
// cluster, tallied at read time from the existing listers.
func (s *Service) applyClusterCounts(ctx context.Context, kv jetstream.KeyValue, cluster string, c *ecs.Cluster) (clusterCounts, error) {
	var counts clusterCounts
	instances, err := s.listInstanceRecords(ctx, kv, cluster)
	if err != nil {
		return counts, err
	}
	c.RegisteredContainerInstancesCount = aws.Int64(int64(len(instances)))

	tasks, err := s.listTaskRecords(ctx, kv, cluster)
	if err != nil {
		return counts, err
	}
	for i := range tasks {
		switch tasks[i].LastStatus {
		case TaskStatusRunning:
			counts.running++
		case TaskStatusPending:
			counts.pending++
		}
	}
	c.RunningTasksCount = aws.Int64(counts.running)
	c.PendingTasksCount = aws.Int64(counts.pending)

	services, err := s.listServiceRecords(ctx, kv, cluster)
	if err != nil {
		return counts, err
	}
	for i := range services {
		if services[i].Status == ServiceStatusActive {
			counts.activeServices++
		}
	}
	c.ActiveServicesCount = aws.Int64(counts.activeServices)
	return counts, nil
}

// ListClusters returns one page of the account's cluster ARNs.
func (s *Service) ListClusters(ctx context.Context, input *ecs.ListClustersInput, accountID string) (*ecs.ListClustersOutput, error) {
	req, err := parseListPage("ListClusters", input.MaxResults, input.NextToken, listPageMax, listPageMax)
	if err != nil {
		return nil, err
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	keys, err := taskdefinition.KeysWithPrefix(ctx, kv, "clusters/")
	if err != nil {
		return nil, err
	}
	arns := make([]string, 0, len(keys))
	for _, k := range keys {
		if !strings.HasSuffix(k, "/meta") {
			continue
		}
		var rec ClusterRecord
		found, err := taskdefinition.GetJSON(ctx, kv, k, &rec)
		if err != nil {
			return nil, err
		}
		if found {
			arns = append(arns, rec.ARN)
		}
	}
	page, next := paging.EC2Page(arns, identity, req)
	return &ecs.ListClustersOutput{ClusterArns: aws.StringSlice(page), NextToken: next}, nil
}

// toAWS renders the stored cluster with the counts zeroed and every list AWS
// always returns present, so an empty one marshals as [] rather than vanishing.
func (r *ClusterRecord) toAWS() *ecs.Cluster {
	c := &ecs.Cluster{
		ClusterName:                       aws.String(r.Name),
		ClusterArn:                        aws.String(r.ARN),
		Status:                            aws.String(r.Status),
		Tags:                              tagsToAWS(r.Tags),
		RegisteredContainerInstancesCount: aws.Int64(0),
		RunningTasksCount:                 aws.Int64(0),
		PendingTasksCount:                 aws.Int64(0),
		ActiveServicesCount:               aws.Int64(0),
		Statistics:                        []*ecs.KeyValuePair{},
		CapacityProviders:                 aws.StringSlice(r.CapacityProviders),
		DefaultCapacityProviderStrategy:   make([]*ecs.CapacityProviderStrategyItem, 0, len(r.DefaultCapacityProviderStrategy)),
	}
	if c.Tags == nil {
		c.Tags = []*ecs.Tag{}
	}
	for _, item := range r.DefaultCapacityProviderStrategy {
		c.DefaultCapacityProviderStrategy = append(c.DefaultCapacityProviderStrategy, item.toAWS())
	}
	for _, st := range r.Settings {
		c.Settings = append(c.Settings, &ecs.ClusterSetting{Name: aws.String(st.Name), Value: aws.String(st.Value)})
	}
	return c
}

// clusterSettingsFromAWS validates CreateCluster settings against the names
// and values AWS accepts, so an unsupported setting is refused, not dropped.
func clusterSettingsFromAWS(in []*ecs.ClusterSetting) ([]ClusterSetting, error) {
	var out []ClusterSetting
	for _, st := range in {
		if st == nil {
			continue
		}
		name, value := aws.StringValue(st.Name), aws.StringValue(st.Value)
		if name != ecs.ClusterSettingNameContainerInsights || !slices.Contains(containerInsightsValues, value) {
			return nil, errors.New(awserrors.ErrorECSInvalidParameter)
		}
		out = append(out, ClusterSetting{Name: name, Value: value})
	}
	return out, nil
}

var containerInsightsValues = []string{"enabled", "disabled", "enhanced"}

// tagsToAWS converts a stored tag map into the AWS list form with a stable
// key order so Describe output is deterministic.
func tagsToAWS(tags map[string]string) []*ecs.Tag {
	if len(tags) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(tags))
	out := make([]*ecs.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, &ecs.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}

// tagsToMap is the inverse of tagsToAWS: it converts the AWS tag list form
// into a stored map, dropping nil entries and empty keys.
func tagsToMap(tags []*ecs.Tag) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		if t == nil || aws.StringValue(t.Key) == "" {
			continue
		}
		out[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// maxTags is the most tags an ECS resource can carry.
const maxTags = 50

var tagPattern = regexp.MustCompile(`^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$`)

// validateTags applies the model's tag constraints with AWS's messages.
func validateTags(tags []*ecs.Tag) error {
	if len(tags) > maxTags {
		return errTagLimitExceeded()
	}
	for _, t := range tags {
		if t == nil {
			return validateTagKey("")
		}
		if err := validateTagKey(aws.StringValue(t.Key)); err != nil {
			return err
		}
		value := aws.StringValue(t.Value)
		if utf8.RuneCountInString(value) > 256 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Tag value must have length less than or equal to 256")
		}
		if !tagPattern.MatchString(value) {
			return errInvalidTagCharacters()
		}
	}
	return nil
}

func validateTagKey(key string) error {
	if key == "" {
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Tag key can not be null or empty.")
	}
	if utf8.RuneCountInString(key) > 128 {
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Tag key must have length less than or equal to 128")
	}
	if !tagPattern.MatchString(key) {
		return errInvalidTagCharacters()
	}
	return nil
}

func errTagLimitExceeded() error {
	return awserrors.Errorf(awserrors.ErrorECSClientException, "Tag Limit Exceeded.")
}

func errInvalidTagCharacters() error {
	return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
		"Some tags contain invalid characters. Valid characters: UTF-8 letters, spaces, numbers and _ . / = + - : @.")
}

// --- Task definition ---

// RegisterTaskDefinition stores a new revision of a family, bumping latest-rev.
func (s *Service) RegisterTaskDefinition(ctx context.Context, input *ecs.RegisterTaskDefinitionInput, accountID string) (*ecs.RegisterTaskDefinitionOutput, error) {
	family := aws.StringValue(input.Family)
	if family == "" {
		return nil, errors.New(awserrors.ErrorECSInvalidParameter)
	}
	if err := validateContainerDefs(input.ContainerDefinitions, aws.StringValue(input.Memory)); err != nil {
		return nil, err
	}
	if err := validateTags(input.Tags); err != nil {
		return nil, err
	}
	warnUnsupportedLogDrivers(ctx, family, input.ContainerDefinitions)
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}

	rec, err := s.taskDefs.Register(ctx, kv, accountID, taskdefinition.Spec{
		Family:           family,
		NetworkMode:      aws.StringValue(input.NetworkMode),
		CPU:              aws.StringValue(input.Cpu),
		Memory:           aws.StringValue(input.Memory),
		TaskRoleArn:      aws.StringValue(input.TaskRoleArn),
		ExecutionRoleArn: aws.StringValue(input.ExecutionRoleArn),
		Tags:             tagsToMap(input.Tags),
		Containers:       containerDefsFromAWS(input.ContainerDefinitions),

		RequiresCompatibilities: aws.StringValueSlice(input.RequiresCompatibilities),
		RuntimePlatform:         runtimePlatformFromAWS(input.RuntimePlatform),
		RegisteredBy:            CallerARN(ctx),
	})
	if err != nil {
		return nil, err
	}
	return &ecs.RegisterTaskDefinitionOutput{TaskDefinition: taskDefToAWS(rec), Tags: tagsToAWS(rec.Tags)}, nil
}

// validateContainerDefs hard-rejects taskdef features the data plane cannot
// honor. secrets[] is dropped silently by the assign path, so a task would run
// believing it has secrets it never receives (ecs-v1 Q18) — reject at register
// instead. The same reasoning extends to the runtime fields a container can
// request but this agent cannot apply: mountPoints/volumesFrom (no task volume
// model), linuxParameters.devices (device injection), initProcessEnabled (no
// init shim) and linuxParameters.sharedMemorySize/tmpfs (mounts).
//
// The test here is per value, not per field: an empty list or a false/unset
// flag requests nothing and is accepted, because there is nothing to enforce
// or refuse. Only a value that asks for the restriction is rejected.
//
// Ahead of those, AWS's own rules: every container needs an image, and without
// a task-level memory every container needs memory or memoryReservation.
func validateContainerDefs(defs []*ecs.ContainerDefinition, taskMemory string) error {
	for _, c := range defs {
		if c == nil {
			continue
		}
		name := aws.StringValue(c.Name)
		if aws.StringValue(c.Image) == "" {
			return awserrors.Errorf(awserrors.ErrorECSClientException,
				"Container.image should not be null or empty.")
		}
		if taskMemory == "" && c.Memory == nil && c.MemoryReservation == nil {
			return awserrors.Errorf(awserrors.ErrorECSClientException,
				"Invalid setting for container '%s'. At least one of 'memory' or 'memoryReservation' must be specified.", name)
		}
		if len(c.Secrets) > 0 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: secrets cannot be applied", name)
		}
		if len(c.MountPoints) > 0 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: mountPoints cannot be applied (no task volume model)", name)
		}
		if len(c.VolumesFrom) > 0 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: volumesFrom cannot be applied (no task volume model)", name)
		}
		lp := c.LinuxParameters
		if lp == nil {
			continue
		}
		if len(lp.Devices) > 0 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: linuxParameters.devices cannot be applied", name)
		}
		if aws.BoolValue(lp.InitProcessEnabled) {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: linuxParameters.initProcessEnabled cannot be applied", name)
		}
		if lp.SharedMemorySize != nil && aws.Int64Value(lp.SharedMemorySize) != 0 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: linuxParameters.sharedMemorySize cannot be applied", name)
		}
		if len(lp.Tmpfs) > 0 {
			return awserrors.Errorf(awserrors.ErrorECSInvalidParameter,
				"container %s: linuxParameters.tmpfs cannot be applied", name)
		}
	}
	return nil
}

// warnUnsupportedLogDrivers emits the honest "logs discarded" operator signal for
// any container whose log driver is not the host-side json-file default. The
// taskdef is still accepted for parity; only json-file is actually collected.
func warnUnsupportedLogDrivers(ctx context.Context, family string, defs []*ecs.ContainerDefinition) {
	for _, c := range defs {
		if c == nil || c.LogConfiguration == nil {
			continue
		}
		driver := aws.StringValue(c.LogConfiguration.LogDriver)
		if driver == "" || driver == LogDriverJSONFile {
			continue
		}
		slog.WarnContext(ctx, "ECS RegisterTaskDefinition: logDriver not implemented; container logs will be discarded",
			"family", family, "container", aws.StringValue(c.Name), "logDriver", driver)
	}
}

// DeregisterTaskDefinition marks a specific task-definition revision INACTIVE.
// AWS requires an explicit family:revision (a bare family is rejected); the
// revision stays describable, matching AWS. Idempotent.
func (s *Service) DeregisterTaskDefinition(ctx context.Context, input *ecs.DeregisterTaskDefinitionInput, accountID string) (*ecs.DeregisterTaskDefinitionOutput, error) {
	family, rev := taskdefinition.ParseRef(aws.StringValue(input.TaskDefinition))
	if family == "" || rev == 0 {
		return nil, errors.New(awserrors.ErrorECSInvalidParameter)
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	rec, err := s.taskDefs.Deregister(ctx, kv, family, rev)
	if err != nil {
		return nil, err
	}
	// AWS reports deregisteredAt on later reads, not in this response.
	td := taskDefToAWS(rec)
	td.DeregisteredAt = nil
	return &ecs.DeregisterTaskDefinitionOutput{TaskDefinition: td}, nil
}

// DescribeTaskDefinition resolves "family", "family:rev" or an ARN to a revision.
func (s *Service) DescribeTaskDefinition(ctx context.Context, input *ecs.DescribeTaskDefinitionInput, accountID string) (*ecs.DescribeTaskDefinitionOutput, error) {
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	ref := aws.StringValue(input.TaskDefinition)
	if family, _ := taskdefinition.ParseRef(ref); family == "" {
		return nil, errors.New(awserrors.ErrorECSInvalidParameter)
	}
	// AWS answers an unknown revision with ClientException; launches get the
	// same code with TaskDefinitionNotFound's message instead.
	rec, err := s.taskDefs.Resolve(ctx, kv, ref)
	if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorECSInvalidParameter {
		return nil, errors.New(awserrors.ErrorECSClientException)
	}
	if err != nil {
		return nil, err
	}
	tags := []*ecs.Tag{}
	if slices.Contains(awsStringSlice(input.Include), ecs.TaskDefinitionFieldTags) {
		tags = append(tags, tagsToAWS(rec.Tags)...)
	}
	return &ecs.DescribeTaskDefinitionOutput{TaskDefinition: taskDefToAWS(rec), Tags: tags}, nil
}

// ListTaskDefinitions returns revision ARNs, optionally filtered by family and
// by status. Matching AWS, the status defaults to ACTIVE when unset, so
// deregistered (INACTIVE) revisions drop off the default listing.
func (s *Service) ListTaskDefinitions(ctx context.Context, input *ecs.ListTaskDefinitionsInput, accountID string) (*ecs.ListTaskDefinitionsOutput, error) {
	req, err := parseListPage("ListTaskDefinitions", input.MaxResults, input.NextToken, listPageMax, listPageMax)
	if err != nil {
		return nil, err
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	wantStatus := aws.StringValue(input.Status)
	if wantStatus == "" {
		wantStatus = taskdefinition.StatusActive
	}
	arns, err := s.taskDefs.List(ctx, kv, aws.StringValue(input.FamilyPrefix), wantStatus)
	if err != nil {
		return nil, err
	}
	page, next := paging.EC2Page(arns, identity, req)
	return &ecs.ListTaskDefinitionsOutput{TaskDefinitionArns: aws.StringSlice(page), NextToken: next}, nil
}

// maxFamiliesPage is the default and the ceiling of ListTaskDefinitionFamilies'
// maxResults.
const maxFamiliesPage = 100

// ListTaskDefinitionFamilies returns one page of family names, sorted. Matching
// AWS, an unset status lists every family, ACTIVE and INACTIVE alike.
func (s *Service) ListTaskDefinitionFamilies(ctx context.Context, input *ecs.ListTaskDefinitionFamiliesInput, accountID string) (*ecs.ListTaskDefinitionFamiliesOutput, error) {
	limit := int64(maxFamiliesPage)
	if input.MaxResults != nil {
		limit = aws.Int64Value(input.MaxResults)
		if limit < 1 || limit > maxFamiliesPage {
			return nil, awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "maxResults must be between 1 and %d.", maxFamiliesPage)
		}
	}
	req, err := paging.NewRequest("ListTaskDefinitionFamilies", int(limit), aws.StringValue(input.NextToken))
	if err != nil {
		return nil, awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Invalid nextToken.")
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	families, err := s.taskDefs.Families(ctx, kv, aws.StringValue(input.FamilyPrefix), aws.StringValue(input.Status))
	if err != nil {
		return nil, err
	}
	page, next := paging.Page(families, func(f string) string { return f }, req)
	out := &ecs.ListTaskDefinitionFamiliesOutput{Families: aws.StringSlice(page)}
	if next != "" {
		out.NextToken = aws.String(next)
	}
	return out, nil
}

// The launch side's view of task definitions: resolve a reference to the
// revision a task or service runs.
type taskDefinitionResolver interface {
	Resolve(ctx context.Context, kv jetstream.KeyValue, ref string) (*taskdefinition.Record, error)
}

var _ taskDefinitionResolver = (*taskdefinition.Owner)(nil)

// TaskDefinitionNotFound is AWS's answer when RunTask, StartTask, CreateService
// or UpdateService names a well-formed but unknown task definition.
func TaskDefinitionNotFound() error {
	return awserrors.Errorf(awserrors.ErrorECSClientException, "TaskDefinition not found.")
}

// resolveTaskDef is how task and service launches reach task definitions.
// A malformed reference (no family) keeps InvalidParameterException.
func (s *Service) resolveTaskDef(ctx context.Context, kv jetstream.KeyValue, ref string) (*taskdefinition.Record, error) {
	rec, err := s.launchDefs.Resolve(ctx, kv, ref)
	if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorECSInvalidParameter {
		if family, _ := taskdefinition.ParseRef(ref); family != "" {
			return nil, TaskDefinitionNotFound()
		}
	}
	return rec, err
}

func taskDefToAWS(r *taskdefinition.Record) *ecs.TaskDefinition {
	td := &ecs.TaskDefinition{
		Family:            aws.String(r.Family),
		Revision:          aws.Int64(int64(r.Revision)),
		TaskDefinitionArn: aws.String(r.ARN),
		Status:            aws.String(r.Status),
		RegisteredAt:      aws.Time(r.RegisteredAt),
		DeregisteredAt:    r.DeregisteredAt,
		// No task volume model, so AWS's empty defaults.
		Volumes:              []*ecs.Volume{},
		PlacementConstraints: []*ecs.TaskDefinitionPlacementConstraint{},
	}
	if r.NetworkMode != "" {
		td.NetworkMode = aws.String(r.NetworkMode)
	}
	if r.CPU != "" {
		td.Cpu = aws.String(r.CPU)
	}
	if r.Memory != "" {
		td.Memory = aws.String(r.Memory)
	}
	if r.TaskRoleArn != "" {
		td.TaskRoleArn = aws.String(r.TaskRoleArn)
	}
	if r.ExecutionRoleArn != "" {
		td.ExecutionRoleArn = aws.String(r.ExecutionRoleArn)
	}
	if r.RegisteredBy != "" {
		td.RegisteredBy = aws.String(r.RegisteredBy)
	}
	if len(r.RequiresCompatibilities) > 0 {
		td.RequiresCompatibilities = aws.StringSlice(r.RequiresCompatibilities)
	}
	if r.RuntimePlatform != nil {
		rp := &ecs.RuntimePlatform{}
		if r.RuntimePlatform.CPUArchitecture != "" {
			rp.CpuArchitecture = aws.String(r.RuntimePlatform.CPUArchitecture)
		}
		if r.RuntimePlatform.OperatingSystemFamily != "" {
			rp.OperatingSystemFamily = aws.String(r.RuntimePlatform.OperatingSystemFamily)
		}
		td.RuntimePlatform = rp
	}
	for _, c := range r.Containers {
		td.ContainerDefinitions = append(td.ContainerDefinitions, containerToAWS(c, r.NetworkMode))
	}
	return td
}
