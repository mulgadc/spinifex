package elbv2

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createLBArn(t *testing.T, svc *ELBv2ServiceImpl, name string) string {
	t.Helper()
	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name: aws.String(name),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	return *out.LoadBalancers[0].LoadBalancerArn
}

func describeLB(t *testing.T, svc *ELBv2ServiceImpl, arn string) *elbv2.LoadBalancer {
	t.Helper()
	out, err := svc.DescribeLoadBalancers(context.Background(), &elbv2.DescribeLoadBalancersInput{
		LoadBalancerArns: []*string{aws.String(arn)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	return out.LoadBalancers[0]
}

func TestSetIpAddressType_IPv4Idempotent(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "ipt-lb")

	out, err := svc.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
		LoadBalancerArn: aws.String(arn),
		IpAddressType:   aws.String("ipv4"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "ipv4", *out.IpAddressType)
	assert.Equal(t, "ipv4", *describeLB(t, svc, arn).IpAddressType)
}

func TestSetIpAddressType_DualstackRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "ipt-ds")

	for _, ipType := range []string{"dualstack", "dualstack-without-public-ipv4"} {
		_, err := svc.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
			LoadBalancerArn: aws.String(arn),
			IpAddressType:   aws.String(ipType),
		}, testAccountID)
		assert.EqualError(t, err, "You must specify subnets with an associated IPv6 CIDR block.: ValidationError", ipType)
	}
	assert.Equal(t, "ipv4", *describeLB(t, svc, arn).IpAddressType)
}

func TestSetIpAddressType_MissingParams(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "ipt-mp")

	_, err := svc.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
		LoadBalancerArn: aws.String(arn),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorMissingParameter)

	_, err = svc.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
		IpAddressType: aws.String("ipv4"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorMissingParameter)
}

func TestSetIpAddressType_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	_, err := svc.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
		LoadBalancerArn: aws.String("arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/missing/lb-deadbeef"),
		IpAddressType:   aws.String("ipv4"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)
}

// A record with a non-appliance realization keeps its stored address type, while
// a matching legacy record still takes the ipv4 write.
func TestSetIpAddressType_RetainedOVNRecordRefusesApplianceChange(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	newRecord := func(id, realization string) *LoadBalancerRecord {
		lb := newTestLB(id, "addr-"+id)
		lb.LoadBalancerArn = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":loadbalancer/net/addr-" + id + "/" + id
		lb.Type = LoadBalancerTypeNetwork
		lb.Realization = realization
		lb.IPAddressType = ""
		require.NoError(t, svc.store.PutLoadBalancer(t.Context(), lb))
		return lb
	}
	ovn := newRecord("ovnaddr00000001", "ovn")
	legacy := newRecord("legacyaddr00001", "")
	setIPv4 := func(lb *LoadBalancerRecord, accountID string) error {
		_, err := svc.SetIpAddressType(t.Context(), &elbv2.SetIpAddressTypeInput{
			LoadBalancerArn: aws.String(lb.LoadBalancerArn),
			IpAddressType:   aws.String(IPAddressTypeIPv4),
		}, accountID)
		return err
	}

	err := setIPv4(ovn, "999999999999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)

	err = setIPv4(ovn, testAccountID)
	assert.Error(t, err)
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	got, err := svc.store.GetLoadBalancer(t.Context(), ovn.LoadBalancerID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "ovn", got.Realization)
	assert.Empty(t, got.IPAddressType, "the refused request must not write the address type")

	require.NoError(t, setIPv4(legacy, testAccountID))
	got, err = svc.store.GetLoadBalancer(t.Context(), legacy.LoadBalancerID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, IPAddressTypeIPv4, got.IPAddressType)
	assert.Empty(t, got.Realization)
}

func TestSetSecurityGroups_UpdatesRecord(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "sg-lb")

	out, err := svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(arn),
		SecurityGroups:  aws.StringSlice([]string{"sg-aaa", "sg-bbb"}),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []string{"sg-aaa", "sg-bbb"}, aws.StringValueSlice(out.SecurityGroupIds))
	assert.Equal(t, []string{"sg-aaa", "sg-bbb"}, aws.StringValueSlice(describeLB(t, svc, arn).SecurityGroups))
}

