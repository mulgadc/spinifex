package elbv2

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ovnCreateEnv is a service with the OVN realization on and a VM launcher that
// records every call.
type ovnCreateEnv struct {
	svc      *ELBv2ServiceImpl
	vpcSvc   *ec2vpc.VPCServiceImpl
	launcher *mockSystemInstanceLauncher
	subnetA  string
	vpcID    string
}

func newOVNCreateEnv(t *testing.T) *ovnCreateEnv {
	t.Helper()
	svc, vpcSvc, mock := setupSubnetTestService(t)
	svc.nlbRealization = RealizationOVN
	subnetA, vpcID := firstSubnet(t, vpcSvc)
	return &ovnCreateEnv{svc: svc, vpcSvc: vpcSvc, launcher: mock, subnetA: subnetA, vpcID: vpcID}
}

func (e *ovnCreateEnv) subnet(t *testing.T, cidr, az string) string {
	t.Helper()
	return getTestSubnetID(t, e.vpcSvc, e.vpcID, cidr, az)
}

func ovnInput(name string, subnets ...string) *elbv2.CreateLoadBalancerInput {
	return &elbv2.CreateLoadBalancerInput{
		Name:    aws.String(name),
		Type:    aws.String("network"),
		Scheme:  aws.String("internal"),
		Subnets: aws.StringSlice(subnets),
	}
}

func ovnMappingInput(name string, mappings ...*elbv2.SubnetMapping) *elbv2.CreateLoadBalancerInput {
	in := ovnInput(name)
	in.SubnetMappings = mappings
	return in
}

func (e *ovnCreateEnv) create(t *testing.T, in *elbv2.CreateLoadBalancerInput) *elbv2.LoadBalancer {
	t.Helper()
	out, err := e.svc.CreateLoadBalancer(context.Background(), in, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	return out.LoadBalancers[0]
}

func (e *ovnCreateEnv) record(t *testing.T, lb *elbv2.LoadBalancer) *LoadBalancerRecord {
	t.Helper()
	rec, err := e.svc.store.GetLoadBalancerByArn(t.Context(), aws.StringValue(lb.LoadBalancerArn))
	require.NoError(t, err)
	require.NotNil(t, rec)
	return rec
}

func awsErrCode(t *testing.T, err error) (code string, status int) {
	t.Helper()
	require.Error(t, err)
	code = awserrors.ValidErrorCodeFromError(err)
	return code, awserrors.LookupErrorMessage("elasticloadbalancing", code).HTTPCode
}

// fillSubnet takes every address that a /28 subnet can give a load balancer.
func (e *ovnCreateEnv) fillSubnet(t *testing.T, subnetID, cidr string) {
	t.Helper()
	for i := range 11 {
		_, err := e.vpcSvc.ReserveVIP(context.Background(), subnetID, cidr, "fill/"+strconv.Itoa(i))
		require.NoError(t, err)
	}
	_, err := e.vpcSvc.ReserveVIP(context.Background(), subnetID, cidr, "fill/overflow")
	require.ErrorIs(t, err, ec2vpc.ErrSubnetExhausted)
}

func TestCreateLoadBalancer_OVNLaunchesNoVMAndCreatesNoENI(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)

	lb := e.create(t, ovnInput("ovn-nlb", e.subnetA))
	e.svc.WaitLaunches()

	rec := e.record(t, lb)
	assert.Equal(t, RealizationOVN, rec.Realization)
	assert.Equal(t, StateProvisioning, rec.State)
	assert.Equal(t, e.vpcID, rec.VpcId)
	assert.Empty(t, rec.ENIs)
	assert.Empty(t, rec.NLBManagedSGID)
	require.Len(t, rec.AvailZones, 1)
	assert.Equal(t, "us-east-1a", rec.AvailZones[0].ZoneName)
	assert.Empty(t, e.launcher.launchCalls, "an OVN load balancer launches no system VM")
	assert.Equal(t, 0, countManagedENIs(t, e.vpcSvc))
	assert.Equal(t, StateProvisioning, aws.StringValue(lb.State.Code))
}

