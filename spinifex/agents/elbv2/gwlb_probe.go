package elbv2

import (
	"strings"
	"time"
)

// trunkProbeFn sends one ARP request for each endpoint's router on the
// endpoint's VLAN, from the endpoint's address, and returns the VLANs whose
// router replied within wait.
type trunkProbeFn func(trunkMAC string, eps []GWLBEndpoint, wait time.Duration) map[int]bool

// probeEndpoints probes the path of each endpoint the node serves. The trunk
// has no address, so the NIC probe does not cover it. A path never shown to
// work reports no failure: the node does not yet carry it.
func (a *Agent) probeEndpoints(engine string) []NICReport {
	if engine != EngineGWLB || a.trunkProbeFn == nil {
		return nil
	}
	cfg, err := loadGWLBConfig(a.gwlbConfigPath)
	if err != nil || cfg.TrunkMAC == "" || len(cfg.Endpoints) == 0 {
		return nil
	}
	reached := a.trunkProbeFn(cfg.TrunkMAC, cfg.Endpoints, arpExchangeWait)
	var out []NICReport
	for _, e := range cfg.Endpoints {
		mac := strings.ToLower(e.MAC)
		st := a.probeState("endpoint:" + mac)
		st.mu.Lock()
		if reached[e.VLAN] {
			st.failures = 0
		} else {
			st.failures++
		}
		failures := st.failures
		st.mu.Unlock()
		if !e.Available && failures > 0 {
			continue
		}
		out = append(out, NICReport{MAC: mac, ProbeOK: failures < probeFailureThreshold, ConsecutiveFailures: failures})
	}
	return out
}
