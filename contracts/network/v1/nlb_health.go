package networkv1

import (
	"encoding/json"
	"fmt"
	"time"
)

const (
	// NLBHealthBucket is the KV bucket that holds one NLBHealth per network
	// load balancer, keyed by the load balancer ID. vpcd writes it.
	NLBHealthBucket = "spinifex-vpc-nlb-health"

	// NLBHealthFormatVersion is the only health-record format this package reads.
	NLBHealthFormatVersion = 1
)

// Target statuses that vpcd records.
const (
	NLBTargetOnline  = "online"
	NLBTargetOffline = "offline"
	// NLBTargetUnknown means OVN has no monitor row or no status for the target yet.
	NLBTargetUnknown = "unknown"
)

// NLBHealth is the status that OVN reports for the natively checked targets of
// one network load balancer. Targets are sorted by target group, IP and port.
type NLBHealth struct {
	FormatVersion  int    `json:"format_version"`
	LoadBalancerID string `json:"load_balancer_id"`
	VpcID          string `json:"vpc_id"`
	// Generation is the applied intent generation this record was read for.
	Generation uint64            `json:"generation"`
	Targets    []NLBTargetStatus `json:"targets"`
}

// NLBTargetStatus is the status of one target at its health check port.
type NLBTargetStatus struct {
	TargetGroupID string `json:"target_group_id"`
	IP            string `json:"ip"`
	Port          int    `json:"port"`
	Status        string `json:"status"`
	// ObservedAt is when this status was first seen. It stays while the status
	// stays the same.
	ObservedAt time.Time `json:"observed_at"`
}

// DecodeNLBHealth parses a stored health record. It refuses a format version
// it does not know.
func DecodeNLBHealth(data []byte) (NLBHealth, error) {
	var h NLBHealth
	if err := json.Unmarshal(data, &h); err != nil {
		return NLBHealth{}, fmt.Errorf("decode NLB health: %w", err)
	}
	if h.FormatVersion != NLBHealthFormatVersion {
		return NLBHealth{}, fmt.Errorf("decode NLB health: unknown format version %d", h.FormatVersion)
	}
	return h, nil
}
