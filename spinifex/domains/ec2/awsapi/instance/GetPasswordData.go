package instance

import (
	"context"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// getPasswordDataTimeout is the NATS request timeout, overridable in tests so
// the ErrTimeout path can be exercised without a real 5-second wait.
var getPasswordDataTimeout = 5 * time.Second

// ValidateGetPasswordDataInput rejects a nil input with InvalidParameterValue and a missing
// InstanceId with MissingParameter.
func ValidateGetPasswordDataInput(input *ec2.GetPasswordDataInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.InstanceId == nil || *input.InstanceId == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	return nil
}

// GetPasswordData retrieves the Windows administrator password ciphertext
// for a specific instance via NATS. Routes directly to the node running the
// instance via ec2.{instanceID}.GetPasswordData.
func GetPasswordData(ctx context.Context, input *ec2.GetPasswordDataInput, natsConn *nats.Conn, accountID string) (*ec2.GetPasswordDataOutput, error) {
	if err := ValidateGetPasswordDataInput(input); err != nil {
		return nil, err
	}

	topic := fmt.Sprintf("ec2.%s.GetPasswordData", *input.InstanceId)
	output, err := natsmsg.NATSRequest[ec2.GetPasswordDataOutput](ctx, natsConn, topic, input, getPasswordDataTimeout, accountID)
	if err != nil {
		// No daemon subscription: stopped/terminated/non-existent instances all
		// surface as NotFound. A timeout says nothing about the instance.
		if errors.Is(err, nats.ErrNoResponders) {
			return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", *input.InstanceId)
		}
		if errors.Is(err, nats.ErrTimeout) {
			slog.ErrorContext(ctx, "GetPasswordData: request timed out", "instance_id", *input.InstanceId, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		slog.ErrorContext(ctx, "GetPasswordData: request failed", "instance_id", *input.InstanceId, "err", err)
		return nil, err
	}
	return output, nil
}
