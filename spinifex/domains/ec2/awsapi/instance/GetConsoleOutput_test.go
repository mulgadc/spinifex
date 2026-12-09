package instance

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// No owning daemon is an absent instance; a daemon that does not answer in time
// says nothing about whether the instance exists.
func TestGetConsoleOutput_NotFoundOnlyWithoutResponder(t *testing.T) {
	prev := getConsoleOutputTimeout
	getConsoleOutputTimeout = 20 * time.Millisecond
	t.Cleanup(func() { getConsoleOutputTimeout = prev })
	_, nc := startTestNATSServer(t)

	sub, err := nc.Subscribe("ec2.i-slow.GetConsoleOutput", func(*nats.Msg) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, nc.Flush())

	_, err = GetConsoleOutput(context.Background(), &ec2.GetConsoleOutputInput{InstanceId: aws.String("i-gone")}, nc, "123456789012")
	assert.EqualError(t, err, "The instance ID 'i-gone' does not exist: "+awserrors.ErrorInvalidInstanceIDNotFound)

	_, err = GetConsoleOutput(context.Background(), &ec2.GetConsoleOutputInput{InstanceId: aws.String("i-slow")}, nc, "123456789012")
	assert.EqualError(t, err, awserrors.ErrorServerInternal)
}
