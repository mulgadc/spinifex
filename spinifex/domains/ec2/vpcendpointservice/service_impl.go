package vpcendpointservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

var _ EndpointServiceService = (*ServiceImpl)(nil)

// claimPublishBudget is half of the ELBv2 gateway claim grace: a create past it
// stops before its service is written.
const claimPublishBudget = time.Minute

// Admission admits a write at the feature level; done is called once.
type Admission func(ctx context.Context) (done func(), ok bool, err error)

// ServiceImpl serves the endpoint service actions from the daemon.
type ServiceImpl struct {
	store   *Store
	region  string
	lbs     GatewayLoadBalancers
	admit   Admission
	offered func(context.Context) (bool, error)
	now     func() time.Time
}

// NewServiceImpl returns a service over store.
func NewServiceImpl(store *Store, region string) *ServiceImpl {
	return &ServiceImpl{store: store, region: region, now: time.Now}
}

// NewServiceImplWithNATS opens the store on conn.
func NewServiceImplWithNATS(ctx context.Context, conn *nats.Conn, region string) (*ServiceImpl, error) {
	js, err := jetstream.New(conn)
	if err != nil {
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	store, err := OpenStore(ctx, js)
	if err != nil {
		return nil, err
	}
	return NewServiceImpl(store, region), nil
}

// Store returns the record store, for the endpoint package and the drain.
func (s *ServiceImpl) Store() *Store { return s.store }

// SetGatewayLoadBalancers installs the ELBv2 capability.
func (s *ServiceImpl) SetGatewayLoadBalancers(lbs GatewayLoadBalancers) { s.lbs = lbs }

// SetActivation installs the admission writes hold and the check reads use.
func (s *ServiceImpl) SetActivation(admit Admission, offered func(context.Context) (bool, error)) {
	s.admit, s.offered = admit, offered
}

// ServiceExists reports whether serviceID names a service, for the ELBv2 claim check.
func (s *ServiceImpl) ServiceExists(ctx context.Context, serviceID string) (bool, error) {
	rec, err := s.store.GetService(ctx, serviceID)
	return rec != nil, err
}

// Below the feature level the actions do not exist, as before.
func errNotOffered() error { return errors.New(awserrors.ErrorInvalidAction) }

func (s *ServiceImpl) admitWrite(ctx context.Context) (func(), error) {
	if s.lbs == nil {
		slog.ErrorContext(ctx, "endpoint service: load balancer capability not installed")
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if s.admit == nil {
		return nil, errNotOffered()
	}
	done, ok, err := s.admit(ctx)
	if err != nil {
		done()
		slog.ErrorContext(ctx, "endpoint service: feature level read failed", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !ok {
		done()
		return nil, errNotOffered()
	}
	return done, nil
}

func (s *ServiceImpl) checkRead(ctx context.Context) error {
	if s.offered == nil {
		return errNotOffered()
	}
	ok, err := s.offered(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "endpoint service: feature level read failed", "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if !ok {
		return errNotOffered()
	}
	return nil
}

func internal(ctx context.Context, op string, err error) error {
	slog.ErrorContext(ctx, op+" failed", "err", err)
	return errors.New(awserrors.ErrorServerInternal)
}

func errServiceNotFound(id string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidVpcEndpointServiceIdNotFound, "The VpcEndpointService Id '%s' does not exist", id)
}

// ownedService returns accountID's service or the not-found error.
func (s *ServiceImpl) ownedService(ctx context.Context, op, id, accountID string) (*ServiceRecord, error) {
	rec, err := s.store.GetService(ctx, id)
	if err != nil {
		return nil, internal(ctx, op, err)
	}
	if rec == nil || rec.AccountID != accountID {
		return nil, errServiceNotFound(id)
	}
	return rec, nil
}

func (s *ServiceImpl) CreateVpcEndpointServiceConfiguration(ctx context.Context, in *ec2.CreateVpcEndpointServiceConfigurationInput, accountID string) (*ec2.CreateVpcEndpointServiceConfigurationOutput, error) {
	done, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	const op = "CreateVpcEndpointServiceConfiguration"
	if len(in.NetworkLoadBalancerArns) > 0 {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Network Load Balancer endpoint services are not supported in this release.")
	}
	if aws.StringValue(in.PrivateDnsName) != "" {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Private DNS names are not supported for Gateway Load Balancer endpoint services.")
	}
	for _, t := range in.SupportedIpAddressTypes {
		if aws.StringValue(t) != "ipv4" {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Supported IP address type '%s' is not supported in this release.", aws.StringValue(t))
		}
	}
	arns := slices.Compact(slices.Sorted(slices.Values(aws.StringValueSlice(in.GatewayLoadBalancerArns))))
	if len(arns) == 0 {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "At least one load balancer must be specified.")
	}
	tags := tagsFor(in.TagSpecifications)
	id := identifiers.GenerateResourceID("vpce-svc")
	token := aws.StringValue(in.ClientToken)
	if token != "" {
		id = tokenServiceID(accountID, token)
		if out, done, err := s.replay(ctx, op, in, accountID, id, arns); done {
			return out, err
		}
	}
	// Claims go first: a claim whose service was never written does not block
	// the load balancer, because DeleteLoadBalancer checks the service exists.
	start := s.now()
	var azs []string
	var claimed []string
	lbZones := map[string]map[string]string{}
	for _, arn := range arns {
		zones, err := s.lbs.ClaimGateway(ctx, accountID, arn, id)
		if err != nil {
			s.release(ctx, accountID, claimed, id)
			return nil, err
		}
		claimed = append(claimed, arn)
		azs = slices.AppendSeq(azs, maps.Keys(zones))
		lbZones[arn] = zones
	}
	rec := &ServiceRecord{
		ServiceID: id, ServiceName: fmt.Sprintf("com.amazonaws.vpce.%s.%s", s.region, id), AccountID: accountID,
		GatewayLoadBalancerArns: arns, AvailabilityZones: slices.Compact(slices.Sorted(slices.Values(azs))), LoadBalancerSubnets: lbZones,
		AcceptanceRequired: aws.BoolValue(in.AcceptanceRequired), State: ServiceStateAvailable, Tags: tags, CreatedAt: s.now().UTC(),
	}
	// Past half the grace another create may take a claim it sees as stale.
	if s.now().Sub(start) > claimPublishBudget {
		s.release(ctx, accountID, claimed, id)
		return nil, internal(ctx, op, errors.New("claims outlived their publish budget"))
	}
	if err := s.store.CreateService(ctx, rec); err != nil {
		// A concurrent retry with the token published this ID and holds the claims.
		if token != "" {
			if out, done, rerr := s.replay(ctx, op, in, accountID, id, arns); done {
				return out, rerr
			}
		}
		s.release(ctx, accountID, claimed, id)
		return nil, internal(ctx, op, err)
	}
	slog.InfoContext(ctx, op+" completed", "serviceId", id, "accountID", accountID)
	return &ec2.CreateVpcEndpointServiceConfigurationOutput{ClientToken: in.ClientToken, ServiceConfiguration: configurationOf(rec)}, nil
}

// tokenServiceID is the service ID a ClientToken names in accountID, so a
// retry after a lost reply finds the service the first request wrote.
func tokenServiceID(accountID, token string) string {
	sum := sha256.Sum256([]byte(accountID + "\x00" + token))
	return "vpce-svc-" + hex.EncodeToString(sum[:9])[:17]
}

// replay answers a retried create from the service its token already wrote:
// the same service when the request matches, else IdempotentParameterMismatch.
func (s *ServiceImpl) replay(ctx context.Context, op string, in *ec2.CreateVpcEndpointServiceConfigurationInput, accountID, id string, arns []string) (*ec2.CreateVpcEndpointServiceConfigurationOutput, bool, error) {
	rec, err := s.store.GetService(ctx, id)
	if err != nil {
		return nil, true, internal(ctx, op, err)
	}
	if rec == nil {
		return nil, false, nil
	}
	if rec.AccountID != accountID || !slices.Equal(rec.GatewayLoadBalancerArns, arns) || rec.AcceptanceRequired != aws.BoolValue(in.AcceptanceRequired) {
		return nil, true, errors.New(awserrors.ErrorIdempotentParameterMismatch)
	}
	return &ec2.CreateVpcEndpointServiceConfigurationOutput{ClientToken: in.ClientToken, ServiceConfiguration: configurationOf(rec)}, true, nil
}

func (s *ServiceImpl) release(ctx context.Context, accountID string, arns []string, serviceID string) {
	for _, arn := range arns {
		if err := s.lbs.ReleaseGateway(ctx, accountID, arn, serviceID); err != nil {
			// The claim stays, but it names a service that does not exist, so it blocks nothing.
			slog.WarnContext(ctx, "endpoint service: release of load balancer claim failed", "serviceId", serviceID, "err", err)
		}
	}
}

// tagsFor collects the tags; the API layer has refused other resource types.
func tagsFor(specs []*ec2.TagSpecification) map[string]string {
	var tags map[string]string
	for _, spec := range specs {
		for _, t := range spec.Tags {
			if tags == nil {
				tags = map[string]string{}
			}
			tags[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
		}
	}
	return tags
}

func sdkTags(m map[string]string) []*ec2.Tag {
	var out []*ec2.Tag
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, &ec2.Tag{Key: aws.String(k), Value: aws.String(m[k])})
	}
	return out
}

func configurationOf(r *ServiceRecord) *ec2.ServiceConfiguration {
	return &ec2.ServiceConfiguration{
		ServiceId: aws.String(r.ServiceID), ServiceName: aws.String(r.ServiceName), ServiceState: aws.String(r.State),
		ServiceType:             []*ec2.ServiceTypeDetail{{ServiceType: aws.String(ServiceTypeGatewayLoadBalancer)}},
		AvailabilityZones:       aws.StringSlice(r.AvailabilityZones),
		AcceptanceRequired:      aws.Bool(r.AcceptanceRequired),
		ManagesVpcEndpoints:     aws.Bool(false),
		GatewayLoadBalancerArns: aws.StringSlice(r.GatewayLoadBalancerArns),
		SupportedIpAddressTypes: aws.StringSlice([]string{"ipv4"}),
		Tags:                    sdkTags(r.Tags),
	}
}

func (s *ServiceImpl) DescribeVpcEndpointServiceConfigurations(ctx context.Context, in *ec2.DescribeVpcEndpointServiceConfigurationsInput, accountID string) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
	if err := s.checkRead(ctx); err != nil {
		return nil, err
	}
	const op = "DescribeVpcEndpointServiceConfigurations"
	all, err := s.store.ListServices(ctx)
	if err != nil {
		return nil, internal(ctx, op, err)
	}
	want := aws.StringValueSlice(in.ServiceIds)
	out := &ec2.DescribeVpcEndpointServiceConfigurationsOutput{ServiceConfigurations: []*ec2.ServiceConfiguration{}}
	found := map[string]bool{}
	for _, r := range all {
		if r.AccountID != accountID || (len(want) > 0 && !slices.Contains(want, r.ServiceID)) || !matchesFilters(r, in.Filters) {
			continue
		}
		found[r.ServiceID] = true
		out.ServiceConfigurations = append(out.ServiceConfigurations, configurationOf(r))
	}
	for _, id := range want {
		if !found[id] && len(in.Filters) == 0 {
			return nil, errServiceNotFound(id)
		}
	}
	slices.SortFunc(out.ServiceConfigurations, func(a, b *ec2.ServiceConfiguration) int {
		return strings.Compare(aws.StringValue(a.ServiceId), aws.StringValue(b.ServiceId))
	})
	return out, nil
}

