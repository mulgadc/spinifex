package ecs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	awsami "github.com/mulgadc/spinifex/spinifex/foundation/aws/ami"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
)

const (
	// defaultCapacityInstanceType is the EC2 type used when the caller omits one.
	// defaultCapacityInstanceTypeARM replaces it on an arm64 node.
	defaultCapacityInstanceType    = "t3.small"
	defaultCapacityInstanceTypeARM = "t4g.small"

	// defaultCapacityDiskSizeGiB is the container instance's root volume when the
	// caller omits one, mirroring the 30 GiB the AWS ECS-optimized AMI declares.
	// The size has to be decided here because EC2 itself has no default: omitting
	// the block device mapping leaves the node on whatever volume the AMI declares,
	// which is sized to hold the image and leaves the agent no room for the
	// container images it exists to pull.
	defaultCapacityDiskSizeGiB = 30

	// maxCapacityCount caps the instances a single ProvisionCapacity launches.
	maxCapacityCount = 10

	// ecsClusterTagKey associates a container instance with its cluster while
	// keeping the instance customer-owned (no system ManagedBy tag).
	ecsClusterTagKey = "spinifex:ecs-cluster"
)

// ErrECSNodeAMINotFound is returned when no spinifex-ecs-node AMI resolves for
// the account. Callers translate it to the AWS shape at the service boundary.
var ErrECSNodeAMINotFound = errors.New("ecs: spinifex-ecs-node AMI not found")

// ErrECSGPUNodeAMINotFound is returned when no AMI carries both the ECS
// managed-by tag and the requested gpu-vendor tag. There is no fallback to
// the non-GPU AMI: running a GPU workload on a driverless image is worse than
// a clear failure.
var ErrECSGPUNodeAMINotFound = errors.New("ecs: ecs GPU node AMI not found")

// ProvisionCapacityInput requests N container instances into a cluster.
// DiskSize is the root volume in GiB; omitted or non-positive takes
// defaultCapacityDiskSizeGiB.
type ProvisionCapacityInput struct {
	Cluster         string
	InstanceType    string
	Count           int
	SubnetID        string
	SecurityGroupID string
	KeyName         string
	DiskSize        int64
}

// ProvisionCapacityOutput returns the launched instance IDs.
type ProvisionCapacityOutput struct {
	InstanceIDs []string
}

// ProvisionCapacity launches container instances into a cluster: it ensures the
// ECS instance role/profile, resolves the spinifex-ecs-node AMI, renders
// keyless user-data (IMDS instance-role creds), and launches via the customer
// RunInstances path with the profile attached and a cluster-association tag.
func (s *Service) ProvisionCapacity(ctx context.Context, input *ProvisionCapacityInput, accountID string) (*ProvisionCapacityOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.Cluster == "" || input.SubnetID == "" || input.SecurityGroupID == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	instanceType := input.InstanceType
	if instanceType == "" {
		instanceType = defaultCapacityType(s.deps.HostArchitecture)
	}
	count := input.Count
	if count <= 0 {
		count = 1
	}
	diskSize := input.DiskSize
	if diskSize <= 0 {
		diskSize = defaultCapacityDiskSizeGiB
	}
	if count > maxCapacityCount {
		count = maxCapacityCount
	}

	if s.deps.IAM == nil {
		return nil, errors.New("ecs: capacity provisioning requires the IAM service, which this worker could not start")
	}
	if s.deps.Images == nil {
		return nil, errors.New("ecs: capacity provisioning requires an image resolver")
	}
	if s.deps.RunInstances == nil {
		return nil, errors.New("ecs: capacity provisioning requires a RunInstances launcher")
	}

	profileARN, err := s.ensureECSInstanceProfile(accountID)
	if err != nil {
		return nil, fmt.Errorf("ensure ECS instance profile: %w", err)
	}

	var amiID string
	// An unknown type keeps the unfiltered lookup; RunInstances refuses it.
	arch, _ := instancetypes.DefaultArchitecture(instanceType)
	if instancetypes.IsGPUTypeName(instanceType) {
		// Refusing beats the non-GPU AMI: that boots a container instance with
		// the GPUs passed through and no driver, which registers no GPU
		// resource and strands every GPU task as PENDING with nothing logged.
		vendor := instancetypes.GPUVendorForType(instanceType)
		if vendor == "" {
			return nil, fmt.Errorf("ecs: instance type %s does not name a GPU vendor, so its GPU node AMI cannot be resolved", instanceType)
		}
		amiID, err = lookupECSGPUNodeAMI(ctx, s.deps.Images, accountID, vendor, arch)
	} else {
		amiID, err = lookupECSNodeAMI(ctx, s.deps.Images, accountID, arch)
	}
	if err != nil {
		return nil, err
	}

	cluster := ClusterShortName(input.Cluster)
	userData := buildContainerInstanceUserData(containerInstanceUserDataInput{
		GatewayURL:    s.deps.GatewayBaseURL,
		GatewayCACert: s.deps.GatewayCACert,
		Region:        s.region,
		ClusterName:   cluster,
	})

	runInput := &ec2.RunInstancesInput{
		ImageId:            aws.String(amiID),
		InstanceType:       aws.String(instanceType),
		MinCount:           aws.Int64(int64(count)),
		MaxCount:           aws.Int64(int64(count)),
		SubnetId:           aws.String(input.SubnetID),
		SecurityGroupIds:   aws.StringSlice([]string{input.SecurityGroupID}),
		UserData:           aws.String(userData),
		IamInstanceProfile: &ec2.IamInstanceProfileSpecification{Arn: aws.String(profileARN)},
		BlockDeviceMappings: []*ec2.BlockDeviceMapping{{
			DeviceName: aws.String(ebsmetadata.RootDeviceName),
			Ebs:        &ec2.EbsBlockDevice{VolumeSize: aws.Int64(diskSize)},
		}},
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("instance"),
			Tags: []*ec2.Tag{
				{Key: aws.String("Name"), Value: aws.String("ecs-node-" + cluster)},
				{Key: aws.String(ecsClusterTagKey), Value: aws.String(cluster)},
			},
		}},
	}
	if input.KeyName != "" {
		runInput.KeyName = aws.String(input.KeyName)
	}

	res, err := s.deps.RunInstances(ctx, runInput, accountID)
	if err != nil {
		return nil, err
	}

	out := &ProvisionCapacityOutput{}
	for _, inst := range res.Instances {
		if id := aws.StringValue(inst.InstanceId); id != "" {
			out.InstanceIDs = append(out.InstanceIDs, id)
		}
	}
	return out, nil
}

