package instance

import (
	"errors"
	"reflect"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// nativeGPULabExecutor is the executor that runs a native-GPU lab instance.
const nativeGPULabExecutor = "incus"

// NativeGPULabMapping pins the one AMI a native-GPU lab type launches to the
// local Incus image that backs it, and the one account allowed to launch it.
type NativeGPULabMapping struct {
	ImageID               string
	IncusImageFingerprint string
	AccountID             string
}

// SetNativeGPULab wires the operator-pinned lab mapping. nil leaves every
// native-GPU lab launch refused.
func (s *InstanceServiceImpl) SetNativeGPULab(m *NativeGPULabMapping) {
	s.nativeGPULab = m
}

// validateNativeGPULabLaunch refuses a lab launch the lab executor cannot
// serve. It runs before capacity, ENI or volume work, so a refusal holds
// nothing.
func (s *InstanceServiceImpl) validateNativeGPULabLaunch(input *ec2.RunInstancesInput, reservationID, accountID, amiArch string) error {
	m := s.nativeGPULab
	if m == nil || m.ImageID == "" || m.IncusImageFingerprint == "" || m.AccountID == "" {
		return errors.New(awserrors.ErrorUnsupported)
	}
	if accountID != m.AccountID {
		return errors.New(awserrors.ErrorUnsupported)
	}
	if aws.StringValue(input.ImageId) != m.ImageID {
		return errors.New(awserrors.ErrorInvalidParameterCombination)
	}
	// The type is arm64 only, so an AMI with no recorded architecture is refused.
	if amiArch != "arm64" && amiArch != "aarch64" {
		return errors.New(awserrors.ErrorInvalidParameterCombination)
	}
	if reservationID != "" || !nativeGPULabInputSupported(input) {
		return errors.New(awserrors.ErrorInvalidParameterCombination)
	}
	// The record reports this node's zone, so a request for any other zone
	// must not launch here.
	if input.Placement != nil {
		az := aws.StringValue(input.Placement.AvailabilityZone)
		if az != "" && (s.config == nil || az != s.config.AZ) {
			return errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}
	return nil
}

// nativeGPULabInputSupported reports whether input asks only for what the lab
// executor serves: the image, type, counts, client token, instance tags and an
// availability zone. Every other field needs network, EBS, IAM, key, user data,
// IMDS or placement work the executor does not do.
func nativeGPULabInputSupported(input *ec2.RunInstancesInput) bool {
	rest := *input
	rest.ImageId = nil
	rest.InstanceType = nil
	rest.MinCount = nil
	rest.MaxCount = nil
	rest.ClientToken = nil
	rest.TagSpecifications = nil
	rest.Placement = nil
	if !reflect.DeepEqual(rest, ec2.RunInstancesInput{}) {
		return false
	}
	for _, spec := range input.TagSpecifications {
		if spec == nil || aws.StringValue(spec.ResourceType) != ec2.ResourceTypeInstance {
			return false
		}
	}
	if p := input.Placement; p != nil {
		if !reflect.DeepEqual(ec2.Placement{AvailabilityZone: p.AvailabilityZone}, *p) {
			return false
		}
	}
	return true
}

// prepareNativeGPULabRecord marks instance as run by the lab executor and
// removes the EBS root, ENA and IMDS fields RunInstance stamps for a QEMU guest.
func (s *InstanceServiceImpl) prepareNativeGPULabRecord(instance *vm.VM, ec2Instance *ec2.Instance) {
	instance.NativeGPU = &vm.NativeGPURuntime{
		Executor:         nativeGPULabExecutor,
		ImageFingerprint: s.nativeGPULab.IncusImageFingerprint,
		Name:             instance.ID,
	}
	instance.BootMode = ""
	ec2Instance.RootDeviceName = nil
	ec2Instance.RootDeviceType = nil
	ec2Instance.EnaSupport = nil
	ec2Instance.MetadataOptions = nil
}

// stripNativeGPULabProjection removes the fields a lab instance has no backing
// for: EBS, network interfaces, IMDS, and QEMU hypervisor and boot details.
func stripNativeGPULabProjection(inst *ec2.Instance) {
	inst.RootDeviceName = nil
	inst.RootDeviceType = nil
	inst.EbsOptimized = nil
	inst.BlockDeviceMappings = []*ec2.InstanceBlockDeviceMapping{}
	inst.EnaSupport = nil
	inst.SourceDestCheck = nil
	inst.NetworkInterfaces = []*ec2.InstanceNetworkInterface{}
	inst.SecurityGroups = []*ec2.GroupIdentifier{}
	inst.PrivateDnsNameOptions = nil
	inst.MetadataOptions = nil
	inst.Hypervisor = nil
	inst.VirtualizationType = nil
	inst.BootMode = nil
	inst.CurrentInstanceBootMode = nil
	inst.CpuOptions = nil
}
