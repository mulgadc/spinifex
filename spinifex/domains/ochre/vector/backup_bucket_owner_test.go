// Reuses the in-package backup test doubles (fake dumper, fake granter,
// test appliance), which have no exported surface.
//
//test:in-package
package vector

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/s3"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// backupOwnerAccount is the account whose schema these tests back up. It is
// neither the system account nor the fixture account.
const backupOwnerAccount = "222222222222"

// claimBackupBucketAsFixtureAccount creates the backup bucket with the fixture
// credentials, so the fixture account owns it. That account stands in for a
// tenant that creates the bucket before the platform does.
func claimBackupBucketAsFixtureAccount(t *testing.T) {
	t.Helper()
	require.NotEqual(t, awsidentifiers.GlobalAccountID, testpredastore.AccountID)
	require.NoError(t, fixtureStore(t).EnsureBucket(context.Background(), backupBucket))
}

// The fixture credentials write any bucket, as the platform key does. A backup
// must not go into a backup bucket that the system account does not own.
func TestBackupService_FixtureRefusesBackupBucketOfAnotherAccount(t *testing.T) {
	claimBackupBucketAsFixtureAccount(t)
	store := fixtureStore(t)
	svc := NewBackupService(newBackupTestAppliance(t, "127.0.0.1", 5432), &fakeAccountGranter{}, store,
		&fakeDumper{dumpContent: []byte("-- CANARY dump of another account\n")})

	out, err := svc.Backup(context.Background(), &BackupAccountRequest{AccountID: backupOwnerAccount}, "")
	require.Error(t, err, "backup wrote into a bucket that the system account does not own")
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "AccessDenied")

	listed, err := store.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
		Bucket: aws.String(backupBucket),
		Prefix: aws.String(backupOwnerAccount + "/"),
	})
	require.NoError(t, err)
	assert.Empty(t, listed.Contents, "a refused backup must leave no object in the bucket")
}

// A restore must not replay a script from a backup bucket that the system
// account does not own: its owner can write any object into it.
func TestBackupService_FixtureRefusesRestoreFromBucketOfAnotherAccount(t *testing.T) {
	claimBackupBucketAsFixtureAccount(t)
	store := fixtureStore(t)
	key := seedBackupObject(t, store, backupOwnerAccount, "-- planted by the bucket owner\nSELECT 1;\n")

	dumper := &fakeDumper{}
	granter := &fakeAccountGranter{}
	svc := NewBackupService(newBackupTestAppliance(t, "127.0.0.1", 5432), granter, store, dumper)

	out, err := svc.Restore(context.Background(), &RestoreAccountRequest{AccountID: backupOwnerAccount, ObjectKey: key}, "")
	require.Error(t, err, "restore read a bucket that the system account does not own")
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.Zero(t, dumper.restoreCalls, "the planted script reached PgDumper.Restore")
	assert.Empty(t, granter.ensureCalls)
}

// With the fixture account as the expected owner, its bucket is accepted: a
// backup lands there and a restore of it reaches psql with the dumped text.
func TestBackupService_FixtureBacksUpAndRestoresInBucketOfOwner(t *testing.T) {
	claimBackupBucketAsFixtureAccount(t)
	const dump = "-- dump in the bucket of its owner\n"
	dumper := &fakeDumper{dumpContent: []byte(dump)}
	svc := NewBackupService(newBackupTestAppliance(t, "127.0.0.1", 5432), &fakeAccountGranter{}, fixtureStore(t), dumper)
	svc.bucketOwner = testpredastore.AccountID

	out, err := svc.Backup(context.Background(), &BackupAccountRequest{AccountID: backupOwnerAccount}, "")
	require.NoError(t, err)

	_, err = svc.Restore(context.Background(), &RestoreAccountRequest{AccountID: backupOwnerAccount, ObjectKey: out.ObjectKey}, "")
	require.NoError(t, err)
	assert.Equal(t, 1, dumper.restoreCalls)
	assert.Equal(t, dump, string(dumper.restoreContent))
}

// backupCallStore records each store call and the expected bucket owner
// it carried. listErr, when set, is the answer to every listing.
type backupCallStore struct {
	*objectstore.MemoryObjectStore

	listErr error
	calls   []string
	owners  map[string][]string
}