// defaultCapacityType is the default type of the handling node's architecture.
// That node runs its own types, so no other node needs to be asked.
func defaultCapacityType(hostArch string) string {
	if hostArch == "arm64" {
		return defaultCapacityInstanceTypeARM
	}
	return defaultCapacityInstanceType
}

// lookupECSNodeAMI resolves the spinifex-ecs-node AMI of arch by the
// spinifex:managed-by=ecs tag rather than a brittle exact name. The newest
// matching image (by CreationDate) wins. An empty arch does not filter.
func lookupECSNodeAMI(ctx context.Context, amiSvc ecsImageResolver, accountID, arch string) (string, error) {
	filters := []*ec2.Filter{
		{Name: aws.String("tag:" + tags.ManagedByKey), Values: aws.StringSlice([]string{tags.ManagedByECS})},
	}
	desc := fmt.Sprintf("tag:%s=%s", tags.ManagedByKey, tags.ManagedByECS)
	if arch != "" {
		desc += ", architecture " + arch
	}
	return resolveNewestAMI(ctx, amiSvc, accountID, filters, arch, true,
		"describe ecs AMI ("+desc+")", ErrECSNodeAMINotFound, desc,
		"ecs: multiple AMIs match managed-by=ecs; using newest")
}

// lookupECSGPUNodeAMI resolves the GPU-tagged ECS node AMI of arch for vendor
// (e.g. "nvidia") by the spinifex:managed-by=ecs + gpu-vendor tags. There is
// no fallback to the non-GPU AMI: a missing GPU image is a hard failure.
func lookupECSGPUNodeAMI(ctx context.Context, amiSvc ecsImageResolver, accountID, vendor, arch string) (string, error) {
	filters := []*ec2.Filter{
		{Name: aws.String("tag:" + tags.ManagedByKey), Values: aws.StringSlice([]string{tags.ManagedByECS})},
		{Name: aws.String("tag:" + tags.GPUVendorKey), Values: aws.StringSlice([]string{vendor})},
	}
	desc := fmt.Sprintf("tag:%s=%s, tag:%s=%s", tags.ManagedByKey, tags.ManagedByECS, tags.GPUVendorKey, vendor)
	if arch != "" {
		desc += ", architecture " + arch
	}
	return resolveNewestAMI(ctx, amiSvc, accountID, filters, arch, false,
		"describe ecs GPU node AMI ("+desc+")", ErrECSGPUNodeAMINotFound, desc,
		"ecs: multiple GPU AMIs match managed-by=ecs+gpu-vendor; using newest")
}

// resolveNewestAMI runs DescribeImages with filters and returns the newest
// (by CreationDate) available image ID of arch; an empty arch does not filter.
// describeErrCtx prefixes a DescribeImages failure; notFoundDesc/warnMsg
// describe the filter for the not-found error and the multi-match log line.
func resolveNewestAMI(ctx context.Context, amiSvc ecsImageResolver, accountID string, filters []*ec2.Filter, arch string, excludeGPUTagged bool, describeErrCtx string, notFound error, notFoundDesc, warnMsg string) (string, error) {
	// A pending import cannot launch, so it must not displace an available one.
	filters = append(filters, &ec2.Filter{Name: aws.String("state"), Values: aws.StringSlice([]string{ec2.ImageStateAvailable})})
	out, err := amiSvc.DescribeImages(ctx, &ec2.DescribeImagesInput{Filters: filters}, accountID)
	if err != nil {
		return "", fmt.Errorf("%s: %w", describeErrCtx, err)
	}
	images := out.Images
	if arch != "" {
		images = awsami.OfArchitecture(images, arch)
	}

	// The GPU node AMI also carries managed-by=ecs, so the non-GPU lookup has to
	// exclude gpu-vendor-tagged images or a newer GPU AMI would hijack ordinary instances.
	excludeKey := ""
	if excludeGPUTagged {
		excludeKey = tags.GPUVendorKey
	}
	newestID, newestCreated, matches := awsami.SelectNewestImage(images, excludeKey)
	if newestID == "" {
		return "", fmt.Errorf("%w (%s, account %s)", notFound, notFoundDesc, accountID)
	}
	if matches > 1 {
		slog.WarnContext(ctx, warnMsg, "count", matches, "imageId", newestID, "created", newestCreated)
	}
	return newestID, nil
}
