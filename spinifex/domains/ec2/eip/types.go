package eip

import "time"

const (
	KVBucketEIPs        = "spinifex-vpc-elastic-ips"
	KVBucketEIPsVersion = 1
)

// EIPRecord represents a stored Elastic IP address allocation.
type EIPRecord struct {
	AllocationId  string `json:"allocation_id"`
	PublicIp      string `json:"public_ip"`
	PoolName      string `json:"pool_name"`
	AssociationId string `json:"association_id,omitempty"`
	ENIId         string `json:"eni_id,omitempty"`
	InstanceId    string `json:"instance_id,omitempty"`
	PrivateIp     string `json:"private_ip,omitempty"`
	// MacAddress is the ENI's MAC captured at associate-time so vpcd can
	// re-apply dnat_and_snat after a host reboot. Empty when unassociated.
	MacAddress string `json:"mac_address,omitempty"`
	VpcId      string `json:"vpc_id,omitempty"`
	// NatGatewayId names the NAT gateway holding the association. AWS refuses
	// to disassociate or release such an address until the gateway is deleted.
	NatGatewayId string `json:"nat_gateway_id,omitempty"`
	// LoadBalancerArn names the network load balancer holding the address. It
	// is refused the same way as a NAT gateway's.
	LoadBalancerArn string            `json:"load_balancer_arn,omitempty"`
	State           string            `json:"state"` // "allocated", "associated"
	Tags            map[string]string `json:"tags"`
	CreatedAt       time.Time         `json:"created_at"`
}
