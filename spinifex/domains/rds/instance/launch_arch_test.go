package instance

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A cluster can hold one engine build per architecture. The fake returns both,
// as the tag query does, so the launch must pick the build the class can boot.
func TestLaunchDBInstanceVMChoosesTheEngineImageOfTheClassArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct {
		instanceType string
		wantImage    string
	}{
		{"t4g.micro", "ami-arm64"},
		{"m7g.large", "ami-arm64"},
		{"t3.micro", "ami-x86"},
		{"m5.large", "ami-x86"},
	}
	for _, tc := range cases {
		t.Run(tc.instanceType, func(t *testing.T) {
			t.Parallel()
			h := newLaunchHarness()
			// The arm64 build is the newer one, so a newest-only choice gives
			// every class the arm64 image.
			h.images.images = []*ec2.Image{
				{ImageId: aws.String("ami-x86"), Architecture: aws.String("x86_64"), CreationDate: aws.String("2026-12-01T00:00:00Z")},
				{ImageId: aws.String("ami-arm64"), Architecture: aws.String("arm64"), CreationDate: aws.String("2026-12-10T00:00:00Z")},
			}
			in := testLaunchInput()
			in.InstanceType = tc.instanceType

			_, err := LaunchDBInstanceVM(t.Context(), h.deps(), in)
			require.NoError(t, err)
			require.NotNil(t, h.launcher.input)
			assert.Equal(t, tc.wantImage, h.launcher.input.ImageID)
		})
	}
}
