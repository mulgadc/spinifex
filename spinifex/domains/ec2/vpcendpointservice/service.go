package vpcendpointservice

import (
	"context"

	"github.com/aws/aws-sdk-go/service/ec2"
)

// EndpointServiceService defines the EC2 endpoint service actions.
type EndpointServiceService interface {
	CreateVpcEndpointServiceConfiguration(ctx context.Context, input *ec2.CreateVpcEndpointServiceConfigurationInput, accountID string) (*ec2.CreateVpcEndpointServiceConfigurationOutput, error)
	DescribeVpcEndpointServiceConfigurations(ctx context.Context, input *ec2.DescribeVpcEndpointServiceConfigurationsInput, accountID string) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error)
	ModifyVpcEndpointServiceConfiguration(ctx context.Context, input *ec2.ModifyVpcEndpointServiceConfigurationInput, accountID string) (*ec2.ModifyVpcEndpointServiceConfigurationOutput, error)
	DeleteVpcEndpointServiceConfigurations(ctx context.Context, input *ec2.DeleteVpcEndpointServiceConfigurationsInput, accountID string) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error)
	DescribeVpcEndpointServicePermissions(ctx context.Context, input *ec2.DescribeVpcEndpointServicePermissionsInput, accountID string) (*ec2.DescribeVpcEndpointServicePermissionsOutput, error)
	ModifyVpcEndpointServicePermissions(ctx context.Context, input *ec2.ModifyVpcEndpointServicePermissionsInput, accountID string) (*ec2.ModifyVpcEndpointServicePermissionsOutput, error)
	AcceptVpcEndpointConnections(ctx context.Context, input *ec2.AcceptVpcEndpointConnectionsInput, accountID string) (*ec2.AcceptVpcEndpointConnectionsOutput, error)
	RejectVpcEndpointConnections(ctx context.Context, input *ec2.RejectVpcEndpointConnectionsInput, accountID string) (*ec2.RejectVpcEndpointConnectionsOutput, error)
	DescribeVpcEndpointConnections(ctx context.Context, input *ec2.DescribeVpcEndpointConnectionsInput, accountID string) (*ec2.DescribeVpcEndpointConnectionsOutput, error)
}

// GatewayLoadBalancers is the narrow ELBv2 capability a service needs: it
// claims an active gateway load balancer of the caller for one service.
type GatewayLoadBalancers interface {
	// ClaimGateway returns the subnet of the load balancer's node in each of
	// its zones once serviceID holds it.
	ClaimGateway(ctx context.Context, accountID, lbArn, serviceID string) (map[string]string, error)
	// ReleaseGateway drops serviceID's claim; a claim of another service stays.
	ReleaseGateway(ctx context.Context, accountID, lbArn, serviceID string) error
}
