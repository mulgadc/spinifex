// Package vpcendpointservice owns the EC2 VPC endpoint service configurations
// that offer a gateway load balancer, their allowed principals and their
// endpoint connections.
package vpcendpointservice

import "time"

// KVBucketEndpointServices holds the service and connection records.
const KVBucketEndpointServices = "spinifex-vpc-endpoint-services"

const (
	keyPrefixService    = "svc."
	keyPrefixConnection = "conn."

	// ServiceTypeGatewayLoadBalancer is the only service type offered.
	ServiceTypeGatewayLoadBalancer = "GatewayLoadBalancer"
	ServiceStateAvailable          = "Available"

	ConnectionPendingAcceptance = "pendingAcceptance"
	ConnectionPending           = "pending"
	ConnectionAvailable         = "available"
	ConnectionRejected          = "rejected"
	ConnectionDeleting          = "deleting"
	ConnectionDeleted           = "deleted"
)

// ServiceRecord is one endpoint service configuration.
type ServiceRecord struct {
	ServiceID               string            `json:"service_id"`
	ServiceName             string            `json:"service_name"`
	AccountID               string            `json:"account_id"`
	GatewayLoadBalancerArns []string          `json:"gateway_load_balancer_arns"`
	AvailabilityZones       []string          `json:"availability_zones"`
	AcceptanceRequired      bool              `json:"acceptance_required"`
	State                   string            `json:"state"`
	Principals              []Principal       `json:"principals,omitempty"`
	Tags                    map[string]string `json:"tags,omitempty"`
	CreatedAt               time.Time         `json:"created_at"`
}

// Principal is one allowed principal of a service.
type Principal struct {
	ARN          string `json:"arn"`
	PermissionID string `json:"permission_id"`
}

// ConnectionRecord is the connection of one endpoint to one service. The
// endpoint package writes it on create; the service owner accepts or rejects it.
type ConnectionRecord struct {
	ConnectionID            string    `json:"connection_id"`
	ServiceID               string    `json:"service_id"`
	EndpointID              string    `json:"endpoint_id"`
	EndpointOwner           string    `json:"endpoint_owner"`
	State                   string    `json:"state"`
	GatewayLoadBalancerArns []string  `json:"gateway_load_balancer_arns,omitempty"`
	CreatedAt               time.Time `json:"created_at"`
}

// blocksDelete reports a connection that keeps its service from deletion.
func (c *ConnectionRecord) blocksDelete() bool {
	return c.State == ConnectionAvailable || c.State == ConnectionPendingAcceptance || c.State == ConnectionPending
}
