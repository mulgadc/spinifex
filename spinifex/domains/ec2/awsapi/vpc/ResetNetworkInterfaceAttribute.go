package vpc

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// ResetNetworkInterfaceAttribute sets sourceDestCheck back to true, its
// default, through the same write as ModifyNetworkInterfaceAttribute.
func ResetNetworkInterfaceAttribute(ctx context.Context, input *ec2.ResetNetworkInterfaceAttributeInput, natsConn *nats.Conn, accountID string) (ec2.ResetNetworkInterfaceAttributeOutput, error) {
	var output ec2.ResetNetworkInterfaceAttributeOutput
	if input == nil {
		return output, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	// AWS takes the attribute as a bare flag and checks it before the interface.
	if input.SourceDestCheck == nil {
		return output, awserrors.Errorf(awserrors.ErrorInvalidParameterCombination, "No attributes specified.")
	}
	if *input.SourceDestCheck != "" {
		return output, awserrors.Errorf(awserrors.ErrorInvalidRequest, "The request received was invalid.")
	}
	if aws.StringValue(input.NetworkInterfaceId) == "" {
		return output, errors.New(awserrors.ErrorMissingParameter)
	}

	// Describe first: it refuses a malformed ID with its own code.
	if _, err := DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{NetworkInterfaceIds: []*string{input.NetworkInterfaceId}}, natsConn, accountID); err != nil {
		return output, err
	}
	if _, err := ec2vpc.NewNATSVPCService(natsConn).ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: input.NetworkInterfaceId,
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
	}, accountID); err != nil {
		return output, err
	}
	return output, nil
}
