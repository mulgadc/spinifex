package vpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const probeSubnet = "subnet-probe-source"

func TestIPAM_ProbeSourceIsDistinctFromTheHealthSourceOfTheSameToken(t *testing.T) {
	t.Parallel()
	ipam, lagging, realKV := laggingIPAM(t, ipamTestJS(t), false)

	src, err := ipam.ReserveHealthSource(t.Context(), probeSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	probe, err := ipam.ReserveProbeSource(t.Context(), probeSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.NotEqual(t, src, probe)

	writes := lagging.writes()
	again, err := ipam.ReserveProbeSource(t.Context(), probeSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.Equal(t, probe, again)
	assert.Equal(t, writes, lagging.writes(), "a held token writes nothing")

	got, err := ipam.LookupProbeSource(t.Context(), probeSubnet, vipCIDR, "lb-0a")
	require.NoError(t, err)
	assert.Equal(t, probe, got)

	assert.Equal(t, []IPEntry{
		{IP: src, Purpose: PurposeNLBHealth, OwnerID: "lb-0a"},
		{IP: probe, Purpose: PurposeNLBProbe, OwnerID: "lb-0a"},
	}, currentIPAMEntries(t, realKV, probeSubnet))
}

func TestIPAM_ReleaseProbeSourceNeedsTheOwnerTokenAndPurpose(t *testing.T) {
	t.Parallel()
	ipam, _, realKV := laggingIPAM(t, ipamTestJS(t), false)
	subnet := probeSubnet + "-rel"
	probe, err := ipam.ReserveProbeSource(t.Context(), subnet, vipCIDR, "lb-0a")
	require.NoError(t, err)

	require.NoError(t, ipam.ReleaseProbeSource(t.Context(), subnet, probe, "lb-0b"))
	require.NoError(t, ipam.ReleaseHealthSource(t.Context(), subnet, probe, "lb-0a"))
	assert.Len(t, currentIPAMEntries(t, realKV, subnet), 1, "a wrong token or purpose frees nothing")

	require.NoError(t, ipam.ReleaseProbeSource(t.Context(), subnet, probe, "lb-0a"))
	assert.Empty(t, currentIPAMEntries(t, realKV, subnet))
}

func TestIPAM_LegacyOperationsRefuseAProbeSource(t *testing.T) {
	t.Parallel()
	ipam, _, realKV := laggingIPAM(t, ipamTestJS(t), false)
	subnet := probeSubnet + "-legacy"
	probe, err := ipam.ReserveProbeSource(t.Context(), subnet, vipCIDR, "lb-0a")
	require.NoError(t, err)

	require.ErrorIs(t, ipam.ReleaseIP(t.Context(), subnet, probe), ErrPurposeReserved)
	_, err = ipam.AllocateIP(t.Context(), subnet, vipCIDR, PurposeNLBProbe, "lb-0b")
	require.ErrorIs(t, err, ErrPurposeReserved)
	assert.Equal(t, []IPEntry{{IP: probe, Purpose: PurposeNLBProbe, OwnerID: "lb-0a"}}, currentIPAMEntries(t, realKV, subnet))
}