func TestCreateLoadBalancer_SettingOffKeepsTheVMPath(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	e.svc.nlbRealization = ""

	lb := e.create(t, ovnInput("vm-nlb", e.subnetA))
	e.svc.WaitLaunches()

	rec := e.record(t, lb)
	assert.Empty(t, rec.Realization)
	assert.Len(t, e.launcher.launchCalls, 1)
	assert.Len(t, rec.ENIs, 1)
}

func TestCreateLoadBalancer_EKSCreateStaysOnTheVMPathWithTheSettingOn(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)

	out, err := e.svc.CreateLoadBalancerSync(nlbSyncInput("eks-nlb", e.subnetA), testAccountID)
	require.NoError(t, err)
	rec := e.record(t, out.LoadBalancers[0])
	assert.Empty(t, rec.Realization)
	assert.Len(t, e.launcher.launchCalls, 1)
	assert.Len(t, rec.ENIs, 1)

	out, err = e.svc.CreateClusterNLBSync(nlbSyncInput("eks-cluster-nlb", e.subnetA), testAccountID, nil)
	require.NoError(t, err)
	assert.Empty(t, e.record(t, out.LoadBalancers[0]).Realization)
	assert.Len(t, e.launcher.launchCalls, 2)
}

// The OVN realization serves only internal NLBs so far. An internet-facing one,
// named or by the default scheme, stays on the VM path with the setting on.
func TestCreateLoadBalancer_InternetFacingNLBStaysOnTheVMPath(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)

	named := ovnInput("vm-public-nlb", e.subnetA)
	named.Scheme = aws.String("internet-facing")
	byDefault := ovnInput("vm-default-nlb", e.subnetA)
	byDefault.Scheme = nil
	for i, in := range []*elbv2.CreateLoadBalancerInput{named, byDefault} {
		lb := e.create(t, in)
		e.svc.WaitLaunches()
		rec := e.record(t, lb)
		assert.Equal(t, SchemeInternetFacing, rec.Scheme, aws.StringValue(in.Name))
		assert.Empty(t, rec.Realization, aws.StringValue(in.Name))
		assert.Len(t, e.launcher.launchCalls, i+1)
	}
}

func TestCreateLoadBalancer_OVNApplicationBalancerStaysOnTheVMPath(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)

	lb := e.create(t, &elbv2.CreateLoadBalancerInput{Name: aws.String("alb"), Subnets: aws.StringSlice([]string{e.subnetA})})
	e.svc.WaitLaunches()
	assert.Empty(t, e.record(t, lb).Realization)
	assert.Len(t, e.launcher.launchCalls, 1)
}

func TestNewELBv2ServiceImpl_ReadsTheNLBRealizationSetting(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{"": "", "ovn": RealizationOVN, "vm": ""} {
		_, nc, _ := testutil.StartTestJetStream(t)
		key, err := iamdomain.GenerateMasterKey()
		require.NoError(t, err)
		svc, err := NewELBv2ServiceImplWithNATS(&config.Config{ELBv2: config.ELBv2Config{NLBRealization: value}}, nc, key)
		require.NoError(t, err)
		assert.Equal(t, want, svc.nlbRealization, "setting %q", value)
	}
}

