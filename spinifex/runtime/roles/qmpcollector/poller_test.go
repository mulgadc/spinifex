package qmpcollector

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	telemetryv1 "github.com/mulgadc/spinifex/contracts/telemetry/v1"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestThreadJiffies(t *testing.T) {
	procRoot := t.TempDir()

	tests := []struct {
		name    string
		tid     int
		stat    string
		want    uint64
		wantErr bool
	}{
		{
			name: "plain comm",
			tid:  100,
			stat: "100 (qemu-system-x86) S 1 100 100 0 -1 4194560 500 0 0 0 1500 700 0 0 20 0 9 0 12345 1000000 200 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0",
			want: 2200,
		},
		{
			name: "comm with spaces and parens",
			tid:  101,
			stat: "101 (CPU 0/KVM) (x) R 1 101 101 0 -1 4194560 500 0 0 0 42 8 0 0 20 0 9 0 12345 1000000 200 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0",
			want: 50,
		},
		{
			name:    "missing tid",
			tid:     999,
			wantErr: true,
		},
		{
			name:    "short stat",
			tid:     102,
			stat:    "102 (x) S 1 2 3",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.stat != "" {
				writeFile(t, filepath.Join(procRoot, strconv.Itoa(tt.tid), "stat"), tt.stat)
			}
			got, err := threadJiffies(procRoot, tt.tid)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("jiffies = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestReadSysfsCounter(t *testing.T) {
	sysRoot := t.TempDir()
	writeFile(t, filepath.Join(sysRoot, "class/net/tap01/statistics/rx_bytes"), "123456\n")

	got, err := readSysfsCounter(sysRoot, "tap01", "rx_bytes")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 123456 {
		t.Errorf("rx_bytes = %d, want 123456", got)
	}
	if _, err := readSysfsCounter(sysRoot, "tapgone", "rx_bytes"); err == nil {
		t.Error("expected error for missing tap")
	}
}

func TestBuildBatch(t *testing.T) {
	meta := telemetryv1.GuestTelemetryMeta{
		InstanceID: "i-0abc", AccountID: "123456789012", VCPUs: 2, PeriodSeconds: 60,
	}
	base := time.Unix(1000, 0)
	prev := &sample{
		at: base, cpuJiffies: 1000,
		rdBytes: 100, wrBytes: 200, rdOps: 10, wrOps: 20,
		rxBytes: 5000, txBytes: 6000, rxPackets: 50, txPackets: 70,
	}
	cur := &sample{
		// 60s elapsed, 2 vCPUs: 3000 jiffies of a 12000-jiffy budget = 25%.
		at: base.Add(60 * time.Second), cpuJiffies: 4000,
		rdBytes: 1100, wrBytes: 1200, rdOps: 60, wrOps: 45,
		rxBytes: 15000, txBytes: 26000, rxPackets: 80, txPackets: 170,
		balloonOK: true, balloon: 1 << 30,
	}

	batch, ok := buildBatch(meta, "node1", prev, cur)
	if !ok {
		t.Fatal("expected batch")
	}
	if batch.Node != "node1" || batch.PeriodSeconds != 60 || batch.TS != cur.at.Unix() {
		t.Errorf("batch header = %+v", batch)
	}

	values := map[string]float64{}
	for _, s := range batch.Series {
		values[s.Name] = s.Value
		if strings.Contains(s.Name, "packets") && s.Unit != "Count" {
			t.Errorf("%s unit = %q, want Count", s.Name, s.Unit)
		}
		if s.Labels["namespace"] != "AWS/EC2" || s.Labels["instance_id"] != "i-0abc" ||
			s.Labels["account_id"] != "123456789012" {
			t.Errorf("%s labels = %v", s.Name, s.Labels)
		}
	}
	want := map[string]float64{
		"goanna_ec2_cpu_utilization":     25,
		"goanna_ec2_network_in_bytes":    20000, // tap tx = guest ingress
		"goanna_ec2_network_out_bytes":   10000, // tap rx = guest egress
		"goanna_ec2_network_packets_in":  100,   // tap tx = guest ingress
		"goanna_ec2_network_packets_out": 30,    // tap rx = guest egress
		"goanna_ec2_disk_read_bytes":     1000,
		"goanna_ec2_disk_write_bytes":    1000,
		"goanna_ec2_disk_read_ops":       50,
		"goanna_ec2_disk_write_ops":      25,
		"goanna_ec2_memory_actual_bytes": 1 << 30,
	}
	for name, w := range want {
		if got, ok := values[name]; !ok || got != w {
			t.Errorf("%s = %v (present %v), want %v", name, got, ok, w)
		}
	}
	if len(batch.Series) != len(want) {
		t.Errorf("series count = %d, want %d", len(batch.Series), len(want))
	}
}

func TestBuildBatchCounterRegression(t *testing.T) {
	meta := telemetryv1.GuestTelemetryMeta{InstanceID: "i-0abc", VCPUs: 1, PeriodSeconds: 60}
	base := time.Unix(1000, 0)
	prev := &sample{at: base, cpuJiffies: 5000, rdBytes: 900}
	// QEMU restarted: counters reset below prev.
	cur := &sample{at: base.Add(60 * time.Second), cpuJiffies: 10, rdBytes: 0}

	if _, ok := buildBatch(meta, "", prev, cur); ok {
		t.Error("expected regression to suppress the batch")
	}
}

// A packet counter that moves backwards while every other counter grows
// still means the tap was recreated, so no negative delta may be published.
func TestBuildBatchPacketCounterRegression(t *testing.T) {
	meta := telemetryv1.GuestTelemetryMeta{InstanceID: "i-0abc", VCPUs: 1, PeriodSeconds: 60}
	base := time.Unix(1000, 0)
	for _, tt := range []struct {
		name      string
		prev, cur sample
	}{
		{"rx", sample{rxPackets: 500}, sample{rxPackets: 3}},
		{"tx", sample{txPackets: 500}, sample{txPackets: 3}},
	} {
		prev, cur := tt.prev, tt.cur
		prev.at, cur.at = base, base.Add(time.Minute)
		if _, ok := buildBatch(meta, "", &prev, &cur); ok {
			t.Errorf("%s packet regression must suppress the batch", tt.name)
		}
	}
}

func TestAddTapCounters(t *testing.T) {
	sysRoot := t.TempDir()
	counters := map[string]map[string]string{
		"tap0": {"rx_bytes": "100", "tx_bytes": "200", "rx_packets": "3", "tx_packets": "5"},
		"tap1": {"rx_bytes": "1000", "tx_bytes": "2000", "rx_packets": "30", "tx_packets": "50"},
		// tap2 lost its packet counters mid-read: skip it as a whole.
		"tap2": {"rx_bytes": "9", "tx_bytes": "9"},
	}
	for tap, files := range counters {
		for name, v := range files {
			writeFile(t, filepath.Join(sysRoot, "class/net", tap, "statistics", name), v+"\n")
		}
	}

	var s sample
	addTapCounters(sysRoot, []string{"tap0", "tap1", "tap2", "tapgone"}, &s)
	if s.rxBytes != 1100 || s.txBytes != 2200 || s.rxPackets != 33 || s.txPackets != 55 {
		t.Errorf("tap counters = rx %d/%d tx %d/%d, want rx 1100/33 tx 2200/55",
			s.rxBytes, s.rxPackets, s.txBytes, s.txPackets)
	}
}

func TestBuildBatchNoBalloon(t *testing.T) {
	meta := telemetryv1.GuestTelemetryMeta{InstanceID: "i-0abc", VCPUs: 1, PeriodSeconds: 60}
	base := time.Unix(1000, 0)
	batch, ok := buildBatch(meta, "",
		&sample{at: base}, &sample{at: base.Add(time.Minute)})
	if !ok {
		t.Fatal("expected batch")
	}
	for _, s := range batch.Series {
		if s.Name == "goanna_ec2_memory_actual_bytes" {
			t.Error("memory series emitted without balloon")
		}
		if _, ok := s.Labels["account_id"]; ok {
			t.Error("empty account_id must be omitted")
		}
	}
}

func TestPollerPeriod(t *testing.T) {
	tests := []struct {
		secs int
		want time.Duration
	}{
		{60, 60 * time.Second},
		{300, 60 * time.Second}, // basic tier still samples at 60s
		{0, 300 * time.Second},  // absent -> basic
		{17, 300 * time.Second}, // garbage -> basic
	}
	for _, tt := range tests {
		p := newPoller(&Config{}, nil, telemetryv1.GuestTelemetryMeta{PeriodSeconds: tt.secs})
		if got := p.period(); got != tt.want {
			t.Errorf("period(%d) = %v, want %v", tt.secs, got, tt.want)
		}
	}
}

// A tier change has to wake the run loop. Without the signal the reset waits
// out the interval being replaced, so moving a 300s instance to the detailed
// tier would take five minutes to take effect.
func TestUpdateMetaSignalsOnlyTierChanges(t *testing.T) {
	p := newPoller(&Config{}, nil, telemetryv1.GuestTelemetryMeta{InstanceID: "i-0aaa", PeriodSeconds: 300})

	signalled := func() bool {
		select {
		case <-p.retier:
			return true
		default:
			return false
		}
	}

	p.updateMeta(telemetryv1.GuestTelemetryMeta{InstanceID: "i-0aaa", PeriodSeconds: 300, Taps: []string{"tap0"}})
	if signalled() {
		t.Error("a taps-only rewrite must not signal a tier change")
	}

	p.updateMeta(telemetryv1.GuestTelemetryMeta{InstanceID: "i-0aaa", PeriodSeconds: 60})
	if !signalled() {
		t.Fatal("moving to the detailed tier must signal")
	}
	if got := p.period(); got != 60*time.Second {
		t.Errorf("period = %v, want 60s", got)
	}

	// The signal is coalesced, so a poller that has not woken yet cannot
	// accumulate a backlog of resets.
	p.updateMeta(telemetryv1.GuestTelemetryMeta{InstanceID: "i-0aaa", PeriodSeconds: 300})
	p.updateMeta(telemetryv1.GuestTelemetryMeta{InstanceID: "i-0aaa", PeriodSeconds: 60})
	if !signalled() {
		t.Fatal("a pending tier change must be visible")
	}
	if signalled() {
		t.Error("repeated changes must coalesce into one pending signal")
	}
}

func TestStaggerOffset(t *testing.T) {
	period := 60 * time.Second
	a := staggerOffset("i-0aaa", period)
	b := staggerOffset("i-0aaa", period)
	if a != b {
		t.Error("stagger must be deterministic")
	}
	if a < 0 || a >= period {
		t.Errorf("offset %v outside [0, %v)", a, period)
	}
}
