package awsapi

import (
	"context"
	encodingxml "encoding/xml"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// The listener attribute shapes live in the domain, because aws-sdk-go v1's
// elbv2 package has none.
type (
	DescribeListenerAttributesInput  = elbv2domain.DescribeListenerAttributesInput
	DescribeListenerAttributesOutput = elbv2domain.DescribeListenerAttributesOutput
	ListenerAttribute                = elbv2domain.ListenerAttribute
)

// ValidateDescribeListenerAttributesInput rejects a nil input with InvalidParameterValue and a
// missing ListenerArn with MissingParameter.
func ValidateDescribeListenerAttributesInput(input *DescribeListenerAttributesInput) error {
	if input == nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.ListenerArn == nil || *input.ListenerArn == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	return nil
}

// tcpIdleTimeoutDefault is the AWS default tcp.idle_timeout.seconds of a TCP listener.
const tcpIdleTimeoutDefault = "350"

// isGatewayListenerArn reports a gateway listener. Only those exist at the
// level where every daemon serves the listener attribute subjects.
func isGatewayListenerArn(arn string) bool {
	return strings.Contains(arn, ":listener/gwy/")
}

// DescribeListenerAttributes returns a gateway listener's stored attributes.
// For other listeners it returns the protocol's defaults, which are not stored.
func DescribeListenerAttributes(ctx context.Context, input *DescribeListenerAttributesInput, natsConn *nats.Conn, accountID string) (DescribeListenerAttributesOutput, error) {
	if err := ValidateDescribeListenerAttributesInput(input); err != nil {
		return DescribeListenerAttributesOutput{}, err
	}
	svc := elbv2domain.NewNATSELBv2Service(natsConn)
	if isGatewayListenerArn(*input.ListenerArn) {
		out, err := svc.DescribeListenerAttributes(ctx, input, accountID)
		if err != nil {
			return DescribeListenerAttributesOutput{}, err
		}
		return *out, nil
	}
	result, err := svc.DescribeListeners(ctx, &elbv2.DescribeListenersInput{ListenerArns: []*string{input.ListenerArn}}, accountID)
	if err != nil {
		return DescribeListenerAttributesOutput{}, err
	}
	if len(result.Listeners) == 0 {
		return DescribeListenerAttributesOutput{}, awserrors.Errorf(awserrors.ErrorELBv2ListenerNotFound, "One or more listeners not found")
	}
	attrs := []ListenerAttribute{}
	if aws.StringValue(result.Listeners[0].Protocol) == elbv2.ProtocolEnumTcp {
		attrs = append(attrs, ListenerAttribute{Key: aws.String("tcp.idle_timeout.seconds"), Value: aws.String(tcpIdleTimeoutDefault)})
	}
	return DescribeListenerAttributesOutput{Attributes: attrs}, nil
}

// describeListenerAttributesResponse is encoded with encoding/xml because the SDK
// builder emits sibling elements in map order, and AWS emits Key before Value.
type describeListenerAttributesResponse struct {
	XMLName encodingxml.Name `xml:"DescribeListenerAttributesResponse"`
	Result  struct {
		Attributes struct {
			Members []ListenerAttribute `xml:"member"`
		} `xml:"Attributes"`
	} `xml:"DescribeListenerAttributesResult"`
	RequestID string `xml:"ResponseMetadata>RequestId"`
}

// marshalDescribeListenerAttributes renders out in the Query envelope with each
// attribute's elements in declaration order.
func marshalDescribeListenerAttributes(out DescribeListenerAttributesOutput, requestID string) ([]byte, error) {
	var resp describeListenerAttributesResponse
	resp.Result.Attributes.Members = out.Attributes
	resp.RequestID = requestID
	return encodingxml.Marshal(resp)
}