func TestCreateLoadBalancer_OVNClaimsTheRequestedAddress(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()

	lb := e.create(t, ovnMappingInput("want-ip", &elbv2.SubnetMapping{
		SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.0.1.50"),
	}))
	rec := e.record(t, lb)
	assert.Equal(t, map[string]string{e.subnetA: "10.0.1.50"}, rec.RequestedAddresses)

	held, err := e.vpcSvc.ReserveVIPAt(ctx, e.subnetA, "10.0.1.0/24", nlbVIPToken(rec.LoadBalancerID, e.subnetA), "10.0.1.50")
	require.NoError(t, err)
	assert.Equal(t, "10.0.1.50", held, "the mapping holds the address it asked for")

	_, err = e.svc.CreateLoadBalancer(ctx, ovnMappingInput("same-ip", &elbv2.SubnetMapping{
		SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.0.1.50"),
	}), testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
}

// Two subnets in one Availability Zone are refused before any record is stored.
func TestCreateLoadBalancer_OVNRefusesTwoSubnetsInOneZone(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	sn, err := e.vpcSvc.GetSubnet(testAccountID, e.subnetA)
	require.NoError(t, err)
	other := e.subnet(t, "10.0.9.0/24", sn.AvailabilityZone)

	_, err = e.svc.CreateLoadBalancer(ctx, ovnInput("ovn-one-zone", e.subnetA, other), testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
	all, err := e.svc.store.ListLoadBalancers(ctx)
	require.NoError(t, err)
	assert.Empty(t, all)
}

func TestCreateLoadBalancer_OVNAddressErrors(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	tiny := e.subnet(t, "10.0.9.0/28", "us-east-1a")
	e.fillSubnet(t, tiny, "10.0.9.0/28")

	for name, tc := range map[string]struct {
		in   *elbv2.CreateLoadBalancerInput
		code string
	}{
		"outside the subnet": {ovnMappingInput("e-outside", &elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.7.7.7")}), awserrors.ErrorELBv2InvalidConfigurationRequest},
		"gateway address":    {ovnMappingInput("e-gateway", &elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.0.1.1")}), awserrors.ErrorELBv2InvalidConfigurationRequest},
		"not an address":     {ovnMappingInput("e-bad", &elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("ten")}), awserrors.ErrorELBv2InvalidConfigurationRequest},
		"subnet is full":     {ovnInput("e-full", tiny), awserrors.ErrorInvalidSubnet},
	} {
		_, err := e.svc.CreateLoadBalancer(ctx, tc.in, testAccountID)
		code, status := awsErrCode(t, err)
		assert.Equal(t, tc.code, code, name)
		assert.Equal(t, 400, status, name)
	}

	_, err := e.vpcSvc.ReserveVIPAt(ctx, e.subnetA, "10.0.1.0/24", "other/owner", "10.0.1.60")
	require.NoError(t, err)
	_, err = e.svc.CreateLoadBalancer(ctx, ovnMappingInput("e-used", &elbv2.SubnetMapping{
		SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.0.1.60"),
	}), testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
	assert.Contains(t, err.Error(), "already in use")

	_, err = e.svc.CreateLoadBalancer(ctx, ovnInput("e-nosubnet", "subnet-nope"), testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2SubnetNotFound, code)
}

func TestCreateLoadBalancer_OVNPartialReserveLeavesNothingVisibleAndFreesTheName(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	tiny := e.subnet(t, "10.0.9.0/28", "us-east-1b")
	e.fillSubnet(t, tiny, "10.0.9.0/28")

	_, err := e.svc.CreateLoadBalancer(ctx, ovnInput("retry-me", e.subnetA, tiny), testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorInvalidSubnet, code)

	all, err := e.svc.store.ListLoadBalancers(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1, "the failed create leaves a record for the cleanup")
	failed := all[0]
	assert.Equal(t, StateDeleting, failed.State)
	assert.Equal(t, RealizationOVN, failed.Realization)

	desc, err := e.svc.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, desc.LoadBalancers)
	_, err = e.svc.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{Names: aws.StringSlice([]string{"retry-me"})}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2LoadBalancerNotFound, code)
	_, err = e.svc.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{LoadBalancerArns: aws.StringSlice([]string{failed.LoadBalancerArn})}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2LoadBalancerNotFound, code)

	held, err := e.vpcSvc.ReserveVIP(ctx, e.subnetA, "10.0.1.0/24", nlbVIPToken(failed.LoadBalancerID, e.subnetA))
	require.NoError(t, err)
	assert.NotEmpty(t, held, "the address of the first mapping stays under its token for the cleanup")

	lb := e.create(t, ovnInput("retry-me", e.subnetA))
	assert.NotEqual(t, failed.LoadBalancerArn, aws.StringValue(lb.LoadBalancerArn))
	desc, err = e.svc.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, desc.LoadBalancers, 1)
}

func TestCreateLoadBalancer_OVNDeletingLoadBalancerIsNotReservedAgain(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	lb := e.create(t, ovnInput("pass-skip", e.subnetA))
	rec := e.record(t, lb)
	_, err := e.svc.store.UpdateLoadBalancer(t.Context(), rec.LoadBalancerID, func(r *LoadBalancerRecord) (bool, error) {
		r.State = StateDeleting
		return true, nil
	})
	require.NoError(t, err)

	reserver := &fakeVIPs{}
	subnets := &fakeSubnets{subnets: []*ec2vpc.SubnetRecord{{SubnetId: e.subnetA, VpcId: e.vpcID, CidrBlock: "10.0.1.0/24", AvailabilityZone: "us-east-1a"}}}
	rc := &nlbIntentReconciler{svc: e.svc, subnets: subnets, vips: reserver, confirm: func(context.Context) error { return nil }}
	rc.pass(t.Context())
	assert.Empty(t, reserver.calls, "a deleting load balancer reserves nothing")
	in, err := e.svc.store.intentGet(t.Context(), rec.LoadBalancerID)
	require.NoError(t, err)
	stored, err := networkv1.DecodeNLBIntent(in.Value())
	require.NoError(t, err)
	assert.True(t, stored.Deleting, "the pass stores a deleting intent so vpcd can prove absence")
}

func TestCreateLoadBalancer_OVNRepeatCreateReturnsTheSameLoadBalancer(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	mapping := &elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.0.1.70")}

	first := e.create(t, ovnMappingInput("again", mapping))
	second := e.create(t, ovnMappingInput("again", mapping))
	assert.Equal(t, aws.StringValue(first.LoadBalancerArn), aws.StringValue(second.LoadBalancerArn))

	all, err := e.svc.store.ListLoadBalancers(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 1)

	_, err = e.svc.CreateLoadBalancer(ctx, ovnMappingInput("again", &elbv2.SubnetMapping{
		SubnetId: aws.String(e.subnetA), PrivateIPv4Address: aws.String("10.0.1.71"),
	}), testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2DuplicateLoadBalancer, code)
}

func TestCreateLoadBalancer_OVNNeedsTheVPCService(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	svc.nlbRealization = RealizationOVN
	_, err := svc.CreateLoadBalancer(context.Background(), ovnInput("no-vpc", "subnet-a"), testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, code)
	all, listErr := svc.store.ListLoadBalancers(t.Context())
	require.NoError(t, listErr)
	assert.Empty(t, all)
}

func TestCreateLoadBalancer_OVNReserveFailureOfAnUnmappedCauseIsInternal(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	e.svc.nlbVIPs = failingVIPs{err: errors.New("ipam down")}

	_, err := e.svc.CreateLoadBalancer(context.Background(), ovnInput("flaky", e.subnetA), testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, code)
	assert.Equal(t, 500, status)
	all, listErr := e.svc.store.ListLoadBalancers(t.Context())
	require.NoError(t, listErr)
	require.Len(t, all, 1)
	assert.Equal(t, StateDeleting, all[0].State)
}

// failingVIPs fails every reservation.
type failingVIPs struct {
	err error
}

func (f failingVIPs) ReserveVIP(context.Context, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) ReserveVIPAt(context.Context, string, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) LookupVIP(context.Context, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) ReleaseVIP(context.Context, string, string, string) error {
	return f.err
}

func (f failingVIPs) ReserveHealthSource(context.Context, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) LookupHealthSource(context.Context, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) ReleaseHealthSource(context.Context, string, string, string) error {
	return f.err
}

func (f failingVIPs) ReserveProbeSource(context.Context, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) LookupProbeSource(context.Context, string, string, string) (string, error) {
	return "", f.err
}

func (f failingVIPs) ReleaseProbeSource(context.Context, string, string, string) error {
	return f.err
}

var _ nlbVIPAllocator = failingVIPs{}

// Operations on an OVN load balancer only change records and never touch a VM.
func TestOVNLoadBalancerOperationsNeverCallTheVMFleet(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	lb := e.create(t, ovnInput("ovn-ops", e.subnetA))
	rec := e.record(t, lb)

	createTCPListener(t, e.svc, lb.LoadBalancerArn, 443)
	_, err := e.svc.ModifyLoadBalancerAttributes(ctx, &elbv2.ModifyLoadBalancerAttributesInput{
		LoadBalancerArn: lb.LoadBalancerArn,
		Attributes:      []*elbv2.LoadBalancerAttribute{{Key: aws.String(AttrCrossZone), Value: aws.String("true")}},
	}, testAccountID)
	require.NoError(t, err)

	_, err = e.svc.LBAgentHeartbeat(ctx, &LBAgentHeartbeatInput{LBID: aws.String(rec.LoadBalancerID)}, testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2LoadBalancerNotFound, code, "an OVN load balancer has no agent to activate it")
	_, err = e.svc.GetLBConfig(ctx, &GetLBConfigInput{LBID: aws.String(rec.LoadBalancerID)}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2LoadBalancerNotFound, code)

	stored := e.record(t, lb)
	assert.Empty(t, stored.ConfigText)
	assert.Empty(t, stored.ConfigHash)
	assert.Equal(t, StateProvisioning, stored.State)
	assert.Empty(t, e.launcher.launchCalls)
	assert.Empty(t, e.launcher.terminateCalls)
	assert.Empty(t, e.launcher.rebootCalls)
	assert.Equal(t, 0, countManagedENIs(t, e.vpcSvc))
}

func (e *ovnCreateEnv) securityGroup(t *testing.T, name string) string {
	t.Helper()
	out, err := e.vpcSvc.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(name),
		Description: aws.String(name),
		VpcId:       aws.String(e.vpcID),
	}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(out.GroupId)
}

func (e *ovnCreateEnv) setGroups(lb *elbv2.LoadBalancer, groups ...string) error {
	_, err := e.svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: lb.LoadBalancerArn,
		SecurityGroups:  aws.StringSlice(groups),
	}, testAccountID)
	return err
}

