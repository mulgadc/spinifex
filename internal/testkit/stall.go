package testutil

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	hostcommand "github.com/mulgadc/spinifex/spinifex/runtime/host/command"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/require"
)

// StallCluster is three in-process NATS servers, each storing JetStream on a
// device-mapper device a test can suspend. scripts/lease-leader-stall.sh builds
// the devices and names them in the environment.
type StallCluster struct {
	Servers []*server.Server
	Devices []string
	Hold    time.Duration
}

// StartStallCluster starts the servers on the devices the script built, or
// skips the test without them. watch runs beside each server, as the NATS
// role runs its stall watch.
func StartStallCluster(t *testing.T, watch func(context.Context, *server.Server, *server.Options)) *StallCluster {
	t.Helper()
	dirsEnv := os.Getenv("SPX_LEASE_STALL_DIRS")
	if dirsEnv == "" {
		t.Skip("needs the devices scripts/lease-leader-stall.sh builds")
	}
	dirs := strings.Split(dirsEnv, ",")
	devices := strings.Split(os.Getenv("SPX_LEASE_STALL_DEVICES"), ",")
	require.Len(t, dirs, 3)
	require.Len(t, devices, 3)
	secs, err := strconv.Atoi(os.Getenv("SPX_LEASE_STALL_SECONDS"))
	require.NoError(t, err)
	logDir := os.Getenv("SPX_LEASE_STALL_LOGS")

	ports := make([]int, len(dirs))
	routes := make([]*url.URL, len(dirs))
	for i := range dirs {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr, ok := l.Addr().(*net.TCPAddr)
		require.True(t, ok)
		ports[i] = addr.Port
		require.NoError(t, l.Close())
		routes[i] = &url.URL{Scheme: "nats-route", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[i]))}
	}
	c := &StallCluster{Devices: devices, Hold: time.Duration(secs) * time.Second}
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
		if watch != nil {
			go watch(ctx, ns, opts)
		}
		c.Servers = append(c.Servers, ns)
	}
	t.Cleanup(func() {
		for _, ns := range c.Servers {
			ns.Shutdown()
		}
	})
	return c
}

// Leader is the index of a server that reports leading stream, or -1.
func (c *StallCluster) Leader(stream string) int {
	for i, ns := range c.Servers {
		if ns.JetStreamIsStreamLeader(server.DEFAULT_GLOBAL_ACCOUNT, stream) {
			return i
		}
	}
	return -1
}

// Suspend holds every I/O to server i's store until the returned resume runs;
// a test cleanup resumes it too. The page cache is dropped first.
func (c *StallCluster) Suspend(t *testing.T, i int) (resume func()) {
	t.Helper()
	// A busy host's reads miss the page cache; dropping it makes reads of the
	// held store wait on the device, as they did on dev-prod.
	out, err := hostcommand.SudoCommand("sh", "-c", "sync && echo 3 > /proc/sys/vm/drop_caches").CombinedOutput()
	require.NoError(t, err, "drop caches: %s", out)
	dmsetup(t, "suspend", "--nolockfs", c.Devices[i])
	done := false
	resume = func() {
		if !done {
			done = true
			dmsetup(t, "resume", c.Devices[i])
		}
	}
	t.Cleanup(func() {
		if !done {
			_ = hostcommand.SudoCommand("dmsetup", "resume", c.Devices[i]).Run()
		}
	})
	return resume
}

func dmsetup(t *testing.T, args ...string) {
	t.Helper()
	out, err := hostcommand.SudoCommand("dmsetup", args...).CombinedOutput()
	require.NoError(t, err, "dmsetup %v: %s", args, out)
}
