package dhcp_test

import (
	"context"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/dhcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var wanDHCPPool = external.ExternalPoolConfig{Name: "wan", Source: external.SourceDHCP, BindBridge: "br-wan"}

// The teardown of a terminated instance runs its release a second time. By then
// the server has given the address to a new interface, whose lease must stay.
func TestAReplayedReleaseLeavesTheAddressWithItsNewInterface(t *testing.T) {
	fake := dhcp.NewFake()
	allocator, store := newPoolAllocator(t, fake, wanDHCPPool)
	ctx := context.Background()

	addr, err := allocator.Allocate(ctx, external.AllocateRequest{PoolName: "wan", ENIID: "eni-old"})
	require.NoError(t, err)
	require.NoError(t, allocator.Release(ctx, "wan", addr, "eni-old"))
	require.Equal(t, 1, fake.ReleaseCount())

	reused, err := allocator.Allocate(ctx, external.AllocateRequest{PoolName: "wan", ENIID: "eni-new"})
	require.NoError(t, err)
	require.Equal(t, addr, reused, "the server did not hand the same address to the new interface")

	require.NoError(t, allocator.Release(ctx, "wan", addr, "eni-old"),
		"a replayed release must report success so the teardown completes")

	assert.Equal(t, 1, fake.ReleaseCount(),
		"the replayed release sent DHCPRELEASE for the lease of the new interface")
	entry, err := store.Get(t.Context(), "eni-new")
	require.NoError(t, err, "the lease of the new interface was deleted, so nothing renews its address")
	assert.Equal(t, addr.String(), entry.Lease.IP.String())
}

// No release that names a different interface may free a live address, however
// many times it runs. Only the interface that holds the lease can give it up.
func TestOnlyTheHoldingInterfaceCanReleaseItsAddress(t *testing.T) {
	fake := dhcp.NewFake()
	allocator, store := newPoolAllocator(t, fake, wanDHCPPool)
	ctx := context.Background()

	addr, err := allocator.Allocate(ctx, external.AllocateRequest{PoolName: "wan", ENIID: "eni-live", InstanceID: "i-live"})
	require.NoError(t, err)

	for _, other := range []string{"eni-departed", "eni-never-held-it", "i-live"} {
		for range 3 {
			require.NoError(t, allocator.Release(ctx, "wan", addr, other), "owner %s", other)
		}
		_, err := store.Get(t.Context(), "eni-live")
		require.NoError(t, err, "a release for %s deleted the lease of eni-live", other)
	}
	assert.Zero(t, fake.ReleaseCount(), "a release for another interface reached the DHCP server")

	require.NoError(t, allocator.Release(ctx, "wan", addr, "eni-live"))
	assert.Equal(t, 1, fake.ReleaseCount(), "the holding interface could not release its own address")
	_, err = store.Get(t.Context(), "eni-live")
	assert.Error(t, err, "the lease record stayed after its interface released it")
}
