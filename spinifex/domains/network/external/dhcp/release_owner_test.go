package dhcp_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/dhcp"
	"github.com/nats-io/nats.go"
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

// A stop and start, or a DHCP rebind, gives an interface a new address under
// the same lease key. A late release for the old address must not free the new one.
func TestAReleaseForAnOldAddressLeavesTheNewAddressOfTheSameInterface(t *testing.T) {
	fake := dhcp.NewFake()
	mgr, store, nc := newTestManager(t, "az1", fake, time.Now)
	seedLeaseFor(t, fake, store, dhcp.PurposeENIPublic, "eni-1", "192.0.2.61")
	_, err := mgr.Subscribe(nc)
	require.NoError(t, err)
	client := dhcp.NewNATSClient(nc, 3*time.Second)

	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.60", "eni-1"))
	require.NoError(t, client.RequestReleaseByIP(t.Context(), "other-pool", "192.0.2.61", "eni-1"))

	assert.Zero(t, fake.ReleaseCount(), "a release for an address the interface no longer holds reached the DHCP server")
	entry, err := store.Get(t.Context(), "eni-1")
	require.NoError(t, err, "the lease for the interface's new address was deleted")
	assert.Equal(t, "192.0.2.61", entry.Lease.IP.String())
}

// A replay finds no lease under its interface and has nothing left to do. Only
// a release that names no interface can report a lease the store never held.
func TestAReplayedOwnerReleaseSucceedsAndAnUnscopedReleaseOfNoLeaseDoesNot(t *testing.T) {
	fake := dhcp.NewFake()
	mgr, _, nc := newTestManager(t, "az1", fake, time.Now)
	_, err := mgr.Subscribe(nc)
	require.NoError(t, err)
	client := dhcp.NewNATSClient(nc, 3*time.Second)

	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.70", "eni-gone"))
	err = client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.70", "")
	require.ErrorIs(t, err, dhcp.ErrLeaseNotTracked)
	assert.Zero(t, fake.ReleaseCount())
}

// leaseBucketCalls records the JetStream API subjects that name the lease
// bucket, so a test can tell a leader read from a replica read or a key listing.
func leaseBucketCalls(t *testing.T, nc *nats.Conn, az string) func() []string {
	t.Helper()
	sub, err := nc.SubscribeSync("$JS.API.>")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	stream := "KV_" + dhcp.BucketName(az)
	return func() []string {
		var calls []string
		for {
			msg, err := sub.NextMsg(50 * time.Millisecond)
			if err != nil {
				return calls
			}
			if rest, ok := strings.CutPrefix(msg.Subject, "$JS.API."); ok && strings.Contains(rest, stream) {
				op, _, _ := strings.Cut(rest, "."+stream)
				calls = append(calls, op)
			}
		}
	}
}

// A release made for an interface decides on one read that the stream leader
// answers: a replica that lags would report a live lease as absent, and a key
// listing reads every lease in the zone.
func TestAnOwnerReleaseReadsItsLeaseFromTheLeaderAndNeverListsTheStore(t *testing.T) {
	fake := dhcp.NewFake()
	mgr, store, nc := newTestManager(t, "az1", fake, time.Now)
	seedLeaseFor(t, fake, store, dhcp.PurposeENIPublic, "eni-1", "192.0.2.81")
	seedLeaseFor(t, fake, store, dhcp.PurposeENIPublic, "eni-2", "192.0.2.82")
	seedLeaseFor(t, fake, store, dhcp.PurposeENIPublic, "eni-3", "192.0.2.83")
	_, err := mgr.Subscribe(nc)
	require.NoError(t, err)
	client := dhcp.NewNATSClient(nc, 3*time.Second)
	calls := leaseBucketCalls(t, nc, "az1")

	// The holder, then its replay, then an address that eni-2 holds.
	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.81", "eni-1"))
	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.81", "eni-1"))
	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.82", "eni-1"))
	require.Equal(t, 1, fake.ReleaseCount())
	assert.Equal(t, []string{"STREAM.MSG.GET", "STREAM.MSG.GET", "STREAM.MSG.GET"}, calls(),
		"each release for an interface must make one leader read, no replica read and no listing")

	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.83", ""))
	assert.Contains(t, calls(), "CONSUMER.CREATE", "the recorder did not see the listing an unscoped release makes")
}

// An owner that is not one literal key must select no lease at all.
func TestAReleaseWithAWildcardOwnerFreesNothing(t *testing.T) {
	fake := dhcp.NewFake()
	mgr, store, nc := newTestManager(t, "az1", fake, time.Now)
	seedLeaseFor(t, fake, store, dhcp.PurposeENIPublic, "eni-1", "192.0.2.85")
	_, err := mgr.Subscribe(nc)
	require.NoError(t, err)
	client := dhcp.NewNATSClient(nc, 3*time.Second)

	for _, owner := range []string{"*", ">", "eni-*", "eni-1.x"} {
		assert.Error(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.85", owner), "owner %q", owner)
	}
	assert.Zero(t, fake.ReleaseCount())
	_, err = store.Get(t.Context(), "eni-1")
	assert.NoError(t, err, "a wildcard owner deleted a lease")
}

// A daemon that predates the owner field sends only the flag. Its release keeps
// the lookup by address: an auto-assigned lease is freed and an EIP lease stays.
func TestAnOwnerScopedReleaseFromAnOlderDaemonKeepsItsBehaviour(t *testing.T) {
	fake := dhcp.NewFake()
	mgr, store, nc := newTestManager(t, "az1", fake, time.Now)
	seedLeaseFor(t, fake, store, dhcp.PurposeENIPublic, "eni-1", "192.0.2.91")
	seedLeaseFor(t, fake, store, dhcp.PurposeEIP, "eipalloc-1", "192.0.2.92")
	_, err := mgr.Subscribe(nc)
	require.NoError(t, err)

	for _, ip := range []string{"192.0.2.91", "192.0.2.92"} {
		reply, err := nc.Request(dhcp.TopicRelease,
			[]byte(`{"pool_name":"wan","ip":"`+ip+`","owner_scoped":true}`), 3*time.Second)
		require.NoError(t, err)
		assert.JSONEq(t, `{}`, string(reply.Data), "release of %s", ip)
	}

	_, err = store.Get(t.Context(), "eni-1")
	assert.Error(t, err, "the auto-assigned lease of an older daemon's release was not freed")
	_, err = store.Get(t.Context(), "eipalloc-1")
	assert.NoError(t, err, "an older daemon's interface release freed an Elastic IP lease")
	assert.Equal(t, 1, fake.ReleaseCount())
}

// A vpcd that predates the owner field reads only the flag, so the request has
// to keep sending it or that vpcd loses its Elastic IP guard.
func TestTheReleaseRequestNamesTheOwnerAndKeepsTheFlag(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	bodies := make(chan string, 2)
	sub, err := nc.Subscribe(dhcp.TopicRelease, func(msg *nats.Msg) {
		bodies <- string(msg.Data)
		_ = msg.Respond([]byte(`{}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	client := dhcp.NewNATSClient(nc, 3*time.Second)

	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.50", "eni-1"))
	assert.JSONEq(t, `{"pool_name":"wan","ip":"192.0.2.50","owner_scoped":true,"owner_eni_id":"eni-1"}`, <-bodies)

	require.NoError(t, client.RequestReleaseByIP(t.Context(), "wan", "192.0.2.50", ""))
	assert.JSONEq(t, `{"pool_name":"wan","ip":"192.0.2.50"}`, <-bodies)
}
