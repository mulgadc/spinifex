// Reuses the in-package backup test doubles (fake dumper, fake granter,
// test appliance), which have no exported surface.
//
//test:in-package
package vector

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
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