// intentGroups runs the real intent pass and returns the stored groups and generation.
func (e *ovnCreateEnv) intentGroups(t *testing.T, lb *elbv2.LoadBalancer) ([]string, uint64) {
	t.Helper()
	rec := &nlbIntentReconciler{svc: e.svc, subnets: e.vpcSvc, vips: e.vpcSvc, confirm: func(context.Context) error { return nil }}
	rec.pass(context.Background())
	entry, err := e.svc.store.intentGet(context.Background(), e.record(t, lb).LoadBalancerID)
	require.NoError(t, err)
	in, err := networkv1.DecodeNLBIntent(entry.Value())
	require.NoError(t, err)
	return in.SecurityGroupIDs, in.Generation
}

func TestSetSecurityGroups_OVNReplacesGroupsAndTheNextIntentCarriesThem(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	sgA := e.securityGroup(t, "ovn-sg-a")
	sgB := e.securityGroup(t, "ovn-sg-b")
	in := ovnInput("ovn-sg-nlb", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{sgA})
	lb := e.create(t, in)

	groups, gen := e.intentGroups(t, lb)
	assert.Equal(t, []string{sgA}, groups)

	require.NoError(t, e.setGroups(lb, sgB))
	assert.Equal(t, []string{sgB}, e.record(t, lb).SecurityGroups)
	groups, gen2 := e.intentGroups(t, lb)
	assert.Equal(t, []string{sgB}, groups)
	assert.Greater(t, gen2, gen)
	assert.Empty(t, e.launcher.launchCalls)
}

