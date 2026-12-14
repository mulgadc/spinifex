package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2volume "github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// volumeReadFailingStore fails every volume document read with an error that
// is not a missing key.
type volumeReadFailingStore struct {
	*objectstore.MemoryObjectStore
}

func (s *volumeReadFailingStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	if strings.Contains(aws.StringValue(input.Key), "/volumes/") {
		return nil, errors.New("predastore: connection reset")
	}
	return s.MemoryObjectStore.GetObject(ctx, input)
}

// Only a volume document that is not there is InvalidVolume.NotFound. A read
// that fails says nothing about the volume.
func TestAttachVolume_FailedVolumeReadIsNotNotFound(t *testing.T) {
	t.Parallel()
	daemon, store := createFullTestDaemonWithStore(t, sharedNATSURL)
	instanceID := "i-attach-vol-readfail"
	daemon.vmMgr.Insert(&vm.VM{
		ID: instanceID, Status: vm.StateRunning, AccountID: testAccountID,
		InstanceType: getTestInstanceType(t), Instance: &ec2.Instance{}, QMPClient: &qmp.QMPClient{},
	})
	attach := func() string {
		body, err := json.Marshal(ec2v1.EC2InstanceCommand{
			ID:               instanceID,
			Attributes:       ec2v1.EC2CommandAttributes{AttachVolume: true},
			AttachVolumeData: &ec2v1.AttachVolumeData{VolumeID: "vol-readfail"},
		})
		require.NoError(t, err)
		reply := requestHandler(t, daemon.natsConn, "ec2.cmd."+instanceID, daemon.handleEC2Events, testAccountID, body)
		code, _ := decodeError(t, reply.Data)["Code"].(string)
		return code
	}

	assert.Equal(t, awserrors.ErrorInvalidVolumeNotFound, attach())

	daemon.volumeService = ec2volume.NewVolumeServiceImplWithStore(daemon.config, &volumeReadFailingStore{store}, daemon.natsConn)
	assert.Equal(t, awserrors.ErrorServerInternal, attach())
}

// A stopped-instance record the shared store does not hold is an absent
// instance. A store that cannot be read says nothing about the instance.
func TestHandleEC2CreateImage_FailedStoppedReadIsNotNotFound(t *testing.T) {
	t.Parallel()
	createImage := func(t *testing.T, store *vmmock.StateStore, id string) string {
		d := daemonWithFakeStateStore(t, store)
		body, err := json.Marshal(&ec2.CreateImageInput{InstanceId: aws.String(id), Name: aws.String("readfail")})
		require.NoError(t, err)
		reply := requestHandler(t, d.natsConn, "ec2.CreateImage."+id, asMsgHandler(d.handleEC2CreateImage), testAccountID, body)
		code, _ := decodeError(t, reply.Data)["Code"].(string)
		return code
	}

	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, createImage(t, vmmock.New(), "i-image-absent"))

	unreadable := vmmock.New()
	unreadable.LoadStoppedErr = errors.New("nats: timeout")
	assert.Equal(t, awserrors.ErrorServerInternal, createImage(t, unreadable, "i-image-unreadable"))

	legacy := vmmock.New()
	legacy.Stopped["i-image-legacy"] = stoppedVMFixture("i-image-legacy", testAccountID)
	legacy.UpdateStoppedErr = errors.New("nats: timeout")
	assert.Equal(t, awserrors.ErrorServerInternal, createImage(t, legacy, "i-image-legacy"))
}
