package awsapi

import (
	"context"
	"errors"

	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

type (
	ModifyListenerAttributesInput  = elbv2domain.ModifyListenerAttributesInput
	ModifyListenerAttributesOutput = elbv2domain.ModifyListenerAttributesOutput
)

// ValidateModifyListenerAttributesInput rejects a nil input with InvalidParameterValue, a
// missing ListenerArn with MissingParameter and missing Attributes with ValidationError.
func ValidateModifyListenerAttributesInput(input *ModifyListenerAttributesInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.ListenerArn == nil || *input.ListenerArn == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.Attributes) == 0 {
		return awserrors.Errorf(awserrors.ErrorValidationError,
			"1 validation error detected: Value null at 'attributes' failed to satisfy constraint: Member must not be null")
	}
	return nil
}

// ModifyListenerAttributes stores the attributes of a gateway listener. Other
// listeners do not store attributes, so their request is echoed back.
func ModifyListenerAttributes(ctx context.Context, input *ModifyListenerAttributesInput, natsConn *nats.Conn, accountID string) (ModifyListenerAttributesOutput, error) {
	if err := ValidateModifyListenerAttributesInput(input); err != nil {
		return ModifyListenerAttributesOutput{}, err
	}
	if !isGatewayListenerArn(*input.ListenerArn) {
		return ModifyListenerAttributesOutput{Attributes: input.Attributes}, nil
	}
	out, err := elbv2domain.NewNATSELBv2Service(natsConn).ModifyListenerAttributes(ctx, input, accountID)
	if err != nil {
		return ModifyListenerAttributesOutput{}, err
	}
	return *out, nil
}