func matchesFilters(r *ServiceRecord, filters []*ec2.Filter) bool {
	for _, f := range filters {
		var have string
		switch name := aws.StringValue(f.Name); {
		case name == "service-id":
			have = r.ServiceID
		case name == "service-name":
			have = r.ServiceName
		case name == "service-state":
			have = r.State
		case strings.HasPrefix(name, "tag:"):
			v, ok := r.Tags[strings.TrimPrefix(name, "tag:")]
			if !ok {
				return false
			}
			have = v
		default:
			return false
		}
		if !slices.Contains(aws.StringValueSlice(f.Values), have) {
			return false
		}
	}
	return true
}

func (s *ServiceImpl) ModifyVpcEndpointServiceConfiguration(ctx context.Context, in *ec2.ModifyVpcEndpointServiceConfigurationInput, accountID string) (*ec2.ModifyVpcEndpointServiceConfigurationOutput, error) {
	done, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	const op = "ModifyVpcEndpointServiceConfiguration"
	id := aws.StringValue(in.ServiceId)
	rec, err := s.ownedService(ctx, op, id, accountID)
	if err != nil {
		return nil, err
	}
	if len(in.AddNetworkLoadBalancerArns) > 0 || aws.StringValue(in.PrivateDnsName) != "" {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Only Gateway Load Balancers can be changed on this service.")
	}
	add := aws.StringValueSlice(in.AddGatewayLoadBalancerArns)
	remove := aws.StringValueSlice(in.RemoveGatewayLoadBalancerArns)
	if len(remove) > 0 {
		conns, err := s.store.ListConnections(ctx, id)
		if err != nil {
			return nil, internal(ctx, op, err)
		}
		// A live connection rides its load balancer, so that load balancer stays.
		if slices.ContainsFunc(conns, func(c *ConnectionRecord) bool {
			return c.blocksDelete() && slices.ContainsFunc(c.GatewayLoadBalancerArns, func(a string) bool { return slices.Contains(remove, a) })
		}) {
			return nil, awserrors.Errorf(awserrors.ErrorExistingVpcEndpointConnections, "Service has existing active VPC Endpoint connections!")
		}
	}
	var claimed []string
	lbZones := map[string]map[string]string{}
	for _, arn := range add {
		if slices.Contains(rec.GatewayLoadBalancerArns, arn) {
			continue
		}
		zones, err := s.lbs.ClaimGateway(ctx, accountID, arn, id)
		if err != nil {
			s.release(ctx, accountID, claimed, id)
			return nil, err
		}
		claimed = append(claimed, arn)
		lbZones[arn] = zones
	}
	updated, err := s.store.UpdateService(ctx, id, func(r *ServiceRecord) (bool, error) {
		next := slices.Concat(r.GatewayLoadBalancerArns, claimed)
		next = slices.DeleteFunc(next, func(a string) bool { return slices.Contains(remove, a) })
		if len(next) == 0 {
			return false, awserrors.Errorf(awserrors.ErrorInvalidParameter, "A service must keep at least one load balancer.")
		}
		r.GatewayLoadBalancerArns = slices.Compact(slices.Sorted(slices.Values(next)))
		if r.LoadBalancerSubnets == nil {
			r.LoadBalancerSubnets = map[string]map[string]string{}
		}
		maps.Copy(r.LoadBalancerSubnets, lbZones)
		var azs []string
		for arn, zones := range r.LoadBalancerSubnets {
			if !slices.Contains(r.GatewayLoadBalancerArns, arn) {
				delete(r.LoadBalancerSubnets, arn)
				continue
			}
			azs = slices.AppendSeq(azs, maps.Keys(zones))
		}
		r.AvailabilityZones = slices.Compact(slices.Sorted(slices.Values(azs)))
		if in.AcceptanceRequired != nil {
			r.AcceptanceRequired = *in.AcceptanceRequired
		}
		return true, nil
	})
	if err != nil {
		s.release(ctx, accountID, claimed, id)
		if code, _, _ := awserrors.ResolveErrorDetail(err); code == awserrors.ErrorInvalidParameter {
			return nil, err
		}
		return nil, internal(ctx, op, err)
	}
	for _, arn := range remove {
		if !slices.Contains(updated.GatewayLoadBalancerArns, arn) {
			s.release(ctx, accountID, []string{arn}, id)
		}
	}
	return &ec2.ModifyVpcEndpointServiceConfigurationOutput{Return: aws.Bool(true)}, nil
}

