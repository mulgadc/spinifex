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

// StoppedConsoleOutputSubject serves the last console output of a stopped
// instance. The node-targeted variant is the subject plus "." and the node ID.
const StoppedConsoleOutputSubject = "ec2.GetStoppedConsoleOutput"

// getConsoleOutputTimeout is the NATS request timeout, overridable in tests so
// the ErrTimeout path can be exercised without a real 5-second wait.
var getConsoleOutputTimeout = 5 * time.Second

// GetConsoleOutput retrieves console output for a specific instance via NATS.
// Routes directly to the node running the instance via ec2.{instanceID}.GetConsoleOutput,
// and when no node runs it, asks for the last output of the stopped instance.
func GetConsoleOutput(ctx context.Context, input *ec2.GetConsoleOutputInput, natsConn *nats.Conn, accountID string) (*ec2.GetConsoleOutputOutput, error) {
	if err := ValidateGetConsoleOutputInput(input); err != nil {
		return nil, err
	}

	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", *input.InstanceId)
	output, err := natsmsg.NATSRequest[ec2.GetConsoleOutputOutput](ctx, natsConn, topic, input, getConsoleOutputTimeout, accountID)
	if errors.Is(err, nats.ErrNoResponders) {
		output, err = natsmsg.NATSRequest[ec2.GetConsoleOutputOutput](ctx, natsConn, StoppedConsoleOutputSubject, input, getConsoleOutputTimeout, accountID)
	}
	if err != nil {
		// No node runs the instance and none answers for a stopped one: terminated
		// or non-existent. A timeout says nothing about the instance.
		if errors.Is(err, nats.ErrNoResponders) {
			return nil, awserrors.IDNotFound(awserrors.ErrorInvalidInstanceIDNotFound, "instance", *input.InstanceId)
		}
		if errors.Is(err, nats.ErrTimeout) {
			slog.ErrorContext(ctx, "GetConsoleOutput: request timed out", "instance_id", *input.InstanceId, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		slog.ErrorContext(ctx, "GetConsoleOutput: request failed", "instance_id", *input.InstanceId, "err", err)
		return nil, err
	}
	return output, nil
}