func TestSetSecurityGroups_OVNCreatedWithoutGroupsIsRefused(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	sgA := e.securityGroup(t, "ovn-sg-late")
	lb := e.create(t, ovnInput("ovn-no-sg", e.subnetA))

	err := e.setGroups(lb, sgA)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
	assert.Empty(t, e.record(t, lb).SecurityGroups)
}

func TestSetSecurityGroups_OVNMissingGroupIsInvalidSecurityGroup(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	sgA := e.securityGroup(t, "ovn-sg-keep")
	in := ovnInput("ovn-sg-missing", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{sgA})
	lb := e.create(t, in)

	for _, bad := range []string{"sg-0123456789abcdef0", "not-a-group"} {
		err := e.setGroups(lb, sgA, bad)
		code, status := awsErrCode(t, err)
		assert.Equal(t, awserrors.ErrorELBv2InvalidSecurityGroup, code, bad)
		assert.Equal(t, 400, status)
		assert.NotContains(t, err.Error(), "InvalidGroup", "the EC2 error does not reach the caller")
		assert.Equal(t, []string{sgA}, e.record(t, lb).SecurityGroups, "stored groups stay as they were")
	}
}

func TestSetSecurityGroups_OVNGroupOfAnotherVPCIsInvalidSecurityGroup(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	sgA := e.securityGroup(t, "ovn-sg-home")
	other, err := e.vpcSvc.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.77.0.0/16")}, testAccountID)
	require.NoError(t, err)
	foreign, err := e.vpcSvc.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
		GroupName: aws.String("foreign"), Description: aws.String("foreign"), VpcId: other.Vpc.VpcId,
	}, testAccountID)
	require.NoError(t, err)
	in := ovnInput("ovn-sg-vpc", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{sgA})
	lb := e.create(t, in)

	err = e.setGroups(lb, aws.StringValue(foreign.GroupId))
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidSecurityGroup, code)
	assert.Equal(t, []string{sgA}, e.record(t, lb).SecurityGroups)
}

