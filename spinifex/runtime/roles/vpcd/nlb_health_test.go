package vpcd

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/sbdb"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type healthEnv struct {
	*nlbEnv

	sbEndpoint string
	sbc        *ovn.SBClient
	raw        client.Client
	kv         jetstream.KeyValue

	mu    sync.Mutex
	clock time.Time
}

func (h *healthEnv) setClock(t time.Time) {
	h.mu.Lock()
	h.clock = t
	h.mu.Unlock()
}

var healthT0 = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func newHealthEnv(t *testing.T) *healthEnv {
	t.Helper()
	e := newNLBEnv(t)
	for _, p := range []struct{ name, mac, ip string }{
		{"port-5", "02:00:00:00:00:05", "10.0.0.5"},
		{"port-6", "02:00:00:00:00:06", "10.0.0.6"},
	} {
		require.NoError(t, e.cli.CreateLogicalSwitchPort(t.Context(), "subnet-a", &nbdb.LogicalSwitchPort{
			Name: p.name, Addresses: []string{p.mac + " " + p.ip},
		}))
	}
	schema := ovntest.ReadSchema(t, filepath.Join("..", "..", "..", "domains", "network", "ovn", "testdata", "ovn-sb-24.03.6.ovsschema"))
	srv := ovntest.StartSBWithSchema(t, schema)
	dbModel, err := sbdb.FullDatabaseModel()
	require.NoError(t, err)
	raw, err := client.NewOVSDBClient(dbModel, client.WithEndpoint(srv.Endpoint))
	require.NoError(t, err)
	require.NoError(t, raw.Connect(t.Context()))
	t.Cleanup(raw.Close)

	sbc := ovn.NewSBClient(srv.Endpoint)
	require.NoError(t, sbc.Connect(t.Context()))
	t.Cleanup(sbc.Close)

	h := &healthEnv{nlbEnv: e, sbEndpoint: srv.Endpoint, sbc: sbc, raw: raw, clock: healthT0}
	e.runner.sb = sbc
	e.runner.now = func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.clock
	}
	h.kv, err = e.js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: networkv1.NLBHealthBucket, History: 1})
	require.NoError(t, err)
	return h
}

func strSet(v string) ovsdb.OvsSet {
	if v == "" {
		return ovsdb.OvsSet{GoSet: []any{}}
	}
	return ovsdb.OvsSet{GoSet: []any{v}}
}

func (h *healthEnv) transact(t *testing.T, ops ...ovsdb.Operation) {
	t.Helper()
	results, err := h.raw.Transact(t.Context(), ops...)
	require.NoError(t, err)
	_, err = ovsdb.CheckOperationResults(results, ops)
	require.NoError(t, err)
}

// addMonitor inserts one Service_Monitor row. An empty status or protocol leaves the column unset.
func (h *healthEnv) addMonitor(t *testing.T, ip, lport string, port int, status, protocol string) {
	t.Helper()
	h.transact(t, ovsdb.Operation{Op: ovsdb.OperationInsert, Table: sbdb.ServiceMonitorTable, Row: ovsdb.Row{
		"ip": ip, "port": port, "logical_port": lport, "protocol": strSet(protocol), "status": strSet(status),
		"src_ip": "10.0.0.11", "src_mac": "0a:00:00:00:00:01", "chassis_name": "host-a",
	}})
}

func (h *healthEnv) setMonitorStatus(t *testing.T, ip, status string) {
	t.Helper()
	h.transact(t, ovsdb.Operation{
		Op: ovsdb.OperationUpdate, Table: sbdb.ServiceMonitorTable,
		Where: []ovsdb.Condition{ovsdb.NewCondition("ip", ovsdb.ConditionEqual, ip)},
		Row:   ovsdb.Row{"status": strSet(status)},
	})
}

