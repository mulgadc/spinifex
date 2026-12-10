package instance

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	labAMI         = "ami-0123456789abcdef0"
	labFingerprint = "6a1b2c3d4e5f"
	labAccount     = "000000000001"
)

// labVolumeCreator records every volume a launch asks for.
type labVolumeCreator struct {
	created []*ec2.CreateVolumeInput
}

func (f *labVolumeCreator) CreateVolume(_ context.Context, input *ec2.CreateVolumeInput, _ string) (*ec2.Volume, error) {
	f.created = append(f.created, input)
	return &ec2.Volume{VolumeId: aws.String("vol-1")}, nil
}

func (f *labVolumeCreator) DeleteVolume(context.Context, *ec2.DeleteVolumeInput, string) (*ec2.DeleteVolumeOutput, error) {
	return &ec2.DeleteVolumeOutput{}, nil
}

type labHarness struct {
	svc  *InstanceServiceImpl
	rm   *fakeResourceCapacityProvider
	eni  *fakeENICreator
	keys *fakeKeyValidator
	vols *labVolumeCreator

	canAllocCalls int
}

// newLabHarness builds a service with the lab type and a CPU type in its
// catalogue. The ENI fake has a default subnet, so any launch that reaches the
// ENI step creates one and the test sees it.
func newLabHarness(t *testing.T, mapping *NativeGPULabMapping) *labHarness {
	t.Helper()
	cpuType := &ec2.InstanceTypeInfo{
		InstanceType:  aws.String("t3.micro"),
		ProcessorInfo: &ec2.ProcessorInfo{SupportedArchitectures: []*string{aws.String("x86_64")}},
	}
	types := map[string]*ec2.InstanceTypeInfo{
		"t3.micro":                         cpuType,
		instancetypes.NativeGPULabTypeName: instancetypes.NativeGPULabType(),
	}
	h := &labHarness{
		keys: &fakeKeyValidator{},
		vols: &labVolumeCreator{},
		eni: &fakeENICreator{
			defaultSubnet: &SubnetInfo{SubnetID: "subnet-1"},
			createOut: &ec2.CreateNetworkInterfaceOutput{NetworkInterface: &ec2.NetworkInterface{
				NetworkInterfaceId: aws.String("eni-1"),
				MacAddress:         aws.String("02:00:00:00:00:01"),
				PrivateIpAddress:   aws.String("10.0.0.5"),
				VpcId:              aws.String("vpc-1"),
			}},
		},
	}
	h.rm = &fakeResourceCapacityProvider{
		instanceTypes: types,
		canAllocFn: func(_ *ec2.InstanceTypeInfo, count int) int {
			h.canAllocCalls++
			return count
		},
		reservationAvailFn: func(string, string, *ec2.InstanceTypeInfo) int { return 1 },
	}
	h.svc = &InstanceServiceImpl{
		config:        &config.Config{Region: "ap-southeast-2", AZ: "ap-southeast-2a"},
		instanceTypes: types,
		resourceMgr:   h.rm,
		amiLoader: &fakeAMILoader{byID: map[string]ebsmetadata.AMI{
			labAMI:         {ImageOwnerAlias: labAccount, Architecture: "arm64", PlatformDetails: "Linux/UNIX"},
			"ami-other":    {ImageOwnerAlias: labAccount, Architecture: "arm64"},
			"ami-foreign":  {ImageOwnerAlias: "000000000002", Architecture: "arm64"},
			"ami-x86":      {ImageOwnerAlias: labAccount, Architecture: "x86_64"},
			"ami-no-arch":  {ImageOwnerAlias: labAccount},
			"ami-public":   {Architecture: "arm64"},
			"ami-cpu-only": {ImageOwnerAlias: labAccount, Architecture: "x86_64"},
			"ami-pending":  {ImageOwnerAlias: labAccount, Architecture: "arm64", State: "pending"},
		}},
		keyValidator:  h.keys,
		eniCreator:    h.eni,
		volumeCreator: h.vols,
	}
	h.svc.SetNativeGPULab(mapping)
	return h
}

func labMapping() *NativeGPULabMapping {
	return &NativeGPULabMapping{ImageID: labAMI, IncusImageFingerprint: labFingerprint, AccountID: labAccount}
}