// The group check reads each named group by key; it never lists the groups of
// the account.
func TestSetSecurityGroups_OVNReadsOnlyTheNamedGroups(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	sgA := e.securityGroup(t, "ovn-sg-scan-a")
	for _, name := range []string{"ovn-sg-scan-b", "ovn-sg-scan-c", "ovn-sg-scan-d"} {
		e.securityGroup(t, name)
	}
	in := ovnInput("ovn-sg-scan", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{sgA})
	lb := e.create(t, in)
	sgB := e.securityGroup(t, "ovn-sg-scan-new")

	nc := e.svc.store.js.Conn()
	sub, err := nc.SubscribeSync("$JS.API.>")
	require.NoError(t, err)
	require.NoError(t, e.setGroups(lb, sgB))
	require.NoError(t, nc.Flush())
	n, _, err := sub.Pending()
	require.NoError(t, err)
	stream := "KV_" + ec2vpc.KVBucketSecurityGroups
	var scans, gets int
	for range n {
		msg, err := sub.NextMsg(time.Second)
		require.NoError(t, err)
		switch {
		case strings.HasPrefix(msg.Subject, "$JS.API.CONSUMER.CREATE."+stream):
			scans++
		case strings.HasPrefix(msg.Subject, "$JS.API.DIRECT.GET."+stream), msg.Subject == "$JS.API.STREAM.MSG.GET."+stream:
			gets++
		}
	}
	require.NoError(t, sub.Unsubscribe())
	assert.Zero(t, scans, "no listing of the security groups of the account")
	assert.Equal(t, 1, gets, "one keyed read for the one named group")
	assert.Equal(t, []string{sgB}, e.record(t, lb).SecurityGroups)
}

func TestCreateLoadBalancer_OVNMissingGroupIsInvalidSecurityGroupAndStoresNothing(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	in := ovnInput("ovn-bad-sg", e.subnetA)
	in.SecurityGroups = aws.StringSlice([]string{"sg-0123456789abcdef0"})

	_, err := e.svc.CreateLoadBalancer(context.Background(), in, testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidSecurityGroup, code)
	assert.Equal(t, 400, status)

	all, err := e.svc.store.ListLoadBalancers(context.Background())
	require.NoError(t, err)
	assert.Empty(t, all)
	in.SecurityGroups = nil
	e.create(t, in)
}

func (e *ovnCreateEnv) targetGroup(t *testing.T, name, protocol, targetType string) *elbv2.TargetGroup {
	t.Helper()
	out, err := e.svc.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name:       aws.String(name),
		Protocol:   aws.String(protocol),
		Port:       aws.Int64(80),
		VpcId:      aws.String(e.vpcID),
		TargetType: aws.String(targetType),
	}, testAccountID)
	require.NoError(t, err)
	return out.TargetGroups[0]
}

func forwardToGroup(tg *elbv2.TargetGroup) []*elbv2.Action {
	return []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tg.TargetGroupArn}}
}

