package natgw

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// laggingKV answers the first Get of each key as a replica that has not yet
// applied the write that created the key. Later Gets pass through.
type laggingKV struct {
	jetstream.KeyValue

	mu   sync.Mutex
	seen map[string]bool
}

func (k *laggingKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	first := !k.seen[key]
	k.seen[key] = true
	k.mu.Unlock()
	if first {
		return nil, jetstream.ErrKeyNotFound
	}
	return k.KeyValue.Get(ctx, key)
}

// An address that AllocateAddress has acknowledged is usable by CreateNatGateway
// at once, also when the replica that answers a direct get has not applied it.
func TestCreateNatGateway_AddressVisibleBehindLaggingReplica(t *testing.T) {
	svc := setupTestService(t)
	svc.eipKV = &laggingKV{KeyValue: svc.eipKV, seen: map[string]bool{}}

	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
}

// The same holds for a subnet that CreateSubnet has acknowledged.
func TestCreateNatGateway_SubnetVisibleBehindLaggingReplica(t *testing.T) {
	svc := setupTestService(t)
	svc.subnetKV = &laggingKV{KeyValue: svc.subnetKV, seen: map[string]bool{}}

	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
}

// staleAfterDeleteKV answers the first Get of a key as a replica that has not
// yet applied the delete of that key.
type staleAfterDeleteKV struct {
	jetstream.KeyValue

	stale map[string]jetstream.KeyValueEntry
}

func (k *staleAfterDeleteKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if e, ok := k.stale[key]; ok {
		delete(k.stale, key)
		return e, nil
	}
	return k.KeyValue.Get(ctx, key)
}

// A released address is refused, also when the replica that answers a direct
// get still holds its record.
func TestCreateNatGateway_ReleasedAddressRefusedBehindLaggingReplica(t *testing.T) {
	svc := setupTestService(t)
	key := kvstore.AccountKey(testAccountID, "eipalloc-test1")
	old, err := svc.eipKV.Get(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, svc.eipKV.Delete(t.Context(), key))
	svc.eipKV = &staleAfterDeleteKV{KeyValue: svc.eipKV, stale: map[string]jetstream.KeyValueEntry{key: old}}

	_, err = svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidElasticIpIDNotFound)
}
