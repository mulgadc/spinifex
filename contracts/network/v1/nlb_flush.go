package networkv1

import (
	"encoding/json"
	"fmt"
)

const (
	// NLBFlushSubject carries a request to flush the conntrack entries of
	// targets that a network load balancer no longer serves. The leader of
	// ELBv2 publishes it and every node reads it. Delivery is at least once.
	NLBFlushSubject = "vpc.nlb-flush"

	// NLBFlushFormatVersion is the only flush format this package reads.
	NLBFlushFormatVersion = 1
)

// NLBFlush asks every node to flush the conntrack entries of the listed flows.
// A node acts only when its chassis reports NbCfg or a later value: until then
// OVN can still select the target. A repeated message is harmless.
type NLBFlush struct {
	FormatVersion  int    `json:"format_version"`
	VpcID          string `json:"vpc_id"`
	LoadBalancerID string `json:"load_balancer_id"`
	// NbCfg is the nb_cfg that vpcd recorded for the applied generation that
	// no longer holds the targets.
	NbCfg int64          `json:"nb_cfg"`
	Flows []NLBFlushFlow `json:"flows"`
}

// NLBFlushFlow is one flow to flush: a VIP and listener port that was sent to
// one target address and port. Protocol is "tcp" or "udp".
type NLBFlushFlow struct {
	VIP        string `json:"vip"`
	Port       int    `json:"port"`
	Protocol   string `json:"protocol"`
	TargetIP   string `json:"target_ip"`
	TargetPort int    `json:"target_port"`
}

// DecodeNLBFlush parses a flush request. It refuses a format version it does
// not know.
func DecodeNLBFlush(data []byte) (NLBFlush, error) {
	var f NLBFlush
	if err := json.Unmarshal(data, &f); err != nil {
		return NLBFlush{}, fmt.Errorf("decode NLB flush: %w", err)
	}
	if f.FormatVersion != NLBFlushFormatVersion {
		return NLBFlush{}, fmt.Errorf("decode NLB flush: unknown format version %d", f.FormatVersion)
	}
	return f, nil
}
