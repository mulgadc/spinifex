package qmpcollector

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	telemetryv1 "github.com/mulgadc/spinifex/contracts/telemetry/v1"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// userHZ is the kernel jiffy rate exposed in /proc/<pid>/stat. USER_HZ is 100
// on every Linux architecture spinifex targets (x86_64, aarch64).
const userHZ = 100.0

// pollerTracerName is the stable instrumentation scope for per-instance poll
// spans. It intentionally survives this package relocation so existing
// dashboards and alerts do not split their trace series.
const pollerTracerName = "github.com/mulgadc/spinifex/spinifex/services/qmpcollector"

// sample is one raw counter snapshot; published values are deltas between
// consecutive samples.
type sample struct {
	at         time.Time
	cpuJiffies uint64 // Σ utime+stime across vCPU threads
	rdBytes    int64  // cumulative, summed across block devices
	wrBytes    int64
	rdOps      int64
	wrOps      int64
	rxBytes    uint64 // tap rx = guest egress (NetworkOut)
	txBytes    uint64 // tap tx = guest ingress (NetworkIn)
	rxPackets  uint64 // tap rx = guest egress (NetworkPacketsOut)
	txPackets  uint64 // tap tx = guest ingress (NetworkPacketsIn)
	balloonOK  bool
	balloon    int64 // current guest memory bytes (gauge)
}

// poller collects one VM on its monitoring period, staggered per instance.
type poller struct {
	cfg    *Config
	nc     *nats.Conn
	cancel context.CancelFunc

	// retier wakes run when the monitoring tier changes, so a period move is
	// not queued behind a tick of the period being replaced.
	retier chan struct{}

	mu   sync.Mutex
	meta telemetryv1.GuestTelemetryMeta
	prev *sample
}

func newPoller(cfg *Config, nc *nats.Conn, meta telemetryv1.GuestTelemetryMeta) *poller {
	return &poller{cfg: cfg, nc: nc, meta: meta, retier: make(chan struct{}, 1)}
}

// updateMeta refreshes taps/period after an ENI hot-plug or monitoring-tier
// rewrite, waking the run loop when the period moved.
func (p *poller) updateMeta(meta telemetryv1.GuestTelemetryMeta) {
	p.mu.Lock()
	retier := meta.PeriodSeconds != p.meta.PeriodSeconds
	p.meta = meta
	p.mu.Unlock()
	if !retier {
		return
	}
	// Non-blocking: the loop re-reads the period itself, so one pending
	// signal is enough and a slow poller must not stall the collector.
	select {
	case p.retier <- struct{}{}:
	default:
	}
}

func (p *poller) snapshotMeta() telemetryv1.GuestTelemetryMeta {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta
}

func (p *poller) period() time.Duration {
	// Both tiers sample at 60s so detailed monitoring has history when it is
	// turned on; 300s stays the safe default for absent/garbage values.
	if secs := p.snapshotMeta().PeriodSeconds; secs != 60 && secs != 300 {
		return 300 * time.Second
	}
	return 60 * time.Second
}

func (p *poller) start(ctx context.Context) {
	ctx, p.cancel = context.WithCancel(ctx)
	p.startLive(ctx)
	go p.run(ctx)
}

// startLive answers the console's live view for this instance until ctx ends.
// Live data is optional, so a failure only costs this instance its live view.
func (p *poller) startLive(ctx context.Context) {
	sub, err := newLiveSampler(p.cfg, p.nc, p.snapshotMeta).subscribe(ctx)
	if err != nil {
		slog.Warn("qmp-collector: live view unavailable", "instanceId", p.snapshotMeta().InstanceID, "err", err)
		return
	}
	go func() {
		<-ctx.Done()
		_ = sub.Unsubscribe()
	}()
}

func (p *poller) stop() {
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *poller) run(ctx context.Context) {
	period := p.period()
	select {
	case <-ctx.Done():
		return
	case <-time.After(staggerOffset(p.snapshotMeta().InstanceID, period)):
	}

	ticker := time.NewTicker(period)
	defer ticker.Stop()

	applyPeriod := func() {
		if next := p.period(); next != period {
			period = next
			ticker.Reset(period)
		}
	}

	for {
		p.tick(ctx)
		// Reset on the retier signal rather than waiting out the interval
		// being replaced: at 300s, moving to the detailed tier would
		// otherwise take five minutes to take effect. The next sample still
		// lands a full new period away, so a published delta always spans
		// the period it declares.
		for ticked := false; !ticked; {
			select {
			case <-ctx.Done():
				return
			case <-p.retier:
				applyPeriod()
			case <-ticker.C:
				ticked = true
			}
		}
		applyPeriod()
	}
}

