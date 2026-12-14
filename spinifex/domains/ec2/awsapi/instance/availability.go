package instance

import (
	"context"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/nats-io/nats.go"
)

// InstanceTypeAvailability is the EC2 projection of which instance types the
// cluster's nodes run, for a domain that must not offer or launch a type no
// node runs. It reads the same fan-out as DescribeInstanceTypes.
type InstanceTypeAvailability struct {
	NATS *nats.Conn
	// NodeIDs returns the configured node set when it is called, so a node
	// that joins later is waited on too.
	NodeIDs func() []string
}

// RunningTypes returns every instance type one or more nodes run. An answer
// from no node is an error, never an empty set.
func (a InstanceTypeAvailability) RunningTypes(ctx context.Context) (map[string]bool, error) {
	nodeIDs := a.nodeIDs()
	out, err := DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{},
		a.NATS, max(len(nodeIDs), 1), nodeIDs, awsidentifiers.GlobalAccountID)
	if err != nil {
		return nil, err
	}
	running := make(map[string]bool, len(out.InstanceTypes))
	for _, info := range out.InstanceTypes {
		if info != nil && info.InstanceType != nil {
			running[*info.InstanceType] = true
		}
	}
	if len(running) == 0 {
		return nil, awserrors.WithRetryAfter(
			awserrors.Errorf(awserrors.ErrorServiceUnavailable, "no node reported an instance type"),
			describeIncompleteRetryAfter)
	}
	return running, nil
}

// Runs reports whether a node runs instanceType. False means every configured
// node answered and none runs it. Any answer short of that is a retryable
// ServiceUnavailable error.
func (a InstanceTypeAvailability) Runs(ctx context.Context, instanceType string) (bool, error) {
	nodeIDs := a.nodeIDs()
	_, err := DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{InstanceTypes: []*string{&instanceType}},
		a.NATS, max(len(nodeIDs), 1), nodeIDs, awsidentifiers.GlobalAccountID)
	switch {
	case err == nil:
		return true, nil
	case awserrors.IsErrorCode(err, awserrors.ErrorInvalidInstanceType):
		return false, nil
	case awserrors.IsErrorCode(err, awserrors.ErrorServiceUnavailable):
		return false, err
	default:
		return false, awserrors.WithRetryAfter(
			awserrors.Errorf(awserrors.ErrorServiceUnavailable, "cannot confirm instance type %s: %v", instanceType, err),
			describeIncompleteRetryAfter)
	}
}

func (a InstanceTypeAvailability) nodeIDs() []string {
	if a.NodeIDs == nil {
		return nil
	}
	return a.NodeIDs()
}
