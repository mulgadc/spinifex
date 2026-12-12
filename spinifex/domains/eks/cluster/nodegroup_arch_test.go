package cluster

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/eks"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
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

// twoArchImages holds an x86_64 and a newer arm64 eks-node build.
func twoArchImages() *filteringK3sAMI {
	return &filteringK3sAMI{images: []*ec2.Image{
		eksNodeImageArch("ami-eks-x86", "x86_64", "2026-12-01T00:00:00.000Z"),
		eksNodeImageArch("ami-eks-arm64", "arm64", "2026-12-10T00:00:00.000Z"),
	}}
}

// With no instance types and no AMI type, the node group takes the default of
// the handling node's architecture, and the AMI type follows it.
func TestCreateNodegroup_DefaultsFollowTheHostArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct {
		hostArch, wantType, wantAMIType, wantImage string
	}{
		{"", "t3.medium", eks.AMITypesAl2X8664, "ami-eks-x86"},
		{"x86_64", "t3.medium", eks.AMITypesAl2X8664, "ami-eks-x86"},
		{"arm64", "t4g.medium", eks.AMITypesAl2Arm64, "ami-eks-arm64"},
	}
	for _, tc := range cases {
		t.Run("host="+tc.hostArch, func(t *testing.T) {
			t.Parallel()
			f := newEKSServiceFixture(t)
			seedActiveClusterWithToken(t, f, "c1")
			f.svc.deps.Image = twoArchImages()
			f.svc.deps.HostArchitecture = tc.hostArch

			markWorkersReady(t, f, "c1", "ng1", 1)
			out, err := f.svc.CreateNodegroup(context.Background(), createNGInput("c1", "ng1", 1), testAccountID)
			require.NoError(t, err)
			f.svc.WaitLaunches()

			assert.Equal(t, []string{tc.wantType}, aws.StringValueSlice(out.Nodegroup.InstanceTypes))
			assert.Equal(t, tc.wantAMIType, aws.StringValue(out.Nodegroup.AmiType))
			require.Len(t, f.worker.runCalls, 1)
			assert.Equal(t, tc.wantType, aws.StringValue(f.worker.runCalls[0].InstanceType))
			assert.Equal(t, tc.wantImage, aws.StringValue(f.worker.runCalls[0].ImageId))
		})
	}
}

// An explicit AMI type with no instance types picks the matching default type,
// whatever the handling node's architecture.
func TestCreateNodegroup_ExplicitAMITypeChoosesTheDefaultType(t *testing.T) {
	t.Parallel()
	cases := []struct{ hostArch, amiType, wantType string }{
		{"x86_64", eks.AMITypesAl2Arm64, "t4g.medium"},
		{"arm64", eks.AMITypesAl2X8664, "t3.medium"},
	}
	for _, tc := range cases {
		t.Run(tc.amiType, func(t *testing.T) {
			t.Parallel()
			f := newEKSServiceFixture(t)
			seedActiveClusterWithToken(t, f, "c1")
			f.svc.deps.Image = twoArchImages()
			f.svc.deps.HostArchitecture = tc.hostArch

			in := createNGInput("c1", "ng1", 1)
			in.AmiType = aws.String(tc.amiType)
			markWorkersReady(t, f, "c1", "ng1", 1)
			out, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
			require.NoError(t, err)
			f.svc.WaitLaunches()
			assert.Equal(t, []string{tc.wantType}, aws.StringValueSlice(out.Nodegroup.InstanceTypes))
			assert.Equal(t, tc.amiType, aws.StringValue(out.Nodegroup.AmiType))
		})
	}
}

// An AMI type that does not boot the instance types, or instance types of two
// architectures, are refused before anything is recorded, as AWS refuses them.
func TestCreateNodegroup_RefusesAMITypeAndInstanceTypeMismatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		amiType       string
		instanceTypes []string
	}{
		{"x86 AMI type on arm64 types", eks.AMITypesAl2X8664, []string{"t4g.medium"}},
		{"arm64 AMI type on x86 types", eks.AMITypesAl2Arm64, []string{"t3.medium"}},
		{"arm64 AL2023 AMI type on x86 types", "AL2023_ARM_64_STANDARD", []string{"t3.medium"}},
		{"types of two architectures", "", []string{"t3.medium", "t4g.medium"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEKSServiceFixture(t)
			seedActiveClusterWithToken(t, f, "c1")
			f.svc.deps.Image = twoArchImages()

			in := createNGInput("c1", "ng1", 1)
			if tc.amiType != "" {
				in.AmiType = aws.String(tc.amiType)
			}
			in.InstanceTypes = aws.StringSlice(tc.instanceTypes)
			_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
			require.Error(t, err)
			assert.Equal(t, awserrors.ErrorEKSInvalidParameter, awserrors.ValidErrorCodeFromError(err))
			f.svc.WaitLaunches()

			_, getErr := GetNodegroupRecord(t.Context(), f.kv, "c1", "ng1")
			require.ErrorIs(t, getErr, ErrNodegroupNotFound, "a refused request records nothing")
			assert.Empty(t, f.worker.runCalls)
		})
	}
}

