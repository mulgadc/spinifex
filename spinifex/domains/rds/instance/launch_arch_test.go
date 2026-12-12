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

// The import stores "aarch64" or "arm64" as given, and older imports have no
// architecture at all, which is the x86_64 default.
func TestResolveEngineAMIReadsEveryArchitectureSpelling(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.images.images = []*ec2.Image{
		{ImageId: aws.String("ami-legacy"), CreationDate: aws.String("2026-12-01T00:00:00Z")},
		{ImageId: aws.String("ami-aarch64"), Architecture: aws.String("aarch64"), CreationDate: aws.String("2026-12-02T00:00:00Z")},
	}

	arm, err := resolveEngineAMI(t.Context(), h.images, "postgres", "18", "arm64")
	require.NoError(t, err)
	assert.Equal(t, "ami-aarch64", arm)

	x86, err := resolveEngineAMI(t.Context(), h.images, "postgres", "18", "x86_64")
	require.NoError(t, err)
	assert.Equal(t, "ami-legacy", x86)
}

func TestResolveEngineAMINamesTheMissingArchitecture(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()

	_, err := resolveEngineAMI(t.Context(), h.images, "postgres", "18", "arm64")
	require.ErrorIs(t, err, ErrEngineAMINotFound)
	assert.Contains(t, err.Error(), "on arm64")
}

// An arm64 build imported with the bios boot mode cannot boot, so a newer one
// must not displace the UEFI build.
func TestResolveEngineAMISkipsAnArm64ImageMarkedBIOS(t *testing.T) {
	t.Parallel()
	h := newLaunchHarness()
	h.images.images = []*ec2.Image{
		{ImageId: aws.String("ami-uefi"), Architecture: aws.String("arm64"), BootMode: aws.String("uefi"), CreationDate: aws.String("2026-12-01T00:00:00Z")},
		{ImageId: aws.String("ami-bios"), Architecture: aws.String("arm64"), BootMode: aws.String("bios"), CreationDate: aws.String("2026-12-10T00:00:00Z")},
	}

	got, err := resolveEngineAMI(t.Context(), h.images, "postgres", "18", "arm64")
	require.NoError(t, err)
	assert.Equal(t, "ami-uefi", got)

	h.images.images = h.images.images[1:]
	_, err = resolveEngineAMI(t.Context(), h.images, "postgres", "18", "arm64")
	require.Error(t, err)
}
