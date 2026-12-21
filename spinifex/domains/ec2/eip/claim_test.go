package eip

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func allocateForClaim(t *testing.T, svc *EIPServiceImpl) string {
	t.Helper()
	out, err := svc.AllocateAddress(t.Context(), &ec2.AllocateAddressInput{}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(out.AllocationId)
}

func readClaimRecord(t *testing.T, svc *EIPServiceImpl, allocID string) EIPRecord {
	t.Helper()
	rec, _, err := readRecord(t.Context(), svc.eipKV, nil, kvstore.AccountKey(testAccountID, allocID))
	require.NoError(t, err)
	return *rec
}

// Many holders racing for one address get exactly one winner; every other
// claim is refused, never silently overwritten.
func TestClaimHolder_ConcurrentClaimsHaveOneWinner(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID := allocateForClaim(t, svc)

	const n = 8
	var wg sync.WaitGroup
	results := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := Holder{LoadBalancerArn: "arn:lb/" + string(rune('a'+i)), AssociationId: "eipassoc-" + string(rune('a'+i))}
			if i%2 == 0 {
				h = Holder{NatGatewayId: "nat-" + string(rune('a'+i)), AssociationId: "eipassoc-" + string(rune('a'+i))}
			}
			_, results[i] = ClaimHolder(context.Background(), svc.eipKV, nil, testAccountID, allocID, h)
		}()
	}
	wg.Wait()

	won := 0
	for _, err := range results {
		if err == nil {
			won++
			continue
		}
		assert.ErrorIs(t, err, ErrAddressHeld)
	}
	assert.Equal(t, 1, won)
	rec := readClaimRecord(t, svc, allocID)
	assert.True(t, (rec.NatGatewayId == "") != (rec.LoadBalancerArn == ""), "exactly one holder is stored")
	assert.Equal(t, "associated", rec.State)
}

// A repeated claim by the same holder succeeds and writes nothing.
func TestClaimHolder_RepeatBySameHolderIsSuccess(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID := allocateForClaim(t, svc)
	h := Holder{LoadBalancerArn: "arn:lb/one", AssociationId: "eipassoc-one", VpcId: "vpc-a"}

	_, err := ClaimHolder(t.Context(), svc.eipKV, nil, testAccountID, allocID, h)
	require.NoError(t, err)
	entry, err := svc.eipKV.Get(t.Context(), kvstore.AccountKey(testAccountID, allocID))
	require.NoError(t, err)

	again := h
	again.AssociationId = "eipassoc-retry"
	rec, err := ClaimHolder(t.Context(), svc.eipKV, nil, testAccountID, allocID, again)
	require.NoError(t, err)
	assert.Equal(t, "eipassoc-one", rec.AssociationId, "the stored association stays")
	after, err := svc.eipKV.Get(t.Context(), kvstore.AccountKey(testAccountID, allocID))
	require.NoError(t, err)
	assert.Equal(t, entry.Revision(), after.Revision())
}

// An address associated with an interface is refused, and a missing one is
// not found.
func TestClaimHolder_RefusesAnAssociatedOrMissingAddress(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID := allocateForClaim(t, svc)
	key := kvstore.AccountKey(testAccountID, allocID)
	_, err := kvstore.Update(t.Context(), svc.eipKV, key, kvstore.CASConfig{}, func(r *EIPRecord) (bool, error) {
		r.AssociationId, r.ENIId, r.State = "eipassoc-eni", "eni-a", "associated"
		return true, nil
	})
	require.NoError(t, err)

	_, err = ClaimHolder(t.Context(), svc.eipKV, nil, testAccountID, allocID, Holder{LoadBalancerArn: "arn:lb/one"})
	require.ErrorIs(t, err, ErrAddressHeld)
	assert.Equal(t, "eni-a", readClaimRecord(t, svc, allocID).ENIId)

	_, err = ClaimHolder(t.Context(), svc.eipKV, nil, testAccountID, "eipalloc-missing", Holder{LoadBalancerArn: "arn:lb/one"})
	require.True(t, errors.Is(err, jetstream.ErrKeyNotFound), "got %v", err)

	_, err = ClaimHolder(t.Context(), svc.eipKV, nil, testAccountID, allocID, Holder{})
	require.Error(t, err, "a claim must name one holder")
}

// Clearing leaves an address another holder took alone.
func TestClearHolder_OnlyTheHolderClears(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID := allocateForClaim(t, svc)
	_, err := svc.ClaimForLoadBalancer(t.Context(), testAccountID, allocID, "arn:lb/one", "vpc-a")
	require.NoError(t, err)

	require.NoError(t, svc.ReleaseLoadBalancerHold(t.Context(), testAccountID, allocID, "arn:lb/other"))
	require.NoError(t, ClearHolder(t.Context(), svc.eipKV, nil, testAccountID, allocID, Holder{NatGatewayId: "nat-a"}))
	assert.Equal(t, "arn:lb/one", readClaimRecord(t, svc, allocID).LoadBalancerArn)

	require.NoError(t, svc.ReleaseLoadBalancerHold(t.Context(), testAccountID, allocID, "arn:lb/one"))
	rec := readClaimRecord(t, svc, allocID)
	assert.Empty(t, rec.LoadBalancerArn)
	assert.Empty(t, rec.AssociationId)
	assert.Empty(t, rec.VpcId)
	assert.Equal(t, "allocated", rec.State)
	require.NoError(t, svc.ReleaseLoadBalancerHold(t.Context(), testAccountID, "eipalloc-missing", "arn:lb/one"), "a missing allocation has nothing to clear")
}

// claimAfterGet runs claim once, right after the first read of the address
// returns, so the caller acts on a revision that is already stale.
type claimAfterGet struct {
	jetstream.KeyValue
	claim func()
}

func (k *claimAfterGet) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	e, err := k.KeyValue.Get(ctx, key)
	if c := k.claim; c != nil {
		k.claim = nil
		c()
	}
	return e, err
}

// Verifies: ADR-0020:S8
// A release that read the address before an NLB claimed it frees nothing: the
// claim, the allocation and the pool entry all stay.
func TestADR0020S8_ReleaseRacingAnNLBClaimFreesNothing(t *testing.T) {
	t.Parallel()
	svc, ipam, _ := setupTestEIP(t)
	allocID := allocateForClaim(t, svc)
	ip := readClaimRecord(t, svc, allocID).PublicIp

	kv := &claimAfterGet{KeyValue: svc.eipKV}
	kv.claim = func() {
		_, err := svc.ClaimForLoadBalancer(t.Context(), testAccountID, allocID, "arn:lb/one", "vpc-a")
		require.NoError(t, err)
	}
	svc.eipKV = kv

	_, err := svc.ReleaseAddress(t.Context(), &ec2.ReleaseAddressInput{AllocationId: aws.String(allocID)}, testAccountID)
	require.Error(t, err, "a release that raced the claim must fail")
	assert.Equal(t, "arn:lb/one", readClaimRecord(t, svc, allocID).LoadBalancerArn)
	pool, err := ipam.GetPoolRecord("test-pool")
	require.NoError(t, err)
	_, held := pool.Allocated[ip]
	assert.True(t, held, "the pool entry of a held address must stay allocated")
}