// healthIntent is a live intent with a native health check on two targets of tg-1.
func healthIntent(id string, gen uint64) networkv1.NLBIntent {
	in := nlbIntentFor(id, "vpc-a", "subnet-a", "10.0.0.10", gen)
	l := &in.Mappings[0].Listeners[0]
	l.HealthCheck = networkv1.NLBHealthCheck{
		Enabled: true, Protocol: "TCP", Port: "traffic-port",
		IntervalSeconds: 30, TimeoutSeconds: 10, HealthyThreshold: 3, UnhealthyThreshold: 2,
	}
	l.Backends = []networkv1.NLBBackend{{IP: "10.0.0.5", Port: 80}, {IP: "10.0.0.6", Port: 80}}
	in.HealthSources = []networkv1.NLBHealthSource{{SubnetID: "subnet-a", IP: "10.0.0.11"}}
	in.HealthTargets = []networkv1.NLBHealthTarget{
		{TargetGroupID: "tg-1", IP: "10.0.0.5", Port: 80, SubnetID: "subnet-a"},
		{TargetGroupID: "tg-1", IP: "10.0.0.6", Port: 80, SubnetID: "subnet-a"},
	}
	return in
}

func (h *healthEnv) readHealth(t *testing.T, id string) (networkv1.NLBHealth, uint64, bool) {
	t.Helper()
	entry, err := h.kv.Get(t.Context(), id)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return networkv1.NLBHealth{}, 0, false
	}
	require.NoError(t, err)
	rec, err := networkv1.DecodeNLBHealth(entry.Value())
	require.NoError(t, err)
	return rec, entry.Revision(), true
}

// statuses maps "tg/ip" of each target to its status.
func statuses(rec networkv1.NLBHealth) map[string]string {
	out := map[string]string{}
	for _, tg := range rec.Targets {
		out[tg.TargetGroupID+"/"+tg.IP] = tg.Status
	}
	return out
}

// passUntilHealth runs passes until the record of id has the wanted statuses.
func (h *healthEnv) passUntilHealth(t *testing.T, id string, want map[string]string) networkv1.NLBHealth {
	t.Helper()
	var rec networkv1.NLBHealth
	require.Eventually(t, func() bool {
		h.runner.pass(t.Context())
		var ok bool
		rec, _, ok = h.readHealth(t, id)
		return ok && assert.ObjectsAreEqual(want, statuses(rec))
	}, 5*time.Second, 20*time.Millisecond)
	return rec
}

func TestNLBHealth_OnlineAndOfflineAndErrorMap(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 4))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "error", "")

	rec := h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "offline"})
	assert.Equal(t, uint64(4), rec.Generation)
	assert.Equal(t, "vpc-a", rec.VpcID)

	h.setMonitorStatus(t, "10.0.0.5", "offline")
	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "offline", "tg-1/10.0.0.6": "offline"})
}

func TestNLBHealth_AbsentIsUnknownNeverOffline(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	// 10.0.0.5 has no row; 10.0.0.6 has a row that has no status yet.
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "", "tcp")

	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "unknown", "tg-1/10.0.0.6": "unknown"})
}

func TestNLBHealth_NoWriteWhenUnchanged(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "online", "tcp")
	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "online"})

	_, rev, _ := h.readHealth(t, "nlb-h1")
	h.setClock(healthT0.Add(time.Hour))
	h.runner.pass(t.Context())
	h.runner.pass(t.Context())
	_, rev2, _ := h.readHealth(t, "nlb-h1")
	assert.Equal(t, rev, rev2)
}

func TestNLBHealth_SharedServiceMonitorMapsToBothTargets(t *testing.T) {
	h := newHealthEnv(t)
	in := healthIntent("nlb-h1", 1)
	// A second listener and group check the same address and port.
	second := in.Mappings[0].Listeners[0]
	second.Port, second.TargetGroupID = 81, "tg-2"
	second.Backends = []networkv1.NLBBackend{{IP: "10.0.0.5", Port: 80}}
	in.Mappings[0].Listeners = append(in.Mappings[0].Listeners, second)
	in.HealthTargets = []networkv1.NLBHealthTarget{
		{TargetGroupID: "tg-1", IP: "10.0.0.5", Port: 80, SubnetID: "subnet-a"},
		{TargetGroupID: "tg-2", IP: "10.0.0.5", Port: 80, SubnetID: "subnet-a"},
	}
	putIntent(t, h.createIntentBucket(t), in)
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")

	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-2/10.0.0.5": "online"})
}

