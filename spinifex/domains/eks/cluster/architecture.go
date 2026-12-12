package cluster

import (
	"strings"

	"github.com/aws/aws-sdk-go/service/eks"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// defaultNodegroupInstanceTypeARM replaces defaultNodegroupInstanceType when
// the AMI type or the handling node is arm64.
const defaultNodegroupInstanceTypeARM = "t4g.medium"

// amiTypeArchitecture returns the architecture an EKS AMI type boots. ok is
// false for a type with no fixed architecture (CUSTOM) or an empty one.
func amiTypeArchitecture(amiType string) (arch string, ok bool) {
	switch {
	case strings.Contains(amiType, "ARM_64"):
		return "arm64", true
	case strings.Contains(amiType, "x86_64"), strings.HasPrefix(amiType, "WINDOWS_"):
		return "x86_64", true
	default:
		return "", false
	}
}

// defaultNodegroupType is the instance type of a node group that names none:
// the match of an explicit AMI type, otherwise the default of the handling
// node's architecture, which runs its own types.
func defaultNodegroupType(hostArch, amiTypeArch string) string {
	arch := amiTypeArch
	if arch == "" {
		arch = hostArch
	}
	if arch == "arm64" {
		return defaultNodegroupInstanceTypeARM
	}
	return defaultNodegroupInstanceType
}

// nodegroupArchitecture returns the one architecture of instanceTypes, or ""
// when none has a known architecture. Types of two architectures are refused,
// as AWS refuses them: one node group boots one AMI.
func nodegroupArchitecture(instanceTypes []string) (string, error) {
	arch := ""
	for _, t := range instanceTypes {
		a, ok := instancetypes.DefaultArchitecture(t)
		if !ok {
			continue
		}
		if arch != "" && a != arch {
			return "", awserrors.Errorf(awserrors.ErrorEKSInvalidParameter,
				"instance types %s mix the %s and %s architectures", strings.Join(instanceTypes, ", "), arch, a)
		}
		arch = a
	}
	return arch, nil
}

// defaultAMIType is the AMI type of a node group that names none.
func defaultAMIType(arch string) string {
	if arch == "arm64" {
		return eks.AMITypesAl2Arm64
	}
	return eks.AMITypesAl2X8664
}

// workerInstanceType is the type launchOneWorker launches for rec.
func workerInstanceType(rec *NodegroupRecord) string {
	if len(rec.InstanceTypes) > 0 {
		return rec.InstanceTypes[0]
	}
	return defaultNodegroupInstanceType
}

// controlPlaneArchitecture reads a template's architecture. A template stored
// before the field existed belongs to an x86_64 cluster.
func controlPlaneArchitecture(in K3sServerInput) string {
	if in.Architecture == "" {
		return "x86_64"
	}
	return in.Architecture
}