func (s *ServiceImpl) DeleteVpcEndpointServiceConfigurations(ctx context.Context, in *ec2.DeleteVpcEndpointServiceConfigurationsInput, accountID string) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error) {
	done, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	const op = "DeleteVpcEndpointServiceConfigurations"
	out := &ec2.DeleteVpcEndpointServiceConfigurationsOutput{Unsuccessful: []*ec2.UnsuccessfulItem{}}
	fail := func(id, code, msg string) {
		out.Unsuccessful = append(out.Unsuccessful, &ec2.UnsuccessfulItem{ResourceId: aws.String(id),
			Error: &ec2.UnsuccessfulItemError{Code: aws.String(code), Message: aws.String(msg)}})
	}
	for _, id := range aws.StringValueSlice(in.ServiceIds) {
		rec, err := s.store.GetService(ctx, id)
		if err != nil {
			return nil, internal(ctx, op, err)
		}
		if rec == nil || rec.AccountID != accountID {
			fail(id, awserrors.ErrorInvalidVpcEndpointServiceIdNotFound, fmt.Sprintf("The VpcEndpointService Id '%s' does not exist", id))
			continue
		}
		conns, err := s.store.ListConnections(ctx, id)
		if err != nil {
			return nil, internal(ctx, op, err)
		}
		if slices.ContainsFunc(conns, (*ConnectionRecord).blocksDelete) {
			fail(id, awserrors.ErrorExistingVpcEndpointConnections, "Service has existing active VPC Endpoint connections!")
			continue
		}
		// The record goes first: a claim left behind names a service that no
		// longer exists, so it blocks nothing. Each connection left goes with
		// its consumer's endpoint, so a rejected endpoint stays rejected.
		if err := s.store.DeleteService(ctx, id); err != nil {
			return nil, internal(ctx, op, err)
		}
		s.release(ctx, accountID, rec.GatewayLoadBalancerArns, id)
	}
	return out, nil
}

