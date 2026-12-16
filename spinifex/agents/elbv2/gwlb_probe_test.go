package elbv2

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// A pending endpoint reports only a reached path; an available one reports a
// failure once the miss threshold is crossed, so only it can impair the node.
func TestProbeEndpoints_FailureCountsOnlyOnceAvailable(t *testing.T) {
	t.Parallel()
	a := newTestAgent(t, "http://unused")
	cfg := GWLBConfig{TrunkMAC: "02:00:00:00:00:99", Endpoints: []GWLBEndpoint{
		{ID: 1, VLAN: 1, MAC: "02:00:00:00:00:0A", IP: "10.0.2.20", RouterIP: "10.0.2.1"},
		{ID: 2, VLAN: 2, MAC: "02:00:00:00:00:0b", IP: "10.0.3.20", RouterIP: "10.0.3.1", Available: true},
	}}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.gwlbConfigPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	reached := map[int]bool{}
	a.trunkProbeFn = func(_ string, _ []GWLBEndpoint, _ time.Duration) map[int]bool { return reached }

	if got := a.probeEndpoints(EngineNginx); got != nil {
		t.Fatalf("another engine probed endpoints: %+v", got)
	}
	var got []NICReport
	for range probeFailureThreshold {
		got = a.probeEndpoints(EngineGWLB)
	}
	if len(got) != 1 || got[0].MAC != "02:00:00:00:00:0b" || got[0].ProbeOK || got[0].ConsecutiveFailures != probeFailureThreshold {
		t.Fatalf("after %d misses = %+v, want only the available endpoint, failing", probeFailureThreshold, got)
	}

	reached[1], reached[2] = true, true
	got = a.probeEndpoints(EngineGWLB)
	if len(got) != 2 || !got[0].ProbeOK || got[0].MAC != "02:00:00:00:00:0a" || !got[1].ProbeOK || got[1].ConsecutiveFailures != 0 {
		t.Fatalf("after a reply = %+v, want both reached", got)
	}
}
