package accountlifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2vpcendpointservice "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
)

// EndpointServiceReapers returns the reaper of the account's endpoint
// services. It runs before the load balancer reaper, because a service
// holds its gateway load balancer.
func EndpointServiceReapers(nc *nats.Conn) []Reaper {
	return []Reaper{&endpointServiceReaper{svc: ec2vpcendpointservice.NewNATSService(nc)}}
}

// rejectableConnectionStates are the states a provider can still reject.
var rejectableConnectionStates = map[string]bool{
	ec2vpcendpointservice.ConnectionPendingAcceptance: true,
	ec2vpcendpointservice.ConnectionPending:           true,
	ec2vpcendpointservice.ConnectionAvailable:         true,
}

// endpointServices is the part of EC2's endpoint service API the reaper uses.
type endpointServices interface {
	DescribeVpcEndpointServiceConfigurations(context.Context, *ec2.DescribeVpcEndpointServiceConfigurationsInput, string) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error)
	DescribeVpcEndpointConnections(context.Context, *ec2.DescribeVpcEndpointConnectionsInput, string) (*ec2.DescribeVpcEndpointConnectionsOutput, error)
	RejectVpcEndpointConnections(context.Context, *ec2.RejectVpcEndpointConnectionsInput, string) (*ec2.RejectVpcEndpointConnectionsOutput, error)
	DeleteVpcEndpointServiceConfigurations(context.Context, *ec2.DeleteVpcEndpointServiceConfigurationsInput, string) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error)
}

var _ endpointServices = (ec2vpcendpointservice.EndpointServiceService)(nil)

type endpointServiceReaper struct {
	svc endpointServices
}

var _ finalRereader = (*endpointServiceReaper)(nil)

func (r *endpointServiceReaper) rereadBeforeDelete() {}

// endpointServicesNotOffered is a formation below the gateway load balancer
// level, which holds no endpoint service: its rollback waits until none is left.
func endpointServicesNotOffered(err error) bool {
	return err != nil && strings.Contains(err.Error(), awserrors.ErrorInvalidAction)
}

func (r *endpointServiceReaper) Kind() string { return "vpc-endpoint-service" }
func (r *endpointServiceReaper) Stage() Stage { return StageNetwork }

func (r *endpointServiceReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	out, err := r.svc.DescribeVpcEndpointServiceConfigurations(ctx, &ec2.DescribeVpcEndpointServiceConfigurationsInput{}, accountID)
	if endpointServicesNotOffered(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []Resource
	for _, c := range out.ServiceConfigurations {
		if c == nil || c.ServiceId == nil {
			continue
		}
		found = append(found, Resource{Kind: r.Kind(), ID: aws.StringValue(c.ServiceId), Detail: aws.StringValue(c.ServiceState)})
	}
	return found, nil
}

// Delete rejects every endpoint still connected, so each consumer keeps its
// endpoint as rejected, then deletes the service, which releases its load balancers.
func (r *endpointServiceReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	conns, err := r.svc.DescribeVpcEndpointConnections(ctx, &ec2.DescribeVpcEndpointConnectionsInput{
		Filters: []*ec2.Filter{{Name: aws.String("service-id"), Values: []*string{aws.String(resource.ID)}}},
	}, accountID)
	if endpointServicesNotOffered(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var connected []*string
	for _, c := range conns.VpcEndpointConnections {
		if c != nil && aws.StringValue(c.ServiceId) == resource.ID && rejectableConnectionStates[aws.StringValue(c.VpcEndpointState)] {
			connected = append(connected, c.VpcEndpointId)
		}
	}
	if len(connected) > 0 {
		out, err := r.svc.RejectVpcEndpointConnections(ctx, &ec2.RejectVpcEndpointConnectionsInput{
			ServiceId: aws.String(resource.ID), VpcEndpointIds: connected,
		}, accountID)
		if err != nil {
			return ignoreAlreadyGone(err)
		}
		if err := unsuccessful(out.Unsuccessful); err != nil {
			return err
		}
	}
	out, err := r.svc.DeleteVpcEndpointServiceConfigurations(ctx, &ec2.DeleteVpcEndpointServiceConfigurationsInput{
		ServiceIds: []*string{aws.String(resource.ID)},
	}, accountID)
	if err != nil {
		return ignoreAlreadyGone(err)
	}
	return unsuccessful(out.Unsuccessful)
}

// unsuccessful joins the batch items an EC2 call refused; an item already
// gone counts as done.
func unsuccessful(items []*ec2.UnsuccessfulItem) error {
	var errs []error
	for _, item := range items {
		if item == nil || item.Error == nil {
			continue
		}
		errs = append(errs, ignoreAlreadyGone(fmt.Errorf("%s: %s", aws.StringValue(item.Error.Code), aws.StringValue(item.Error.Message))))
	}
	return errors.Join(errs...)
}