func (s *ServiceImpl) DescribeVpcEndpointServicePermissions(ctx context.Context, in *ec2.DescribeVpcEndpointServicePermissionsInput, accountID string) (*ec2.DescribeVpcEndpointServicePermissionsOutput, error) {
	if err := s.checkRead(ctx); err != nil {
		return nil, err
	}
	rec, err := s.ownedService(ctx, "DescribeVpcEndpointServicePermissions", aws.StringValue(in.ServiceId), accountID)
	if err != nil {
		return nil, err
	}
	out := &ec2.DescribeVpcEndpointServicePermissionsOutput{AllowedPrincipals: []*ec2.AllowedPrincipal{}}
	for _, p := range rec.Principals {
		out.AllowedPrincipals = append(out.AllowedPrincipals, &ec2.AllowedPrincipal{
			Principal: aws.String(p.ARN), PrincipalType: aws.String(principalType(p.ARN)),
			ServiceId: aws.String(rec.ServiceID), ServicePermissionId: aws.String(p.PermissionID),
		})
	}
	return out, nil
}

func principalType(arn string) string {
	switch {
	case arn == "*":
		return "All"
	case strings.HasSuffix(arn, ":root"):
		return "Account"
	case strings.Contains(arn, ":role/"):
		return "Role"
	case strings.Contains(arn, ":user/"):
		return "User"
	}
	return "Service"
}

