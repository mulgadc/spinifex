//test:in-package — uses the package IPAM fixtures that reach the unexported IPAM store.

package vpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIPAM_ReserveVIPAtRules(t *testing.T) {
	js := ipamTestJS(t)
	const cidr = "10.0.60.0/24"

	t.Run("free address is reserved with the lb-vip purpose", func(t *testing.T) {
		ipam, _, realKV := laggingIPAM(t, js, false)
		const subnet = "subnet-vipat-ok"
		ip, err := ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", "10.0.60.99")
		require.NoError(t, err)
		assert.Equal(t, "10.0.60.99", ip)
		assert.Equal(t, []IPEntry{{IP: "10.0.60.99", Purpose: PurposeLBVIP, OwnerID: "lb-0a/s"}}, currentIPAMEntries(t, realKV, subnet))
	})

	t.Run("same token asking again gets the same address and writes nothing", func(t *testing.T) {
		ipam, lagging, _ := laggingIPAM(t, js, false)
		const subnet = "subnet-vipat-same"
		_, err := ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", "10.0.60.20")
		require.NoError(t, err)
		writes := lagging.writes()
		ip, err := ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", "10.0.60.20")
		require.NoError(t, err)
		assert.Equal(t, "10.0.60.20", ip)
		assert.Equal(t, writes, lagging.writes())
	})

	t.Run("token holding another address is refused", func(t *testing.T) {
		ipam, _, _ := laggingIPAM(t, js, false)
		const subnet = "subnet-vipat-other"
		held, err := ipam.ReserveVIP(t.Context(), subnet, cidr, "lb-0a/s")
		require.NoError(t, err)
		_, err = ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", "10.0.60.50")
		assert.ErrorIs(t, err, ErrVIPTokenHoldsOther)
		again, err := ipam.ReserveVIP(t.Context(), subnet, cidr, "lb-0a/s")
		require.NoError(t, err)
		assert.Equal(t, held, again)
	})

	t.Run("address held by another owner is in use", func(t *testing.T) {
		ipam, _, realKV := laggingIPAM(t, js, false)
		const subnet = "subnet-vipat-busy"
		_, err := ipam.AllocateIP(t.Context(), subnet, cidr, PurposeENIPrimary, "eni-0a")
		require.NoError(t, err)
		_, err = ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", "10.0.60.4")
		assert.ErrorIs(t, err, ErrVIPInUse)
		assert.Len(t, currentIPAMEntries(t, realKV, subnet), 1, "nothing is written")

		_, err = ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0b/s", "10.0.60.30")
		require.NoError(t, err)
		_, err = ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0c/s", "10.0.60.30")
		assert.ErrorIs(t, err, ErrVIPInUse, "another load balancer address too")
	})

	t.Run("addresses outside the usable range are refused", func(t *testing.T) {
		ipam, _, _ := laggingIPAM(t, js, false)
		const subnet = "subnet-vipat-range"
		for _, bad := range []string{"", "bogus", "10.0.61.9", "10.0.60.0", "10.0.60.1", "10.0.60.2", "10.0.60.3", "10.0.60.255", "10.0.060.9", "::1"} {
			_, err := ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", bad)
			assert.ErrorIs(t, err, ErrVIPNotUsable, "address %q", bad)
		}
		ip, err := ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0a/s", "10.0.60.4")
		require.NoError(t, err)
		assert.Equal(t, "10.0.60.4", ip, "first usable address")
		ip, err = ipam.ReserveVIPAt(t.Context(), subnet, cidr, "lb-0b/s", "10.0.60.254")
		require.NoError(t, err)
		assert.Equal(t, "10.0.60.254", ip, "last usable address")
	})
}