func (e *ovnCreateEnv) setPreservation(tg *elbv2.TargetGroup, value string) error {
	_, err := e.svc.ModifyTargetGroupAttributes(context.Background(), &elbv2.ModifyTargetGroupAttributesInput{
		TargetGroupArn: tg.TargetGroupArn,
		Attributes:     []*elbv2.TargetGroupAttribute{{Key: aws.String("preserve_client_ip.enabled"), Value: aws.String(value)}},
	}, testAccountID)
	return err
}

// Verifies: ADR-0020:S7
// An OVN network load balancer never serves a target group with client IP preservation off.
func TestADR0020S7_PreservationOffStaysOnLegacy(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	lb := e.create(t, ovnInput("ovn-preserve", e.subnetA))
	off := e.targetGroup(t, "tcp-ip-off", "TCP", "ip")
	on := e.targetGroup(t, "tcp-instance-on", "TCP", "instance")
	udp := e.targetGroup(t, "udp-ip", "UDP", "ip")

	_, err := e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Protocol: aws.String("TCP"), Port: aws.Int64(80), DefaultActions: forwardToGroup(off),
	}, testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
	assert.Contains(t, err.Error(), "client IP preservation disabled")
	listeners, err := e.svc.store.ListListeners(ctx)
	require.NoError(t, err)
	assert.Empty(t, listeners)
	_, gen := e.intentGroups(t, lb)
	assert.Equal(t, uint64(1), gen)
	entry, err := e.svc.store.intentGet(ctx, e.record(t, lb).LoadBalancerID)
	require.NoError(t, err)
	in, err := networkv1.DecodeNLBIntent(entry.Value())
	require.NoError(t, err)
	for _, m := range in.Mappings {
		assert.Empty(t, m.Listeners, "no listener row serves the refused group")
	}

	// Groups that keep the client address are served.
	okListener, err := e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Protocol: aws.String("TCP"), Port: aws.Int64(80), DefaultActions: forwardToGroup(on),
	}, testAccountID)
	require.NoError(t, err)
	_, err = e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Protocol: aws.String("UDP"), Port: aws.Int64(53), DefaultActions: forwardToGroup(udp),
	}, testAccountID)
	require.NoError(t, err)

	// ModifyListener refuses a group without preservation.
	_, err = e.svc.ModifyListener(ctx, &elbv2.ModifyListenerInput{
		ListenerArn: okListener.Listeners[0].ListenerArn, DefaultActions: forwardToGroup(off),
	}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	got, err := e.svc.store.GetListenerByArn(ctx, aws.StringValue(okListener.Listeners[0].ListenerArn))
	require.NoError(t, err)
	assert.Equal(t, aws.StringValue(on.TargetGroupArn), got.DefaultActions[0].TargetGroupArn)

	// ModifyTargetGroupAttributes refuses to turn it off on a group in use.
	err = e.setPreservation(on, "false")
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	stored, err := e.svc.store.GetTargetGroupByArn(ctx, aws.StringValue(on.TargetGroupArn))
	require.NoError(t, err)
	assert.NotEqual(t, "false", stored.Attributes["preserve_client_ip.enabled"])

	// A group that no OVN listener uses can still change, and turning it on is allowed.
	require.NoError(t, e.setPreservation(off, "false"))
	require.NoError(t, e.setPreservation(off, "true"))
}