func TestSetSecurityGroups_EmptyRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "sg-empty")

	_, err := svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(arn),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorMissingParameter)
}

func TestSetSecurityGroups_NLBRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name: aws.String("sg-nlb"),
		Type: aws.String("network"),
	}, testAccountID)
	require.NoError(t, err)
	arn := *out.LoadBalancers[0].LoadBalancerArn

	_, err = svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(arn),
		SecurityGroups:  aws.StringSlice([]string{"sg-aaa"}),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2InvalidConfigurationRequest)
}

func TestSetSecurityGroups_NLBWithSGs_Replaces(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:           aws.String("sg-nlb-repl"),
		Type:           aws.String("network"),
		SecurityGroups: aws.StringSlice([]string{"sg-orig"}),
	}, testAccountID)
	require.NoError(t, err)
	arn := *out.LoadBalancers[0].LoadBalancerArn

	res, err := svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(arn),
		SecurityGroups:  aws.StringSlice([]string{"sg-new1", "sg-new2"}),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []string{"sg-new1", "sg-new2"}, aws.StringValueSlice(res.SecurityGroupIds))

	rec, err := svc.store.GetLoadBalancerByArn(t.Context(), arn)
	require.NoError(t, err)
	assert.Equal(t, []string{"sg-new1", "sg-new2"}, rec.SecurityGroups)
}

func TestSetSecurityGroups_TooManyRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "sg-too-many")

	_, err := svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(arn),
		SecurityGroups:  aws.StringSlice([]string{"sg-1", "sg-2", "sg-3", "sg-4", "sg-5", "sg-6"}),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2InvalidConfigurationRequest)
}

func TestSetSecurityGroups_CrossAccount(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "sg-xacct")

	_, err := svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(arn),
		SecurityGroups:  aws.StringSlice([]string{"sg-aaa"}),
	}, "999999999999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)
}

// A record with a non-appliance realization must keep its stored groups and the
// groups on its retained ENI when the appliance security-group path is asked to
// replace them.
func TestSetSecurityGroups_RetainedOVNRecordRefusesApplianceChange(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, _ := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.42.0/24", "us-east-1a")
	newSG := func(name string) string {
		out, err := vpcSvc.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
			GroupName:   aws.String(name),
			Description: aws.String(name),
			VpcId:       aws.String(vid),
		}, testAccountID)
		require.NoError(t, err)
		return *out.GroupId
	}
	sgOrig := newSG("ovn-sg-orig")
	sgNew := newSG("ovn-sg-new")
	eniOut, err := vpcSvc.CreateNetworkInterface(t.Context(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(sub1),
		Groups:   aws.StringSlice([]string{sgOrig}),
	}, testAccountID)
	require.NoError(t, err)
	eniID := *eniOut.NetworkInterface.NetworkInterfaceId

	lb := newTestLB("ovnsgs000000001", "ovn-sgs")
	lb.LoadBalancerArn = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":loadbalancer/net/ovn-sgs/ovnsgs000000001"
	lb.Type = LoadBalancerTypeNetwork
	lb.Realization = "ovn"
	lb.VpcId = vid
	lb.SecurityGroups = []string{sgOrig}
	lb.Subnets = []string{sub1}
	lb.AvailZones = []AvailZoneInfo{{ZoneName: "us-east-1a", SubnetId: sub1}}
	lb.ENIs = []string{eniID}
	require.NoError(t, svc.store.PutLoadBalancer(t.Context(), lb))

	_, err = svc.SetSecurityGroups(t.Context(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(lb.LoadBalancerArn),
		SecurityGroups:  aws.StringSlice([]string{sgNew}),
	}, "999999999999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)

	_, err = svc.SetSecurityGroups(t.Context(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: aws.String(lb.LoadBalancerArn),
		SecurityGroups:  aws.StringSlice([]string{sgNew}),
	}, testAccountID)
	assert.Error(t, err)
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)

	got, err := svc.store.GetLoadBalancer(t.Context(), lb.LoadBalancerID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "ovn", got.Realization)
	assert.Equal(t, []string{sgOrig}, got.SecurityGroups)
	assert.Equal(t, []string{eniID}, got.ENIs)

	enis, err := vpcSvc.DescribeNetworkInterfaces(t.Context(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: aws.StringSlice([]string{eniID}),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, enis.NetworkInterfaces, 1)
	var eniGroups []string
	for _, g := range enis.NetworkInterfaces[0].Groups {
		eniGroups = append(eniGroups, aws.StringValue(g.GroupId))
	}
	assert.Equal(t, []string{sgOrig}, eniGroups, "retained ENI groups must not change")
}

