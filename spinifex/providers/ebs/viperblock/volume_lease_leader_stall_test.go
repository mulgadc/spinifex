package viperblock

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	natsrole "github.com/mulgadc/spinifex/spinifex/runtime/roles/nats"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// leaseStream is the JetStream stream behind the volume lease bucket.
const leaseStream = "KV_" + volumeLeaseBucket

// stallCluster is three in-process NATS servers, each storing JetStream on
// its own device-mapper device that the test can suspend.
type stallCluster struct {
	servers []*server.Server
	devices []string
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func startStallCluster(t *testing.T, dirs, devices []string, logDir string) *stallCluster {
	t.Helper()
	ports := make([]int, len(dirs))
	routes := make([]*url.URL, len(dirs))
	for i := range dirs {
		ports[i] = freePort(t)
		routes[i] = &url.URL{Scheme: "nats-route", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[i]))}
	}
	c := &stallCluster{devices: devices}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for i, dir := range dirs {
		opts := &server.Options{
			ServerName: fmt.Sprintf("stall-n%d", i+1),
			Host:       "127.0.0.1",
			Port:       -1,
			JetStream:  true,
			StoreDir:   dir,
			NoSigs:     true,
			LogFile:    filepath.Join(logDir, fmt.Sprintf("n%d.log", i+1)),
			Cluster:    server.ClusterOpts{Name: "lease-stall", Host: "127.0.0.1", Port: ports[i]},
			Routes:     routes,
		}
		ns, err := server.NewServer(opts)
		require.NoError(t, err)
		ns.ConfigureLogger()
		ns.Start()
		require.True(t, ns.ReadyForConnections(10*time.Second))
		// The NATS role runs this beside every server it starts.
		go natsrole.WatchLeaderStall(ctx, ns, opts)
		c.servers = append(c.servers, ns)
	}
	t.Cleanup(func() {
		for _, ns := range c.servers {
			ns.Shutdown()
		}
	})
	return c
}

// leader is the index of the server leading the lease stream, or -1.
func (c *stallCluster) leader() int {
	for i, ns := range c.servers {
		if ns.JetStreamIsStreamLeader(server.DEFAULT_GLOBAL_ACCOUNT, leaseStream) {
			return i
		}
	}
	return -1
}

func dmsetup(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.Command("sudo", append([]string{"-n", "dmsetup"}, args...)...).CombinedOutput()
	require.NoError(t, err, "dmsetup %v: %s", args, out)
}

// refuseAsStaleLeader answers every conditional write to the lease bucket from
// ns at once with the refusal a stale stream leader sent on dev-prod: it kept
// the stream's subscription and refused while the new leader stored the write.
// staleRefusals is what the held server refused: per lease key, the revisions
// the refused writes were conditioned on.
type staleRefusals struct {
	mu    sync.Mutex
	conds map[string][]uint64
}

func (r *staleRefusals) add(key string, cond uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.conds[key] = append(r.conds[key], cond)
}

func refuseAsStaleLeader(t *testing.T, ns *server.Server, refused *staleRefusals) *nats.Subscription {
	t.Helper()
	nc, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	refusal := []byte(`{"error":{"code":400,"err_code":10164,"description":"wrong last sequence"}}`)
	sub, err := nc.Subscribe("$KV."+volumeLeaseBucket+".>", func(m *nats.Msg) {
		cond, err := strconv.ParseUint(m.Header.Get(jetstream.ExpectedLastSubjSeqHeader), 10, 64)
		if m.Reply != "" && err == nil && m.Respond(refusal) == nil {
			refused.add(strings.TrimPrefix(m.Subject, "$KV."+volumeLeaseBucket+"."), cond)
		}
	})
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	return sub
}