func newBackupCallStore() *backupCallStore {
	return &backupCallStore{MemoryObjectStore: objectstore.NewMemoryObjectStore(), owners: map[string][]string{}}
}

func (s *backupCallStore) record(call string, owner *string) {
	s.calls = append(s.calls, call)
	s.owners[call] = append(s.owners[call], aws.StringValue(owner))
}

func (s *backupCallStore) EnsureBucket(ctx context.Context, bucket string) error {
	s.record("EnsureBucket", nil)
	return s.MemoryObjectStore.EnsureBucket(ctx, bucket)
}

func (s *backupCallStore) ListObjectsV2(ctx context.Context, input *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	s.record("ListObjectsV2", input.ExpectedBucketOwner)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.MemoryObjectStore.ListObjectsV2(ctx, input)
}

func (s *backupCallStore) PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	s.record("PutObject", input.ExpectedBucketOwner)
	return s.MemoryObjectStore.PutObject(ctx, input)
}

func (s *backupCallStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	s.record("GetObject", input.ExpectedBucketOwner)
	return s.MemoryObjectStore.GetObject(ctx, input)
}

// Predastore checks the owner only on the listing today, so this is the one
// test that pins the field on the object write and read.
func TestBackupService_SendsBucketOwnerOnEveryBucketCall(t *testing.T) {
	t.Parallel()
	store := newBackupCallStore()
	svc := NewBackupService(newBackupTestAppliance(t, "127.0.0.1", 5432), &fakeAccountGranter{}, store,
		&fakeDumper{dumpContent: []byte("-- dump\n")})

	out, err := svc.Backup(context.Background(), &BackupAccountRequest{AccountID: backupOwnerAccount}, "")
	require.NoError(t, err)
	_, err = svc.Restore(context.Background(), &RestoreAccountRequest{AccountID: backupOwnerAccount, ObjectKey: out.ObjectKey}, "")
	require.NoError(t, err)

	system := awsidentifiers.GlobalAccountID
	assert.Equal(t, []string{system, system}, store.owners["ListObjectsV2"], "one listing each for backup and restore")
	assert.Equal(t, []string{system}, store.owners["PutObject"])
	assert.Equal(t, []string{system}, store.owners["GetObject"])
}

// An empty owner would assert nothing and accept any bucket, so it is refused
// before the store is touched at all.
func TestBackupService_RefusesEmptyBucketOwner(t *testing.T) {
	t.Parallel()
	store := newBackupCallStore()
	dumper := &fakeDumper{dumpContent: []byte("-- dump\n")}
	svc := NewBackupService(newBackupTestAppliance(t, "127.0.0.1", 5432), &fakeAccountGranter{}, store, dumper)
	svc.bucketOwner = ""

	_, err := svc.Backup(context.Background(), &BackupAccountRequest{AccountID: backupOwnerAccount}, "")
	require.Error(t, err)
	_, err = svc.Restore(context.Background(), &RestoreAccountRequest{AccountID: backupOwnerAccount, ObjectKey: backupOwnerAccount + "/x.sql.gz"}, "")
	require.Error(t, err)

	assert.Empty(t, store.calls)
	assert.Zero(t, dumper.dumpCalls)
	assert.Zero(t, dumper.restoreCalls)
}

// A refused bucket stops the backup before pg_dump runs.
func TestBackupService_Backup_RefusedBucketRunsNoDump(t *testing.T) {
	t.Parallel()
	store := newBackupCallStore()
	store.listErr = awserr.New("AccessDenied", "Access Denied", nil)
	dumper := &fakeDumper{dumpContent: []byte("-- dump\n")}
	svc := NewBackupService(newBackupTestAppliance(t, "127.0.0.1", 5432), &fakeAccountGranter{}, store, dumper)

	_, err := svc.Backup(context.Background(), &BackupAccountRequest{AccountID: backupOwnerAccount}, "")
	require.Error(t, err)
	assert.Zero(t, dumper.dumpCalls)
	assert.Equal(t, []string{"EnsureBucket", "ListObjectsV2"}, store.calls)
}
