package networkv1

import (
	"encoding/json"
	"fmt"
	"time"
)

const (
	// NLBIntentBucket is the KV bucket that holds one NLBIntent per network
	// load balancer, keyed by the load balancer ID.
	NLBIntentBucket = "spinifex-vpc-nlb-intents"

	// NLBIntentFormatVersion is the only intent format this package reads.
	NLBIntentFormatVersion = 1

	// NLBAppliedBucket is the KV bucket that holds one NLBApplied per network
	// load balancer, keyed by the load balancer ID. vpcd writes it.
	NLBAppliedBucket = "spinifex-vpc-nlb-applied"

	// NLBAppliedFormatVersion is the only applied-record format this package reads.
	NLBAppliedFormatVersion = 1
)

// NLBIntent is what ELBv2 wants realized in OVN for one network load balancer.
// ELBv2 writes it and vpcd reads it. Generation rises at each content change.
// Every slice is sorted, so equal content gives equal bytes. A deleting intent
// asks for no OVN state; it keeps the mappings so vpcd knows which addresses to
// check for absence.
type NLBIntent struct {
	FormatVersion    int          `json:"format_version"`
	AccountID        string       `json:"account_id"`
	VpcID            string       `json:"vpc_id"`
	LoadBalancerID   string       `json:"load_balancer_id"`
	Generation       uint64       `json:"generation"`
	Deleting         bool         `json:"deleting,omitempty"`
	SecurityGroupIDs []string     `json:"security_group_ids"`
	InboundRules     []NLBRule    `json:"inbound_rules"`
	Mappings         []NLBMapping `json:"mappings"`
	// HealthSources are sorted by SubnetID and HealthTargets by target group,
	// IP and port. Both stay absent when no target needs a health check.
	HealthSources []NLBHealthSource `json:"health_sources,omitempty"`
	HealthTargets []NLBHealthTarget `json:"health_targets,omitempty"`
	// ProbeSources are the addresses of the probe ports, one in each subnet
	// with a prober target, sorted by SubnetID. Absent when no target needs one.
	ProbeSources []NLBHealthSource `json:"probe_sources,omitempty"`
}

// NLBHealthSource is the address the NLB owns in one subnet as the source of
// its native health checks. It is never a VIP.
type NLBHealthSource struct {
	SubnetID string `json:"subnet_id"`
	IP       string `json:"ip"`
}

// NLBHealthTarget is one registered target of one target group, at its health
// check port.
type NLBHealthTarget struct {
	TargetGroupID string `json:"target_group_id"`
	IP            string `json:"ip"`
	// Port is the health check port, with traffic-port resolved.
	Port int `json:"port"`
	// SubnetID is the VPC subnet that holds IP. It is empty outside the VPC.
	SubnetID string `json:"subnet_id,omitempty"`
	// Prober is true when the prober checks the target and OVN does not.
	Prober bool `json:"prober,omitempty"`
	// RegisteredAt is when the target was registered. A status observed before
	// it does not describe this registration. Zero means unknown.
	RegisteredAt time.Time `json:"registered_at,omitzero"`
}

// NLBRule is one inbound rule of the security groups of the load balancer, with
// one source. Protocol is "tcp", "udp", "icmp" or "-1" for all. A port range of
// 0 to 0 or -1 to -1 covers every port. A rule with no source admits any address.
type NLBRule struct {
	Protocol              string `json:"protocol"`
	FromPort              int    `json:"from_port"`
	ToPort                int    `json:"to_port"`
	CIDR                  string `json:"cidr,omitempty"`
	SourceSecurityGroupID string `json:"source_security_group_id,omitempty"`
	PrefixListID          string `json:"prefix_list_id,omitempty"`
}

// NLBMapping is one subnet of the load balancer, with the addresses and the
// listeners served there. A VIP is empty until one is assigned.
type NLBMapping struct {
	SubnetID         string        `json:"subnet_id"`
	AvailabilityZone string        `json:"availability_zone"`
	PrivateVIP       string        `json:"private_vip"`
	PublicVIP        string        `json:"public_vip"`
	Listeners        []NLBListener `json:"listeners"`
	// PublicOwner is the allocation ID that the pool binding of PublicVIP
	// carries: the Elastic IP allocation, or the owner token of a pool address.
	PublicOwner string `json:"public_owner,omitempty"`
}

