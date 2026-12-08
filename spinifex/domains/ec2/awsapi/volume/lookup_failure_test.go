package volume

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
)

// An instance the stopped-instance lookup does not hold and no daemon owns is
// absent. A stopped-instance lookup that cannot be answered is not.
func TestVolumeAttachment_FailedStoppedLookupIsNotNotFound(t *testing.T) {
	attach := func(nc *nats.Conn) error {
		_, err := AttachVolume(context.Background(), &ec2.AttachVolumeInput{
			VolumeId: aws.String("vol-a"), InstanceId: aws.String("i-gone"), Device: aws.String("/dev/sdf"),
		}, nc, "000000000001")
		return err
	}
	detach := func(nc *nats.Conn) error {
		_, err := DetachVolume(context.Background(), &ec2.DetachVolumeInput{
			VolumeId: aws.String("vol-a"), InstanceId: aws.String("i-gone"),
		}, nc, "000000000001")
		return err
	}
	for name, call := range map[string]func(*nats.Conn) error{"AttachVolume": attach, "DetachVolume": detach} {
		t.Run(name, func(t *testing.T) {
			_, absent := testutil.StartTestNATS(t)
			replyAsNode(t, absent, "ec2.DescribeStoppedInstances", "", []byte(`{}`))
			assert.EqualError(t, call(absent), "The instance ID 'i-gone' does not exist: "+awserrors.ErrorInvalidInstanceIDNotFound)

			_, unread := testutil.StartTestNATS(t)
			assert.EqualError(t, call(unread), awserrors.ErrorServerInternal)

			_, malformed := testutil.StartTestNATS(t)
			replyAsNode(t, malformed, "ec2.DescribeStoppedInstances", "", awserrors.GenerateErrorPayload(awserrors.ErrorInvalidInstanceIDMalformed))
			code, _ := awserrors.ResolveErrorCode(call(malformed))
			assert.Equal(t, awserrors.ErrorInvalidInstanceIDMalformed, code)
		})
	}
}

// Without an instance ID, DetachVolume resolves the attachment by describing
// the volume. Only the describe's own NotFound means the volume is absent.
func TestDetachVolume_FailedVolumeDescribeIsNotNotFound(t *testing.T) {
	_, absent := testutil.StartTestNATS(t)
	replyAsNode(t, absent, "ec2.DescribeVolumes", "", awserrors.GenerateErrorPayload(awserrors.ErrorInvalidVolumeNotFound))
	_, err := DetachVolume(context.Background(), &ec2.DetachVolumeInput{VolumeId: aws.String("vol-a")}, absent, "000000000001")
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorInvalidVolumeNotFound, code)

	_, unread := testutil.StartTestNATS(t)
	_, err = DetachVolume(context.Background(), &ec2.DetachVolumeInput{VolumeId: aws.String("vol-a")}, unread, "000000000001")
	assert.EqualError(t, err, awserrors.ErrorServerInternal)
}