// frontendPublicIP returns the first non-empty public IpAddress across the LB's
// AZ addresses, or "" when none is set yet.
func frontendPublicIP(lb *elbv2.LoadBalancer) string {
	for _, az := range lb.AvailabilityZones {
		for _, addr := range az.LoadBalancerAddresses {
			if ip := aws.StringValue(addr.IpAddress); ip != "" {
				return ip
			}
		}
	}
	return ""
}

func TestCreateLoadBalancerSync_ReturnsFrontendIP(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	mock.launchResult.PublicIP = "203.0.113.9"
	vid := vpcID(t, vpcSvc)
	sub := getTestSubnetID(t, vpcSvc, vid, "10.0.30.0/24", "us-east-1a")

	out, err := svc.CreateLoadBalancerSync(&elbv2.CreateLoadBalancerInput{
		Name:    aws.String("sync-lb"),
		Type:    aws.String("network"),
		Scheme:  aws.String(elbv2.LoadBalancerSchemeEnumInternetFacing),
		Subnets: []*string{aws.String(sub)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	// Sync create drove the launch inline — no WaitLaunches needed — so the
	// returned LB already carries its front-end IP.
	require.Len(t, mock.launchCalls, 1)
	assert.Equal(t, "203.0.113.9", frontendPublicIP(out.LoadBalancers[0]))
}

// laggingLBReplicaKV answers every Get of a load-balancer key with the entry as
// first written, as a replica that has applied no later write would.
type laggingLBReplicaKV struct {
	jetstream.KeyValue

	mu    sync.Mutex
	first map[string]jetstream.KeyValueEntry
}

func (k *laggingLBReplicaKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	rev, err := k.KeyValue.Put(ctx, key, value)
	if err != nil || !strings.HasPrefix(key, KeyPrefixLB) {
		return rev, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, seen := k.first[key]; !seen {
		entry, gerr := k.KeyValue.Get(ctx, key)
		if gerr != nil {
			return rev, gerr
		}
		k.first[key] = entry
	}
	return rev, nil
}

func (k *laggingLBReplicaKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	entry, ok := k.first[key]
	k.mu.Unlock()
	if ok {
		return entry, nil
	}
	return k.KeyValue.Get(ctx, key)
}

func TestCreateLoadBalancerSync_LaggingReplicaKeepsFrontendIP(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	mock.launchResult.PublicIP = "203.0.113.10"
	vid := vpcID(t, vpcSvc)
	sub := getTestSubnetID(t, vpcSvc, vid, "10.0.32.0/24", "us-east-1a")
	leader := svc.store.kv
	svc.store.kv = &laggingLBReplicaKV{KeyValue: leader, first: map[string]jetstream.KeyValueEntry{}}

	out, err := svc.CreateLoadBalancerSync(&elbv2.CreateLoadBalancerInput{
		Name:    aws.String("lagging-lb"),
		Type:    aws.String("network"),
		Scheme:  aws.String(elbv2.LoadBalancerSchemeEnumInternetFacing),
		Subnets: []*string{aws.String(sub)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	assert.Equal(t, "203.0.113.10", frontendPublicIP(out.LoadBalancers[0]))

	// The bucket holds the launch write, while a read still sees the pre-launch record.
	arn := aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)
	stale, err := svc.store.GetLoadBalancerByArn(t.Context(), arn)
	require.NoError(t, err)
	require.NotNil(t, stale)
	assert.Empty(t, stale.AvailZones[0].PublicIP)
	svc.store.kv = leader
	current, err := svc.store.GetLoadBalancerByArn(t.Context(), arn)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, "203.0.113.10", current.AvailZones[0].PublicIP)
}

func TestCreateLoadBalancer_AsyncDefersFrontendIP(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	mock.launchResult.PublicIP = "203.0.113.9"
	vid := vpcID(t, vpcSvc)
	sub := getTestSubnetID(t, vpcSvc, vid, "10.0.31.0/24", "us-east-1a")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("async-lb"),
		Type:    aws.String("network"),
		Scheme:  aws.String(elbv2.LoadBalancerSchemeEnumInternetFacing),
		Subnets: []*string{aws.String(sub)},
	}, testAccountID)
	require.NoError(t, err)
	// Async create returns provisioning before the launch goroutine runs — the
	// front-end IP is not yet known (this is the race EKS must not read).
	assert.Equal(t, StateProvisioning, aws.StringValue(out.LoadBalancers[0].State.Code))
	assert.Empty(t, frontendPublicIP(out.LoadBalancers[0]))
	svc.WaitLaunches()
	// Once the launch settles, the IP is on the persisted record.
	assert.Equal(t, "203.0.113.9", frontendPublicIP(describeLB(t, svc, *out.LoadBalancers[0].LoadBalancerArn)))
}

// setupSubnetTestService wires a VPC-backed ELBv2 service with a launcher mock
// so SetSubnets can exercise ENI create/delete plus the LB-VM relaunch.
func setupSubnetTestService(t *testing.T) (*ELBv2ServiceImpl, *ec2vpc.VPCServiceImpl, *mockSystemInstanceLauncher) {
	t.Helper()
	svc, vpcSvc := setupTestServiceWithVPC(t)
	mock := &mockSystemInstanceLauncher{
		launchResult: &SystemInstanceOutput{InstanceID: "i-lb", PrivateIP: "10.0.1.5"},
	}
	svc.InstanceLauncher = mock
	svc.GatewayURL = "https://10.0.0.1:9999"
	svc.SystemAccessKey = "AKID"
	svc.SystemSecretKey = "SECRET"
	return svc, vpcSvc, mock
}

func countManagedENIs(t *testing.T, vpcSvc *ec2vpc.VPCServiceImpl) int {
	t.Helper()
	out, err := vpcSvc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{}, testAccountID)
	require.NoError(t, err)
	n := 0
	for _, eni := range out.NetworkInterfaces {
		if eni.RequesterManaged != nil && *eni.RequesterManaged {
			n++
		}
	}
	return n
}

func vpcID(t *testing.T, vpcSvc *ec2vpc.VPCServiceImpl) string {
	t.Helper()
	vpcs, err := vpcSvc.DescribeVpcs(context.Background(), &ec2.DescribeVpcsInput{}, testAccountID)
	require.NoError(t, err)
	require.NotEmpty(t, vpcs.Vpcs)
	return *vpcs.Vpcs[0].VpcId
}

func TestSetSubnets_AddSubnet(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.20.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.21.0/24", "us-east-1b")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("add-lb"),
		Subnets: []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn
	require.Equal(t, 1, countManagedENIs(t, vpcSvc))
	require.Len(t, mock.launchCalls, 1)

	res, err := svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String(sub1), aws.String(sub2)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, res.AvailabilityZones, 2)

	// New ENI created in sub2; LB VM relaunched on the new set.
	assert.Equal(t, 2, countManagedENIs(t, vpcSvc))
	assert.Len(t, mock.terminateCalls, 1)
	require.Len(t, mock.launchCalls, 2)
	assert.Len(t, mock.launchCalls[1].ExtraENIs, 1, "relaunch must carry the added subnet as an ExtraENI")

	lb := describeLB(t, svc, arn)
	assert.ElementsMatch(t, []string{sub1, sub2}, subnetIDsOfLB(lb))
}

func TestSetSubnets_RemoveSubnet(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.22.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.23.0/24", "us-east-1b")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("rm-lb"),
		Subnets: []*string{aws.String(sub1), aws.String(sub2)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn
	require.Equal(t, 2, countManagedENIs(t, vpcSvc))

	res, err := svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, res.AvailabilityZones, 1)

	// sub2's ENI is deleted; only sub1's remains.
	assert.Equal(t, 1, countManagedENIs(t, vpcSvc))
	assert.Len(t, mock.terminateCalls, 1)
	lb := describeLB(t, svc, arn)
	assert.Equal(t, []string{sub1}, subnetIDsOfLB(lb))
}

// TestSetSubnets_RemovedENIStillAttachedIsDeleted pins the removed-subnet
// teardown to the single detach+delete flow. The old shape detached in one loop
// and then deleted with force=false in another, so a delete whose read had not
// yet caught up with the detach saw the ENI in use, logged, and left it behind.
// An ENI still marked attached at delete time is that state, made deterministic.
func TestSetSubnets_RemovedENIStillAttachedIsDeleted(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, _ := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.30.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.31.0/24", "us-east-1b")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("stale-rm-lb"),
		Subnets: []*string{aws.String(sub1), aws.String(sub2)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn
	require.Equal(t, 2, countManagedENIs(t, vpcSvc))

	enis, err := vpcSvc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{}, testAccountID)
	require.NoError(t, err)
	var removedENI string
	for _, eni := range enis.NetworkInterfaces {
		if eni.SubnetId != nil && *eni.SubnetId == sub2 {
			removedENI = *eni.NetworkInterfaceId
		}
	}
	require.NotEmpty(t, removedENI, "sub2 must have a managed ENI to remove")

	_, err = vpcSvc.AttachENI(testAccountID, removedENI, "i-stale", 1)
	require.NoError(t, err)

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)

	assert.Equal(t, 1, countManagedENIs(t, vpcSvc),
		"the removed subnet's ENI must be deleted, not left behind as a leak")
}