// tick takes a snapshot and publishes the delta against the previous one.
// The first snapshot only primes counters; any error or counter regression
// (QEMU restarted) re-primes instead of publishing garbage. Each call opens a
// root span so poll failures surface in APM alongside the journald warning.
func (p *poller) tick(ctx context.Context) {
	meta := p.snapshotMeta()
	ctx, span := otel.Tracer(pollerTracerName).Start(ctx, "qmp.poll_instance",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String("instance.id", meta.InstanceID)))
	defer span.End()

	cur, err := p.collect(meta)
	if err != nil {
		slog.WarnContext(ctx, "qmp-collector: collect failed, re-priming",
			"instanceId", meta.InstanceID, "err", err)
		natsmsg.MarkSpanError(span, err)
		p.mu.Lock()
		p.prev = nil
		p.mu.Unlock()
		return
	}

	p.mu.Lock()
	prev := p.prev
	p.prev = cur
	p.mu.Unlock()
	if prev == nil {
		return
	}

	batch, ok := buildBatch(meta, p.cfg.NodeName, prev, cur)
	if !ok {
		return
	}
	data, err := json.Marshal(batch)
	if err != nil {
		slog.ErrorContext(ctx, "qmp-collector: marshal batch", "instanceId", meta.InstanceID, "err", err)
		natsmsg.MarkSpanError(span, err)
		return
	}
	if err := p.nc.Publish(MetricsEC2SubjectPrefix+meta.InstanceID, data); err != nil {
		slog.WarnContext(ctx, "qmp-collector: publish failed", "instanceId", meta.InstanceID, "err", err)
		natsmsg.MarkSpanError(span, err)
		return
	}
	slog.DebugContext(ctx, "qmp-collector: published", "instanceId", meta.InstanceID, "series", len(batch.Series))
}

// collect dials the telemetry socket fresh each tick (no held connection to
// leak across QEMU restarts) and reads QMP + procfs + sysfs counters.
func (p *poller) collect(meta telemetryv1.GuestTelemetryMeta) (*sample, error) {
	client, err := qmp.NewQMPClient(meta.Socket)
	if err != nil {
		return nil, fmt.Errorf("dial telemetry socket: %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := client.Execute(qmp.QMPCommand{Execute: "qmp_capabilities"}, nil); err != nil {
		return nil, fmt.Errorf("qmp_capabilities: %w", err)
	}

	var cpus []qmp.CPUInfoFast
	if err := client.Execute(qmp.QMPCommand{Execute: "query-cpus-fast"}, &cpus); err != nil {
		return nil, fmt.Errorf("query-cpus-fast: %w", err)
	}
	var stats []qmp.BlockStats
	if err := client.Execute(qmp.QMPCommand{Execute: "query-blockstats"}, &stats); err != nil {
		return nil, fmt.Errorf("query-blockstats: %w", err)
	}

	s := &sample{at: time.Now()}

	// Balloon is optional hardware; absence just drops the memory series.
	var balloon qmp.BalloonInfo
	if err := client.Execute(qmp.QMPCommand{Execute: "query-balloon"}, &balloon); err == nil {
		s.balloonOK = true
		s.balloon = balloon.Actual
	}

	for _, cpu := range cpus {
		jiffies, err := threadJiffies(p.cfg.ProcRoot, cpu.ThreadID)
		if err != nil {
			return nil, fmt.Errorf("vCPU %d thread %d: %w", cpu.CPUIndex, cpu.ThreadID, err)
		}
		s.cpuJiffies += jiffies
	}

	for _, bs := range stats {
		s.rdBytes += bs.Stats.RdBytes
		s.wrBytes += bs.Stats.WrBytes
		s.rdOps += bs.Stats.RdOperations
		s.wrOps += bs.Stats.WrOperations
	}

	addTapCounters(p.cfg.SysRoot, meta.Taps, s)

	return s, nil
}

// addTapCounters sums each tap's byte and packet counters into s. A tap that
// disappeared mid-interval (hot-unplug race) is skipped; the next metadata
// refresh drops it for good.
func addTapCounters(sysRoot string, taps []string, s *sample) {
	for _, tap := range taps {
		var values [4]uint64
		ok := true
		for i, name := range []string{"rx_bytes", "tx_bytes", "rx_packets", "tx_packets"} {
			v, err := readSysfsCounter(sysRoot, tap, name)
			if err != nil {
				ok = false
				break
			}
			values[i] = v
		}
		if !ok {
			continue
		}
		s.rxBytes += values[0]
		s.txBytes += values[1]
		s.rxPackets += values[2]
		s.txPackets += values[3]
	}
}

// threadJiffies returns utime+stime for a host thread from /proc/<tid>/stat.
// Fields are parsed after the last ')' so a comm containing spaces or parens
// cannot shift positions: utime and stime are then fields 12 and 13 (0-based)
// of the remainder.
func threadJiffies(procRoot string, tid int) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(tid), "stat"))
	if err != nil {
		return 0, err
	}
	raw := string(data)
	_, after, ok := strings.CutLast(raw, ")")
	if !ok {
		return 0, fmt.Errorf("malformed stat for tid %d", tid)
	}
	fields := strings.Fields(after)
	if len(fields) < 14 {
		return 0, fmt.Errorf("short stat for tid %d: %d fields", tid, len(fields))
	}
	utime, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse utime for tid %d: %w", tid, err)
	}
	stime, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse stime for tid %d: %w", tid, err)
	}
	return utime + stime, nil
}

