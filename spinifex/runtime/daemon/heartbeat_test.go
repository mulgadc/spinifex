package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildHeartbeat verifies that buildHeartbeat populates the struct from daemon state.
func TestBuildHeartbeat(t *testing.T) {
	t.Parallel()
	rm, err := NewResourceManager(nil, nil, nil)
	require.NoError(t, err)

	d := &Daemon{
		node: "test-node",
		clusterConfig: &config.ClusterConfig{
			Epoch: 5,
		},
		config: &config.Config{
			Services: []string{"daemon", "nats", "viperblock"},
		},
		resourceMgr: rm,
		vmMgr:       vm.NewManager(),
	}

	h := d.buildHeartbeat()
	assert.Equal(t, featurelevel.GatewayEndpoints-1, h.FeatureLevel, "without its vpcd's report, a node holds below the gateway-endpoint level")

	assert.Equal(t, "test-node", h.Node)
	assert.Equal(t, uint64(5), h.Epoch)
	assert.NotEmpty(t, h.Timestamp)
	assert.Equal(t, []string{"daemon", "nats", "viperblock"}, h.Services)
	assert.Equal(t, 0, h.VMCount)
	assert.Equal(t, 0, h.AllocatedVCPU)
	assert.Positive(t, h.AvailableVCPU)
	assert.Greater(t, h.AvailableMem, 0.0)
	assert.Equal(t, rm.reservedVCPU, h.ReservedVCPU, "ReservedVCPU must be populated from ResourceManager")
	assert.InDelta(t, rm.reservedMem, h.ReservedMem, 0.001, "ReservedMem must be populated from ResourceManager")
	assert.Positive(t, h.ReservedVCPU, "default reserve is non-zero")
	assert.Greater(t, h.ReservedMem, 0.0, "default reserve is non-zero")
}

// TestHeartbeatReflectsAllocation verifies that allocating resources changes the heartbeat values.
func TestHeartbeatReflectsAllocation(t *testing.T) {
	t.Parallel()
	rm, err := NewResourceManager(nil, nil, nil)
	require.NoError(t, err)

	d := &Daemon{
		node: "alloc-node",
		clusterConfig: &config.ClusterConfig{
			Epoch: 1,
		},
		config: &config.Config{
			Services: []string{"daemon"},
		},
		resourceMgr: rm,
		vmMgr:       vm.NewManager(),
	}

	// Take a heartbeat before allocation
	before := d.buildHeartbeat()

	// Find an instance type we can allocate
	var allocType string
	for typeName := range d.resourceMgr.instanceTypes {
		if d.resourceMgr.canAllocate(d.resourceMgr.instanceTypes[typeName], 1) >= 1 {
			allocType = typeName
			break
		}
	}
	require.NotEmpty(t, allocType, "Should have at least one allocatable instance type")

	// Allocate resources
	err = d.resourceMgr.allocate(d.resourceMgr.instanceTypes[allocType])
	require.NoError(t, err)

	// Add a VM to the instance map
	d.vmMgr.Insert(&vm.VM{
		ID:           "i-test-001",
		Status:       vm.StateRunning,
		InstanceType: allocType,
	})

	// Take a heartbeat after allocation
	after := d.buildHeartbeat()

	assert.Equal(t, 1, after.VMCount, "Should reflect 1 VM")
	assert.Greater(t, after.AllocatedVCPU, before.AllocatedVCPU, "AllocatedVCPU should increase")
	assert.Less(t, after.AvailableVCPU, before.AvailableVCPU, "AvailableVCPU should decrease")
}

// TestHeartbeatKVContract pins the on-wire JSON shape and the KV key layout
// for WriteHeartbeat/ReadHeartbeat. A renamed struct tag or changed key
// prefix would break cross-version cluster reads — a pure round-trip would
// not catch either, so we assert against the raw KV bytes.
func TestHeartbeatKVContract(t *testing.T) {
	t.Parallel()
	nc, err := nats.Connect(sharedJSNATSURL)
	require.NoError(t, err)
	defer nc.Close()

	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, jsm.InitClusterStateBucket())

	h := &Heartbeat{
		Node:          "kv-contract-node",
		Epoch:         3,
		Timestamp:     "2025-01-01T00:00:00Z",
		Services:      []string{"daemon", "nats"},
		VMCount:       2,
		AllocatedVCPU: 4,
		AvailableVCPU: 12,
		AllocatedMem:  8.0,
		AvailableMem:  24.0,
		ReservedVCPU:  2,
		ReservedMem:   4.0,
	}

	require.NoError(t, jsm.WriteHeartbeat(h))

	// Verify the KV key prefix and the JSON tag names directly. Reading back
	// via ReadHeartbeat alone would also pass against a typo'd tag.
	entry, err := jsm.clusterKV.Get(t.Context(), clusterv1.HeartbeatKey(h.Node))
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(entry.Value(), &raw))
	assert.Equal(t, "kv-contract-node", raw["node"])
	assert.Equal(t, float64(3), raw["epoch"])
	assert.Equal(t, "2025-01-01T00:00:00Z", raw["timestamp"])
	assert.Equal(t, []any{"daemon", "nats"}, raw["services"])
	assert.Equal(t, float64(2), raw["vm_count"])
	assert.Equal(t, float64(4), raw["allocated_vcpu"])
	assert.Equal(t, float64(12), raw["available_vcpu"])
	assert.Equal(t, 8.0, raw["allocated_mem_gb"])
	assert.Equal(t, 24.0, raw["available_mem_gb"])
	assert.Equal(t, float64(2), raw["reserved_vcpu"])
	assert.Equal(t, 4.0, raw["reserved_mem_gb"])

	// And ReadHeartbeat decodes the same value.
	loaded, err := jsm.ReadHeartbeat(h.Node)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	assert.Equal(t, h, loaded)
}