func TestSetSubnets_Replace(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, _ := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.24.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.25.0/24", "us-east-1b")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("swap-lb"),
		Subnets: []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String(sub2)},
	}, testAccountID)
	require.NoError(t, err)

	// One ENI swapped for another — still a single managed ENI, now in sub2.
	assert.Equal(t, 1, countManagedENIs(t, vpcSvc))
	lb := describeLB(t, svc, arn)
	assert.Equal(t, []string{sub2}, subnetIDsOfLB(lb))
}

func TestSetSubnets_TerminateFailureRollsBackNewENIs(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.26.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.27.0/24", "us-east-1b")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("rollback-lb"),
		Subnets: []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn
	require.Equal(t, 1, countManagedENIs(t, vpcSvc))

	// Terminate fails mid-relaunch (e.g. owning daemon unreachable). The ENI
	// created for the added subnet must be rolled back, not leaked.
	mock.terminateErr = errors.New("no responders available")

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String(sub1), aws.String(sub2)},
	}, testAccountID)
	require.Error(t, err)

	// No leak: still the single original ENI; LB record unchanged; no relaunch.
	assert.Equal(t, 1, countManagedENIs(t, vpcSvc))
	assert.Len(t, mock.launchCalls, 1)
	lb := describeLB(t, svc, arn)
	assert.Equal(t, []string{sub1}, subnetIDsOfLB(lb))
}

