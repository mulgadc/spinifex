package accountlifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeEndpointServices refuses to delete a service while a connection is
// live, the way EC2 does.
type fakeEndpointServices struct {
	services map[string]bool
	conns    map[string]string // endpoint id -> state, all on svc-1
	refuse   string
	closed   bool
}

func (f *fakeEndpointServices) DescribeVpcEndpointServiceConfigurations(context.Context, *ec2.DescribeVpcEndpointServiceConfigurationsInput, string) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
	if f.closed {
		return nil, errors.New(awserrors.ErrorInvalidAction)
	}
	out := &ec2.DescribeVpcEndpointServiceConfigurationsOutput{}
	for id := range f.services {
		out.ServiceConfigurations = append(out.ServiceConfigurations, &ec2.ServiceConfiguration{ServiceId: aws.String(id), ServiceState: aws.String("Available")})
	}
	return out, nil
}

func (f *fakeEndpointServices) DescribeVpcEndpointConnections(context.Context, *ec2.DescribeVpcEndpointConnectionsInput, string) (*ec2.DescribeVpcEndpointConnectionsOutput, error) {
	if f.closed {
		return nil, errors.New(awserrors.ErrorInvalidAction)
	}
	out := &ec2.DescribeVpcEndpointConnectionsOutput{}
	for id, state := range f.conns {
		out.VpcEndpointConnections = append(out.VpcEndpointConnections, &ec2.VpcEndpointConnection{
			ServiceId: aws.String("svc-1"), VpcEndpointId: aws.String(id), VpcEndpointState: aws.String(state)})
	}
	out.VpcEndpointConnections = append(out.VpcEndpointConnections, &ec2.VpcEndpointConnection{
		ServiceId: aws.String("svc-other"), VpcEndpointId: aws.String("vpce-other"), VpcEndpointState: aws.String("available")})
	return out, nil
}

func (f *fakeEndpointServices) RejectVpcEndpointConnections(_ context.Context, in *ec2.RejectVpcEndpointConnectionsInput, _ string) (*ec2.RejectVpcEndpointConnectionsOutput, error) {
	for _, id := range aws.StringValueSlice(in.VpcEndpointIds) {
		if _, ok := f.conns[id]; !ok || aws.StringValue(in.ServiceId) != "svc-1" {
			panic("rejected an endpoint of another service: " + id)
		}
		f.conns[id] = "rejected"
	}
	return &ec2.RejectVpcEndpointConnectionsOutput{}, nil
}

func (f *fakeEndpointServices) DeleteVpcEndpointServiceConfigurations(_ context.Context, in *ec2.DeleteVpcEndpointServiceConfigurationsInput, _ string) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error) {
	out := &ec2.DeleteVpcEndpointServiceConfigurationsOutput{}
	for _, id := range aws.StringValueSlice(in.ServiceIds) {
		code := ""
		switch {
		case id == f.refuse:
			code = "InternalError"
		case !f.services[id]:
			code = "InvalidVpcEndpointService.NotFound"
		}
		for _, state := range f.conns {
			if state != "rejected" && state != "deleted" {
				code = "ExistingVpcEndpointConnections"
			}
		}
		if code != "" {
			out.Unsuccessful = append(out.Unsuccessful, &ec2.UnsuccessfulItem{ResourceId: aws.String(id),
				Error: &ec2.UnsuccessfulItemError{Code: aws.String(code), Message: aws.String("refused")}})
			continue
		}
		delete(f.services, id)
	}
	return out, nil
}

// Termination rejects the live consumers of a provider's service, then
// deletes the service, so the load balancer reaper after it is not blocked.
func TestEndpointServiceReaper_RejectsConsumersThenDeletes(t *testing.T) {
	f := &fakeEndpointServices{
		services: map[string]bool{"svc-1": true},
		conns:    map[string]string{"vpce-1": "available", "vpce-2": "pendingAcceptance", "vpce-3": "rejected", "vpce-4": "deleted"},
	}
	r := &endpointServiceReaper{svc: f}
	found, err := r.List(t.Context(), "000000000001")
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.NoError(t, r.Delete(t.Context(), "000000000001", found[0], false))

	assert.Empty(t, f.services)
	assert.Equal(t, map[string]string{"vpce-1": "rejected", "vpce-2": "rejected", "vpce-3": "rejected", "vpce-4": "deleted"}, f.conns)
	require.NoError(t, r.Delete(t.Context(), "000000000001", Resource{Kind: r.Kind(), ID: "svc-gone"}, false))
}

func TestEndpointServiceReaper_RefusalFailsThePass(t *testing.T) {
	f := &fakeEndpointServices{services: map[string]bool{"svc-1": true}, refuse: "svc-1"}
	r := &endpointServiceReaper{svc: f}
	require.Error(t, r.Delete(t.Context(), "000000000001", Resource{Kind: r.Kind(), ID: "svc-1"}, false))
}

// Below the gateway load balancer level no endpoint service can exist, so the
// refused API is an empty inventory, not a failed termination.
func TestEndpointServiceReaper_BelowTheLevelFindsNothing(t *testing.T) {
	r := &endpointServiceReaper{svc: &fakeEndpointServices{closed: true}}
	found, err := r.List(t.Context(), "000000000001")
	require.NoError(t, err)
	assert.Empty(t, found)
	require.NoError(t, r.Delete(t.Context(), "000000000001", Resource{Kind: r.Kind(), ID: "svc-1"}, false))
}
