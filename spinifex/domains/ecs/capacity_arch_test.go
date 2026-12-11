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
