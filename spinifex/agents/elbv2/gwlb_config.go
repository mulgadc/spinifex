package elbv2

// GWLBConfig is the configuration of a gateway load balancer node. The daemon
// renders it as JSON and the agent's GENEVE forwarder applies it.
type GWLBConfig struct {
	// SourceIP is the GWLB interface address that GENEVE packets leave from.
	SourceIP string `json:"source_ip"`
	// TCPIdleTimeoutSeconds and OtherIdleTimeoutSeconds expire idle flows.
	TCPIdleTimeoutSeconds   int `json:"tcp_idle_timeout_seconds"`
	OtherIdleTimeoutSeconds int `json:"other_idle_timeout_seconds"`
	// Stickiness is the tuple a new flow hashes on: StickinessFiveTuple,
	// StickinessThreeTuple or StickinessTwoTuple.
	Stickiness string `json:"stickiness"`
	// FailoverOnDeregistration and FailoverOnUnhealthy are "no_rebalance" or "rebalance".
	FailoverOnDeregistration string `json:"failover_on_deregistration"`
	FailoverOnUnhealthy      string `json:"failover_on_unhealthy"`
	// DeregistrationDelaySeconds is how long a draining target keeps its flows.
	DeregistrationDelaySeconds int `json:"deregistration_delay_seconds"`
	// Targets are the appliances, sorted by ServerName.
	Targets []GWLBTarget `json:"targets"`
	// TrunkMAC names the NIC that carries the endpoints; empty until one exists.
	TrunkMAC string `json:"trunk_mac,omitempty"`
	// Endpoints are the GWLB endpoints this node serves, sorted by VLAN.
	Endpoints []GWLBEndpoint `json:"endpoints"`
}

// Stickiness tuples of a GWLBConfig.
const (
	StickinessFiveTuple  = "5-tuple"
	StickinessThreeTuple = "3-tuple"
	StickinessTwoTuple   = "2-tuple"
)

// Failover policies and target health decisions of a GWLBConfig.
const (
	FailoverNoRebalance = "no_rebalance"
	FailoverRebalance   = "rebalance"
	HealthHealthy       = "healthy"
	HealthUnhealthy     = "unhealthy"
	HealthDraining      = "draining"
)

// GWLBTarget is one appliance. Health is the daemon's health decision:
// initial, healthy, unhealthy or draining.
type GWLBTarget struct {
	ServerName string `json:"server_name"`
	Address    string `json:"address"`
	Port       int64  `json:"port"`
	Health     string `json:"health"`
}

// GWLBEndpoint is one GWLB endpoint carried on the trunk NIC as a VLAN.
type GWLBEndpoint struct {
	ID        uint64 `json:"id"`
	VLAN      int    `json:"vlan"`
	MAC       string `json:"mac"`
	IP        string `json:"ip"`
	RouterMAC string `json:"router_mac"`
	RouterIP  string `json:"router_ip"`
	// Available is set once a probe has shown the path; only then does a
	// failing probe count against the node.
	Available bool `json:"available,omitempty"`
}