func (s *ServiceImpl) ModifyVpcEndpointServicePermissions(ctx context.Context, in *ec2.ModifyVpcEndpointServicePermissionsInput, accountID string) (*ec2.ModifyVpcEndpointServicePermissionsOutput, error) {
	done, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	const op = "ModifyVpcEndpointServicePermissions"
	id := aws.StringValue(in.ServiceId)
	if _, err := s.ownedService(ctx, op, id, accountID); err != nil {
		return nil, err
	}
	for _, p := range aws.StringValueSlice(in.AddAllowedPrincipals) {
		if p != "*" && !strings.HasPrefix(p, "arn:") {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameter, "Invalid Principal: '%s'", p)
		}
	}
	var added []*ec2.AddedPrincipal
	_, err = s.store.UpdateService(ctx, id, func(r *ServiceRecord) (bool, error) {
		added = nil
		remove := aws.StringValueSlice(in.RemoveAllowedPrincipals)
		r.Principals = slices.DeleteFunc(r.Principals, func(p Principal) bool { return slices.Contains(remove, p.ARN) })
		for _, arn := range aws.StringValueSlice(in.AddAllowedPrincipals) {
			if slices.ContainsFunc(r.Principals, func(p Principal) bool { return p.ARN == arn }) {
				continue
			}
			p := Principal{ARN: arn, PermissionID: identifiers.GenerateResourceID("vpce-spn")}
			r.Principals = append(r.Principals, p)
			added = append(added, &ec2.AddedPrincipal{Principal: aws.String(arn), PrincipalType: aws.String(principalType(arn)),
				ServiceId: aws.String(id), ServicePermissionId: aws.String(p.PermissionID)})
		}
		return true, nil
	})
	if err != nil {
		return nil, internal(ctx, op, err)
	}
	return &ec2.ModifyVpcEndpointServicePermissionsOutput{ReturnValue: aws.Bool(true), AddedPrincipals: added}, nil
}

