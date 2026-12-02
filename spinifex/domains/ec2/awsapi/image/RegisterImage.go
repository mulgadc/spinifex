package image

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2image "github.com/mulgadc/spinifex/spinifex/domains/ec2/image"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// i386 is accepted (not scheduled) so pass-through callers don't fail validation.
var validRegisterImageArchitectures = map[string]bool{
	"x86_64": true,
	"arm64":  true,
	"i386":   true,
}

// uefi-preferred is accepted and treated as uefi at launch (single host, single
// firmware path — the BIOS-fallback ambiguity AWS resolves doesn't apply here).
var validRegisterImageBootModes = map[string]bool{
	"bios":           true,
	"uefi":           true,
	"uefi-preferred": true,
}

// ValidateRegisterImageInput rejects inputs that ask for behaviour spinifex
// doesn't have (PV, S3 bundles, kernel/ramdisk, IMDS/TPM hints) rather than
// silently discarding them. Registration is pointer-only: caller supplies a
// snapshot and we write a config.json that references it.
func ValidateRegisterImageInput(input *ec2.RegisterImageInput) error {
	if input == nil {
		return awserrors.Errorf(awserrors.ErrorMissingParameter, "The request must contain the parameter Name")
	}

	if input.Name == nil || *input.Name == "" {
		return missingParam("Name")
	}
	if n := len(*input.Name); n < 3 || n > 128 {
		return invalidParam(awserrors.ErrorInvalidAMINameMalformed, "Name", *input.Name, "AMI names must be between 3 and 128 characters long.")
	}

	if aws.StringValue(input.ImageLocation) != "" {
		return unsupportedParam("ImageLocation", *input.ImageLocation)
	}

	if arch := aws.StringValue(input.Architecture); arch != "" && !validRegisterImageArchitectures[arch] {
		return invalidParam(awserrors.ErrorInvalidParameterValue, "Architecture", arch, "Supported values are x86_64, arm64 and i386.")
	}

	if virt := aws.StringValue(input.VirtualizationType); virt != "" && virt != "hvm" {
		return invalidParam(awserrors.ErrorInvalidParameterValue, "VirtualizationType", virt, "Only hvm is supported.")
	}

	if mode := aws.StringValue(input.BootMode); mode != "" && !validRegisterImageBootModes[mode] {
		return invalidParam(awserrors.ErrorInvalidParameterValue, "BootMode", mode, "Supported values are bios, uefi and uefi-preferred.")
	}
	if aws.StringValue(input.KernelId) != "" {
		return unsupportedParam("KernelId", *input.KernelId)
	}
	if aws.StringValue(input.RamdiskId) != "" {
		return unsupportedParam("RamdiskId", *input.RamdiskId)
	}
	if aws.StringValue(input.TpmSupport) != "" {
		return unsupportedParam("TpmSupport", *input.TpmSupport)
	}
	// The value is a variable store of up to 64 KB, so the message omits it.
	if aws.StringValue(input.UefiData) != "" {
		return awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "The parameter UefiData is not supported.")
	}
	if aws.StringValue(input.ImdsSupport) != "" {
		return unsupportedParam("ImdsSupport", *input.ImdsSupport)
	}
	if aws.StringValue(input.SriovNetSupport) != "" {
		return unsupportedParam("SriovNetSupport", *input.SriovNetSupport)
	}

	if len(input.BlockDeviceMappings) == 0 {
		return missingParam("BlockDeviceMapping")
	}

	root := selectRootBlockDeviceMapping(input.BlockDeviceMappings, input.RootDeviceName)
	if root == nil || root.Ebs == nil || root.Ebs.SnapshotId == nil || *root.Ebs.SnapshotId == "" {
		if name := aws.StringValue(input.RootDeviceName); name != "" && root == nil {
			return awserrors.Errorf(awserrors.ErrorMissingParameter,
				"Value (%s) for parameter RootDeviceName is invalid. No block device mapping has that DeviceName.", name)
		}
		return missingParam("SnapshotId in the root block device mapping")
	}
	if !strings.HasPrefix(*root.Ebs.SnapshotId, "snap-") {
		return invalidParam(awserrors.ErrorInvalidSnapshotIDMalformed, "SnapshotId", *root.Ebs.SnapshotId, "Expected: 'snap-...'.")
	}

	return nil
}

// missingParam is EC2's wording for an absent required parameter.
func missingParam(name string) error {
	return awserrors.Errorf(awserrors.ErrorMissingParameter, "The request must contain the parameter %s", name)
}

// invalidParam is EC2's wording for a parameter value it refuses.
func invalidParam(code, name, value, reason string) error {
	return awserrors.Errorf(code, "Value (%s) for parameter %s is invalid. %s", value, name, reason)
}

// unsupportedParam refuses a parameter spinifex has no behaviour for.
func unsupportedParam(name, value string) error {
	return invalidParam(awserrors.ErrorInvalidParameterValue, name, value, name+" is not supported.")
}

// selectRootBlockDeviceMapping returns the BDM matching RootDeviceName if set,
// else the first BDM carrying an EBS snapshot reference.
func selectRootBlockDeviceMapping(mappings []*ec2.BlockDeviceMapping, rootDeviceName *string) *ec2.BlockDeviceMapping {
	wantName := ""
	if rootDeviceName != nil {
		wantName = *rootDeviceName
	}

	if wantName != "" {
		for _, bdm := range mappings {
			if bdm == nil || bdm.DeviceName == nil {
				continue
			}
			if *bdm.DeviceName == wantName {
				return bdm
			}
		}
		return nil
	}

	for _, bdm := range mappings {
		if bdm == nil || bdm.Ebs == nil || bdm.Ebs.SnapshotId == nil {
			continue
		}
		return bdm
	}
	return nil
}

// RegisterImage implements the EC2 RegisterImage action, registering an AMI that points at an
// existing EBS snapshot via the NATS image service.
func RegisterImage(ctx context.Context, input *ec2.RegisterImageInput, natsConn *nats.Conn, accountID string) (ec2.RegisterImageOutput, error) {
	var output ec2.RegisterImageOutput

	if err := ValidateRegisterImageInput(input); err != nil {
		return output, err
	}

	svc := ec2image.NewNATSImageService(natsConn, 0)
	result, err := svc.RegisterImage(ctx, input, accountID)
	if err != nil {
		return output, err
	}
	return *result, nil
}
