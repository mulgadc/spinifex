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

// ValidateGetConsoleOutputInput rejects a nil input with InvalidParameterValue and a missing
// InstanceId with MissingParameter.
func ValidateGetConsoleOutputInput(input *ec2.GetConsoleOutputInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.InstanceId == nil || *input.InstanceId == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	return nil
}

// GetConsoleOutput retrieves console output for a specific instance via NATS.
// Routes directly to the node running the instance via ec2.{instanceID}.GetConsoleOutput.
func GetConsoleOutput(ctx context.Context, input *ec2.GetConsoleOutputInput, natsConn *nats.Conn, accountID string) (*ec2.GetConsoleOutputOutput, error) {
	if err := ValidateGetConsoleOutputInput(input); err != nil {
		return nil, err
	}

	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", *input.InstanceId)
	output, err := natsmsg.NATSRequest[ec2.GetConsoleOutputOutput](ctx, natsConn, topic, input, 5*time.Second, accountID)
	if err != nil {
		// No daemon subscription or timeout: stopped/terminated/non-existent instances all surface as NotFound.
		if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, nats.ErrTimeout) {
			return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", *input.InstanceId)
		}
		slog.ErrorContext(ctx, "GetConsoleOutput: request failed", "instance_id", *input.InstanceId, "err", err)
		return nil, err
	}
	return output, nil
}
