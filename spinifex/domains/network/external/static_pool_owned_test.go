package external

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An owned address is taken once per token, is found again by its token, and
// only an unscoped release frees it.
func TestStaticPool_OwnedAddressFollowsItsToken(t *testing.T) {
	a := newStaticAllocator(t, []ExternalPoolConfig{wanPool()})
	ctx := t.Context()
	req := AllocateRequest{PoolName: "wan", Purpose: "nlb-public", AllocationID: "nlb-a-subnet-1"}

	_, found, err := a.LookupOwned(ctx, "wan", req.Purpose, req.AllocationID)
	require.NoError(t, err)
	assert.False(t, found)

	first, err := a.AllocateOwned(ctx, req)
	require.NoError(t, err)
	again, err := a.AllocateOwned(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, first, again, "a retry takes no second address")

	other, err := a.AllocateOwned(ctx, AllocateRequest{PoolName: "wan", Purpose: "nlb-public", AllocationID: "nlb-a-subnet-2"})
	require.NoError(t, err)
	assert.NotEqual(t, first, other)

	got, found, err := a.LookupOwned(ctx, "wan", req.Purpose, req.AllocationID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, first, got)

	require.NoError(t, a.Release(ctx, "wan", first, "eni-sweep"))
	_, found, err = a.LookupOwned(ctx, "wan", req.Purpose, req.AllocationID)
	require.NoError(t, err)
	assert.True(t, found, "an interface teardown must not free an owned address")

	require.NoError(t, a.Release(ctx, "wan", first, ""))
	_, found, err = a.LookupOwned(ctx, "wan", req.Purpose, req.AllocationID)
	require.NoError(t, err)
	assert.False(t, found)

	_, err = a.AllocateOwned(ctx, AllocateRequest{PoolName: "wan", Purpose: "nlb-public"})
	require.Error(t, err, "an owned allocation needs a token")
	assert.True(t, a.OwnsByToken())
}