func TestSetSubnets_Idempotent(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.26.0/24", "us-east-1a")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("idem-lb"),
		Subnets: []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)

	// No change: no relaunch, no terminate, ENI count unchanged.
	assert.Equal(t, 1, countManagedENIs(t, vpcSvc))
	assert.Empty(t, mock.terminateCalls)
	assert.Len(t, mock.launchCalls, 1)
}

func TestSetSubnets_SubnetMappings(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, _ := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.27.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.28.0/24", "us-east-1b")

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("mapping-lb"),
		Subnets: []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := *out.LoadBalancers[0].LoadBalancerArn

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		SubnetMappings: []*elbv2.SubnetMapping{
			{SubnetId: aws.String(sub1)},
			{SubnetId: aws.String(sub2)},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, 2, countManagedENIs(t, vpcSvc))
}

func TestSetSubnets_WithoutVPCService(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "novpc-subnets")

	res, err := svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String("subnet-aaa"), aws.String("subnet-bbb")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, res.AvailabilityZones, 2)
	assert.ElementsMatch(t, []string{"subnet-aaa", "subnet-bbb"}, subnetIDsOfLB(describeLB(t, svc, arn)))
}

func TestSetSubnets_MissingParams(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "subnets-mp")

	_, err := svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorMissingParameter)

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		Subnets: []*string{aws.String("subnet-aaa")},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorMissingParameter)
}

