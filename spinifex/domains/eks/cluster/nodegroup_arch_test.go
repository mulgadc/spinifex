package cluster

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eksNodeImageArch is a plain eks-node image of one architecture.
func eksNodeImageArch(id, arch, created string) *ec2.Image {
	return &ec2.Image{
		ImageId:      aws.String(id),
		Architecture: aws.String(arch),
		CreationDate: aws.String(created),
		Tags:         []*ec2.Tag{{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByEKS)}},
	}
}

// A cluster can hold one eks-node build per architecture. The tag query returns
// both, so a worker must launch the build its instance type can boot.
func TestCreateNodegroup_WorkerLaunchUsesTheImageOfTheInstanceTypeArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct {
		instanceType string
		wantImage    string
	}{
		{"t4g.medium", "ami-eks-arm64"},
		{"t3.medium", "ami-eks-x86"},
	}
	for _, tc := range cases {
		t.Run(tc.instanceType, func(t *testing.T) {
			t.Parallel()
			f := newEKSServiceFixture(t)
			seedActiveClusterWithToken(t, f, "c1")
			// The arm64 build is the newer one, so a newest-only choice gives
			// every worker the arm64 image.
			f.svc.deps.Image = &filteringK3sAMI{images: []*ec2.Image{
				eksNodeImageArch("ami-eks-x86", "x86_64", "2026-12-01T00:00:00.000Z"),
				eksNodeImageArch("ami-eks-arm64", "arm64", "2026-12-10T00:00:00.000Z"),
			}}

			in := createNGInput("c1", "ng1", 1)
			in.InstanceTypes = aws.StringSlice([]string{tc.instanceType})
			markWorkersReady(t, f, "c1", "ng1", 1)
			_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
			require.NoError(t, err)
			f.svc.WaitLaunches()

			require.Len(t, f.worker.runCalls, 1)
			assert.Equal(t, tc.wantImage, aws.StringValue(f.worker.runCalls[0].ImageId))
		})
	}
}