func TestNLBHealth_OtherLogicalPortDoesNotLeak(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	// Another VPC runs the same address on another logical port.
	h.addMonitor(t, "10.0.0.5", "other-vpc-port", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "offline", "tcp")

	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "unknown", "tg-1/10.0.0.6": "offline"})
}

func TestNLBHealth_UDPMonitorRowIsIgnored(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "udp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "online", "tcp")

	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "unknown", "tg-1/10.0.0.6": "online"})
}

// A prober target is unknown while no prober on this node has decided it, even
// when a Service_Monitor row exists for the same endpoint.
func TestNLBHealth_ProberTargetIsUnknownWithoutAProberResult(t *testing.T) {
	h := newHealthEnv(t)
	in := healthIntent("nlb-h1", 1)
	in.HealthTargets[1].Prober = true
	putIntent(t, h.createIntentBucket(t), in)
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "online", "tcp")

	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "unknown"})
}

func TestNLBHealth_ObservedAtMovesOnlyWithTheStatus(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "online", "tcp")
	rec := h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "online"})
	for _, tg := range rec.Targets {
		assert.True(t, tg.ObservedAt.Equal(healthT0))
	}

	t1 := healthT0.Add(time.Minute)
	h.setClock(t1)
	h.setMonitorStatus(t, "10.0.0.5", "offline")
	rec = h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "offline", "tg-1/10.0.0.6": "online"})
	for _, tg := range rec.Targets {
		if tg.IP == "10.0.0.5" {
			assert.True(t, tg.ObservedAt.Equal(t1), "changed target takes the new time")
		} else {
			assert.True(t, tg.ObservedAt.Equal(healthT0), "unchanged target keeps its time")
		}
	}
}

func TestNLBHealth_ReRegisteredTargetStampsTheFirstReadAfterTheRegistration(t *testing.T) {
	h := newHealthEnv(t)
	kv := h.createIntentBucket(t)
	putIntent(t, kv, healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "online", "tcp")
	want := map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "online"}
	h.passUntilHealth(t, "nlb-h1", want)

	// The target 10.0.0.5 registered again after the status was first seen.
	in := healthIntent("nlb-h1", 2)
	in.HealthTargets[0].RegisteredAt = healthT0.Add(time.Minute)
	putIntent(t, kv, in)
	t2 := healthT0.Add(2 * time.Minute)
	h.setClock(t2)
	require.Eventually(t, func() bool {
		h.runner.pass(t.Context())
		rec, _, _ := h.readHealth(t, "nlb-h1")
		return rec.Generation == 2
	}, 5*time.Second, 20*time.Millisecond)

	rec, _, _ := h.readHealth(t, "nlb-h1")
	for _, tg := range rec.Targets {
		if tg.IP == "10.0.0.5" {
			assert.True(t, tg.ObservedAt.Equal(t2), "the time is the first read after the new registration; ELBv2 decides when the status counts")
		} else {
			assert.True(t, tg.ObservedAt.Equal(healthT0), "a target registered earlier keeps its time")
		}
	}
}

func TestNLBHealth_ClockBehindRegistrationStampsTheRegistrationTime(t *testing.T) {
	h := newHealthEnv(t)
	kv := h.createIntentBucket(t)
	in := healthIntent("nlb-h1", 1)
	reg := healthT0.Add(time.Minute)
	in.HealthTargets[0].RegisteredAt = reg
	putIntent(t, kv, in)
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.addMonitor(t, "10.0.0.6", "port-6", 80, "online", "tcp")
	want := map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "online"}
	h.passUntilHealth(t, "nlb-h1", want)

	rec, rev, _ := h.readHealth(t, "nlb-h1")
	for _, tg := range rec.Targets {
		if tg.IP == "10.0.0.5" {
			assert.True(t, tg.ObservedAt.Equal(reg), "a status read after the registration is not older than it")
		}
	}
	h.runner.pass(t.Context())
	_, rev2, _ := h.readHealth(t, "nlb-h1")
	assert.Equal(t, rev, rev2, "an unchanged status is not written again")
}