func TestSetSubnets_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	_, err := svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String("arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/missing/lb-deadbeef"),
		Subnets:         []*string{aws.String("subnet-aaa")},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)
}

func TestSetSubnets_CrossAccount(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createLBArn(t, svc, "subnets-xacct")

	_, err := svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(arn),
		Subnets:         []*string{aws.String("subnet-aaa")},
	}, "999999999999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)
}

// A record with a non-appliance realization has no appliance ENIs or VM, so the
// appliance subnet path must refuse it before it creates an ENI or launches a VM.
func TestSetSubnets_RetainedOVNRecordRefusesApplianceChange(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.40.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.41.0/24", "us-east-1b")

	lb := newTestLB("ovnsubnets00001", "ovn-subnets")
	lb.LoadBalancerArn = "arn:aws:elasticloadbalancing:us-east-1:" + testAccountID + ":loadbalancer/net/ovn-subnets/ovnsubnets00001"
	lb.Type = LoadBalancerTypeNetwork
	lb.Realization = "ovn"
	lb.VpcId = vid
	lb.SecurityGroups = nil
	lb.Subnets = []string{sub1}
	origZones := []AvailZoneInfo{{ZoneName: "us-east-1a", SubnetId: sub1}}
	lb.AvailZones = append([]AvailZoneInfo(nil), origZones...)
	require.NoError(t, svc.store.PutLoadBalancer(t.Context(), lb))

	_, err := svc.SetSubnets(t.Context(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: aws.String(lb.LoadBalancerArn),
		Subnets:         []*string{aws.String(sub1)},
	}, "999999999999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound)

	for _, desired := range [][]string{{sub1}, {sub1, sub2}} {
		_, err := svc.SetSubnets(t.Context(), &elbv2.SetSubnetsInput{
			LoadBalancerArn: aws.String(lb.LoadBalancerArn),
			Subnets:         aws.StringSlice(desired),
		}, testAccountID)
		assert.Error(t, err, "subnets %v", desired)
		code, _ := awserrors.ResolveErrorCode(err)
		assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code, "subnets %v", desired)
	}

	svc.WaitLaunches()
	assert.Zero(t, countManagedENIs(t, vpcSvc), "no appliance ENI may be created")
	mock.mu.Lock()
	assert.Empty(t, mock.launchCalls, "no appliance VM may be launched")
	assert.Empty(t, mock.terminateCalls, "no appliance VM may be terminated")
	mock.mu.Unlock()

	got, err := svc.store.GetLoadBalancer(t.Context(), lb.LoadBalancerID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "ovn", got.Realization)
	assert.Equal(t, []string{sub1}, got.Subnets)
	assert.Equal(t, origZones, got.AvailZones)
	assert.Empty(t, got.ENIs)

	health, err := svc.store.GetLBHealth(t.Context(), lb.LoadBalancerID)
	require.NoError(t, err)
	assert.Nil(t, health, "a refused change may not write a health record")
}

