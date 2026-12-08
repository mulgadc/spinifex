package volume

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// interleavingStore runs between once, after the first read of key returns
// and before the caller can write, standing in for a writer on another node.
type interleavingStore struct {
	objectstore.ObjectStore

	key     string
	once    sync.Once
	between func()
}

func (s *interleavingStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := s.ObjectStore.GetObject(ctx, input)
	if aws.StringValue(input.Key) == s.key {
		s.once.Do(s.between)
	}
	return out, err
}

func (s *interleavingStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	return s.ObjectStore.(objectstore.ConditionalPutter).PutObjectIf(ctx, input, cond)
}

// A state change and a tag write that commit between the mirror's read and its
// write are kept: the mirror's write is refused and it applies its tag again
// to the new document.
func TestVolumeTagMirror_KeepsInterleavedWrites(t *testing.T) {
	ctx := context.Background()
	store := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", store)
	volumeID := "vol-interleavetag1"
	seedVolume(t, svc, volumeID, "available", "")

	interleaved := false
	other := ebsmetadata.NewStore(store, "test-bucket")
	svc.metadata = ebsmetadata.NewStore(&interleavingStore{
		ObjectStore: store,
		key:         metadataKey(t, volumeID),
		between: func() {
			interleaved = true
			_, err := other.UpdateVolume(ctx, testVolAccountID, volumeID, func(v *ebsmetadata.Volume) error {
				v.State, v.AttachedInstance, v.AttachedAt = "in-use", "i-interleaved0001", time.Now().UTC()
				v.Tags = map[string]string{"b": "2"}
				return nil
			})
			require.NoError(t, err)
		},
	}, "test-bucket")

	require.NoError(t, svc.ApplyRecordTags(&ec2.CreateTagsInput{
		Resources: []*string{aws.String(volumeID)},
		Tags:      []*ec2.Tag{{Key: aws.String("a"), Value: aws.String("1")}},
	}, testVolAccountID))

	require.True(t, interleaved, "the concurrent write must land inside the mirror's read-then-put")
	final, err := other.GetVolume(ctx, testVolAccountID, volumeID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"a": "1", "b": "2"}, final.Tags, "the interleaved tag b is kept")
	assert.Equal(t, "in-use", final.State, "the interleaved attach is kept")
	assert.Equal(t, "i-interleaved0001", final.AttachedInstance)
}