func labInput() *ec2.RunInstancesInput {
	return &ec2.RunInstancesInput{
		InstanceType: aws.String(instancetypes.NativeGPULabTypeName),
		ImageId:      aws.String(labAMI),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
}

// assertNothingHeld checks a refused launch took no capacity and made no ENI,
// key lookup or volume.
func (h *labHarness) assertNothingHeld(t *testing.T) {
	t.Helper()
	assert.Zero(t, h.canAllocCalls, "capacity was consulted")
	assert.Empty(t, h.rm.allocated)
	assert.Empty(t, h.rm.reservationAllocated)
	assert.Zero(t, h.eni.createCalls)
	assert.Zero(t, h.eni.attachCalls)
	assert.Empty(t, h.vols.created)
}

func TestNativeGPULab_PrepareRefusals(t *testing.T) {
	tests := []struct {
		name          string
		mapping       *NativeGPULabMapping
		mutate        func(*ec2.RunInstancesInput)
		reservationID string
		account       string
		wantErr       string
	}{
		{name: "no mapping", mapping: nil, wantErr: awserrors.ErrorUnsupported},
		{name: "mapping without fingerprint", mapping: &NativeGPULabMapping{ImageID: labAMI, AccountID: labAccount}, wantErr: awserrors.ErrorUnsupported},
		{name: "mapping without account", mapping: &NativeGPULabMapping{ImageID: labAMI, IncusImageFingerprint: labFingerprint}, wantErr: awserrors.ErrorUnsupported},
		{
			name:    "other account",
			mapping: &NativeGPULabMapping{ImageID: "ami-public", IncusImageFingerprint: labFingerprint, AccountID: labAccount},
			mutate:  func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-public") },
			account: "000000000002",
			wantErr: awserrors.ErrorUnsupported,
		},
		{
			name:    "pinned AMI without architecture",
			mapping: &NativeGPULabMapping{ImageID: "ami-no-arch", IncusImageFingerprint: labFingerprint, AccountID: labAccount},
			mutate:  func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-no-arch") },
			wantErr: awserrors.ErrorInvalidParameterCombination,
		},
		{name: "different AMI", mutate: func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-other") }, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "foreign AMI", mutate: func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-foreign") }, wantErr: awserrors.ErrorInvalidAMIIDNotFound},
		{name: "unknown AMI", mutate: func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-missing") }, wantErr: awserrors.ErrorInvalidAMIIDNotFound},
		{name: "pending AMI", mutate: func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-pending") }, wantErr: awserrors.ErrorInvalidAMIIDUnavailable},
		{name: "x86_64 AMI", mutate: func(in *ec2.RunInstancesInput) { in.ImageId = aws.String("ami-x86") }, wantErr: awserrors.ErrorInvalidParameterValue},
		{name: "subnet", mutate: func(in *ec2.RunInstancesInput) { in.SubnetId = aws.String("subnet-1") }, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "security group", mutate: func(in *ec2.RunInstancesInput) { in.SecurityGroupIds = []*string{aws.String("sg-1")} }, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "network interface", mutate: func(in *ec2.RunInstancesInput) {
			in.NetworkInterfaces = []*ec2.InstanceNetworkInterfaceSpecification{{NetworkInterfaceId: aws.String("eni-9")}}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "block device mapping", mutate: func(in *ec2.RunInstancesInput) {
			in.BlockDeviceMappings = []*ec2.BlockDeviceMapping{{DeviceName: aws.String("/dev/sda1"), Ebs: &ec2.EbsBlockDevice{VolumeSize: aws.Int64(20)}}}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "iam instance profile", mutate: func(in *ec2.RunInstancesInput) {
			in.IamInstanceProfile = &ec2.IamInstanceProfileSpecification{Arn: aws.String("arn:aws:iam::000000000001:instance-profile/p")}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "key pair", mutate: func(in *ec2.RunInstancesInput) { in.KeyName = aws.String("k") }, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "user data", mutate: func(in *ec2.RunInstancesInput) { in.UserData = aws.String("IyEvYmluL3NoCg==") }, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "metadata options", mutate: func(in *ec2.RunInstancesInput) {
			in.MetadataOptions = &ec2.InstanceMetadataOptionsRequest{HttpTokens: aws.String("required")}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "placement group", mutate: func(in *ec2.RunInstancesInput) {
			in.Placement = &ec2.Placement{AvailabilityZone: aws.String("ap-southeast-2a"), GroupName: aws.String("pg")}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "other availability zone", mutate: func(in *ec2.RunInstancesInput) {
			in.Placement = &ec2.Placement{AvailabilityZone: aws.String("ap-southeast-2b")}
		}, wantErr: awserrors.ErrorInvalidParameterValue},
		{name: "volume tags", mutate: func(in *ec2.RunInstancesInput) {
			in.TagSpecifications = []*ec2.TagSpecification{{ResourceType: aws.String(ec2.ResourceTypeVolume), Tags: []*ec2.Tag{{Key: aws.String("k"), Value: aws.String("v")}}}}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "reservation preference", mutate: func(in *ec2.RunInstancesInput) {
			in.CapacityReservationSpecification = &ec2.CapacityReservationSpecification{CapacityReservationPreference: aws.String("none")}
		}, wantErr: awserrors.ErrorInvalidParameterCombination},
		{name: "targeted reservation", reservationID: "cr-0123456789abcdef0", wantErr: awserrors.ErrorInvalidParameterCombination},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapping := labMapping()
			if tt.name == "no mapping" || tt.mapping != nil {
				mapping = tt.mapping
			}
			h := newLabHarness(t, mapping)
			in := labInput()
			if tt.mutate != nil {
				tt.mutate(in)
			}

			account := labAccount
			if tt.account != "" {
				account = tt.account
			}
			reservation, instances, _, err := h.svc.PrepareRunInstances(context.Background(), in, account, tt.reservationID)

			require.Error(t, err)
			assert.Equal(t, tt.wantErr, awserrors.ValidErrorCodeFromError(err))
			assert.Nil(t, reservation)
			assert.Empty(t, instances)
			h.assertNothingHeld(t)
		})
	}
}

func TestNativeGPULab_PrepareValidLaunch(t *testing.T) {
	h := newLabHarness(t, labMapping())
	in := labInput()
	in.ClientToken = aws.String("tok-1")
	in.Placement = &ec2.Placement{AvailabilityZone: aws.String("ap-southeast-2a")}
	in.TagSpecifications = []*ec2.TagSpecification{{
		ResourceType: aws.String(ec2.ResourceTypeInstance),
		Tags:         []*ec2.Tag{{Key: aws.String("Name"), Value: aws.String("lab")}},
	}}

	reservation, instances, it, err := h.svc.PrepareRunInstances(context.Background(), in, labAccount, "")
	require.NoError(t, err)

	assert.Equal(t, instancetypes.NativeGPULabTypeName, aws.StringValue(it.InstanceType))
	assert.Equal(t, 1, h.canAllocCalls)
	require.Len(t, h.rm.allocated, 1, "the lab instance takes one allocation")
	assert.Zero(t, h.eni.createCalls, "no ENI for a lab instance")
	assert.Zero(t, h.eni.attachCalls)
	assert.Empty(t, h.vols.created, "no volume for a lab instance")

	assert.Equal(t, labAccount, aws.StringValue(reservation.OwnerId))
	require.Len(t, instances, 1)
	v := instances[0]
	assert.Equal(t, labAccount, v.AccountID)
	assert.Equal(t, vm.StateProvisioning, v.Status)
	assert.Empty(t, v.ENIId)
	assert.Empty(t, v.EBSRequests.Requests)
	assert.Empty(t, v.BootMode)
	require.NotNil(t, v.NativeGPU)
	assert.Equal(t, vm.NativeGPURuntime{Executor: "incus", ImageFingerprint: labFingerprint, Name: v.ID}, *v.NativeGPU)

	// The runtime identity survives the persisted record.
	raw, err := json.Marshal(v.Record())
	require.NoError(t, err)
	var rec vm.InstanceRecord
	require.NoError(t, json.Unmarshal(raw, &rec))
	assert.Equal(t, v.NativeGPU, vm.VMFromRecord(&rec).NativeGPU)

	require.Len(t, reservation.Instances, 1)
	got := reservation.Instances[0]
	assert.Equal(t, v.ID, aws.StringValue(got.InstanceId))
	assert.Equal(t, "pending", aws.StringValue(got.State.Name))
	assert.Equal(t, labAMI, aws.StringValue(got.ImageId))
	assert.Equal(t, "arm64", aws.StringValue(got.Architecture))
	assert.Equal(t, "tok-1", aws.StringValue(got.ClientToken))
	assert.Equal(t, "ap-southeast-2a", aws.StringValue(got.Placement.AvailabilityZone))
	assert.Equal(t, "Linux/UNIX", aws.StringValue(got.PlatformDetails))
	require.Len(t, got.Tags, 1)

	// No EBS, network or IMDS claim the lab executor cannot back.
	assert.Nil(t, got.RootDeviceName)
	assert.Nil(t, got.RootDeviceType)
	assert.Nil(t, got.EbsOptimized)
	assert.Empty(t, got.BlockDeviceMappings)
	assert.Nil(t, got.EnaSupport)
	assert.Nil(t, got.SourceDestCheck)
	assert.Empty(t, got.NetworkInterfaces)
	assert.Empty(t, got.SecurityGroups)
	assert.Nil(t, got.PrivateIpAddress)
	assert.Nil(t, got.SubnetId)
	assert.Nil(t, got.VpcId)
	assert.Empty(t, aws.StringValue(got.PrivateDnsName))
	assert.Nil(t, got.PrivateDnsNameOptions)
	assert.Nil(t, got.MetadataOptions)
	assert.Nil(t, got.Hypervisor)
	assert.Nil(t, got.VirtualizationType)
	assert.Nil(t, got.BootMode)
	assert.Nil(t, got.CurrentInstanceBootMode)
	assert.Nil(t, got.IamInstanceProfile)
	assert.Nil(t, got.KeyName)
}

// A lab type name in the request does not change how an ordinary type
// prepares: the CPU launch still gets its ENI, EBS root and IMDS fields.
func TestNativeGPULab_OrdinaryPrepareUnchanged(t *testing.T) {
	h := newLabHarness(t, labMapping())
	in := &ec2.RunInstancesInput{
		InstanceType: aws.String("t3.micro"),
		ImageId:      aws.String("ami-cpu-only"),
		KeyName:      aws.String("k"),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}

	reservation, instances, _, err := h.svc.PrepareRunInstances(context.Background(), in, labAccount, "")
	require.NoError(t, err)

	require.Len(t, instances, 1)
	assert.Nil(t, instances[0].NativeGPU)
	assert.Equal(t, "eni-1", instances[0].ENIId)
	assert.Equal(t, 1, h.eni.createCalls)
	got := reservation.Instances[0]
	assert.Equal(t, ebsmetadata.RootDeviceName, aws.StringValue(got.RootDeviceName))
	assert.Equal(t, ec2.DeviceTypeEbs, aws.StringValue(got.RootDeviceType))
	assert.NotNil(t, got.MetadataOptions)
	assert.Equal(t, ec2.HypervisorTypeXen, aws.StringValue(got.Hypervisor))
	assert.True(t, aws.BoolValue(got.SourceDestCheck))
	require.Len(t, got.NetworkInterfaces, 1)
}

// With no lab executor composed, launch leaves a lab record before the volume,
// GPU passthrough and QEMU steps.
// labExecutor answers every launch with launchErr and records each call.
type labExecutor struct {
	mu        sync.Mutex
	calls     []string
	launchErr error
}

func (e *labExecutor) Launch(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, "launch "+id)
	return e.launchErr
}

func (e *labExecutor) Remove(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, "remove "+id)
	return nil
}

var _ vm.NativeGPUExecutor = (*labExecutor)(nil)

// labSlots counts the slot releases a launch makes.
type labSlots struct {
	mu       sync.Mutex
	released int
}

func (r *labSlots) Allocate(string) error { return nil }
func (r *labSlots) Deallocate(string) {
	r.mu.Lock()
	r.released++
	r.mu.Unlock()
}
func (r *labSlots) ReleaseToReservation(string, string) {}
func (r *labSlots) CanAllocate(_ string, n int) int     { return n }

var _ vm.ResourceController = (*labSlots)(nil)

func TestNativeGPULab_LaunchDoesNotReachQEMU(t *testing.T) {
	launch := func(t *testing.T, exec vm.NativeGPUExecutor) (*vm.Manager, *vm.VM, *labSlots, *labHarness) {
		h := newLabHarness(t, labMapping())
		_, instances, it, err := h.svc.PrepareRunInstances(context.Background(), labInput(), labAccount, "")
		require.NoError(t, err)
		m := mgrWith(map[string]*vm.VM{instances[0].ID: instances[0]})
		slots := &labSlots{}
		m.SetDeps(vm.Deps{
			NodeID: "lab-node", Resources: slots, NativeGPU: exec,
			TransitionState: func(v *vm.VM, to vm.InstanceState) error {
				v.Status = to
				return nil
			},
		})
		h.svc.vmMgr = m

		h.svc.LaunchRunInstances(context.Background(), instances, labInput(), it)
		m.WaitForBackgroundWork()

		assert.Empty(t, h.vols.created)
		assert.Empty(t, instances[0].Instance.BlockDeviceMappings)
		assert.Empty(t, instances[0].GPUAttachments)
		return m, instances[0], slots, h
	}

	t.Run("executor reports running", func(t *testing.T) {
		exec := &labExecutor{}
		m, inst, slots, _ := launch(t, exec)
		assert.Equal(t, vm.StateRunning, m.Status(inst))
		assert.Equal(t, []string{"launch " + inst.ID}, exec.calls)
		assert.Zero(t, slots.released)
	})

	t.Run("no executor fails the launch and holds the slot", func(t *testing.T) {
		m, inst, slots, _ := launch(t, nil)
		assert.Equal(t, vm.StateShuttingDown, m.Status(inst))
		assert.Zero(t, slots.released, "an unconfirmed removal never frees the slot")
		_, inMap := m.Get(inst.ID)
		assert.True(t, inMap)
	})

	t.Run("failed launch is removed, then the slot is freed", func(t *testing.T) {
		exec := &labExecutor{launchErr: errors.New("start failed")}
		m, inst, slots, _ := launch(t, exec)
		assert.Equal(t, vm.StateTerminated, m.Status(inst))
		assert.Equal(t, []string{"launch " + inst.ID, "remove " + inst.ID}, exec.calls)
		assert.Equal(t, 1, slots.released)
	})
}
