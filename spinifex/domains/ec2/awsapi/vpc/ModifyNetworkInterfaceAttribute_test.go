package vpc

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
)

func TestModifyNetworkInterfaceAttribute_NilInput(t *testing.T) {
	_, err := ModifyNetworkInterfaceAttribute(context.Background(), nil, nil, "123456789012")
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestModifyNetworkInterfaceAttribute_NilNetworkInterfaceId(t *testing.T) {
	_, err := ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{}, nil, "123456789012")
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestModifyNetworkInterfaceAttribute_EmptyNetworkInterfaceId(t *testing.T) {
	_, err := ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(""),
	}, nil, "123456789012")
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestModifyNetworkInterfaceAttribute_NoAttributes(t *testing.T) {
	_, err := ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-abc123"),
	}, nil, "123456789012")
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestModifyNetworkInterfaceAttribute_SourceDestCheckTrue_PassesValidation(t *testing.T) {
	err := ValidateModifyNetworkInterfaceAttributeInput(&ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-abc123"),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
	})
	assert.NoError(t, err)
}

// The gateway passes false on: the daemon decides it at the feature level.
func TestModifyNetworkInterfaceAttribute_SourceDestCheckFalse_PassesValidation(t *testing.T) {
	err := ValidateModifyNetworkInterfaceAttributeInput(&ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-abc123"),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(false)},
	})
	assert.NoError(t, err)
}

func TestModifyNetworkInterfaceAttribute_NilNATS(t *testing.T) {
	_, err := ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-abc123"),
		Description:        &ec2.AttributeValue{Value: aws.String("desc")},
	}, nil, "123456789012")
	assert.Error(t, err)
}

// AWS rejects the combination before judging any one attribute, so disabling
// source/dest check alongside a description is not reported as Unsupported.
func TestModifyNetworkInterfaceAttribute_CombinationBeforeUnsupported(t *testing.T) {
	err := ValidateModifyNetworkInterfaceAttributeInput(&ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-abc123"),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(false)},
		Description:        &ec2.AttributeValue{Value: aws.String("desc")},
	})
	code, ok := awserrors.ResolveErrorCode(err)
	assert.True(t, ok, "error %v carries no AWS code", err)
	assert.Equal(t, awserrors.ErrorInvalidParameterCombination, code)
}
