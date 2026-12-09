package instance_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/bluebottle/pkg/safecast"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeVolumeCreator stands in for the volume service, recording what a launch
// asked it to create and what it was asked to delete again.
type fakeVolumeCreator struct {
	created  []*ec2.CreateVolumeInput
	deleted  []string
	failFrom int
	metadata *ebsmetadata.Store
}

func (f *fakeVolumeCreator) CreateVolume(ctx context.Context, input *ec2.CreateVolumeInput, accountID string) (*ec2.Volume, error) {
	if f.failFrom > 0 && len(f.created) >= f.failFrom {
		return nil, errors.New("create refused")
	}
	f.created = append(f.created, input)
	id := "vol-data-" + string(rune('a'+len(f.created)-1))
	if f.metadata != nil {
		doc := ebsmetadata.Volume{
			VolumeID: id, TenantID: accountID,
			CapacityGiB: safecast.Int64ToUint64(aws.Int64Value(input.Size)),
			State:       string(ebsprovider.VolumeStateAvailable),
		}
		if err := f.metadata.CreateVolume(ctx, doc); err != nil {
			return nil, err
		}
	}
	return &ec2.Volume{VolumeId: aws.String(id), Size: input.Size}, nil
}

func (f *fakeVolumeCreator) DeleteVolume(_ context.Context, input *ec2.DeleteVolumeInput, _ string) (*ec2.DeleteVolumeOutput, error) {
	f.deleted = append(f.deleted, aws.StringValue(input.VolumeId))
	return &ec2.DeleteVolumeOutput{}, nil
}

// dataVolumeService builds an instance service with a metadata store and the
// fake creator wired in, which is all the data-volume path touches.
func dataVolumeService(t *testing.T, creator *fakeVolumeCreator) *ec2instance.InstanceServiceImpl {
	t.Helper()
	svc := ec2instance.NewProviderRootVolumeTestService(t)
	creator.metadata = svc.MetadataStore()
	svc.SetVolumeCreator(creator)
	return svc
}

func dataMappingInput(devices ...string) *ec2.RunInstancesInput {
	input := &ec2.RunInstancesInput{
		ImageId: aws.String("ami-1"),
		BlockDeviceMappings: []*ec2.BlockDeviceMapping{
			{DeviceName: aws.String(ebsmetadata.RootDeviceName), Ebs: &ec2.EbsBlockDevice{VolumeSize: aws.Int64(8)}},
		},
	}
	for i, device := range devices {
		input.BlockDeviceMappings = append(input.BlockDeviceMappings, &ec2.BlockDeviceMapping{
			DeviceName: aws.String(device),
			Ebs:        &ec2.EbsBlockDevice{VolumeSize: aws.Int64(int64(4 + i))},
		})
	}
	return input
}

// The mapping order the caller gave is the order the volumes are created in,
// and each is attached at the device name the request named.
func TestPrepareDataVolumes_CreatesOnePerMapping(t *testing.T) {
	creator := &fakeVolumeCreator{}
	svc := dataVolumeService(t, creator)
	instance := &vm.VM{AccountID: ec2instance.TestRootAccount}

	infos, err := svc.PrepareDataVolumes(context.Background(), dataMappingInput("/dev/sdf", "/dev/sdg"), instance)
	require.NoError(t, err)
	require.Len(t, infos, 2)
	assert.Equal(t, "/dev/sdf", infos[0].DeviceName)
	assert.Equal(t, "/dev/sdg", infos[1].DeviceName)

	require.Len(t, creator.created, 2)
	assert.Equal(t, int64(4), aws.Int64Value(creator.created[0].Size))
	assert.Equal(t, int64(5), aws.Int64Value(creator.created[1].Size))
	assert.Equal(t, ec2instance.TestRootAZ, aws.StringValue(creator.created[0].AvailabilityZone))

	require.Len(t, instance.EBSRequests.Requests, 2)
	for i, req := range instance.EBSRequests.Requests {
		assert.False(t, req.Boot, "a data volume must not be marked bootable")
		assert.Equal(t, infos[i].VolumeId, req.Name)
		assert.Equal(t, infos[i].DeviceName, req.DeviceName)
		assert.True(t, req.DeleteOnTermination, "a launch-created volume defaults to delete on termination")
	}
}

func TestPrepareDataVolumes_NoMappingsCreatesNothing(t *testing.T) {
	creator := &fakeVolumeCreator{}
	svc := dataVolumeService(t, creator)
	instance := &vm.VM{AccountID: ec2instance.TestRootAccount}

	infos, err := svc.PrepareDataVolumes(context.Background(), dataMappingInput(), instance)
	require.NoError(t, err)
	assert.Empty(t, infos)
	assert.Empty(t, creator.created)
	assert.Empty(t, instance.EBSRequests.Requests)
}

// A launch that fails partway has already created volumes nothing will ever
// attach, so it deletes them rather than leaving them behind.
func TestPrepareDataVolumes_UnwindsWhatItCreated(t *testing.T) {
	creator := &fakeVolumeCreator{failFrom: 1}
	svc := dataVolumeService(t, creator)
	instance := &vm.VM{AccountID: ec2instance.TestRootAccount}

	_, err := svc.PrepareDataVolumes(context.Background(), dataMappingInput("/dev/sdf", "/dev/sdg"), instance)
	require.Error(t, err)
	assert.Len(t, creator.created, 1)
	assert.Equal(t, []string{"vol-data-a"}, creator.deleted)
}