// The gateway judges node staleness as a multiple of this interval, and holds
// its own copy because it cannot import this package. Lengthening the publish
// cadence without moving that copy would flap every instance to impaired.
func TestHeartbeatIntervalMatchesLivenessCopy(t *testing.T) {
	t.Parallel()
	if heartbeatInterval != instancecache.HeartbeatInterval {
		t.Fatalf("heartbeat publish interval %v != instancecache.HeartbeatInterval %v; "+
			"the gateway's staleness threshold is derived from its copy, so the two must move together",
			heartbeatInterval, instancecache.HeartbeatInterval)
	}
}

// shortHeartbeatTimings divides the heartbeat write timeout, retry and
// isolation fence by ten for one test, which must not run in parallel.
func shortHeartbeatTimings(t *testing.T) {
	write, retry, fence := heartbeatWriteTimeout, heartbeatRetry, isolationFenceAfter
	heartbeatWriteTimeout, heartbeatRetry, isolationFenceAfter = write/10, retry/10, fence/10
	t.Cleanup(func() { heartbeatWriteTimeout, heartbeatRetry, isolationFenceAfter = write, retry, fence })
}

func heartbeatDaemon(t *testing.T, node string) *Daemon {
	t.Helper()
	rm, err := NewResourceManager(nil, nil, nil)
	require.NoError(t, err)
	return &Daemon{
		node:          node,
		clusterConfig: &config.ClusterConfig{Epoch: 7},
		config:        &config.Config{Services: []string{"daemon"}},
		resourceMgr:   rm,
		vmMgr:         vm.NewManager(),
	}
}

func TestStartHeartbeat_PublishesImmediately(t *testing.T) {
	t.Parallel()
	jsm, _ := newFaultInjectedJSM(t)
	d := heartbeatDaemon(t, "hb-start-node")
	d.jsManager = jsm
	ctx, cancel := context.WithCancel(t.Context())
	d.ctx = ctx
	defer cancel()

	d.startHeartbeat()

	var got *Heartbeat
	require.Eventually(t, func() bool {
		h, err := jsm.ReadHeartbeat("hb-start-node")
		got = h
		return err == nil
	}, 2*time.Second, time.Millisecond, "the first heartbeat must not wait for the ticker")
	assert.Equal(t, uint64(7), got.Epoch)
	assert.Equal(t, []string{"daemon"}, got.Services)
}

func TestPublishHeartbeat_WriteFailure(t *testing.T) {
	t.Parallel()
	jsm, f := newFaultInjectedJSM(t)
	d := heartbeatDaemon(t, "hb-fail-node")
	d.jsManager = jsm

	f.setFail("Put", true)
	d.publishHeartbeat()
	f.setFail("Put", false)

	_, err := jsm.ReadHeartbeat("hb-fail-node")
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

// TestStartHeartbeat_RetriesItsOwnConnection: a dial of the heartbeat
// connection that fails at start is tried again, so heartbeats leave the
// shared connection once their server answers.
func TestStartHeartbeat_RetriesItsOwnConnection(t *testing.T) {
	// Not parallel: the heartbeat goroutines read the interval it shortens.
	interval := heartbeatInterval
	heartbeatInterval = 100 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = interval })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	jsm, _ := newFaultInjectedJSM(t)
	d := heartbeatDaemon(t, "hb-redial-node")
	d.jsManager = jsm
	d.config.NATS.Host = fmt.Sprintf("127.0.0.1:%d", port)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.ctx = ctx
	d.startHeartbeat()

	// The heartbeat's own server comes up after the start; once the dial is
	// tried again, the beats land in its bucket.
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: port, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	require.NoError(t, err)
	ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))
	t.Cleanup(ns.Shutdown)
	nc, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	own, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, own.InitClusterStateBucket())
	require.Eventually(t, func() bool {
		_, err := own.ReadHeartbeat("hb-redial-node")
		return err == nil
	}, 50*heartbeatInterval, 20*time.Millisecond, "the heartbeat connection was never dialled again")
}
