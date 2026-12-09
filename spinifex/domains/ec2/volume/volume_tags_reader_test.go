package volume

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2tags "github.com/mulgadc/spinifex/spinifex/domains/ec2/tags"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// describeVolumeRows returns DescribeTags' volume rows for account, read by a
// tags service wired to svc as the daemon wires it.
func describeVolumeRows(t *testing.T, svc *VolumeServiceImpl, cfg *config.Config, store objectstore.ObjectStore, account string, filters ...*ec2.Filter) map[string]map[string]string {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := ec2tags.GetOrCreateTagsBucket(t.Context(), js)
	require.NoError(t, err)
	tags := ec2tags.NewTagsServiceImplWithStore(cfg, store, kv)
	tags.SetVolumeTagReader(svc)

	out, err := tags.DescribeTags(t.Context(), &ec2.DescribeTagsInput{Filters: filters}, account)
	require.NoError(t, err)
	rows := map[string]map[string]string{}
	for _, tag := range out.Tags {
		id := aws.StringValue(tag.ResourceId)
		if rows[id] == nil {
			rows[id] = map[string]string{}
		}
		rows[id][aws.StringValue(tag.Key)] = aws.StringValue(tag.Value)
	}
	return rows
}

// TestVolumeTags_SnapshotBackedCreateVolumeTagsReachDescribeTags covers the
// snapshot path of CreateVolume, and that another account reads no row.
func TestVolumeTags_SnapshotBackedCreateVolumeTagsReachDescribeTags(t *testing.T) {
	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{AZ: providerTestAZ, Predastore: config.PredastoreConfig{Bucket: "test-bucket"}}
	svc := NewVolumeServiceImplWithStore(cfg, store, nil)
	svc.SetEBSProvider(newSnapshotSourceProvider())
	writeSnapshotMetadata(t, store, "snap-src", "vol-origin", "000000000001", 8)

	created, err := svc.CreateVolume(context.Background(), &ec2.CreateVolumeInput{
		Size: aws.Int64(8), AvailabilityZone: aws.String(providerTestAZ), SnapshotId: aws.String("snap-src"),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String(ec2.ResourceTypeVolume),
			Tags:         []*ec2.Tag{{Key: aws.String("Name"), Value: aws.String("restored")}},
		}},
	}, "000000000001")
	require.NoError(t, err)
	volumeID := aws.StringValue(created.VolumeId)
	byID := &ec2.Filter{Name: aws.String("resource-id"), Values: []*string{created.VolumeId}}

	want := map[string]map[string]string{volumeID: {"Name": "restored"}}
	assert.Equal(t, want, describeVolumeRows(t, svc, cfg, store, "000000000001"))
	assert.Equal(t, want, describeVolumeRows(t, svc, cfg, store, "000000000001", byID))

	assert.Empty(t, describeVolumeRows(t, svc, cfg, store, "000000000002"))
	assert.Empty(t, describeVolumeRows(t, svc, cfg, store, "000000000002", byID))
}

// countingStore counts the volume documents read, to show how many records a
// DescribeTags page fetches.
type countingStore struct {
	*objectstore.MemoryObjectStore

	volumeReads atomic.Int64
}

func (c *countingStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	if strings.Contains(aws.StringValue(input.Key), "/ebsmetadata/v2/volumes/") {
		c.volumeReads.Add(1)
	}
	return c.MemoryObjectStore.GetObject(ctx, input)
}

func TestVolumeTags_DescribeTagsPageReadsOnlyItsVolumeDocuments(t *testing.T) {
	store := &countingStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	cfg := &config.Config{AZ: providerTestAZ, Predastore: config.PredastoreConfig{Bucket: "test-bucket"}}
	svc := NewVolumeServiceImplWithStore(cfg, store, nil)
	const volumes = 12
	for i := range volumes {
		seedVolumeDocument(t, store, ebsmetadata.Volume{VolumeID: fmt.Sprintf("vol-%017d", i), Tags: map[string]string{"Name": "data"}})
	}
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := ec2tags.GetOrCreateTagsBucket(t.Context(), js)
	require.NoError(t, err)
	tags := ec2tags.NewTagsServiceImplWithStore(cfg, store, kv)
	tags.SetVolumeTagReader(svc)

	input := &ec2.DescribeTagsInput{MaxResults: aws.Int64(5)}
	var seen []string
	for range volumes {
		store.volumeReads.Store(0)
		out, err := tags.DescribeTags(t.Context(), input, testVolAccountID)
		require.NoError(t, err)
		assert.LessOrEqual(t, store.volumeReads.Load(), int64(5), "a page reads at most MaxResults volume documents")
		for _, tag := range out.Tags {
			seen = append(seen, aws.StringValue(tag.ResourceId))
		}
		if out.NextToken == nil {
			break
		}
		input.NextToken = out.NextToken
	}
	assert.Len(t, seen, volumes, "the pages together return every volume once")
	assert.True(t, slices.IsSorted(seen))
	assert.Len(t, slices.Compact(seen), volumes)
}