// setConnections moves each endpoint's connection from one of the from states to state.
func (s *ServiceImpl) setConnections(ctx context.Context, op, serviceID string, endpointIDs []string, accountID string, from []string, to string) ([]*ec2.UnsuccessfulItem, error) {
	if _, err := s.ownedService(ctx, op, serviceID, accountID); err != nil {
		return nil, err
	}
	out := []*ec2.UnsuccessfulItem{}
	fail := func(id, code, msg string) {
		out = append(out, &ec2.UnsuccessfulItem{ResourceId: aws.String(id),
			Error: &ec2.UnsuccessfulItemError{Code: aws.String(code), Message: aws.String(msg)}})
	}
	for _, eid := range endpointIDs {
		_, err := s.store.UpdateConnection(ctx, serviceID, eid, func(c *ConnectionRecord) (bool, error) {
			if c.State == to {
				return false, nil
			}
			if !slices.Contains(from, c.State) {
				return false, errInvalidState
			}
			c.State = to
			return true, nil
		})
		switch {
		case err == nil:
		case errors.Is(err, errNotFound):
			fail(eid, awserrors.ErrorInvalidVpcEndpointIdNotFound, fmt.Sprintf("The Vpc Endpoint Id '%s' does not exist", eid))
		case errors.Is(err, errInvalidState):
			fail(eid, awserrors.ErrorInvalidStateTransition, fmt.Sprintf("The VPC endpoint connection %s cannot change to %s from its current state.", eid, to))
		default:
			return nil, internal(ctx, op, err)
		}
	}
	return out, nil
}

var errInvalidState = errors.New("vpcendpointservice: connection state does not allow this change")

func (s *ServiceImpl) AcceptVpcEndpointConnections(ctx context.Context, in *ec2.AcceptVpcEndpointConnectionsInput, accountID string) (*ec2.AcceptVpcEndpointConnectionsOutput, error) {
	done, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	items, err := s.setConnections(ctx, "AcceptVpcEndpointConnections", aws.StringValue(in.ServiceId), aws.StringValueSlice(in.VpcEndpointIds), accountID,
		[]string{ConnectionPendingAcceptance}, ConnectionPending)
	if err != nil {
		return nil, err
	}
	return &ec2.AcceptVpcEndpointConnectionsOutput{Unsuccessful: items}, nil
}

func (s *ServiceImpl) RejectVpcEndpointConnections(ctx context.Context, in *ec2.RejectVpcEndpointConnectionsInput, accountID string) (*ec2.RejectVpcEndpointConnectionsOutput, error) {
	done, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	items, err := s.setConnections(ctx, "RejectVpcEndpointConnections", aws.StringValue(in.ServiceId), aws.StringValueSlice(in.VpcEndpointIds), accountID,
		[]string{ConnectionPendingAcceptance, ConnectionPending, ConnectionAvailable}, ConnectionRejected)
	if err != nil {
		return nil, err
	}
	return &ec2.RejectVpcEndpointConnectionsOutput{Unsuccessful: items}, nil
}

func (s *ServiceImpl) DescribeVpcEndpointConnections(ctx context.Context, in *ec2.DescribeVpcEndpointConnectionsInput, accountID string) (*ec2.DescribeVpcEndpointConnectionsOutput, error) {
	if err := s.checkRead(ctx); err != nil {
		return nil, err
	}
	const op = "DescribeVpcEndpointConnections"
	svcs, err := s.connectionServices(ctx, in.Filters)
	if err != nil {
		return nil, internal(ctx, op, err)
	}
	out := &ec2.DescribeVpcEndpointConnectionsOutput{VpcEndpointConnections: []*ec2.VpcEndpointConnection{}}
	for _, svc := range svcs {
		if svc.AccountID != accountID {
			continue
		}
		conns, err := s.store.ListConnections(ctx, svc.ServiceID)
		if err != nil {
			return nil, internal(ctx, op, err)
		}
		for _, c := range conns {
			if !connectionMatches(c, in.Filters) {
				continue
			}
			out.VpcEndpointConnections = append(out.VpcEndpointConnections, &ec2.VpcEndpointConnection{
				ServiceId: aws.String(c.ServiceID), VpcEndpointId: aws.String(c.EndpointID), VpcEndpointOwner: aws.String(c.EndpointOwner),
				VpcEndpointState: aws.String(c.State), VpcEndpointConnectionId: aws.String(c.ConnectionID),
				CreationTimestamp: aws.Time(c.CreatedAt), GatewayLoadBalancerArns: aws.StringSlice(c.GatewayLoadBalancerArns),
				IpAddressType: aws.String("ipv4"),
			})
		}
	}
	return out, nil
}

