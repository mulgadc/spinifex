package vpcendpoint

import (
	"context"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	"github.com/nats-io/nats.go"
)

// CreateVpcEndpointServiceConfiguration forwards a create to the service scoped to accountID.
func CreateVpcEndpointServiceConfiguration(ctx context.Context, input *ec2.CreateVpcEndpointServiceConfigurationInput, natsConn *nats.Conn, accountID string) (ec2.CreateVpcEndpointServiceConfigurationOutput, error) {
	return forward(input, func(in *ec2.CreateVpcEndpointServiceConfigurationInput) (*ec2.CreateVpcEndpointServiceConfigurationOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).CreateVpcEndpointServiceConfiguration(ctx, in, accountID)
	})
}

// DescribeVpcEndpointServiceConfigurations forwards a describe to the service scoped to accountID.
func DescribeVpcEndpointServiceConfigurations(ctx context.Context, input *ec2.DescribeVpcEndpointServiceConfigurationsInput, natsConn *nats.Conn, accountID string) (ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
	return forward(input, func(in *ec2.DescribeVpcEndpointServiceConfigurationsInput) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).DescribeVpcEndpointServiceConfigurations(ctx, in, accountID)
	})
}

// ModifyVpcEndpointServiceConfiguration forwards a modify to the service scoped to accountID.
func ModifyVpcEndpointServiceConfiguration(ctx context.Context, input *ec2.ModifyVpcEndpointServiceConfigurationInput, natsConn *nats.Conn, accountID string) (ec2.ModifyVpcEndpointServiceConfigurationOutput, error) {
	return forward(input, func(in *ec2.ModifyVpcEndpointServiceConfigurationInput) (*ec2.ModifyVpcEndpointServiceConfigurationOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).ModifyVpcEndpointServiceConfiguration(ctx, in, accountID)
	})
}

// DeleteVpcEndpointServiceConfigurations forwards a batch delete to the service scoped to accountID.
func DeleteVpcEndpointServiceConfigurations(ctx context.Context, input *ec2.DeleteVpcEndpointServiceConfigurationsInput, natsConn *nats.Conn, accountID string) (ec2.DeleteVpcEndpointServiceConfigurationsOutput, error) {
	return forward(input, func(in *ec2.DeleteVpcEndpointServiceConfigurationsInput) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).DeleteVpcEndpointServiceConfigurations(ctx, in, accountID)
	})
}

// DescribeVpcEndpointServicePermissions forwards a permissions read to the service scoped to accountID.
func DescribeVpcEndpointServicePermissions(ctx context.Context, input *ec2.DescribeVpcEndpointServicePermissionsInput, natsConn *nats.Conn, accountID string) (ec2.DescribeVpcEndpointServicePermissionsOutput, error) {
	return forward(input, func(in *ec2.DescribeVpcEndpointServicePermissionsInput) (*ec2.DescribeVpcEndpointServicePermissionsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).DescribeVpcEndpointServicePermissions(ctx, in, accountID)
	})
}

// ModifyVpcEndpointServicePermissions forwards a permissions change to the service scoped to accountID.
func ModifyVpcEndpointServicePermissions(ctx context.Context, input *ec2.ModifyVpcEndpointServicePermissionsInput, natsConn *nats.Conn, accountID string) (ec2.ModifyVpcEndpointServicePermissionsOutput, error) {
	return forward(input, func(in *ec2.ModifyVpcEndpointServicePermissionsInput) (*ec2.ModifyVpcEndpointServicePermissionsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).ModifyVpcEndpointServicePermissions(ctx, in, accountID)
	})
}

// AcceptVpcEndpointConnections forwards an accept to the service scoped to accountID.
func AcceptVpcEndpointConnections(ctx context.Context, input *ec2.AcceptVpcEndpointConnectionsInput, natsConn *nats.Conn, accountID string) (ec2.AcceptVpcEndpointConnectionsOutput, error) {
	return forward(input, func(in *ec2.AcceptVpcEndpointConnectionsInput) (*ec2.AcceptVpcEndpointConnectionsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).AcceptVpcEndpointConnections(ctx, in, accountID)
	})
}

// RejectVpcEndpointConnections forwards a reject to the service scoped to accountID.
func RejectVpcEndpointConnections(ctx context.Context, input *ec2.RejectVpcEndpointConnectionsInput, natsConn *nats.Conn, accountID string) (ec2.RejectVpcEndpointConnectionsOutput, error) {
	return forward(input, func(in *ec2.RejectVpcEndpointConnectionsInput) (*ec2.RejectVpcEndpointConnectionsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).RejectVpcEndpointConnections(ctx, in, accountID)
	})
}

// DescribeVpcEndpointConnections forwards a connections read to the service scoped to accountID.
func DescribeVpcEndpointConnections(ctx context.Context, input *ec2.DescribeVpcEndpointConnectionsInput, natsConn *nats.Conn, accountID string) (ec2.DescribeVpcEndpointConnectionsOutput, error) {
	return forward(input, func(in *ec2.DescribeVpcEndpointConnectionsInput) (*ec2.DescribeVpcEndpointConnectionsOutput, error) {
		return vpcendpointservice.NewNATSService(natsConn).DescribeVpcEndpointConnections(ctx, in, accountID)
	})
}
