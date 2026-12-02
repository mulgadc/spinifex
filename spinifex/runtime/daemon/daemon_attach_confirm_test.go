package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2volume "github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingPutStore counts conditional writes and fails them with err.
type countingPutStore struct {
	*objectstore.MemoryObjectStore

	mu   sync.Mutex
	puts int
	err  error
}

func (s *countingPutStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	s.mu.Lock()
	s.puts++
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.MemoryObjectStore.PutObjectIf(ctx, input, cond)
}

// A repeated attach answers success only while the guest holds the disk and
// a confirming write lands; otherwise it rewrites nothing.
func TestAttachVolume_RepeatedAttachConfirmsTheGuestHoldsTheDisk(t *testing.T) {
	writeErr := errors.New("predastore unavailable")
	cases := []struct {
		name      string
		mapping   []vm.EBSRequest
		writeErr  error
		wantCode  string
		wantPuts  int
	}{
		{name: "after a detach whose unpublish failed",
			mapping:  []vm.EBSRequest{{Name: "vol-repeat", DeviceName: "/dev/sdf", Detaching: true}},
			wantCode: "VolumeInUse"},
		{name: "after a detach whose metadata write was refused",
			wantCode: "VolumeInUse"},
		{name: "with a confirming write that fails",
			mapping:  []vm.EBSRequest{{Name: "vol-repeat", DeviceName: "/dev/sdf"}},
			writeErr: writeErr, wantCode: "ServerInternal", wantPuts: 1},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			daemon, mem := createFullTestDaemonWithStore(t, sharedNATSURL)
			store := &countingPutStore{MemoryObjectStore: mem}
			daemon.volumeService = ec2volume.NewVolumeServiceImplWithStore(daemon.config, store, daemon.natsConn)
			daemon.volumeService.SetEBSProvider(daemon.ebsProvider)

			instanceID := fmt.Sprintf("i-repeat-attach-%d", i)
			daemon.vmMgr.Insert(&vm.VM{
				ID: instanceID, Status: vm.StateRunning, AccountID: testAccountID,
				InstanceType: getTestInstanceType(t), Instance: &ec2.Instance{}, QMPClient: &qmp.QMPClient{},
				EBSRequests: vm.EBSRequests{Requests: tc.mapping},
			})
			doc := ebsmetadata.Volume{
				VolumeID: "vol-repeat", CapacityGiB: 10, State: "in-use", TenantID: testAccountID,
				AttachedInstance: instanceID, DeviceName: "/dev/sdf", AttachedAt: time.Unix(1_700_000_000, 0).UTC(),
			}
			seedVolumeConfig(t, daemon, mem, doc)
			store.err = tc.writeErr

			sub, err := daemon.natsConn.Subscribe("ec2.cmd."+instanceID, daemon.handleEC2Events)
			require.NoError(t, err)
			defer func() { _ = sub.Unsubscribe() }()
			cmd, err := json.Marshal(ec2v1.EC2InstanceCommand{
				ID:               instanceID,
				Attributes:       ec2v1.EC2CommandAttributes{AttachVolume: true},
				AttachVolumeData: &ec2v1.AttachVolumeData{VolumeID: "vol-repeat", Device: "/dev/sdf"},
			})
			require.NoError(t, err)

			resp, err := natsRequest(daemon.natsConn, "ec2.cmd."+instanceID, cmd, 5*time.Second)
			require.NoError(t, err)

			assert.Contains(t, string(resp.Data), tc.wantCode)
			assert.Equal(t, tc.wantPuts, store.puts)
			after, err := ebsmetadata.NewStore(mem, daemon.config.Predastore.Bucket).GetVolume(context.Background(), testAccountID, "vol-repeat")
			require.NoError(t, err)
			assert.Equal(t, instanceID, after.AttachedInstance)
			assert.True(t, after.AttachedAt.Equal(doc.AttachedAt), "the attachment is not rewritten")
		})
	}
}
