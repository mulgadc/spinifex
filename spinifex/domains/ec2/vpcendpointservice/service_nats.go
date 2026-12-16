package vpcendpointservice

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
)

var _ EndpointServiceService = (*NATSService)(nil)

const natsTimeout = 30 * time.Second

// NATSService forwards the endpoint service actions to the daemon.
type NATSService struct{ conn *nats.Conn }

// NewNATSService returns the NATS client.
func NewNATSService(conn *nats.Conn) *NATSService { return &NATSService{conn: conn} }

func req[Out any](ctx context.Context, c *nats.Conn, action string, in any, accountID string) (*Out, error) {
	return natsmsg.NATSRequest[Out](ctx, c, "ec2."+action, in, natsTimeout, accountID)
}

func (s *NATSService) CreateVpcEndpointServiceConfiguration(ctx context.Context, in *ec2.CreateVpcEndpointServiceConfigurationInput, a string) (*ec2.CreateVpcEndpointServiceConfigurationOutput, error) {
	return req[ec2.CreateVpcEndpointServiceConfigurationOutput](ctx, s.conn, "CreateVpcEndpointServiceConfiguration", in, a)
}

func (s *NATSService) DescribeVpcEndpointServiceConfigurations(ctx context.Context, in *ec2.DescribeVpcEndpointServiceConfigurationsInput, a string) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
	return req[ec2.DescribeVpcEndpointServiceConfigurationsOutput](ctx, s.conn, "DescribeVpcEndpointServiceConfigurations", in, a)
}

func (s *NATSService) ModifyVpcEndpointServiceConfiguration(ctx context.Context, in *ec2.ModifyVpcEndpointServiceConfigurationInput, a string) (*ec2.ModifyVpcEndpointServiceConfigurationOutput, error) {
	return req[ec2.ModifyVpcEndpointServiceConfigurationOutput](ctx, s.conn, "ModifyVpcEndpointServiceConfiguration", in, a)
}

func (s *NATSService) DeleteVpcEndpointServiceConfigurations(ctx context.Context, in *ec2.DeleteVpcEndpointServiceConfigurationsInput, a string) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error) {
	return req[ec2.DeleteVpcEndpointServiceConfigurationsOutput](ctx, s.conn, "DeleteVpcEndpointServiceConfigurations", in, a)
}

func (s *NATSService) DescribeVpcEndpointServicePermissions(ctx context.Context, in *ec2.DescribeVpcEndpointServicePermissionsInput, a string) (*ec2.DescribeVpcEndpointServicePermissionsOutput, error) {
	return req[ec2.DescribeVpcEndpointServicePermissionsOutput](ctx, s.conn, "DescribeVpcEndpointServicePermissions", in, a)
}

func (s *NATSService) ModifyVpcEndpointServicePermissions(ctx context.Context, in *ec2.ModifyVpcEndpointServicePermissionsInput, a string) (*ec2.ModifyVpcEndpointServicePermissionsOutput, error) {
	return req[ec2.ModifyVpcEndpointServicePermissionsOutput](ctx, s.conn, "ModifyVpcEndpointServicePermissions", in, a)
}

func (s *NATSService) AcceptVpcEndpointConnections(ctx context.Context, in *ec2.AcceptVpcEndpointConnectionsInput, a string) (*ec2.AcceptVpcEndpointConnectionsOutput, error) {
	return req[ec2.AcceptVpcEndpointConnectionsOutput](ctx, s.conn, "AcceptVpcEndpointConnections", in, a)
}

func (s *NATSService) RejectVpcEndpointConnections(ctx context.Context, in *ec2.RejectVpcEndpointConnectionsInput, a string) (*ec2.RejectVpcEndpointConnectionsOutput, error) {
	return req[ec2.RejectVpcEndpointConnectionsOutput](ctx, s.conn, "RejectVpcEndpointConnections", in, a)
}

func (s *NATSService) DescribeVpcEndpointConnections(ctx context.Context, in *ec2.DescribeVpcEndpointConnectionsInput, a string) (*ec2.DescribeVpcEndpointConnectionsOutput, error) {
	return req[ec2.DescribeVpcEndpointConnectionsOutput](ctx, s.conn, "DescribeVpcEndpointConnections", in, a)
}