func TestNLBHealth_LeaseLossStopsTheWrite(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	// The lease holds while the rows are written and fails after.
	h.runner.confirm = func(ctx context.Context) error {
		if len(h.owners(t)) > 0 {
			return errors.New("lease lost")
		}
		return nil
	}
	require.Eventually(t, func() bool {
		h.runner.pass(t.Context())
		return len(h.owners(t)) > 0
	}, 5*time.Second, 20*time.Millisecond)
	// The pass gate fails now, so call the realizer step directly.
	for range 3 {
		_, _, _ = h.runner.realize(t.Context(), "vpc-a", []networkv1.NLBIntent{healthIntent("nlb-h1", 1)})
	}
	_, _, ok := h.readHealth(t, "nlb-h1")
	assert.False(t, ok, "no health record without a confirmed lease")

	h.runner.confirm = func(context.Context) error { return nil }
	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "unknown"})
}

func TestNLBHealth_SBNotConnectedWritesNothing(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	down := ovn.NewSBClient(h.sbEndpoint)
	h.runner.sb = down

	h.passUntilApplied(t, "nlb-h1", 1)
	h.runner.pass(t.Context())
	_, _, ok := h.readHealth(t, "nlb-h1")
	assert.False(t, ok, "an unreachable Southbound DB records no unknown")
	assert.True(t, h.runner.sbDown)

	require.NoError(t, down.Connect(t.Context()))
	t.Cleanup(down.Close)
	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "unknown"})
	assert.False(t, h.runner.sbDown)
}

func TestNLBHealth_SBNotConnectedWritesProberResultsAndKeepsNative(t *testing.T) {
	h := newHealthEnv(t)
	in := healthIntent("nlb-h1", 1)
	in.HealthTargets[1].Prober = true
	putIntent(t, h.createIntentBucket(t), in)
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")

	p, now, _ := scriptedProber(t, false, false, true)
	tgt := tcpTarget("10.0.0.6", 1, 2)
	tgt.key.lb = "nlb-h1"
	p.set([]proberTarget{tgt})
	step(t, p, now)
	step(t, p, now)
	h.runner.prober = p
	before := h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "offline"})

	h.runner.sb = ovn.NewSBClient(h.sbEndpoint)
	h.setClock(healthT0.Add(time.Minute))
	step(t, p, now)
	after := h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "online"})
	assert.True(t, h.runner.sbDown)
	assert.Equal(t, before.Targets[0], after.Targets[0], "an OVN-checked target keeps its stored status and time")
	assert.Equal(t, healthT0.Add(time.Minute), after.Targets[1].ObservedAt)
}

func TestNLBHealth_NoSBClientWritesNothing(t *testing.T) {
	h := newHealthEnv(t)
	putIntent(t, h.createIntentBucket(t), healthIntent("nlb-h1", 1))
	h.runner.sb = nil
	h.passUntilApplied(t, "nlb-h1", 1)
	_, _, ok := h.readHealth(t, "nlb-h1")
	assert.False(t, ok)
}

func TestNLBHealth_DeletingIntentRemovesTheRecord(t *testing.T) {
	h := newHealthEnv(t)
	kv := h.createIntentBucket(t)
	putIntent(t, kv, healthIntent("nlb-h1", 1))
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")
	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "unknown"})

	del := healthIntent("nlb-h1", 2)
	del.Deleting = true
	del.Mappings[0].Listeners = []networkv1.NLBListener{}
	putIntent(t, kv, del)
	require.Eventually(t, func() bool {
		h.runner.pass(t.Context())
		_, absent, ok := h.appliedAbsent(t, "nlb-h1")
		_, _, has := h.readHealth(t, "nlb-h1")
		return ok && absent && !has
	}, 5*time.Second, 20*time.Millisecond)
}
