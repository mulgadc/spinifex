package vpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const healthSubnet = "subnet-health-source"

func TestIPAM_ReserveHealthSourceIsIdempotentAndDistinctFromTheVIP(t *testing.T) {
	t.Parallel()
	ipam, lagging, realKV := laggingIPAM(t, ipamTestJS(t), false)

	vip, err := ipam.ReserveVIP(t.Context(), healthSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	src, err := ipam.ReserveHealthSource(t.Context(), healthSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.NotEqual(t, vip, src, "the same token holds a VIP and a different health source")

	writes := lagging.writes()
	again, err := ipam.ReserveHealthSource(t.Context(), healthSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.Equal(t, src, again)
	assert.Equal(t, writes, lagging.writes(), "a held token writes nothing")

	got, err := ipam.LookupHealthSource(t.Context(), healthSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.Equal(t, src, got)
	gotVIP, err := ipam.LookupVIP(t.Context(), healthSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.Equal(t, vip, gotVIP)

	assert.Equal(t, []IPEntry{
		{IP: vip, Purpose: PurposeLBVIP, OwnerID: "lb-0a"},
		{IP: src, Purpose: PurposeNLBHealth, OwnerID: "lb-0a"},
	}, currentIPAMEntries(t, realKV, healthSubnet))
}

func TestIPAM_ReleaseHealthSourceNeedsTheOwnerToken(t *testing.T) {
	t.Parallel()
	ipam, _, realKV := laggingIPAM(t, ipamTestJS(t), false)
	src, err := ipam.ReserveHealthSource(t.Context(), healthSubnet+"-rel", vipCIDR, "lb-0a")
	require.NoError(t, err)

	require.NoError(t, ipam.ReleaseHealthSource(t.Context(), healthSubnet+"-rel", src, "lb-0b"))
	assert.Len(t, currentIPAMEntries(t, realKV, healthSubnet+"-rel"), 1, "a wrong token frees nothing")

	require.NoError(t, ipam.ReleaseVIP(t.Context(), healthSubnet+"-rel", src, "lb-0a"))
	assert.Len(t, currentIPAMEntries(t, realKV, healthSubnet+"-rel"), 1, "the VIP release does not free a health source")

	require.NoError(t, ipam.ReleaseHealthSource(t.Context(), healthSubnet+"-rel", src, "lb-0a"))
	assert.Empty(t, currentIPAMEntries(t, realKV, healthSubnet+"-rel"))
}

func TestIPAM_LegacyOperationsRefuseAHealthSource(t *testing.T) {
	t.Parallel()
	ipam, _, realKV := laggingIPAM(t, ipamTestJS(t), false)
	subnet := healthSubnet + "-legacy"
	src, err := ipam.ReserveHealthSource(t.Context(), subnet, vipCIDR, "lb-0a")
	require.NoError(t, err)

	err = ipam.ReleaseIP(t.Context(), subnet, src)
	require.ErrorIs(t, err, ErrPurposeReserved)
	_, err = ipam.AllocateIP(t.Context(), subnet, vipCIDR, PurposeNLBHealth, "lb-0b")
	require.ErrorIs(t, err, ErrPurposeReserved)
	_, err = ipam.ClaimIP(t.Context(), subnet, vipCIDR, PurposeNLBHealth, "lb-0b", "10.0.50.40")
	require.ErrorIs(t, err, ErrPurposeReserved)
	assert.Equal(t, []IPEntry{{IP: src, Purpose: PurposeNLBHealth, OwnerID: "lb-0a"}}, currentIPAMEntries(t, realKV, subnet))
}
