package ami

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/stretchr/testify/assert"
)

func TestArchitectureNormalisesTheImportSpellings(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":        "x86_64",
		"x86_64":  "x86_64",
		"amd64":   "x86_64",
		"arm64":   "arm64",
		"aarch64": "arm64",
	}
	for stored, want := range cases {
		img := &ec2.Image{}
		if stored != "" {
			img.Architecture = aws.String(stored)
		}
		assert.Equal(t, want, Architecture(img), "stored %q", stored)
	}
}

func TestOfArchitectureKeepsOnlyTheImagesOfTheArchitecture(t *testing.T) {
	t.Parallel()
	images := []*ec2.Image{
		{ImageId: aws.String("ami-legacy")},
		nil,
		{ImageId: aws.String("ami-aarch64"), Architecture: aws.String("aarch64")},
		{ImageId: aws.String("ami-x86"), Architecture: aws.String("x86_64")},
		{ImageId: aws.String("ami-arm64"), Architecture: aws.String("arm64")},
	}
	ids := func(imgs []*ec2.Image) []string {
		var out []string
		for _, i := range imgs {
			out = append(out, aws.StringValue(i.ImageId))
		}
		return out
	}
	assert.Equal(t, []string{"ami-aarch64", "ami-arm64"}, ids(OfArchitecture(images, "arm64")))
	assert.Equal(t, []string{"ami-legacy", "ami-x86"}, ids(OfArchitecture(images, "x86_64")))
}

func TestOfArchitectureSkipsAnArm64ImageMarkedBIOS(t *testing.T) {
	t.Parallel()
	images := []*ec2.Image{
		{ImageId: aws.String("ami-arm-bios"), Architecture: aws.String("arm64"), BootMode: aws.String("bios")},
		{ImageId: aws.String("ami-arm-uefi"), Architecture: aws.String("arm64"), BootMode: aws.String("uefi")},
		{ImageId: aws.String("ami-x86-bios"), Architecture: aws.String("x86_64"), BootMode: aws.String("bios")},
	}
	arm := OfArchitecture(images, "arm64")
	if assert.Len(t, arm, 1) {
		assert.Equal(t, "ami-arm-uefi", aws.StringValue(arm[0].ImageId))
	}
	x86 := OfArchitecture(images, "x86_64")
	if assert.Len(t, x86, 1) {
		assert.Equal(t, "ami-x86-bios", aws.StringValue(x86[0].ImageId))
	}
}
