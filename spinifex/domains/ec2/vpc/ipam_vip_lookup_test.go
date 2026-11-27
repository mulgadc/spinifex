//test:in-package — the lookup uses the package IPAM fixtures laggingIPAM, putIPAMRow and
//committedIPAMRow, which reach the unexported IPAM store.

package vpc

import (
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIPAM_LookupVIPLeaderDecidesAndNeverWrites(t *testing.T) {
	js := ipamTestJS(t)
	held := IPEntry{IP: "10.0.50.4", Purpose: PurposeLBVIP, OwnerID: "lb-0a"}

	t.Run("missing row is pending and stays missing", func(t *testing.T) {
		ipam, lagging, realKV := laggingIPAM(t, js, false)
		const subnet = "subnet-vip-lookup-absent"
		ip, err := ipam.LookupVIP(t.Context(), subnet, vipCIDR, "lb-0a")
		require.NoError(t, err)
		assert.Empty(t, ip)
		assert.Zero(t, lagging.writes())
		_, err = realKV.Get(t.Context(), subnet)
		assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
	})

	t.Run("leader holds the reservation a replica lacks", func(t *testing.T) {
		ipam, lagging, realKV := laggingIPAM(t, js, false)
		stale := putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR})
		before := putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{held}}).Value()
		lagging.stale[vipSubnet] = stale

		ip, err := ipam.LookupVIP(t.Context(), vipSubnet, vipCIDR, "lb-0a")
		require.NoError(t, err)
		assert.Equal(t, "10.0.50.4", ip)
		staleReads, _ := lagging.counts()
		assert.Zero(t, staleReads, "no ordinary read")
		assert.Zero(t, lagging.writes())
		assert.Equal(t, string(before), string(committedIPAMRow(t, realKV, vipSubnet)))
	})

	t.Run("leader released what a replica still shows", func(t *testing.T) {
		ipam, lagging, realKV := laggingIPAM(t, js, false)
		stale := putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{held}})
		putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR})
		lagging.stale[vipSubnet] = stale

		ip, err := ipam.LookupVIP(t.Context(), vipSubnet, vipCIDR, "lb-0a")
		require.NoError(t, err)
		assert.Empty(t, ip, "an unreserved mapping is pending and is not reserved")
		assert.Zero(t, lagging.writes())
	})

	for name, entries := range map[string][]IPEntry{
		"different token":   {{IP: "10.0.50.4", Purpose: PurposeLBVIP, OwnerID: "lb-0b"}},
		"different purpose": {{IP: "10.0.50.4", Purpose: PurposeENIPrimary, OwnerID: "lb-0a"}},
	} {
		t.Run(name, func(t *testing.T) {
			ipam, lagging, realKV := laggingIPAM(t, js, false)
			putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: entries})
			ip, err := ipam.LookupVIP(t.Context(), vipSubnet, vipCIDR, "lb-0a")
			require.NoError(t, err)
			assert.Empty(t, ip)
			assert.Zero(t, lagging.writes())
		})
	}
}

func TestIPAM_LookupVIPRefusesBeforeAnyRead(t *testing.T) {
	t.Parallel()
	ipam, lagging, _ := laggingIPAM(t, ipamTestJS(t), true)

	for name, req := range map[string][3]string{
		"wildcard key":     {"subnet-vip.*", vipCIDR, "lb-0a"},
		"empty subnet key": {"", vipCIDR, "lb-0a"},
		"empty token":      {vipSubnet, vipCIDR, ""},
		"address":          {vipSubnet, "10.0.50.4", "lb-0a"},
		"IPv6 CIDR":        {vipSubnet, "2001:db8::/64", "lb-0a"},
	} {
		_, err := ipam.LookupVIP(t.Context(), req[0], req[1], req[2])
		assert.ErrorIs(t, err, ErrInvalidVIPRequest, name)
	}
	assert.Zero(t, lagging.reads(), "no ordinary or leader read")
}

func TestIPAM_LookupVIPUnreadableOrInconsistent(t *testing.T) {
	js := ipamTestJS(t)
	exact := IPEntry{IP: "10.0.50.4", Purpose: PurposeLBVIP, OwnerID: "lb-0a"}

	t.Run("leader read fails", func(t *testing.T) {
		ipam, lagging, realKV := laggingIPAM(t, js, true)
		putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{exact}})
		ip, err := ipam.LookupVIP(t.Context(), vipSubnet, vipCIDR, "lb-0a")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrInvalidVIPRequest)
		assert.Empty(t, ip, "an unread row is never taken as pending")
		assert.Zero(t, lagging.writes())
	})

	t.Run("no leader", func(t *testing.T) {
		_, _, realKV := laggingIPAM(t, js, false)
		putIPAMRow(t, realKV, IPAMRecord{SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{exact}})
		ip, err := NewIPAMWithKV(realKV).LookupVIP(t.Context(), vipSubnet, vipCIDR, "lb-0a")
		require.ErrorIs(t, err, errNoIPAMLeader)
		assert.Empty(t, ip)
	})

	for name, row := range map[string]IPAMRecord{
		"another subnet's identity": {SubnetId: "subnet-other", CidrBlock: vipCIDR, Allocated: []IPEntry{exact}},
		"another CIDR":              {SubnetId: vipSubnet, CidrBlock: "10.0.51.0/24", Allocated: []IPEntry{exact}},
		"exact entry twice":         {SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{exact, {IP: "10.0.50.5", Purpose: PurposeLBVIP, OwnerID: "lb-0a"}}},
		"address shared": {SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{
			exact, {IP: "10.0.50.4", Purpose: PurposeENIPrimary, OwnerID: "eni-0a"},
		}},
		"unusable address": {SubnetId: vipSubnet, CidrBlock: vipCIDR, Allocated: []IPEntry{{IP: "10.0.50.0", Purpose: PurposeLBVIP, OwnerID: "lb-0a"}}},
	} {
		t.Run(name, func(t *testing.T) {
			ipam, lagging, realKV := laggingIPAM(t, js, false)
			before := putIPAMRowAt(t, realKV, vipSubnet, row).Value()
			ip, err := ipam.LookupVIP(t.Context(), vipSubnet, vipCIDR, "lb-0a")
			require.ErrorIs(t, err, ErrIPAMInconsistent)
			assert.Empty(t, ip)
			assert.Zero(t, lagging.writes())
			assert.Equal(t, string(before), string(committedIPAMRow(t, realKV, vipSubnet)), "the row is not repaired")
		})
	}
}
