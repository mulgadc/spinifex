package vpc

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A static pool owns addresses by token; a pool of another source with no
// installed allocator does not borrow the static allocator.
func TestExternalIPAM_OwnedPoolNeedsAnAllocatorThatOwnsByToken(t *testing.T) {
	static := testPool()
	static.Region, static.AZ = "r1", "az-a"
	floating := external.ExternalPoolConfig{Name: "floating", Source: "latitude", Region: "r1", AZ: "az-b"}
	ipam := setupTestExternalIPAM(t, []external.ExternalPoolConfig{static, floating})

	name, ok := ipam.OwnedPool("r1", "az-a")
	require.True(t, ok)
	assert.Equal(t, "wan", name)

	_, ok = ipam.OwnedPool("r1", "az-b")
	assert.False(t, ok, "a pool with no installed allocator must not fall through to the static allocator")
	_, err := ipam.AllocateOwnedIP(t.Context(), "floating", PurposeNLBPublic, "nlb-a-subnet-1")
	require.Error(t, err)

	ip, err := ipam.AllocateOwnedIP(t.Context(), "wan", PurposeNLBPublic, "nlb-a-subnet-1")
	require.NoError(t, err)
	got, found, err := ipam.LookupOwnedIP(t.Context(), "wan", PurposeNLBPublic, "nlb-a-subnet-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, ip, got)
}
