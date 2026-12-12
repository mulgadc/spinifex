package ami

import (
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
)

// Architecture reads an image's architecture in the form instance types use.
// The import accepts "aarch64" as well as "arm64", and an empty value is the
// x86_64 default every older import had.
func Architecture(img *ec2.Image) string {
	switch arch := aws.StringValue(img.Architecture); arch {
	case "", "x86_64", "amd64":
		return "x86_64"
	case "aarch64":
		return "arm64"
	default:
		return arch
	}
}

// OfArchitecture returns the images of arch that can boot, in their original
// order. QEMU has no BIOS on arm64, so an arm64 image marked bios is skipped.
func OfArchitecture(images []*ec2.Image, arch string) []*ec2.Image {
	out := make([]*ec2.Image, 0, len(images))
	for _, img := range images {
		if img != nil && Architecture(img) == arch && (arch != "arm64" || aws.StringValue(img.BootMode) != "bios") {
			out = append(out, img)
		}
	}
	return out
}