func readSysfsCounter(sysRoot, iface, counter string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(sysRoot, "class", "net", iface, "statistics", counter))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

// buildBatch converts two snapshots into the locked goanna_ec2_* series set.
// ok is false when a counter regressed (QEMU restart between ticks) — the
// fresh snapshot then serves as the new baseline and nothing is published.
func buildBatch(meta telemetryv1.GuestTelemetryMeta, node string, prev, cur *sample) (TelemetryBatch, bool) {
	elapsed := cur.at.Sub(prev.at).Seconds()
	if elapsed <= 0 {
		return TelemetryBatch{}, false
	}
	if cur.cpuJiffies < prev.cpuJiffies ||
		cur.rdBytes < prev.rdBytes || cur.wrBytes < prev.wrBytes ||
		cur.rdOps < prev.rdOps || cur.wrOps < prev.wrOps ||
		cur.rxBytes < prev.rxBytes || cur.txBytes < prev.txBytes ||
		cur.rxPackets < prev.rxPackets || cur.txPackets < prev.txPackets {
		return TelemetryBatch{}, false
	}

	labels := map[string]string{
		"namespace":   "AWS/EC2",
		"instance_id": meta.InstanceID,
	}
	if meta.AccountID != "" {
		labels[cloudwatchAccountDimension] = meta.AccountID
	}

	vcpus := max(meta.VCPUs, 1)
	cpuPct := float64(cur.cpuJiffies-prev.cpuJiffies) / userHZ / elapsed / float64(vcpus) * 100
	if cpuPct > 100 {
		cpuPct = 100
	}

	series := []TelemetrySeries{
		{Name: "goanna_ec2_cpu_utilization", Labels: labels, Value: cpuPct, Unit: "Percent"},
		{Name: "goanna_ec2_network_in_bytes", Labels: labels, Value: float64(cur.txBytes - prev.txBytes), Unit: "Bytes"},
		{Name: "goanna_ec2_network_out_bytes", Labels: labels, Value: float64(cur.rxBytes - prev.rxBytes), Unit: "Bytes"},
		{Name: "goanna_ec2_network_packets_in", Labels: labels, Value: float64(cur.txPackets - prev.txPackets), Unit: "Count"},
		{Name: "goanna_ec2_network_packets_out", Labels: labels, Value: float64(cur.rxPackets - prev.rxPackets), Unit: "Count"},
		{Name: "goanna_ec2_disk_read_bytes", Labels: labels, Value: float64(cur.rdBytes - prev.rdBytes), Unit: "Bytes"},
		{Name: "goanna_ec2_disk_write_bytes", Labels: labels, Value: float64(cur.wrBytes - prev.wrBytes), Unit: "Bytes"},
		{Name: "goanna_ec2_disk_read_ops", Labels: labels, Value: float64(cur.rdOps - prev.rdOps), Unit: "Count"},
		{Name: "goanna_ec2_disk_write_ops", Labels: labels, Value: float64(cur.wrOps - prev.wrOps), Unit: "Count"},
	}
	if cur.balloonOK {
		series = append(series, TelemetrySeries{
			Name: "goanna_ec2_memory_actual_bytes", Labels: labels,
			Value: float64(cur.balloon), Unit: "Bytes",
		})
	}

	return TelemetryBatch{
		TS:            cur.at.Unix(),
		PeriodSeconds: int(elapsed + 0.5),
		Node:          node,
		Series:        series,
	}, true
}