// connectionServices reads the services a service-id filter names by key, so
// a one-service request does not wait on every service in the cluster.
func (s *ServiceImpl) connectionServices(ctx context.Context, filters []*ec2.Filter) ([]*ServiceRecord, error) {
	i := slices.IndexFunc(filters, func(f *ec2.Filter) bool { return aws.StringValue(f.Name) == "service-id" })
	if i < 0 {
		return s.store.ListServices(ctx)
	}
	var out []*ServiceRecord
	for _, id := range slices.Compact(slices.Sorted(slices.Values(aws.StringValueSlice(filters[i].Values)))) {
		r, err := s.store.GetService(ctx, id)
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

func connectionMatches(c *ConnectionRecord, filters []*ec2.Filter) bool {
	for _, f := range filters {
		var have string
		switch aws.StringValue(f.Name) {
		case "service-id":
			have = c.ServiceID
		case "vpc-endpoint-id":
			have = c.EndpointID
		case "vpc-endpoint-owner":
			have = c.EndpointOwner
		case "vpc-endpoint-state":
			have = c.State
		default:
			return false
		}
		if !slices.Contains(aws.StringValueSlice(f.Values), have) {
			return false
		}
	}
	return true
}

// VisibleServices lists the services principal, in accountID, may see in
// DescribeVpcEndpointServices: its own and those that allow it. Named
// services are read by key; with no names, every service is read.
func (s *ServiceImpl) VisibleServices(ctx context.Context, accountID, principal string, names []string) ([]*ec2.ServiceDetail, error) {
	if s.checkRead(ctx) != nil {
		return nil, nil //nolint:nilerr // a closed feature has no services to show
	}
	var all []*ServiceRecord
	var err error
	if len(names) > 0 {
		for _, n := range names {
			r, err := s.serviceNamed(ctx, n)
			if err != nil {
				return nil, err
			}
			if r != nil {
				all = append(all, r)
			}
		}
	} else if all, err = s.store.ListServices(ctx); err != nil {
		return nil, err
	}
	var out []*ec2.ServiceDetail
	for _, r := range all {
		if !visibleTo(r, accountID, principal) {
			continue
		}
		out = append(out, &ec2.ServiceDetail{
			ServiceId: aws.String(r.ServiceID), ServiceName: aws.String(r.ServiceName), Owner: aws.String(r.AccountID),
			ServiceType:                []*ec2.ServiceTypeDetail{{ServiceType: aws.String(ServiceTypeGatewayLoadBalancer)}},
			AvailabilityZones:          aws.StringSlice(r.AvailabilityZones),
			AcceptanceRequired:         aws.Bool(r.AcceptanceRequired),
			ManagesVpcEndpoints:        aws.Bool(false),
			VpcEndpointPolicySupported: aws.Bool(false),
			SupportedIpAddressTypes:    aws.StringSlice([]string{"ipv4"}),
			Tags:                       sdkTags(r.Tags),
		})
	}
	return out, nil
}

// visibleTo reports whether principal, in accountID, owns r or is allowed by it.
func visibleTo(r *ServiceRecord, accountID, principal string) bool {
	return r.AccountID == accountID || slices.ContainsFunc(r.Principals, func(p Principal) bool { return allows(p.ARN, accountID, principal) })
}

// allows reports whether the grant admits caller in accountID. "*" and an
// account root admit the whole account; a user or role admits only itself.
func allows(grant, accountID, caller string) bool {
	if grant == "*" {
		return true
	}
	if grant == "arn:aws:iam::"+accountID+":root" {
		return true
	}
	return caller != "" && grant == caller
}