// A group recorded before the AMI type check with t3.medium and AL2_ARM_64
// still scales up with the image its instance type boots.
func TestUpdateNodegroupConfig_ScaleUpFollowsTheInstanceTypeNotTheRecordedAMIType(t *testing.T) {
	t.Parallel()
	f := newEKSServiceFixture(t)
	seedActiveClusterWithToken(t, f, "c1")
	f.svc.deps.Image = twoArchImages()
	in := createNGInput("c1", "ng1", 1)
	in.InstanceTypes = aws.StringSlice([]string{"t3.medium"})
	markWorkersReady(t, f, "c1", "ng1", 1)
	_, err := f.svc.CreateNodegroup(context.Background(), in, testAccountID)
	require.NoError(t, err)
	f.svc.WaitLaunches()

	rec, rev, err := getNodegroupEntry(t.Context(), f.kv, "c1", "ng1")
	require.NoError(t, err)
	rec.AMIType = eks.AMITypesAl2Arm64
	ok, err := f.svc.casPutNodegroup(t.Context(), f.kv, rec, rev)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = f.svc.UpdateNodegroupConfig(context.Background(), &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("ng1"),
		ScalingConfig: &eks.NodegroupScalingConfig{DesiredSize: aws.Int64(2)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, f.worker.runCalls, 2)
	assert.Equal(t, "ami-eks-x86", aws.StringValue(f.worker.runCalls[1].ImageId))
}

// The control plane launches the image of its template's architecture. A
// template stored before the field existed belongs to an x86_64 cluster.
func TestLaunchK3sServerVM_UsesTheTemplateArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct{ arch, wantImage string }{
		{"", "ami-eks-x86"},
		{"x86_64", "ami-eks-x86"},
		{"arm64", "ami-eks-arm64"},
	}
	for _, tc := range cases {
		t.Run("arch="+tc.arch, func(t *testing.T) {
			t.Parallel()
			vpc, inst := &fakeK3sVPC{}, &fakeK3sInst{}
			in := validK3sInput()
			in.Architecture = tc.arch
			_, err := LaunchK3sServerVM(context.Background(), vpc, inst, twoArchImages(), in)
			require.NoError(t, err)
			require.Len(t, inst.launchCalls, 1)
			assert.Equal(t, tc.wantImage, inst.launchCalls[0].ImageID)
		})
	}
}

// CreateCluster fixes the control-plane architecture in the stored template, so
// recovery and snapshot restore replay it, and the first launch uses that image.
func TestCreateCluster_StoresTheHostArchitectureInTheTemplate(t *testing.T) {
	t.Parallel()
	cases := []struct{ hostArch, want, wantImage string }{
		{"", "x86_64", "ami-eks-x86"},
		{"arm64", "arm64", "ami-eks-arm64"},
	}
	for _, tc := range cases {
		t.Run("host="+tc.hostArch, func(t *testing.T) {
			t.Parallel()
			f := newEKSServiceFixture(t)
			f.svc.deps.HostArchitecture = tc.hostArch
			f.ami.describeOut = &ec2.DescribeImagesOutput{Images: twoArchImages().images}
			// Fails after placement, which is after the template is stored.
			f.nlb.registerErr = errors.New("TargetGroupNotFound")

			_, err := f.svc.CreateCluster(context.Background(), createInput("alpha"), testAccountID, "")
			require.NoError(t, err)
			f.svc.WaitLaunches()

			meta, err := GetClusterMeta(t.Context(), f.kv, "alpha")
			require.NoError(t, err)
			require.NotNil(t, meta.ControlPlaneTemplate)
			assert.Equal(t, tc.want, meta.ControlPlaneTemplate.Architecture)
			require.NotEmpty(t, f.inst.launchCalls)
			assert.Equal(t, tc.wantImage, f.inst.launchCalls[0].ImageID)
		})
	}
}

// Member replacement and snapshot restore replay the stored template, so they
// launch the image of the template's architecture.
func TestControlPlaneReplay_LaunchesTheTemplateArchitecture(t *testing.T) {
	t.Parallel()
	cases := []struct{ arch, wantImage string }{
		{"", "ami-eks-x86"},
		{"arm64", "ami-eks-arm64"},
	}
	for _, tc := range cases {
		t.Run("replacement/arch="+tc.arch, func(t *testing.T) {
			t.Parallel()
			inst := &seqK3sInst{}
			svc := newPlacerService(&fakeHostScheduler{hosts: []string{"node-a"}}, &fakePlacer{}, &seqK3sVPC{}, inst)
			svc.deps.Image = twoArchImages()
			svc.deps.SystemAccessKey, svc.deps.SystemSecretKey = "AKIATEST", "secret"
			tmpl := validK3sInput()
			tmpl.Architecture = tc.arch

			_, err := svc.ProvisionReplacementCP(context.Background(), ReplacementCPRequest{
				ClusterName: "alpha",
				Template:    &tmpl,
				JoinURL:     k3sServerJoinURL("10.0.0.10"),
				MemberCount: haControlPlaneCount,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantImage, inst.imageIDs["node-a"])
		})
		t.Run("fresh/arch="+tc.arch, func(t *testing.T) {
			t.Parallel()
			inst := &seqK3sInst{}
			svc := newPlacerService(&fakeHostScheduler{hosts: []string{"node-a"}}, &fakePlacer{}, &seqK3sVPC{}, inst)
			svc.deps.Image = twoArchImages()
			svc.deps.SystemAccessKey, svc.deps.SystemSecretKey = "AKIATEST", "secret"
			tmpl := validK3sInput()
			tmpl.Architecture = tc.arch

			_, err := svc.ProvisionFreshControlPlane(context.Background(), FreshCPRequest{
				ClusterName: "alpha",
				Template:    &tmpl,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantImage, inst.imageIDs["node-a"])
		})
	}
}
