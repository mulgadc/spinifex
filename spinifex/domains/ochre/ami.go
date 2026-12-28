package ochre

import (
	"context"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awsami "github.com/mulgadc/spinifex/spinifex/foundation/aws/ami"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
)

// servingAMIRoleTag identifies a serving runtime AMI, the same way
// engineTagKey/engineVersionTagKey identify an RDS engine build. Its value is
// the imageRole of the engines the AMI carries.
const servingAMIRoleTag = "spinifex:bedrock-role"

// ErrServingAMINotFound is returned when no AMI with the wanted role is registered.
var ErrServingAMINotFound = errors.New("bedrock: no serving AMI found")

type amiResolver interface {
	DescribeImages(ctx context.Context, input *ec2.DescribeImagesInput, accountID string) (*ec2.DescribeImagesOutput, error)
}

func servingImageRole(members []LaunchMemberInput) (string, error) {
	role := ""
	for _, m := range members {
		memberRole := m.Engine.describe().imageRole
		if role != "" && memberRole != role {
			return "", fmt.Errorf("bedrock: no single serving AMI carries both %s and %s engines", role, memberRole)
		}
		role = memberRole
	}
	return role, nil
}

// resolveServingAMI finds the serving AMI tagged with role, taking the most recently
// imported one if more than one is registered (a rebuild leaves the old image
// in place until an operator prunes it).
func resolveServingAMI(ctx context.Context, imgSvc amiResolver, role string) (string, error) {
	out, err := imgSvc.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("tag:" + tags.ManagedByKey), Values: aws.StringSlice([]string{tags.ManagedByBedrock})},
			{Name: aws.String("tag:" + servingAMIRoleTag), Values: aws.StringSlice([]string{role})},
		},
	}, awsidentifiers.GlobalAccountID)
	if err != nil {
		return "", fmt.Errorf("bedrock: describe %s AMI: %w", role, err)
	}
	if out == nil {
		return "", fmt.Errorf("%w with role %s", ErrServingAMINotFound, role)
	}

	// Serving images are GPU-tagged by design, so nothing is excluded here.
	newestID, _, matches := awsami.SelectNewestImage(out.Images, "")
	if newestID == "" {
		return "", fmt.Errorf("%w with role %s", ErrServingAMINotFound, role)
	}
	if matches > 1 {
		slog.WarnContext(ctx, "bedrock: multiple serving AMIs registered; using newest",
			"role", role, "imageId", newestID, "matches", matches)
	}
	return newestID, nil
}