// TestLeaseLeaderStall_DeviceSuspend holds the lease stream leader's store
// device for longer than lease validity. No lease may be surrendered. It runs
// only under scripts/lease-leader-stall.sh, which builds the devices.
func TestLeaseLeaderStall_DeviceSuspend(t *testing.T) {
	dirsEnv := os.Getenv("SPX_LEASE_STALL_DIRS")
	if dirsEnv == "" {
		t.Skip("needs the devices scripts/lease-leader-stall.sh builds")
	}
	dirs := strings.Split(dirsEnv, ",")
	devices := strings.Split(os.Getenv("SPX_LEASE_STALL_DEVICES"), ",")
	require.Len(t, dirs, 3)
	require.Len(t, devices, 3)
	stall, err := strconv.Atoi(os.Getenv("SPX_LEASE_STALL_SECONDS"))
	require.NoError(t, err)

	clustersize.RedeclareForTest(t, 3)
	c := startStallCluster(t, dirs, devices, os.Getenv("SPX_LEASE_STALL_LOGS"))

	ctx := t.Context()
	nc0, err := nats.Connect(c.servers[0].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc0.Close)
	js0, err := jetstream.New(nc0)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := js0.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
			Bucket: volumeLeaseBucket, TTL: volumeLeaseTTL, History: 1, Replicas: 3,
		})
		return err == nil
	}, 60*time.Second, 500*time.Millisecond, "the lease bucket was never created")

	// One lease store per server, as each host's viperblock talks to its own.
	var lostMu sync.Mutex
	var lost []string
	stores := make([]*volumeLeases, len(c.servers))
	for i, ns := range c.servers {
		nc, err := nats.Connect(ns.ClientURL())
		require.NoError(t, err)
		t.Cleanup(nc.Close)
		stores[i], err = newVolumeLeases(ctx, nc, fmt.Sprintf("node-%d", i+1))
		require.NoError(t, err)
		stores[i].onLost = func(_ context.Context, volume string, _ leaseLossKind) {
			lostMu.Lock()
			lost = append(lost, volume)
			lostMu.Unlock()
		}
	}

	// Spread the confirmations across one renewal interval, as on a live host.
	const perStore = 6
	held := 0
	step := volumeLeaseRenewInterval / (perStore * 3)
	for v := range perStore {
		for i, store := range stores {
			_, err := store.acquire(ctx, fmt.Sprintf("vol-stall-n%d-%02d", i+1, v))
			require.NoError(t, err)
			held++
			<-time.After(step)
		}
	}
	t.Logf("holding %d leases", held)

	leader := c.leader()
	require.NotEqual(t, -1, leader, "no server leads the lease stream")
	t.Logf("lease stream leader is %s; suspending %s for %ds", c.servers[leader].Name(), devices[leader], stall)

	var all []*volumeLease
	for _, store := range stores {
		store.mu.Lock()
		for _, lease := range store.held {
			all = append(all, lease)
		}
		store.mu.Unlock()
	}
	least := volumeLeaseValidity
	for _, lease := range all {
		least = min(least, lease.untilLapse())
	}
	// renewedSince counts the leases confirmed by a write sent after at.
	renewedSince := func(at time.Time) int {
		n := 0
		for _, lease := range all {
			if lease.lastConfirmed().After(at) {
				n++
			}
		}
		return n
	}

	start := time.Now()
	dmsetup(t, "suspend", "--nolockfs", devices[leader])
	t.Logf("the least validity any lease had left at the suspend: %s", least.Round(time.Millisecond))
	resumed := false
	t.Cleanup(func() {
		if !resumed {
			_ = exec.Command("sudo", "-n", "dmsetup", "resume", devices[leader]).Run()
		}
	})

	// Record where each server says the leadership is while the device is held.
	hold := time.After(time.Duration(stall) * time.Second)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	seen := ""
	renewed := 0
	var stale *nats.Subscription
	refused := &staleRefusals{conds: map[string][]uint64{}}
	for over := false; !over; {
		select {
		case <-hold:
			over = true
		case <-tick.C:
			var leaders []string
			for _, ns := range c.servers {
				if ns.JetStreamIsStreamLeader(server.DEFAULT_GLOBAL_ACCOUNT, leaseStream) {
					leaders = append(leaders, ns.Name())
				}
			}
			if n := renewedSince(start); n != renewed {
				t.Logf("+%s leases confirmed by a renewal sent during the stall: %d of %d", time.Since(start).Round(time.Millisecond), n, len(all))
				renewed = n
			}
			if now := strings.Join(leaders, ","); now != seen {
				t.Logf("+%s servers that report the lease stream leadership: %s", time.Since(start).Round(time.Millisecond), now)
				seen = now
			}
			if stale == nil && slices.ContainsFunc(leaders, func(n string) bool { return n != c.servers[leader].Name() }) {
				stale = refuseAsStaleLeader(t, c.servers[leader], refused)
				t.Logf("+%s the held server now refuses conditional writes at once, as a stale leader did on dev-prod", time.Since(start).Round(time.Millisecond))
			}
		}
	}
	inHold := renewedSince(start)
	dmsetup(t, "resume", devices[leader])
	resumed = true
	require.NotNil(t, stale, "no other server took the lease stream's leadership during the stall")
	// A write conditioned on revision R can only be stored as a revision above
	// R, so a holder past every R it was refused on confirmed a refused write.
	refused.mu.Lock()
	n, past := 0, 0
	for _, lease := range all {
		conds := refused.conds[lease.key]
		n += len(conds)
		lease.mu.Lock()
		if len(conds) > 0 && lease.revision > slices.Max(conds) {
			past++
		}
		lease.mu.Unlock()
	}
	refused.mu.Unlock()
	require.Positive(t, n, "the held server refused no renewal, so the stale-leader case was not exercised")
	require.Positive(t, past, "no holder confirmed a write the held server refused")
	t.Logf("renewals refused by the held server: %d; holders past every refused revision: %d; leases confirmed during the stall: %d of %d", n, past, inHold, len(all))
	require.Equal(t, len(all), inHold, "a lease was not confirmed while the held server refused its renewals")
	t.Logf("+%s device resumed", time.Since(start).Round(time.Millisecond))

	// Give every lease one more validity deadline after the resume.
	<-time.After(volumeLeaseRenewInterval + volumeLeaseCheckInterval)

	lostMu.Lock()
	defer lostMu.Unlock()
	require.Empty(t, lost, "%d of %d leases were surrendered while one store device stalled", len(lost), held)
}
