package igw

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireAttached(t *testing.T, svc *IGWServiceImpl, vpcID string, want bool) {
	t.Helper()
	got, err := svc.AttachedToVPC(t.Context(), testAccountID, vpcID)
	require.NoError(t, err)
	assert.Equal(t, want, got, "AttachedToVPC(%s)", vpcID)
}

// A requested attachment counts at once, and a detach removes it.
func TestAttachedToVPC_FollowsAttachAndDetach(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestIGWService(t)
	igwID := createTestIGW(t, svc)
	requireAttached(t, svc, "vpc-test123", false)

	_, err := svc.AttachInternetGateway(t.Context(), &ec2.AttachInternetGatewayInput{
		InternetGatewayId: aws.String(igwID), VpcId: aws.String("vpc-test123"),
	}, testAccountID)
	require.NoError(t, err)
	requireAttached(t, svc, "vpc-test123", true)
	requireAttached(t, svc, "vpc-other", false)

	_, err = svc.DetachInternetGateway(t.Context(), &ec2.DetachInternetGatewayInput{
		InternetGatewayId: aws.String(igwID), VpcId: aws.String("vpc-test123"),
	}, testAccountID)
	require.NoError(t, err)
	requireAttached(t, svc, "vpc-test123", false)
	_, err = svc.vpcIdxKV.Get(t.Context(), kvstore.AccountKey(testAccountID, "vpc-test123"))
	require.Error(t, err, "detach must remove the index entry")
}

func TestAttachedToVPC_CreateAttachedGatewayCounts(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestIGWService(t)
	created, err := svc.CreateAttachedInternetGateway(t.Context(), testAccountID, "igw-default", "vpc-test123")
	require.NoError(t, err)
	require.True(t, created)
	requireAttached(t, svc, "vpc-test123", true)
}

// An entry that names a gateway whose record moved on reads as not attached.
func TestAttachedToVPC_StaleEntryReadsTheRecord(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestIGWService(t)
	igwID := createTestIGW(t, svc)
	_, err := svc.vpcIdxKV.Put(t.Context(), kvstore.AccountKey(testAccountID, "vpc-test123"), []byte(igwID))
	require.NoError(t, err)
	requireAttached(t, svc, "vpc-test123", false)

	_, err = svc.vpcIdxKV.Put(t.Context(), kvstore.AccountKey(testAccountID, "vpc-other"), []byte("igw-gone"))
	require.NoError(t, err)
	requireAttached(t, svc, "vpc-other", false)
}

// A gateway attached before the index existed is indexed when the service starts.
func TestAttachedToVPC_BackfillsGatewaysAttachedBeforeTheIndex(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	testutil.SeedKV(t, js, ec2vpc.KVBucketVPCs, map[string][]byte{
		kvstore.AccountKey(testAccountID, "vpc-test123"): []byte(`{"vpc_id":"vpc-test123","state":"available"}`),
	})
	record := func(igwID, vpcID string) []byte {
		data, err := json.Marshal(IGWRecord{InternetGatewayId: igwID, VpcId: vpcID, State: "available", AttachState: attachStateAttached})
		require.NoError(t, err)
		return data
	}
	testutil.SeedKV(t, js, KVBucketIGW, map[string][]byte{
		kvstore.AccountKey(testAccountID, "igw-old"):      record("igw-old", "vpc-test123"),
		kvstore.AccountKey(testAccountID, "igw-detached"): record("igw-detached", ""),
	})

	svc, err := NewIGWServiceImplWithNATS(t.Context(), nil, nc)
	require.NoError(t, err)
	requireAttached(t, svc, "vpc-test123", true)

	keys, err := svc.vpcIdxKV.Keys(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{kvstore.AccountKey(testAccountID, "vpc-test123")}, keys, "a detached gateway gets no entry")
}

// A failed backfill does not stop the service. Until a retry completes the
// index, AttachedToVPC refuses instead of scanning the records; after it, the
// gateway attached before the index existed is seen.
func TestAttachedToVPC_FailedBackfillRetriesAndRefusesMeanwhile(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	data, err := json.Marshal(IGWRecord{InternetGatewayId: "igw-old", VpcId: "vpc-test123", State: "available", AttachState: attachStateAttached})
	require.NoError(t, err)
	testutil.SeedKV(t, js, KVBucketIGW, map[string][]byte{kvstore.AccountKey(testAccountID, "igw-old"): data})

	var calls atomic.Int32
	release := make(chan struct{})
	backfill := func(ctx context.Context, igwKV, idxKV jetstream.KeyValue) error {
		if calls.Add(1) == 1 {
			return errors.New("injected backfill failure")
		}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return backfillVPCIndex(ctx, igwKV, idxKV)
	}
	svc, err := newIGWService(t.Context(), nil, nc, backfill, 10*time.Millisecond)
	require.NoError(t, err, "a failed backfill must not stop the service")
	require.False(t, svc.indexed.Load())

	for _, vpc := range []string{"vpc-test123", "vpc-other"} {
		_, err = svc.AttachedToVPC(t.Context(), testAccountID, vpc)
		require.ErrorIs(t, err, ErrIndexNotReady, "no scan answers while the index is not complete")
	}

	close(release)
	require.Eventually(t, svc.indexed.Load, 5*time.Second, 10*time.Millisecond)
	entry, err := svc.vpcIdxKV.Get(t.Context(), kvstore.AccountKey(testAccountID, "vpc-test123"))
	require.NoError(t, err)
	assert.Equal(t, "igw-old", string(entry.Value()))
	requireAttached(t, svc, "vpc-test123", true)
	requireAttached(t, svc, "vpc-other", false)
}
