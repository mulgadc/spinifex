package vpc

import (
	"context"
	"encoding/json"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestNATS(t *testing.T) *nats.Conn {
	t.Helper()
	_, nc := testutil.StartTestNATS(t)
	return nc
}

// describeNetworkInterfacesResponder seeds a DescribeNetworkInterfaces NATS
// responder that returns the supplied attachment-id → instance-id mapping.
func describeNetworkInterfacesResponder(ctx context.Context, t *testing.T, nc *nats.Conn, attachID, instanceID, eniID string) {
	t.Helper()
	sub, err := nc.Subscribe("ec2.DescribeNetworkInterfaces", func(msg *nats.Msg) {
		resp := ec2.DescribeNetworkInterfacesOutput{
			NetworkInterfaces: []*ec2.NetworkInterface{
				{
					NetworkInterfaceId: aws.String(eniID),
					Attachment: &ec2.NetworkInterfaceAttachment{
						AttachmentId: aws.String(attachID),
						InstanceId:   aws.String(instanceID),
					},
				},
			},
		}
		data, _ := json.Marshal(resp)
		_ = msg.Respond(data)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

// --- AttachNetworkInterface ---

func TestAttachNetworkInterface_NilInput(t *testing.T) {
	_, err := AttachNetworkInterface(context.Background(), nil, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestAttachNetworkInterface_MissingNetworkInterfaceID(t *testing.T) {
	_, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		InstanceId:  aws.String("i-abc"),
		DeviceIndex: aws.Int64(0),
	}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestAttachNetworkInterface_EmptyNetworkInterfaceID(t *testing.T) {
	_, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(""),
		InstanceId:         aws.String("i-abc"),
		DeviceIndex:        aws.Int64(0),
	}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestAttachNetworkInterface_MissingInstanceID(t *testing.T) {
	_, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-1"),
		DeviceIndex:        aws.Int64(0),
	}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestAttachNetworkInterface_MissingDeviceIndex(t *testing.T) {
	_, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-1"),
		InstanceId:         aws.String("i-abc"),
	}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

// A negative index is refused before any daemon sees it.
func TestAttachNetworkInterface_NegativeDeviceIndex(t *testing.T) {
	_, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-1"),
		InstanceId:         aws.String("i-abc"),
		DeviceIndex:        aws.Int64(-1),
	}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestAttachNetworkInterface_NoResponders(t *testing.T) {
	nc := newTestNATS(t)
	_, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-1"),
		InstanceId:         aws.String("i-no-responder"),
		DeviceIndex:        aws.Int64(0),
	}, nc, testAccountID)
	assert.EqualError(t, err, "The instance ID 'i-no-responder' does not exist: "+awserrors.ErrorInvalidInstanceIDNotFound)
}

func TestAttachNetworkInterface_Success(t *testing.T) {
	nc := newTestNATS(t)

	var received ec2v1.EC2InstanceCommand
	var receivedAccount string
	sub, err := nc.Subscribe("ec2.cmd.i-success", func(msg *nats.Msg) {
		receivedAccount = msg.Header.Get(natsmsg.AccountIDHeader)
		_ = json.Unmarshal(msg.Data, &received)
		data, _ := json.Marshal(ec2.AttachNetworkInterfaceOutput{
			AttachmentId: aws.String("eni-attach-xyz"),
		})
		_ = msg.Respond(data)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	out, err := AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-feedface"),
		InstanceId:         aws.String("i-success"),
		DeviceIndex:        aws.Int64(2),
	}, nc, testAccountID)

	require.NoError(t, err)
	require.NotNil(t, out.AttachmentId)
	assert.Equal(t, "eni-attach-xyz", *out.AttachmentId)
	assert.Equal(t, testAccountID, receivedAccount)
	assert.True(t, received.Attributes.AttachENI)
	require.NotNil(t, received.AttachENIData)
	assert.Equal(t, "eni-feedface", received.AttachENIData.NetworkInterfaceID)
	assert.Equal(t, int64(2), received.AttachENIData.DeviceIndex)
	assert.Equal(t, "i-success", received.ID)
}

func TestAttachNetworkInterface_DaemonErrorResponse(t *testing.T) {
	nc := newTestNATS(t)

	sub, err := nc.Subscribe("ec2.cmd.i-err", func(msg *nats.Msg) {
		_ = msg.Respond(awserrors.GenerateErrorPayload(awserrors.ErrorIncorrectInstanceState))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-bad"),
		InstanceId:         aws.String("i-err"),
		DeviceIndex:        aws.Int64(0),
	}, nc, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorIncorrectInstanceState)
}

// The daemon's AWS error text must reach the client alongside the code.
func TestAttachNetworkInterface_DaemonErrorKeepsMessage(t *testing.T) {
	nc := newTestNATS(t)
	const text = "Instance 'i-msg' already has an interface attached at device index '1'."

	sub, err := nc.Subscribe("ec2.cmd.i-msg", func(msg *nats.Msg) {
		_ = msg.Respond(awserrors.GenerateErrorPayloadWithMessage(awserrors.ErrorInvalidParameterValue, text))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-msg"),
		InstanceId:         aws.String("i-msg"),
		DeviceIndex:        aws.Int64(1),
	}, nc, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, text, msg)
}

func TestAttachNetworkInterface_MalformedDaemonResponse(t *testing.T) {
	nc := newTestNATS(t)

	sub, err := nc.Subscribe("ec2.cmd.i-malformed", func(msg *nats.Msg) {
		_ = msg.Respond([]byte("not-json"))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = AttachNetworkInterface(context.Background(), &ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String("eni-bad"),
		InstanceId:         aws.String("i-malformed"),
		DeviceIndex:        aws.Int64(0),
	}, nc, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorServerInternal)
}

// --- DetachNetworkInterface ---

func TestDetachNetworkInterface_NilInput(t *testing.T) {
	_, err := DetachNetworkInterface(context.Background(), nil, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestDetachNetworkInterface_MissingAttachmentID(t *testing.T) {
	_, err := DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestDetachNetworkInterface_EmptyAttachmentID(t *testing.T) {
	_, err := DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String(""),
	}, nil, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestDetachNetworkInterface_UnknownAttachment(t *testing.T) {
	nc := newTestNATS(t)

	sub, err := nc.Subscribe("ec2.DescribeNetworkInterfaces", func(msg *nats.Msg) {
		data, _ := json.Marshal(ec2.DescribeNetworkInterfacesOutput{})
		_ = msg.Respond(data)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-missing"),
	}, nc, testAccountID)
	assert.EqualError(t, err, "The interface attachment 'eni-attach-missing' does not exist.: "+awserrors.ErrorInvalidAttachmentIDNotFound)
}

func TestDetachNetworkInterface_DescribeErrorResponse(t *testing.T) {
	nc := newTestNATS(t)

	sub, err := nc.Subscribe("ec2.DescribeNetworkInterfaces", func(msg *nats.Msg) {
		_ = msg.Respond(awserrors.GenerateErrorPayload(awserrors.ErrorServerInternal))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-1"),
	}, nc, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorServerInternal)
}

func TestDetachNetworkInterface_AttachmentWithoutInstance(t *testing.T) {
	nc := newTestNATS(t)

	sub, err := nc.Subscribe("ec2.DescribeNetworkInterfaces", func(msg *nats.Msg) {
		resp := ec2.DescribeNetworkInterfacesOutput{
			NetworkInterfaces: []*ec2.NetworkInterface{
				{
					NetworkInterfaceId: aws.String("eni-orphan"),
					Attachment: &ec2.NetworkInterfaceAttachment{
						AttachmentId: aws.String("eni-attach-orphan"),
					},
				},
			},
		}
		data, _ := json.Marshal(resp)
		_ = msg.Respond(data)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-orphan"),
	}, nc, testAccountID)
	assert.EqualError(t, err, "The interface attachment 'eni-attach-orphan' does not exist.: "+awserrors.ErrorInvalidAttachmentIDNotFound)
}

func TestDetachNetworkInterface_NoResponders(t *testing.T) {
	nc := newTestNATS(t)
	describeNetworkInterfacesResponder(context.Background(), t, nc, "eni-attach-1", "i-no-daemon", "eni-1")

	_, err := DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-1"),
	}, nc, testAccountID)
	assert.EqualError(t, err, "The instance ID 'i-no-daemon' does not exist: "+awserrors.ErrorInvalidInstanceIDNotFound)
}

func TestDetachNetworkInterface_Success(t *testing.T) {
	nc := newTestNATS(t)
	describeNetworkInterfacesResponder(context.Background(), t, nc, "eni-attach-ok", "i-detach", "eni-detachable")

	var received ec2v1.EC2InstanceCommand
	var receivedAccount string
	sub, err := nc.Subscribe("ec2.cmd.i-detach", func(msg *nats.Msg) {
		receivedAccount = msg.Header.Get(natsmsg.AccountIDHeader)
		_ = json.Unmarshal(msg.Data, &received)
		data, _ := json.Marshal(ec2.DetachNetworkInterfaceOutput{})
		_ = msg.Respond(data)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-ok"),
		Force:        aws.Bool(true),
	}, nc, testAccountID)
	require.NoError(t, err)

	assert.Equal(t, testAccountID, receivedAccount)
	assert.True(t, received.Attributes.DetachENI)
	require.NotNil(t, received.DetachENIData)
	assert.Equal(t, "eni-attach-ok", received.DetachENIData.AttachmentID)
	assert.True(t, received.DetachENIData.Force)
	assert.Equal(t, "i-detach", received.ID)
}

func TestDetachNetworkInterface_DaemonErrorResponse(t *testing.T) {
	nc := newTestNATS(t)
	describeNetworkInterfacesResponder(context.Background(), t, nc, "eni-attach-err", "i-err", "eni-x")

	sub, err := nc.Subscribe("ec2.cmd.i-err", func(msg *nats.Msg) {
		_ = msg.Respond(awserrors.GenerateErrorPayload(awserrors.ErrorIncorrectInstanceState))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-err"),
	}, nc, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorIncorrectInstanceState)
}

func TestDetachNetworkInterface_MalformedDaemonResponse(t *testing.T) {
	nc := newTestNATS(t)
	describeNetworkInterfacesResponder(context.Background(), t, nc, "eni-attach-bad", "i-bad", "eni-bad")

	sub, err := nc.Subscribe("ec2.cmd.i-bad", func(msg *nats.Msg) {
		_ = msg.Respond([]byte("not-json"))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = DetachNetworkInterface(context.Background(), &ec2.DetachNetworkInterfaceInput{
		AttachmentId: aws.String("eni-attach-bad"),
	}, nc, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorServerInternal)
}