// DeleteOnTermination is what the terminate sweep reads, and the metadata copy
// is what DescribeVolumes reports as the attachment's flag.
func TestPrepareDataVolumes_RecordsDeleteOnTermination(t *testing.T) {
	creator := &fakeVolumeCreator{}
	svc := dataVolumeService(t, creator)
	instance := &vm.VM{AccountID: ec2instance.TestRootAccount}

	input := dataMappingInput("/dev/sdf")
	input.BlockDeviceMappings[1].Ebs.DeleteOnTermination = aws.Bool(false)
	infos, err := svc.PrepareDataVolumes(context.Background(), input, instance)
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.False(t, infos[0].DeleteOnTermination)
	require.Len(t, instance.EBSRequests.Requests, 1)
	assert.False(t, instance.EBSRequests.Requests[0].DeleteOnTermination)

	doc, err := svc.MetadataStore().GetVolume(context.Background(), ec2instance.TestRootAccount, infos[0].VolumeId)
	require.NoError(t, err)
	assert.False(t, doc.DeleteOnTermination)

	kept := &fakeVolumeCreator{}
	keptSvc := dataVolumeService(t, kept)
	keptInfos, err := keptSvc.PrepareDataVolumes(context.Background(), dataMappingInput("/dev/sdf"), &vm.VM{AccountID: ec2instance.TestRootAccount})
	require.NoError(t, err)
	require.Len(t, keptInfos, 1)
	doc, err = keptSvc.MetadataStore().GetVolume(context.Background(), ec2instance.TestRootAccount, keptInfos[0].VolumeId)
	require.NoError(t, err)
	assert.True(t, doc.DeleteOnTermination)
}

// parseDataVolumeParams decides which mappings are data volumes at all.
func TestParseDataVolumeParams_SkipsRootAndEphemeral(t *testing.T) {
	input := &ec2.RunInstancesInput{
		BlockDeviceMappings: []*ec2.BlockDeviceMapping{
			{DeviceName: aws.String("/dev/sdf"), Ebs: &ec2.EbsBlockDevice{VolumeSize: aws.Int64(4)}},
			{DeviceName: aws.String(ebsmetadata.RootDeviceName), Ebs: &ec2.EbsBlockDevice{VolumeSize: aws.Int64(8)}},
			{DeviceName: aws.String("/dev/sdb"), VirtualName: aws.String("ephemeral0")},
		},
	}
	params := ec2instance.ParseDataVolumeParams(input)
	require.Len(t, params, 1)
	assert.Equal(t, "/dev/sdf", params[0].DeviceName)
	assert.Equal(t, int64(4), params[0].SizeGiB)
	assert.True(t, params[0].DeleteOnTermination)
}

// signallingVolumeCreator reports each create it completes.
type signallingVolumeCreator struct {
	*fakeVolumeCreator

	created chan struct{}
}

func (c *signallingVolumeCreator) CreateVolume(ctx context.Context, input *ec2.CreateVolumeInput, accountID string) (*ec2.Volume, error) {
	defer func() { c.created <- struct{}{} }()
	return c.fakeVolumeCreator.CreateVolume(ctx, input, accountID)
}

// A launch that records a data volume while a seal holds the VM's requests
// lock leaves the manager lock free for other launches and state saves.
func TestPrepareDataVolumes_AppendWaitsOutsideTheManagerLock(t *testing.T) {
	creator := &signallingVolumeCreator{fakeVolumeCreator: &fakeVolumeCreator{}, created: make(chan struct{}, 1)}
	svc := ec2instance.NewProviderRootVolumeTestService(t)
	creator.metadata = svc.MetadataStore()
	svc.SetVolumeCreator(creator)
	mgr := svc.VMManager()
	instance := &vm.VM{ID: "i-0000000000000002a", AccountID: ec2instance.TestRootAccount}
	other := &vm.VM{ID: "i-0000000000000002b"}
	mgr.Insert(instance)
	mgr.Insert(other)

	instance.EBSRequests.Mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := svc.PrepareDataVolumes(t.Context(), dataMappingInput("/dev/sdf"), instance)
		done <- err
	}()
	<-creator.created
	assert.Never(t, func() bool { return len(done) > 0 }, 200*time.Millisecond, 20*time.Millisecond,
		"the append must wait while the requests lock is held")

	inspected := make(chan struct{})
	go func() {
		mgr.Inspect(other, func(*vm.VM) {})
		close(inspected)
	}()
	select {
	case <-inspected:
	case <-time.After(2 * time.Second):
		t.Error("the manager lock stayed held while the append waited for the requests lock")
	}
	instance.EBSRequests.Mu.Unlock()
	require.NoError(t, <-done)
	require.Len(t, instance.EBSRequests.Requests, 1)
	assert.Equal(t, "/dev/sdf", instance.EBSRequests.Requests[0].DeviceName)
}