func subnetIDsOfLB(lb *elbv2.LoadBalancer) []string {
	out := make([]string, 0, len(lb.AvailabilityZones))
	for _, az := range lb.AvailabilityZones {
		out = append(out, aws.StringValue(az.SubnetId))
	}
	return out
}

func TestCreateLoadBalancer_IpAddressTypeIPv4Only(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name: aws.String("ipt-create-v4"), IpAddressType: aws.String("ipv4"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "ipv4", aws.StringValue(out.LoadBalancers[0].IpAddressType))

	for _, ipType := range []string{"dualstack", "dualstack-without-public-ipv4"} {
		_, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
			Name: aws.String("ipt-create-ds"), IpAddressType: aws.String(ipType),
		}, testAccountID)
		assert.EqualError(t, err, awserrors.ErrorELBv2InvalidConfigurationRequest, ipType)
	}
}

func TestCreateLoadBalancer_CustomerOwnedIpv4PoolRefused(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)

	_, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name: aws.String("coip-lb"), CustomerOwnedIpv4Pool: aws.String("ipv4pool-coip-abc123"),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorELBv2InvalidConfigurationRequest)
}

func TestSetSubnets_RelaunchRefreshesRecoveryIndex(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	vid := vpcID(t, vpcSvc)
	sub1 := getTestSubnetID(t, vpcSvc, vid, "10.0.40.0/24", "us-east-1a")
	sub2 := getTestSubnetID(t, vpcSvc, vid, "10.0.41.0/24", "us-east-1b")
	mock.launchResult = &SystemInstanceOutput{InstanceID: "i-lb-old", PrivateIP: "10.0.40.5"}

	out, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:    aws.String("recovery-index-lb"),
		Subnets: []*string{aws.String(sub1)},
	}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()

	// A second daemon on the same JetStream, as when SetSubnets lands on another node.
	mk, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	other, err := NewELBv2ServiceImplWithNATS(svc.config, svc.nc, mk)
	require.NoError(t, err)
	other.VPCService = vpcSvc

	// Populate both recovery indexes with the original VM.
	for _, s := range []*ELBv2ServiceImpl{svc, other} {
		_, err = s.RebuildSystemInstanceInput(RecoveryContext{InstanceID: "i-lb-old", InstanceType: "sys.micro"})
		require.NoError(t, err)
	}

	mock.launchResult = &SystemInstanceOutput{InstanceID: "i-lb-new", PrivateIP: "10.0.40.6"}
	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{
		LoadBalancerArn: out.LoadBalancers[0].LoadBalancerArn,
		Subnets:         []*string{aws.String(sub1), aws.String(sub2)},
	}, testAccountID)
	require.NoError(t, err)

	rebuilt, err := svc.RebuildSystemInstanceInput(RecoveryContext{InstanceID: "i-lb-new", InstanceType: "sys.micro"})
	require.NoError(t, err)
	assert.Len(t, rebuilt.ExtraENIs, 1, "recovery must rebuild from the reshaped LB")
	_, err = other.RebuildSystemInstanceInput(RecoveryContext{InstanceID: "i-lb-new", InstanceType: "sys.micro"})
	require.NoError(t, err, "another node's stale index must reload on a miss")

	_, err = svc.RebuildSystemInstanceInput(RecoveryContext{InstanceID: "i-lb-old", InstanceType: "sys.micro"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no LB record references instance i-lb-old")
}

// unappliedReplicaKV answers every Get of a key under prefix as absent, as a
// replica that has not applied the key's create would. failWritesAfter > 0
// fails each write to such a key after that many have committed.
type unappliedReplicaKV struct {
	jetstream.KeyValue

	prefix          string
	failWritesAfter int

	mu     sync.Mutex
	writes int
}

func (k *unappliedReplicaKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if strings.HasPrefix(key, k.prefix) {
		return nil, jetstream.ErrKeyNotFound
	}
	return k.KeyValue.Get(ctx, key)
}

func (k *unappliedReplicaKV) write(key string) error {
	if !strings.HasPrefix(key, k.prefix) || k.failWritesAfter == 0 {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.writes >= k.failWritesAfter {
		return errors.New("nats: timeout")
	}
	k.writes++
	return nil
}

func (k *unappliedReplicaKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	if err := k.write(key); err != nil {
		return 0, err
	}
	return k.KeyValue.Put(ctx, key, value)
}

func (k *unappliedReplicaKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	if err := k.write(key); err != nil {
		return 0, err
	}
	return k.KeyValue.Update(ctx, key, value, last)
}

func TestCreateLoadBalancerSync_ReplicaWithoutTheCreateStillRecordsTheLaunch(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	mock.launchResult.PublicIP = "203.0.113.11"
	sub := getTestSubnetID(t, vpcSvc, vpcID(t, vpcSvc), "10.0.33.0/24", "us-east-1a")
	leader := svc.store.kv
	svc.store.kv = &unappliedReplicaKV{KeyValue: leader, prefix: KeyPrefixLB}

	out, err := svc.CreateLoadBalancerSync(nlbSyncInput("unapplied-lb", sub), testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	assert.Equal(t, "203.0.113.11", frontendPublicIP(out.LoadBalancers[0]))
	assert.Empty(t, mock.terminateCalls, "a recorded launch keeps its VM")

	svc.store.kv = leader
	got, err := svc.store.GetLoadBalancerByArn(t.Context(), aws.StringValue(out.LoadBalancers[0].LoadBalancerArn))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "i-lb", got.InstanceID)
	assert.Equal(t, "203.0.113.11", got.AvailZones[0].PublicIP)
}

// A launch whose result cannot be recorded leaves no record naming its VM, so
// the unwind terminates that VM and no other. Verifies: ADR-0003:S7.
func TestS7_DataPlaneLaunchWhoseRecordWriteFailsTerminatesOnlyItsOwnVM(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	sub := getTestSubnetID(t, vpcSvc, vpcID(t, vpcSvc), "10.0.34.0/24", "us-east-1a")
	other := testLBRecord("other0000000000", StateActive, time.Now().UTC(), time.Time{})
	other.InstanceID = "i-other"
	require.NoError(t, svc.store.PutLoadBalancer(t.Context(), other))
	svc.store.kv = &unappliedReplicaKV{KeyValue: svc.store.kv, prefix: KeyPrefixLB, failWritesAfter: 1}

	_, err := svc.CreateLoadBalancerSync(nlbSyncInput("unrecorded-lb", sub), testAccountID)
	require.Error(t, err)
	require.Len(t, mock.launchCalls, 1)
	assert.Equal(t, []string{"i-lb"}, mock.terminateCalls,
		"ADR-0003:S7: the unwind terminates only the VM this launch started, which no record names")
}

func TestCreateListener_ReplicaWithoutTheTargetGroupStillFindsIt(t *testing.T) {
	t.Parallel()
	svc, vpcSvc := setupTestServiceWithVPC(t)
	subnetID, _ := firstSubnet(t, vpcSvc)
	lb := createNLB(t, svc, "nlb-fresh-tg", "internal", subnetID)
	tg, err := svc.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name:     aws.String("tg-fresh"),
		Protocol: aws.String(elbv2.ProtocolEnumTcp),
		Port:     aws.Int64(6443),
	}, testAccountID)
	require.NoError(t, err)
	svc.store.kv = &unappliedReplicaKV{KeyValue: svc.store.kv, prefix: KeyPrefixTG}

	out, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn,
		Protocol:        aws.String(elbv2.ProtocolEnumTcp),
		Port:            aws.Int64(6443),
		DefaultActions:  []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tg.TargetGroups[0].TargetGroupArn}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Listeners, 1)
}
