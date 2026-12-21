package floating

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fixed set gives one member per token, finds it again by its token, and
// creates nothing at the provider.
func TestFixedSet_OwnedMemberFollowsItsToken(t *testing.T) {
	fake, _, a, b := fixedSetup(t, 2)
	ctx := t.Context()
	req := external.AllocateRequest{PoolName: pool, Purpose: "nlb-public", AllocationID: "nlb-a-subnet-1"}
	require.True(t, a.alloc.OwnsByToken())

	first, err := a.alloc.AllocateOwned(ctx, req)
	require.NoError(t, err)
	again, err := b.alloc.AllocateOwned(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, first, again, "a retry on any node takes no second member")
	assert.Equal(t, 0, fake.callsWith("create"))

	got, found, err := b.alloc.LookupOwned(ctx, pool, req.Purpose, req.AllocationID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, first, got)

	require.NoError(t, a.alloc.Release(ctx, pool, first, ""))
	_, found, err = a.alloc.LookupOwned(ctx, pool, req.Purpose, req.AllocationID)
	require.NoError(t, err)
	assert.False(t, found)

	_, err = a.alloc.AllocateOwned(ctx, external.AllocateRequest{PoolName: pool, Purpose: "nlb-public"})
	require.Error(t, err, "an owned allocation needs a token")
}

// A pool that creates its addresses cannot own one by token.
func TestCreatingPool_DoesNotOwnByToken(t *testing.T) {
	_, _, a, _ := setup(t)
	assert.False(t, a.alloc.OwnsByToken())
	_, err := a.alloc.AllocateOwned(t.Context(), external.AllocateRequest{PoolName: pool, Purpose: "nlb-public", AllocationID: "nlb-a-subnet-1"})
	require.Error(t, err)
}
