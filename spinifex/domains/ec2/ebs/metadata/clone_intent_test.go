package ebsmetadata_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const intentBucket = "control-plane"

func putRaw(t *testing.T, objects *objectstore.MemoryObjectStore, key string, data []byte) {
	t.Helper()
	_, err := objects.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(intentBucket), Key: aws.String(key), Body: strings.NewReader(string(data)),
	})
	require.NoError(t, err)
}

// The lister reads one account's intents and reports the ones it cannot
// trust, including an intent filed under the wrong account.
func TestListCloneIntentsPartial(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	objects := objectstore.NewMemoryObjectStore()
	store := ebsmetadata.NewStore(objects, intentBucket)
	for _, intent := range []ebsmetadata.CloneIntent{
		{AccountID: "000000000000", VolumeID: "vol-a", SnapshotID: "snap-1"},
		{AccountID: "000000000000", VolumeID: "vol-b", SnapshotID: "snap-2"},
		{AccountID: "000000000001", VolumeID: "vol-other", SnapshotID: "snap-1"},
	} {
		require.NoError(t, store.CreateCloneIntent(ctx, intent))
	}
	corruptKey, err := ebsmetadata.CloneIntentKey("000000000000", "vol-corrupt")
	require.NoError(t, err)
	putRaw(t, objects, corruptKey, []byte("{not json"))
	require.NoError(t, store.CreateCloneIntent(ctx, ebsmetadata.CloneIntent{AccountID: "000000000000", VolumeID: "vol-blank"}))
	misfiled, err := json.Marshal(ebsmetadata.CloneIntent{
		SchemaVersion: ebsmetadata.SchemaVersion, AccountID: "000000000001", VolumeID: "vol-misfiled", SnapshotID: "snap-1",
	})
	require.NoError(t, err)
	misfiledKey, err := ebsmetadata.CloneIntentKey("000000000000", "vol-misfiled")
	require.NoError(t, err)
	putRaw(t, objects, misfiledKey, misfiled)

	intents, unreadable, err := store.ListCloneIntentsPartial(ctx, "000000000000")
	require.NoError(t, err)
	var ids []string
	for _, intent := range intents {
		ids = append(ids, intent.VolumeID)
	}
	assert.ElementsMatch(t, []string{"vol-a", "vol-b"}, ids)
	require.Len(t, unreadable, 3)
	byID := map[string]ebsmetadata.UnreadableDocument{}
	for _, doc := range unreadable {
		byID[doc.ID] = doc
	}
	for _, id := range []string{"vol-corrupt", "vol-misfiled", "vol-blank"} {
		assert.Equal(t, "000000000000", byID[id].AccountID, id)
		assert.ErrorIs(t, byID[id].Err, ebsmetadata.ErrCorruptDocument, id)
	}

	_, _, err = store.ListCloneIntentsPartial(ctx, "not-an-account")
	require.Error(t, err)
	_, _, err = (&ebsmetadata.Store{}).ListCloneIntentsPartial(ctx, "000000000000")
	require.Error(t, err)
}

// Removing an intent removes only that key, and an absent intent counts as
// removed.
func TestDeleteCloneIntent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := ebsmetadata.NewStore(objectstore.NewMemoryObjectStore(), intentBucket)
	require.NoError(t, store.CreateCloneIntent(ctx, ebsmetadata.CloneIntent{AccountID: "000000000000", VolumeID: "vol-a"}))
	require.NoError(t, store.CreateCloneIntent(ctx, ebsmetadata.CloneIntent{AccountID: "000000000000", VolumeID: "vol-b"}))

	require.NoError(t, store.DeleteCloneIntent(ctx, "000000000000", "vol-a"))
	_, err := store.GetCloneIntent(ctx, "000000000000", "vol-a")
	assert.True(t, ebsmetadata.IsAbsent(err), "vol-a removed: %v", err)
	_, err = store.GetCloneIntent(ctx, "000000000000", "vol-b")
	require.NoError(t, err, "vol-b kept")

	require.NoError(t, store.DeleteCloneIntent(ctx, "000000000000", "vol-a"), "an absent intent counts as removed")
	require.Error(t, store.DeleteCloneIntent(ctx, "000000000000", "../vol-b"))
	require.Error(t, store.DeleteCloneIntent(ctx, "bad", "vol-b"))
}
