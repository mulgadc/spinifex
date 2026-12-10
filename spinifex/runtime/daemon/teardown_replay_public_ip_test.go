package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/dhcp"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Terminate leaves the NAT dependent pending, so the teardown reaper releases
// the address a second time. If a new instance got the address in between, the
// replay must leave that instance's DHCP lease with it.
func TestTeardownReplayLeavesARecycledPublicIPWithItsNewInstance(t *testing.T) {
	clustersize.DeclareForTest(t, 1)
	_, nc, js := testutil.StartTestJetStream(t)
	const region, az, pool = "test-region", "test-az", "wan"

	fake := dhcp.NewFake()
	leases, err := dhcp.NewStore(t.Context(), js, az)
	require.NoError(t, err)
	mgr, err := dhcp.NewManager(dhcp.ManagerConfig{Client: fake, Store: leases})
	require.NoError(t, err)
	t.Cleanup(mgr.Stop)
	_, err = mgr.Subscribe(nc)
	require.NoError(t, err)

	ipam := ec2vpc.NewExternalIPAMWithKV(nil, []external.ExternalPoolConfig{{
		Name: pool, Source: external.SourceDHCP, BindBridge: "br-wan", Region: region, AZ: az,
	}})
	require.NoError(t, ipam.EnableDHCP(dhcp.NewNATSClient(nc, 0)))

	d := &Daemon{node: "node-a", externalIPAM: ipam, natsConn: nc}
	cleaner := newInstanceCleanerAdapter(d)
	recordNATEvents(t, nc, "vpc.delete-nat", "")

	ctx := context.Background()
	oldIP, _, err := ipam.AllocateIP(ctx, region, az, ec2vpc.PurposeENIPublic, "", "eni-old", "i-old")
	require.NoError(t, err)
	terminated := &vm.VM{
		ID: "i-old", ENIId: "eni-old", PublicIP: oldIP, PublicIPPool: pool, LastNode: "node-a",
		Teardown: map[string]string{vm.TeardownNAT: string(vm.TeardownPending)},
	}
	require.NoError(t, cleaner.ReleasePublicIP(terminated))
	require.Equal(t, 1, fake.ReleaseCount())

	newIP, _, err := ipam.AllocateIP(ctx, region, az, ec2vpc.PurposeENIPublic, "", "eni-new", "i-new")
	require.NoError(t, err)
	require.Equal(t, oldIP, newIP, "the DHCP server did not hand the address to the new instance")

	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	store := vmmock.New()
	require.NoError(t, store.WriteTerminatedInstance(terminated.ID, terminated))
	m := vm.NewManagerWithDeps(vm.Deps{NodeID: "node-a", StateStore: store, InstanceCleaner: cleaner})
	_, err = m.NewTerminatedTeardownReaper().Sweep(ctx)
	require.NoError(t, err)

	assert.Equal(t, 1, fake.ReleaseCount(),
		"the teardown replay for i-old sent DHCPRELEASE for the address that i-new holds")
	held, err := leases.Get(t.Context(), "eni-new")
	require.NoError(t, err, "the lease of i-new was deleted, so nothing renews its public IP")
	assert.Equal(t, newIP, held.Lease.IP.String())
	assert.Equal(t, string(vm.TeardownDone), terminated.Teardown[vm.TeardownNAT],
		"the replay did not complete, so the reaper runs it again")
	assert.NotContains(t, logged.String(), "Public IP lease stranded",
		"the replay of a release that succeeded was recorded as a leaked address")
}
