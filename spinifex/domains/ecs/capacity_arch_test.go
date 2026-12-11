package ecs

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ecsNodeImageArch is a plain ECS node image of one architecture.
func ecsNodeImageArch(id, arch, created string) *ec2.Image {
	return &ec2.Image{
		ImageId:      aws.String(id),
		Architecture: aws.String(arch),
		CreationDate: aws.String(created),
		Tags: []*ec2.Tag{
			{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByECS)},
		},
	}
}

// A cluster can hold one node build per architecture. The tag query returns
// both, so capacity must launch the build its instance type can boot.
func TestProvisionCapacity_ChoosesTheNodeImageOfTheInstanceTypeArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct {
		instanceType string
		wantImage    string
	}{
		{"t4g.small", "ami-arm64"},
		{"m7g.large", "ami-arm64"},
		{"t3.small", "ami-x86"},
		{"m5.large", "ami-x86"},
	}
	for _, tc := range cases {
		t.Run(tc.instanceType, func(t *testing.T) {
			t.Parallel()
			var captured *ec2.RunInstancesInput
			// The arm64 build is the newer one, so a newest-only choice gives
			// every type the arm64 image.
			svc := NewService(nil, testRegion, "internal").WithDeps(Deps{
				IAM: newStubIAM(),
				Images: &stubImages{images: []*ec2.Image{
					ecsNodeImageArch("ami-x86", "x86_64", "2026-12-01T00:00:00.000Z"),
					ecsNodeImageArch("ami-arm64", "arm64", "2026-12-10T00:00:00.000Z"),
				}},
				RunInstances: func(_ context.Context, in *ec2.RunInstancesInput, _ string) (*ec2.Reservation, error) {
					captured = in
					return &ec2.Reservation{Instances: []*ec2.Instance{{InstanceId: aws.String("i-1")}}}, nil
				},
			})

			_, err := svc.ProvisionCapacity(context.Background(), &ProvisionCapacityInput{
				Cluster:         "web",
				InstanceType:    tc.instanceType,
				SubnetID:        "subnet-1",
				SecurityGroupID: "sg-1",
			}, testAccountID)
			require.NoError(t, err)
			require.NotNil(t, captured)
			assert.Equal(t, tc.wantImage, aws.StringValue(captured.ImageId))
		})
	}
}

// With no instance type, capacity takes the default of the handling node's
// architecture and the node image of that architecture.
func TestProvisionCapacity_DefaultTypeFollowsTheHostArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct {
		hostArch  string
		wantType  string
		wantImage string
	}{
		{"", "t3.small", "ami-x86"},
		{"x86_64", "t3.small", "ami-x86"},
		{"arm64", "t4g.small", "ami-arm64"},
	}
	for _, tc := range cases {
		t.Run("host="+tc.hostArch, func(t *testing.T) {
			t.Parallel()
			var captured *ec2.RunInstancesInput
			svc := NewService(nil, testRegion, "internal").WithDeps(Deps{
				IAM: newStubIAM(),
				Images: &stubImages{images: []*ec2.Image{
					ecsNodeImageArch("ami-x86", "x86_64", "2026-12-01T00:00:00.000Z"),
					ecsNodeImageArch("ami-arm64", "arm64", "2026-12-10T00:00:00.000Z"),
				}},
				RunInstances: func(_ context.Context, in *ec2.RunInstancesInput, _ string) (*ec2.Reservation, error) {
					captured = in
					return &ec2.Reservation{Instances: []*ec2.Instance{{InstanceId: aws.String("i-1")}}}, nil
				},
				HostArchitecture: tc.hostArch,
			})

			_, err := svc.ProvisionCapacity(context.Background(), &ProvisionCapacityInput{
				Cluster: "web", SubnetID: "subnet-1", SecurityGroupID: "sg-1",
			}, testAccountID)
			require.NoError(t, err)
			require.NotNil(t, captured)
			assert.Equal(t, tc.wantType, aws.StringValue(captured.InstanceType))
			assert.Equal(t, tc.wantImage, aws.StringValue(captured.ImageId))
		})
	}
}

// The lookup asks only for available images, so a newer import that is still
// pending cannot displace the image that launches.
func TestLookupECSNodeAMI_AsksOnlyForAvailableImages(t *testing.T) {
	t.Parallel()
	rec := &recordingImages{}
	_, _ = lookupECSNodeAMI(context.Background(), rec, testAccountID, "arm64")
	require.NotNil(t, rec.input)
	var state []string
	for _, f := range rec.input.Filters {
		if aws.StringValue(f.Name) == "state" {
			state = aws.StringValueSlice(f.Values)
		}
	}
	assert.Equal(t, []string{ec2.ImageStateAvailable}, state)
}

// An arm64 request with only an x86_64 image fails and names the architecture.
func TestLookupECSNodeAMI_NoImageOfTheArchitectureNamesIt(t *testing.T) {
	t.Parallel()
	images := &stubImages{images: []*ec2.Image{ecsNodeImageArch("ami-x86", "x86_64", "2026-12-01T00:00:00.000Z")}}
	_, err := lookupECSNodeAMI(context.Background(), images, testAccountID, "arm64")
	require.ErrorIs(t, err, ErrECSNodeAMINotFound)
	assert.Contains(t, err.Error(), "architecture arm64")
}

type recordingImages struct{ input *ec2.DescribeImagesInput }

var _ ecsImageResolver = (*recordingImages)(nil)

func (r *recordingImages) DescribeImages(_ context.Context, in *ec2.DescribeImagesInput, _ string) (*ec2.DescribeImagesOutput, error) {
	r.input = in
	return &ec2.DescribeImagesOutput{}, nil
}