// An OVN network load balancer refuses a TLS listener, which it cannot serve
// yet; a network load balancer on the VM realization keeps TLS.
func TestOVNNetworkLoadBalancerRefusesTLSListener(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	lb := e.create(t, ovnInput("ovn-tls", e.subnetA))
	tg := e.targetGroup(t, "ovn-tls-tg", "TCP", "instance")
	tls := func(lbArn *string) *elbv2.CreateListenerInput {
		return &elbv2.CreateListenerInput{
			LoadBalancerArn: lbArn, Protocol: aws.String("TLS"), Port: aws.Int64(443),
			Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}}, DefaultActions: forwardToGroup(tg),
		}
	}

	_, err := e.svc.CreateListener(ctx, tls(lb.LoadBalancerArn), testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
	listeners, err := e.svc.store.ListListeners(ctx)
	require.NoError(t, err)
	assert.Empty(t, listeners, "the refused listener is not stored")

	tcp, err := e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Protocol: aws.String("TCP"), Port: aws.Int64(443), DefaultActions: forwardToGroup(tg),
	}, testAccountID)
	require.NoError(t, err)
	_, err = e.svc.ModifyListener(ctx, &elbv2.ModifyListenerInput{
		ListenerArn: tcp.Listeners[0].ListenerArn, Protocol: aws.String("TLS"),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
	}, testAccountID)
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	got, err := e.svc.store.GetListenerByArn(ctx, aws.StringValue(tcp.Listeners[0].ListenerArn))
	require.NoError(t, err)
	assert.Equal(t, ProtocolTCP, got.Protocol)

	svc := setupTestService(t)
	vm, err := svc.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{Name: aws.String("vm-tls"), Type: aws.String("network")}, testAccountID)
	require.NoError(t, err)
	vmTG, err := svc.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{Name: aws.String("vm-tls-tg"), Protocol: aws.String("TCP"), Port: aws.Int64(443)}, testAccountID)
	require.NoError(t, err)
	in := tls(vm.LoadBalancers[0].LoadBalancerArn)
	in.DefaultActions = forwardToGroup(vmTG.TargetGroups[0])
	out, err := svc.CreateListener(ctx, in, testAccountID)
	require.NoError(t, err, "the VM realization keeps TLS")
	assert.Equal(t, "TLS", aws.StringValue(out.Listeners[0].Protocol))
}

// CreateListener checks a group named only in ForwardConfig as it checks the
// flat TargetGroupArn: another account's group is not found, and a group
// without preservation is refused.
func TestCreateListenerChecksTheForwardConfigGroup(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	ctx := context.Background()
	lb := e.create(t, ovnInput("ovn-fwdcfg", e.subnetA))
	foreign := e.targetGroup(t, "tcp-foreign", "TCP", "instance")
	_, err := e.svc.store.UpdateTargetGroupByArn(ctx, aws.StringValue(foreign.TargetGroupArn), func(tg *TargetGroupRecord) (bool, error) {
		tg.AccountID = "000000000999"
		return true, nil
	})
	require.NoError(t, err)
	off := e.targetGroup(t, "tcp-ip-off-fwd", "TCP", "ip")
	viaConfig := func(tg *elbv2.TargetGroup) []*elbv2.Action {
		return []*elbv2.Action{{Type: aws.String("forward"), ForwardConfig: &elbv2.ForwardActionConfig{
			TargetGroups: []*elbv2.TargetGroupTuple{{TargetGroupArn: tg.TargetGroupArn}},
		}}}
	}

	for _, c := range []struct {
		tg   *elbv2.TargetGroup
		code string
	}{
		{foreign, awserrors.ErrorELBv2TargetGroupNotFound},
		{off, awserrors.ErrorELBv2InvalidConfigurationRequest},
	} {
		_, err := e.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
			LoadBalancerArn: lb.LoadBalancerArn, Protocol: aws.String("TCP"), Port: aws.Int64(80), DefaultActions: viaConfig(c.tg),
		}, testAccountID)
		code, _ := awsErrCode(t, err)
		assert.Equal(t, c.code, code, aws.StringValue(c.tg.TargetGroupName))
	}
	listeners, err := e.svc.store.ListListeners(ctx)
	require.NoError(t, err)
	assert.Empty(t, listeners)
}

func TestPreservationOffIsServedByTheVMRealization(t *testing.T) {
	t.Parallel()
	e := newOVNCreateEnv(t)
	e.svc.nlbRealization = ""
	lb := e.create(t, ovnInput("vm-preserve", e.subnetA))
	off := e.targetGroup(t, "vm-tcp-ip-off", "TCP", "ip")
	_, err := e.svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Protocol: aws.String("TCP"), Port: aws.Int64(80), DefaultActions: forwardToGroup(off),
	}, testAccountID)
	require.NoError(t, err)
}