// NLBListener is one protocol and port with the targets eligible behind the
// VIP of its mapping. Protocol is "tcp" or "udp".
type NLBListener struct {
	Protocol      string         `json:"protocol"`
	Port          int            `json:"port"`
	TargetGroupID string         `json:"target_group_id"`
	Stickiness    NLBStickiness  `json:"stickiness"`
	HealthCheck   NLBHealthCheck `json:"health_check"`
	Backends      []NLBBackend   `json:"backends"`
	// Registered holds every registered target with an address, of any health,
	// draining ones included until the drain ends. It is sorted.
	Registered []NLBBackend `json:"registered,omitempty"`
}

// NLBStickiness holds the effective stickiness attributes of the target group.
type NLBStickiness struct {
	Enabled bool   `json:"enabled"`
	Type    string `json:"type"`
}

// SourceIP reports whether the listener keeps each client on one target by
// source address. The type alone does not count: stickiness must be enabled.
func (s NLBStickiness) SourceIP() bool {
	return s.Enabled && s.Type == "source_ip"
}

// NLBBackend is one eligible target address and port.
type NLBBackend struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// NLBHealthCheck holds the health check settings of the target group. Port is
// a port number or "traffic-port".
type NLBHealthCheck struct {
	Enabled  bool   `json:"enabled"`
	Protocol string `json:"protocol"`
	Port     string `json:"port"`
	Path     string `json:"path,omitempty"`
	// Matcher is the HTTP success code list of an HTTP or HTTPS check.
	Matcher            string `json:"matcher,omitempty"`
	IntervalSeconds    int    `json:"interval_seconds"`
	TimeoutSeconds     int    `json:"timeout_seconds"`
	HealthyThreshold   int    `json:"healthy_threshold"`
	UnhealthyThreshold int    `json:"unhealthy_threshold"`
}

// DecodeNLBIntent parses a stored intent. It refuses a format version it does
// not know, so a reader never acts on a record it cannot interpret.
func DecodeNLBIntent(data []byte) (NLBIntent, error) {
	var in NLBIntent
	if err := json.Unmarshal(data, &in); err != nil {
		return NLBIntent{}, fmt.Errorf("decode NLB intent: %w", err)
	}
	if in.FormatVersion != NLBIntentFormatVersion {
		return NLBIntent{}, fmt.Errorf("decode NLB intent: unknown format version %d", in.FormatVersion)
	}
	return in, nil
}

// NLBApplied is the intent generation that vpcd has written to OVN and read
// back for one network load balancer. ELBv2 compares it with the intent.
type NLBApplied struct {
	FormatVersion  int    `json:"format_version"`
	LoadBalancerID string `json:"load_balancer_id"`
	VpcID          string `json:"vpc_id"`
	Generation     uint64 `json:"generation"`
	// Absent means vpcd read back that no OVN state of the load balancer
	// remains at this generation.
	Absent bool `json:"absent,omitempty"`
	// NbCfg is the NB_Global.nb_cfg value set after the rows of this generation
	// were committed. A chassis that reports this value or a later one has
	// installed them.
	NbCfg int64 `json:"nb_cfg,omitempty"`
}

// DecodeNLBApplied parses a stored applied record. It refuses a format version
// it does not know.
func DecodeNLBApplied(data []byte) (NLBApplied, error) {
	var a NLBApplied
	if err := json.Unmarshal(data, &a); err != nil {
		return NLBApplied{}, fmt.Errorf("decode NLB applied: %w", err)
	}
	if a.FormatVersion != NLBAppliedFormatVersion {
		return NLBApplied{}, fmt.Errorf("decode NLB applied: unknown format version %d", a.FormatVersion)
	}
	return a, nil
}
