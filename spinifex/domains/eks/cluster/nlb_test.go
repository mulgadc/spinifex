package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeNLBProvisioner struct {
	createLBCalls          []*elbv2.CreateLoadBalancerInput
	createLBSyncCalls      []*elbv2.CreateLoadBalancerInput
	createClusterNLBExtras [][]systeminstance.ExtraENIInput
	describeLBCalls        []*elbv2.DescribeLoadBalancersInput
	deleteLBCalls          []*elbv2.DeleteLoadBalancerInput
	createTGCalls          []*elbv2.CreateTargetGroupInput
	describeTGCalls        []*elbv2.DescribeTargetGroupsInput
	deleteTGCalls          []*elbv2.DeleteTargetGroupInput
	createListenerCalls    []*elbv2.CreateListenerInput
	describeListeners      []*elbv2.DescribeListenersInput
	registerCalls          []*elbv2.RegisterTargetsInput
	deregisterCalls        []*elbv2.DeregisterTargetsInput
	setIngressCalls        []setIngressCIDRsCall

	// frontendIP is the address CreateLoadBalancerSync stamps onto the launched
	// LB's AZ addresses (both public + private slots, so frontendIPFromLB resolves
	// it for either scheme). Empty models a box with no external IP pool.
	frontendIP string

	lbByName       map[string]*elbv2.LoadBalancer
	tgByName       map[string]*elbv2.TargetGroup
	listenerByPort map[string]map[int64]*elbv2.Listener // lbArn → port → listener
	tagsByArn      map[string][]*elbv2.Tag              // lb arn → tags (LBC ownership reap)

	describeTagsCalls []*elbv2.DescribeTagsInput

	// describeLBHook, when set, runs at the start of DescribeLoadBalancers.
	describeLBHook  func(ctx context.Context)
	describeTagsErr error

	createLBOut       *elbv2.CreateLoadBalancerOutput
	createTGOut       *elbv2.CreateTargetGroupOutput
	createLBErr       error
	createTGErr       error
	createListenerErr error
	deleteLBErr       error
	deleteTGErr       error
	registerErr       error
	deregisterErr     error
	setIngressErr     error
}

type setIngressCIDRsCall struct {
	lbArn string
	cidrs []string
}

var _ nlbProvisioner = (*fakeNLBProvisioner)(nil)

func newFakeNLBProvisioner() *fakeNLBProvisioner {
	return &fakeNLBProvisioner{
		frontendIP:     "10.0.0.10",
		lbByName:       map[string]*elbv2.LoadBalancer{},
		tgByName:       map[string]*elbv2.TargetGroup{},
		listenerByPort: map[string]map[int64]*elbv2.Listener{},
		tagsByArn:      map[string][]*elbv2.Tag{},
	}
}

// CreateLoadBalancerSync models the synchronous path: it creates the LB (sharing
// CreateLoadBalancer's recording + storage) and stamps the launched front-end
// address onto the returned + stored LB, as a real sync launch would.
func (f *fakeNLBProvisioner) CreateLoadBalancerSync(input *elbv2.CreateLoadBalancerInput, accountID string) (*elbv2.CreateLoadBalancerOutput, error) {
	f.createLBSyncCalls = append(f.createLBSyncCalls, input)
	out, err := f.CreateLoadBalancer(context.Background(), input, accountID)
	if err != nil || out == nil || len(out.LoadBalancers) == 0 {
		return out, err
	}
	lb := out.LoadBalancers[0]
	if f.frontendIP != "" && len(lb.AvailabilityZones) == 0 {
		lb.AvailabilityZones = []*elbv2.AvailabilityZone{{
			LoadBalancerAddresses: []*elbv2.LoadBalancerAddress{{
				IpAddress:          aws.String(f.frontendIP),
				PrivateIPv4Address: aws.String(f.frontendIP),
			}},
		}}
	}
	return out, nil
}

// CreateClusterNLBSync records the cross-account ENIs and delegates to the sync
// path so existing front-end-IP assertions still hold.
func (f *fakeNLBProvisioner) CreateClusterNLBSync(input *elbv2.CreateLoadBalancerInput, accountID string, crossAccountENIs []systeminstance.ExtraENIInput) (*elbv2.CreateLoadBalancerOutput, error) {
	f.createClusterNLBExtras = append(f.createClusterNLBExtras, crossAccountENIs)
	return f.CreateLoadBalancerSync(input, accountID)
}

func (f *fakeNLBProvisioner) CreateLoadBalancer(_ context.Context, input *elbv2.CreateLoadBalancerInput, _ string) (*elbv2.CreateLoadBalancerOutput, error) {
	f.createLBCalls = append(f.createLBCalls, input)
	if f.createLBErr != nil {
		return nil, f.createLBErr
	}
	out := f.createLBOut
	if out == nil {
		// Build per call so distinct names get distinct LBs.
		name := aws.StringValue(input.Name)
		arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/net/" + name + "/lb-001"
		dns := name + "-lb-001.us-east-1.elb.spinifex.local"
		out = &elbv2.CreateLoadBalancerOutput{
			LoadBalancers: []*elbv2.LoadBalancer{{
				LoadBalancerArn:  aws.String(arn),
				LoadBalancerName: aws.String(name),
				DNSName:          aws.String(dns),
				Type:             aws.String(elbv2.LoadBalancerTypeEnumNetwork),
				Scheme:           aws.String(elbv2.LoadBalancerSchemeEnumInternal),
			}},
		}
	}
	if len(out.LoadBalancers) > 0 {
		name := aws.StringValue(out.LoadBalancers[0].LoadBalancerName)
		f.lbByName[name] = out.LoadBalancers[0]
		f.tagsByArn[aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)] = input.Tags
	}
	return out, nil
}

func (f *fakeNLBProvisioner) DescribeLoadBalancers(ctx context.Context, input *elbv2.DescribeLoadBalancersInput, _ string) (*elbv2.DescribeLoadBalancersOutput, error) {
	if f.describeLBHook != nil {
		f.describeLBHook(ctx)
	}
	f.describeLBCalls = append(f.describeLBCalls, input)
	out := &elbv2.DescribeLoadBalancersOutput{}
	// No name/arn filter: list every LB (account-scoped in the real impl), as the
	// LBC ALB reap relies on to enumerate untracked load balancers.
	if len(input.Names) == 0 && len(input.LoadBalancerArns) == 0 {
		for _, lb := range f.lbByName {
			out.LoadBalancers = append(out.LoadBalancers, lb)
		}
		return out, nil
	}
	for _, n := range input.Names {
		if n == nil {
			continue
		}
		lb, ok := f.lbByName[*n]
		if !ok {
			return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
		}
		out.LoadBalancers = append(out.LoadBalancers, lb)
	}
	return out, nil
}

func (f *fakeNLBProvisioner) DescribeTags(_ context.Context, input *elbv2.DescribeTagsInput, _ string) (*elbv2.DescribeTagsOutput, error) {
	f.describeTagsCalls = append(f.describeTagsCalls, input)
	if f.describeTagsErr != nil {
		return nil, f.describeTagsErr
	}
	out := &elbv2.DescribeTagsOutput{}
	for _, arn := range input.ResourceArns {
		if arn == nil {
			continue
		}
		out.TagDescriptions = append(out.TagDescriptions, &elbv2.TagDescription{
			ResourceArn: arn,
			Tags:        f.tagsByArn[*arn],
		})
	}
	return out, nil
}

func (f *fakeNLBProvisioner) DeleteLoadBalancer(_ context.Context, input *elbv2.DeleteLoadBalancerInput, _ string) (*elbv2.DeleteLoadBalancerOutput, error) {
	f.deleteLBCalls = append(f.deleteLBCalls, input)
	if f.deleteLBErr != nil {
		return nil, f.deleteLBErr
	}
	if input.LoadBalancerArn != nil {
		for name, lb := range f.lbByName {
			if aws.StringValue(lb.LoadBalancerArn) == *input.LoadBalancerArn {
				delete(f.lbByName, name)
			}
		}
	}
	return &elbv2.DeleteLoadBalancerOutput{}, nil
}

func (f *fakeNLBProvisioner) CreateTargetGroup(_ context.Context, input *elbv2.CreateTargetGroupInput, _ string) (*elbv2.CreateTargetGroupOutput, error) {
	f.createTGCalls = append(f.createTGCalls, input)
	if f.createTGErr != nil {
		return nil, f.createTGErr
	}
	out := f.createTGOut
	if out == nil {
		// Build per-call so distinct names (cp + konn) get distinct ARNs and both
		// register for idempotent re-entry — a single cached output mis-serves both.
		name := aws.StringValue(input.Name)
		arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:targetgroup/" + name + "/tg-001"
		out = &elbv2.CreateTargetGroupOutput{
			TargetGroups: []*elbv2.TargetGroup{{
				TargetGroupArn:  aws.String(arn),
				TargetGroupName: aws.String(name),
				Protocol:        input.Protocol,
				Port:            input.Port,
				TargetType:      input.TargetType,

				HealthCheckProtocol:        input.HealthCheckProtocol,
				HealthCheckPort:            input.HealthCheckPort,
				HealthCheckPath:            input.HealthCheckPath,
				HealthCheckIntervalSeconds: input.HealthCheckIntervalSeconds,
				HealthCheckTimeoutSeconds:  input.HealthCheckTimeoutSeconds,
				HealthyThresholdCount:      input.HealthyThresholdCount,
				UnhealthyThresholdCount:    input.UnhealthyThresholdCount,
			}},
		}
	}
	if len(out.TargetGroups) > 0 {
		name := aws.StringValue(out.TargetGroups[0].TargetGroupName)
		f.tgByName[name] = out.TargetGroups[0]
		f.tagsByArn[aws.StringValue(out.TargetGroups[0].TargetGroupArn)] = input.Tags
	}
	return out, nil
}

func (f *fakeNLBProvisioner) DescribeTargetGroups(_ context.Context, input *elbv2.DescribeTargetGroupsInput, _ string) (*elbv2.DescribeTargetGroupsOutput, error) {
	f.describeTGCalls = append(f.describeTGCalls, input)
	out := &elbv2.DescribeTargetGroupsOutput{}
	for _, n := range input.Names {
		if n == nil {
			continue
		}
		tg, ok := f.tgByName[*n]
		if !ok {
			return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
		}
		out.TargetGroups = append(out.TargetGroups, tg)
	}
	return out, nil
}

func (f *fakeNLBProvisioner) DeleteTargetGroup(_ context.Context, input *elbv2.DeleteTargetGroupInput, _ string) (*elbv2.DeleteTargetGroupOutput, error) {
	f.deleteTGCalls = append(f.deleteTGCalls, input)
	if f.deleteTGErr != nil {
		return nil, f.deleteTGErr
	}
	if input.TargetGroupArn != nil {
		for name, tg := range f.tgByName {
			if aws.StringValue(tg.TargetGroupArn) == *input.TargetGroupArn {
				delete(f.tgByName, name)
			}
		}
	}
	return &elbv2.DeleteTargetGroupOutput{}, nil
}

func (f *fakeNLBProvisioner) CreateListener(_ context.Context, input *elbv2.CreateListenerInput, _ string) (*elbv2.CreateListenerOutput, error) {
	f.createListenerCalls = append(f.createListenerCalls, input)
	if f.createListenerErr != nil {
		return nil, f.createListenerErr
	}
	lbArn := aws.StringValue(input.LoadBalancerArn)
	port := aws.Int64Value(input.Port)
	listener := &elbv2.Listener{
		ListenerArn:     aws.String(fmt.Sprintf("%s/listener/lst-%d", lbArn, port)),
		LoadBalancerArn: input.LoadBalancerArn,
		Port:            input.Port,
		Protocol:        input.Protocol,
		DefaultActions:  input.DefaultActions,
	}
	if f.listenerByPort[lbArn] == nil {
		f.listenerByPort[lbArn] = map[int64]*elbv2.Listener{}
	}
	f.listenerByPort[lbArn][port] = listener
	return &elbv2.CreateListenerOutput{Listeners: []*elbv2.Listener{listener}}, nil
}

func (f *fakeNLBProvisioner) DescribeListeners(_ context.Context, input *elbv2.DescribeListenersInput, _ string) (*elbv2.DescribeListenersOutput, error) {
	f.describeListeners = append(f.describeListeners, input)
	out := &elbv2.DescribeListenersOutput{}
	if input.LoadBalancerArn != nil {
		for _, l := range f.listenerByPort[*input.LoadBalancerArn] {
			out.Listeners = append(out.Listeners, l)
		}
	}
	return out, nil
}

func (f *fakeNLBProvisioner) RegisterTargets(_ context.Context, input *elbv2.RegisterTargetsInput, _ string) (*elbv2.RegisterTargetsOutput, error) {
	f.registerCalls = append(f.registerCalls, input)
	if f.registerErr != nil {
		return nil, f.registerErr
	}
	return &elbv2.RegisterTargetsOutput{}, nil
}

func (f *fakeNLBProvisioner) DeregisterTargets(_ context.Context, input *elbv2.DeregisterTargetsInput, _ string) (*elbv2.DeregisterTargetsOutput, error) {
	f.deregisterCalls = append(f.deregisterCalls, input)
	if f.deregisterErr != nil {
		return nil, f.deregisterErr
	}
	return &elbv2.DeregisterTargetsOutput{}, nil
}

func (f *fakeNLBProvisioner) SetLoadBalancerIngressCIDRs(lbArn string, cidrs []string, _ string) error {
	f.setIngressCalls = append(f.setIngressCalls, setIngressCIDRsCall{lbArn: lbArn, cidrs: cidrs})
	return f.setIngressErr
}

func TestEnsureClusterNLB_EmptyInputsRejected(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "", []string{"subnet-aaa"}, false, nil, nil)
	require.Error(t, err)

	_, err = EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", nil, false, nil, nil)
	require.Error(t, err)

	assert.Empty(t, nlbp.createLBCalls)
}

func TestEnsureClusterNLB_LongNameTruncatedDeterministically(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	longName := strings.Repeat("x", maxELBv2NameLen) // "eks-" + 32x = 36 chars, over the ELBv2 limit
	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, longName, []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, out)

	require.Len(t, nlbp.createLBCalls, 1)
	lbName := aws.StringValue(nlbp.createLBCalls[0].Name)
	assert.LessOrEqual(t, len(lbName), maxELBv2NameLen)

	require.Len(t, nlbp.createTGCalls, 2)
	tgName := aws.StringValue(nlbp.createTGCalls[0].Name)
	konnTGName := aws.StringValue(nlbp.createTGCalls[1].Name)
	assert.LessOrEqual(t, len(tgName), maxELBv2NameLen)
	assert.LessOrEqual(t, len(konnTGName), maxELBv2NameLen)
	// The three derived names must stay distinct (different suffixes) despite truncation.
	assert.NotEqual(t, lbName, tgName)
	assert.NotEqual(t, tgName, konnTGName)

	// Deterministic + stable: recomputing from the same cluster name yields the
	// same names, so create/lookup/delete all agree without persisting anything extra.
	assert.Equal(t, lbName, ClusterNLBName(testAccountID, longName))
	assert.Equal(t, tgName, ClusterTargetGroupName(testAccountID, longName))
	assert.Equal(t, konnTGName, ClusterKonnTargetGroupName(testAccountID, longName))
}

func TestSafeELBv2Name(t *testing.T) {
	t.Parallel()
	short := ClusterNLBName(testAccountID, "alpha")
	assert.True(t, strings.HasPrefix(short, "eks-alpha-"), "short names stay readable: %s", short)
	assert.Len(t, short, len("eks-alpha-")+8)

	long := strings.Repeat("y", 64)
	name1 := ClusterNLBName(testAccountID, long)
	name2 := ClusterNLBName(testAccountID, long)
	assert.LessOrEqual(t, len(name1), maxELBv2NameLen)
	assert.Equal(t, name1, name2, "must be stable across calls for the same cluster name")

	// Two different long names must not collide onto the same truncated name.
	other := strings.Repeat("z", 64)
	assert.NotEqual(t, name1, ClusterNLBName(testAccountID, other))
}

func TestEnsureClusterNLB_FreshCreatesAllThree(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa", "subnet-bbb"}, false, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.NotEmpty(t, out.LoadBalancerArn)
	assert.NotEmpty(t, out.TargetGroupArn)
	assert.NotEmpty(t, out.ListenerArn)
	assert.Contains(t, out.DNSName, "eks-alpha")
	// Synchronous create returns the launched front-end IP — no read-back race.
	assert.Equal(t, "10.0.0.10", out.FrontendIP)
	assert.Len(t, nlbp.createLBSyncCalls, 1)

	require.Len(t, nlbp.createLBCalls, 1)
	lbIn := nlbp.createLBCalls[0]
	assert.Equal(t, ClusterNLBName(testAccountID, "alpha"), aws.StringValue(lbIn.Name))
	assert.Equal(t, elbv2.LoadBalancerTypeEnumNetwork, aws.StringValue(lbIn.Type))
	assert.Equal(t, elbv2.LoadBalancerSchemeEnumInternal, aws.StringValue(lbIn.Scheme))
	assert.Equal(t, []string{"subnet-aaa", "subnet-bbb"}, aws.StringValueSlice(lbIn.Subnets))
	assertELBv2TaggedAsEKS(t, lbIn.Tags, "alpha")

	require.Len(t, nlbp.createTGCalls, 2)
	tgIn := nlbp.createTGCalls[0]
	assert.Equal(t, ClusterTargetGroupName(testAccountID, "alpha"), aws.StringValue(tgIn.Name))
	assert.Equal(t, elbv2.ProtocolEnumTcp, aws.StringValue(tgIn.Protocol))
	assert.Equal(t, k3sAPIServerPort, aws.Int64Value(tgIn.Port))
	assert.Equal(t, elbv2.TargetTypeEnumIp, aws.StringValue(tgIn.TargetType))
	assertELBv2TaggedAsEKS(t, tgIn.Tags, "alpha")
	// Second TG is the konnectivity :8132 group fronting the CP konnectivity-servers.
	konnTGIn := nlbp.createTGCalls[1]
	assert.Equal(t, ClusterKonnTargetGroupName(testAccountID, "alpha"), aws.StringValue(konnTGIn.Name))
	assert.Equal(t, konnectivityAgentPort, aws.Int64Value(konnTGIn.Port))
	assert.NotEmpty(t, out.KonnTargetGroupArn)

	require.Len(t, nlbp.createListenerCalls, 3)
	lstIn := nlbp.createListenerCalls[0]
	assert.Equal(t, out.LoadBalancerArn, aws.StringValue(lstIn.LoadBalancerArn))
	assert.Equal(t, elbv2.ProtocolEnumTcp, aws.StringValue(lstIn.Protocol))
	assert.Equal(t, clusterNLBListenPort, aws.Int64Value(lstIn.Port))
	require.Len(t, lstIn.DefaultActions, 1)
	assert.Equal(t, elbv2.ActionTypeEnumForward, aws.StringValue(lstIn.DefaultActions[0].Type))
	assert.Equal(t, out.TargetGroupArn, aws.StringValue(lstIn.DefaultActions[0].TargetGroupArn))
	// Second listener serves :6443 to the same TG — the in-cluster kubernetes Endpoints path.
	apiLstIn := nlbp.createListenerCalls[1]
	assert.Equal(t, k3sAPIServerPort, aws.Int64Value(apiLstIn.Port))
	assert.Equal(t, elbv2.ProtocolEnumTcp, aws.StringValue(apiLstIn.Protocol))
	require.Len(t, apiLstIn.DefaultActions, 1)
	assert.Equal(t, out.TargetGroupArn, aws.StringValue(apiLstIn.DefaultActions[0].TargetGroupArn))
	// Third listener serves :8132 to the konnectivity TG.
	konnLstIn := nlbp.createListenerCalls[2]
	assert.Equal(t, konnectivityAgentPort, aws.Int64Value(konnLstIn.Port))
	require.Len(t, konnLstIn.DefaultActions, 1)
	assert.Equal(t, out.KonnTargetGroupArn, aws.StringValue(konnLstIn.DefaultActions[0].TargetGroupArn))
}

func TestEnsureClusterNLB_NoFrontendIPFailsLoud(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.frontendIP = "" // no external IP pool → LB comes up without a reachable address

	_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, true, nil, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrClusterNLBFrontendIPUnavailable)
	// The LB was still created (sync attempt) before the loud fail.
	assert.Len(t, nlbp.createLBSyncCalls, 1)
}

func TestEnsureClusterNLB_InternetFacingUsesPublicAddress(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.frontendIP = "203.0.113.7"

	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, true, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", out.FrontendIP)
	require.Len(t, nlbp.createLBSyncCalls, 1)
	assert.Equal(t, elbv2.LoadBalancerSchemeEnumInternetFacing, aws.StringValue(nlbp.createLBSyncCalls[0].Scheme))
}

func TestEnsureClusterNLB_APIServerTGHealthChecksWebhookReadiness(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)

	api := nlbp.tgByName[ClusterTargetGroupName(testAccountID, "alpha")]
	require.NotNil(t, api)
	assert.Equal(t, elbv2.ProtocolEnumTcp, aws.StringValue(api.Protocol), "traffic stays TCP")
	assert.Equal(t, elbv2.ProtocolEnumHttp, aws.StringValue(api.HealthCheckProtocol))
	assert.Equal(t, "8444", aws.StringValue(api.HealthCheckPort))
	assert.Equal(t, "/readyz", aws.StringValue(api.HealthCheckPath))
	assert.Equal(t, int64(5), aws.Int64Value(api.HealthCheckIntervalSeconds))
	assert.Equal(t, int64(2), aws.Int64Value(api.HealthyThresholdCount))
	assert.Equal(t, int64(2), aws.Int64Value(api.UnhealthyThresholdCount))
	assert.Less(t, aws.Int64Value(api.HealthCheckTimeoutSeconds), aws.Int64Value(api.HealthCheckIntervalSeconds),
		"the probe must time out before the next one starts")

	konn := nlbp.tgByName[ClusterKonnTargetGroupName(testAccountID, "alpha")]
	require.NotNil(t, konn)
	assert.Nil(t, konn.HealthCheckProtocol, "konnectivity TG keeps the default health check")
	assert.Nil(t, konn.HealthCheckPort)
	assert.Nil(t, konn.HealthCheckPath)
}

func TestEnsureClusterNLB_ExistingAPIServerTGIsLeftAsIs(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	tgName := ClusterTargetGroupName(testAccountID, "alpha")
	legacy := &elbv2.TargetGroup{
		TargetGroupArn:  aws.String("arn:aws:elasticloadbalancing:us-east-1:111122223333:targetgroup/" + tgName + "/legacy"),
		TargetGroupName: aws.String(tgName),
		Protocol:        aws.String(elbv2.ProtocolEnumTcp),
		Port:            aws.Int64(k3sAPIServerPort),
	}
	nlbp.tgByName[tgName] = legacy
	nlbp.tagsByArn[aws.StringValue(legacy.TargetGroupArn)] = clusterELBv2Tags(testAccountID, "alpha")

	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, aws.StringValue(legacy.TargetGroupArn), out.TargetGroupArn)
	for _, in := range nlbp.createTGCalls {
		assert.NotEqual(t, tgName, aws.StringValue(in.Name), "an existing TG is not re-created")
	}
	stored := nlbp.tgByName[tgName]
	assert.Nil(t, stored.HealthCheckProtocol, "an existing TG keeps its original health check")
	assert.Nil(t, stored.HealthCheckPort)
	assert.Nil(t, stored.HealthCheckPath)
}

func TestEnsureClusterNLB_IdempotentReusesExisting(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	first, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)

	createLBCount := len(nlbp.createLBCalls)
	createTGCount := len(nlbp.createTGCalls)
	createListenerCount := len(nlbp.createListenerCalls)

	second, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, first.LoadBalancerArn, second.LoadBalancerArn)
	assert.Equal(t, first.TargetGroupArn, second.TargetGroupArn)
	assert.Equal(t, first.ListenerArn, second.ListenerArn)
	assert.Equal(t, first.DNSName, second.DNSName)

	assert.Len(t, nlbp.createLBCalls, createLBCount, "no new LB create on idempotent call")
	assert.Len(t, nlbp.createTGCalls, createTGCount, "no new TG create on idempotent call")
	assert.Len(t, nlbp.createListenerCalls, createListenerCount, "no new listener create on idempotent call")
}

func TestEnsureClusterNLB_LBCreateErrorSurfaced(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.createLBErr = errors.New("InsufficientCapacity")

	_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create NLB eks-alpha")
	assert.Empty(t, nlbp.createTGCalls, "TG create should not run when LB create fails")
}

func TestEnsureClusterNLB_InternetFacingSchemeAndPublicFrontendIP(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	// Internet-facing LB record exposes a public IpAddress in its AZ addresses.
	arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/net/eks-alpha/lb-001"
	nlbp.createLBOut = &elbv2.CreateLoadBalancerOutput{
		LoadBalancers: []*elbv2.LoadBalancer{{
			LoadBalancerArn:  aws.String(arn),
			LoadBalancerName: aws.String("eks-alpha"),
			DNSName:          aws.String("eks-alpha-lb-001.us-east-1.elb.spinifex.local"),
			Type:             aws.String(elbv2.LoadBalancerTypeEnumNetwork),
			Scheme:           aws.String(elbv2.LoadBalancerSchemeEnumInternetFacing),
			AvailabilityZones: []*elbv2.AvailabilityZone{{
				LoadBalancerAddresses: []*elbv2.LoadBalancerAddress{
					{PrivateIPv4Address: aws.String("10.0.1.5")},
					{IpAddress: aws.String("203.0.113.10")},
				},
			}},
		}},
	}

	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, true, nil, nil)
	require.NoError(t, err)
	require.Len(t, nlbp.createLBCalls, 1)
	assert.Equal(t, elbv2.LoadBalancerSchemeEnumInternetFacing, aws.StringValue(nlbp.createLBCalls[0].Scheme))
	assert.Equal(t, "203.0.113.10", out.FrontendIP, "internet-facing front-end uses the public IpAddress")
}

func TestEnsureClusterNLB_InternalSchemeUsesPrivateFrontendIP(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/net/eks-alpha/lb-001"
	nlbp.createLBOut = &elbv2.CreateLoadBalancerOutput{
		LoadBalancers: []*elbv2.LoadBalancer{{
			LoadBalancerArn:  aws.String(arn),
			LoadBalancerName: aws.String("eks-alpha"),
			DNSName:          aws.String("eks-alpha-lb-001.us-east-1.elb.spinifex.local"),
			Type:             aws.String(elbv2.LoadBalancerTypeEnumNetwork),
			Scheme:           aws.String(elbv2.LoadBalancerSchemeEnumInternal),
			AvailabilityZones: []*elbv2.AvailabilityZone{{
				LoadBalancerAddresses: []*elbv2.LoadBalancerAddress{
					{PrivateIPv4Address: aws.String("10.0.1.5")},
				},
			}},
		}},
	}

	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)
	require.Len(t, nlbp.createLBCalls, 1)
	assert.Equal(t, elbv2.LoadBalancerSchemeEnumInternal, aws.StringValue(nlbp.createLBCalls[0].Scheme))
	assert.Equal(t, "10.0.1.5", out.FrontendIP, "internal front-end uses the private IPv4 address")
}

func TestEnsureClusterNLB_NarrowedPublicAccessSetsIngressCIDRs(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	cidrs := []string{"203.0.113.0/24", "198.51.100.7/32"}
	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, true, cidrs, nil)
	require.NoError(t, err)

	require.Len(t, nlbp.setIngressCalls, 1, "narrowed public access should drive SetLoadBalancerIngressCIDRs")
	assert.Equal(t, out.LoadBalancerArn, nlbp.setIngressCalls[0].lbArn)
	assert.Equal(t, cidrs, nlbp.setIngressCalls[0].cidrs)
}

func TestEnsureClusterNLB_DefaultPublicAccessSkipsIngressCIDRs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cidrs []string
	}{
		{"nil", nil},
		{"empty", []string{}},
		{"wide-open default", []string{defaultPublicAccessCidr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nlbp := newFakeNLBProvisioner()
			_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, true, tc.cidrs, nil)
			require.NoError(t, err)
			assert.Empty(t, nlbp.setIngressCalls, "wide-open front-end needs no ingress override")
		})
	}
}

func TestEnsureClusterNLB_InternalSkipsIngressCIDRs(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	// Even with narrowed CIDRs, an internal NLB ignores them — its ingress
	// already tracks the VPC CIDR, not a public front-end.
	_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, []string{"203.0.113.0/24"}, nil)
	require.NoError(t, err)
	assert.Empty(t, nlbp.setIngressCalls)
}

func TestEnsureClusterNLB_SetIngressErrorSurfaced(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.setIngressErr = errors.New("InvalidLoadBalancer")

	_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, true, []string{"203.0.113.0/24"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "set NLB ingress CIDRs for eks-alpha")
}

func TestRegisterClusterTarget_PostsENIIPAndAPIPort(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	err := RegisterClusterTarget(context.Background(), nlbp, "111122223333", "arn:tg/alpha", "10.0.1.42", k3sAPIServerPort)
	require.NoError(t, err)
	require.Len(t, nlbp.registerCalls, 1)

	in := nlbp.registerCalls[0]
	assert.Equal(t, "arn:tg/alpha", aws.StringValue(in.TargetGroupArn))
	require.Len(t, in.Targets, 1)
	assert.Equal(t, "10.0.1.42", aws.StringValue(in.Targets[0].Id))
	assert.Equal(t, k3sAPIServerPort, aws.Int64Value(in.Targets[0].Port))
}

func TestRegisterClusterTarget_EmptyInputsRejected(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	require.Error(t, RegisterClusterTarget(context.Background(), nlbp, "111122223333", "", "10.0.1.42", k3sAPIServerPort))
	require.Error(t, RegisterClusterTarget(context.Background(), nlbp, "111122223333", "arn:tg/alpha", "", k3sAPIServerPort))
	assert.Empty(t, nlbp.registerCalls)
}

func TestRegisterClusterTargets_RegistersEveryENIIPInOneCall(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	err := RegisterClusterTargets(context.Background(), nlbp, "111122223333", "arn:tg/alpha",
		[]string{"10.0.1.10", "10.0.2.11", "10.0.3.12"}, k3sAPIServerPort)
	require.NoError(t, err)
	require.Len(t, nlbp.registerCalls, 1)

	in := nlbp.registerCalls[0]
	assert.Equal(t, "arn:tg/alpha", aws.StringValue(in.TargetGroupArn))
	require.Len(t, in.Targets, 3)
	for i, ip := range []string{"10.0.1.10", "10.0.2.11", "10.0.3.12"} {
		assert.Equal(t, ip, aws.StringValue(in.Targets[i].Id))
		assert.Equal(t, k3sAPIServerPort, aws.Int64Value(in.Targets[i].Port))
	}
}

func TestRegisterClusterTargets_SkipsEmptyIPs(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	err := RegisterClusterTargets(context.Background(), nlbp, "111122223333", "arn:tg/alpha",
		[]string{"10.0.1.10", "", "10.0.3.12"}, k3sAPIServerPort)
	require.NoError(t, err)
	require.Len(t, nlbp.registerCalls, 1)
	require.Len(t, nlbp.registerCalls[0].Targets, 2)
	assert.Equal(t, "10.0.1.10", aws.StringValue(nlbp.registerCalls[0].Targets[0].Id))
	assert.Equal(t, "10.0.3.12", aws.StringValue(nlbp.registerCalls[0].Targets[1].Id))
}

func TestRegisterClusterTargets_EmptyInputsRejected(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	require.Error(t, RegisterClusterTargets(context.Background(), nlbp, "111122223333", "", []string{"10.0.1.10"}, k3sAPIServerPort))
	require.Error(t, RegisterClusterTargets(context.Background(), nlbp, "111122223333", "arn:tg/alpha", nil, k3sAPIServerPort))
	require.Error(t, RegisterClusterTargets(context.Background(), nlbp, "111122223333", "arn:tg/alpha", []string{"", ""}, k3sAPIServerPort))
	assert.Empty(t, nlbp.registerCalls)
}

func TestRegisterClusterTargets_RegisterErrorSurfaced(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.registerErr = errors.New("TargetGroupNotFound")

	err := RegisterClusterTargets(context.Background(), nlbp, "111122223333", "arn:tg/alpha", []string{"10.0.1.10"}, k3sAPIServerPort)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "arn:tg/alpha")
}

func TestDeregisterClusterTarget_PostsENIIPAndAPIPort(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	err := DeregisterClusterTarget(context.Background(), nlbp, "111122223333", "arn:tg/alpha", "10.0.1.42", k3sAPIServerPort)
	require.NoError(t, err)
	require.Len(t, nlbp.deregisterCalls, 1)

	in := nlbp.deregisterCalls[0]
	assert.Equal(t, "arn:tg/alpha", aws.StringValue(in.TargetGroupArn))
	require.Len(t, in.Targets, 1)
	assert.Equal(t, "10.0.1.42", aws.StringValue(in.Targets[0].Id))
	assert.Equal(t, k3sAPIServerPort, aws.Int64Value(in.Targets[0].Port))
}

func TestDeleteClusterNLB_DeletesBoth(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)

	require.NoError(t, DeleteClusterNLB(context.Background(), nlbp, "111122223333", *out))
	require.Len(t, nlbp.deleteLBCalls, 1)
	assert.Equal(t, out.LoadBalancerArn, aws.StringValue(nlbp.deleteLBCalls[0].LoadBalancerArn))
	require.Len(t, nlbp.deleteTGCalls, 2, "control-plane TG + konnectivity TG")
	deletedTGs := map[string]bool{}
	for _, d := range nlbp.deleteTGCalls {
		deletedTGs[aws.StringValue(d.TargetGroupArn)] = true
	}
	assert.True(t, deletedTGs[out.TargetGroupArn], "control-plane TG deleted")
	assert.True(t, deletedTGs[out.KonnTargetGroupArn], "konnectivity TG deleted")
}

func TestDeleteClusterNLB_NothingRecordedNoOp(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()

	require.NoError(t, DeleteClusterNLB(context.Background(), nlbp, "111122223333", ClusterNLB{}))
	assert.Empty(t, nlbp.deleteLBCalls)
	assert.Empty(t, nlbp.deleteTGCalls)
}

func TestDeleteClusterNLB_FirstErrorSurfacedSweepContinues(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	out, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)
	nlbp.deleteLBErr = errors.New("LoadBalancerInUse")

	err = DeleteClusterNLB(context.Background(), nlbp, "111122223333", *out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete NLB "+out.LoadBalancerArn)
	assert.Len(t, nlbp.deleteLBCalls, 1)
	assert.Len(t, nlbp.deleteTGCalls, 2, "both TG deletes still attempted after LB delete fails")
}

// Same-name clusters in two accounts share the system account that holds the
// NLBs, so each must get its own NLB and TGs, and deleting one leaves the other.
func TestClusterNLB_SameNameInTwoAccountsIsolated(t *testing.T) {
	t.Parallel()
	const sysAcct, acctA, acctB = "000000000000", "111111111111", "222222222222"
	nlbp := newFakeNLBProvisioner()

	a, err := EnsureClusterNLB(context.Background(), nlbp, sysAcct, acctA, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)
	b, err := EnsureClusterNLB(context.Background(), nlbp, sysAcct, acctB, "alpha", []string{"subnet-aaa"}, false, nil, nil)
	require.NoError(t, err)

	assert.Len(t, nlbp.createLBCalls, 2, "account B must not reuse account A's NLB")
	assert.Len(t, nlbp.createTGCalls, 4, "account B must not reuse account A's target groups")
	assert.NotEqual(t, a.LoadBalancerArn, b.LoadBalancerArn)
	assert.NotEqual(t, a.TargetGroupArn, b.TargetGroupArn)
	assert.NotEqual(t, a.KonnTargetGroupArn, b.KonnTargetGroupArn)

	require.NoError(t, DeleteClusterNLB(context.Background(), nlbp, sysAcct, *b))

	assert.Contains(t, nlbp.lbByName, ClusterNLBName(acctA, "alpha"), "account A's NLB must survive account B's delete")
	assert.Contains(t, nlbp.tgByName, ClusterTargetGroupName(acctA, "alpha"))
	assert.Contains(t, nlbp.tgByName, ClusterKonnTargetGroupName(acctA, "alpha"))
	assert.NotContains(t, nlbp.lbByName, ClusterNLBName(acctB, "alpha"))
	assert.NotContains(t, nlbp.tgByName, ClusterTargetGroupName(acctB, "alpha"))
	assert.NotContains(t, nlbp.tgByName, ClusterKonnTargetGroupName(acctB, "alpha"))
}

// A resource that already holds the cluster's derived name but carries another
// cluster's ownership tags is refused, never adopted.
func TestEnsureClusterNLB_RefusesResourceOwnedByOtherCluster(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		seed func(f *fakeNLBProvisioner)
	}{
		{"load balancer", func(f *fakeNLBProvisioner) {
			n := ClusterNLBName(testAccountID, "alpha")
			arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/net/" + n + "/other"
			f.lbByName[n] = &elbv2.LoadBalancer{LoadBalancerArn: aws.String(arn), LoadBalancerName: aws.String(n), DNSName: aws.String(n + ".elb")}
			f.tagsByArn[arn] = clusterELBv2Tags("999999999999", "alpha")
		}},
		{"target group", func(f *fakeNLBProvisioner) {
			n := ClusterTargetGroupName(testAccountID, "alpha")
			arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:targetgroup/" + n + "/other"
			f.tgByName[n] = &elbv2.TargetGroup{TargetGroupArn: aws.String(arn), TargetGroupName: aws.String(n)}
			f.tagsByArn[arn] = clusterELBv2Tags(testAccountID, "beta")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nlbp := newFakeNLBProvisioner()
			tc.seed(nlbp)

			_, err := EnsureClusterNLB(context.Background(), nlbp, "111122223333", testAccountID, "alpha", []string{"subnet-aaa"}, false, nil, nil)
			require.ErrorIs(t, err, ErrClusterNLBOwnedByOther)
			assert.Empty(t, nlbp.createListenerCalls, "no listener may be wired onto another cluster's resource")
			assert.Empty(t, nlbp.registerCalls)
		})
	}
}

// Clusters created before names carried the owner account recorded the ARNs of
// their NLB and TGs, and teardown deletes those ARNs.
func TestDeleteClusterNLB_LegacyNamedResourcesDeletedByRecordedArn(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	recorded := ClusterNLB{
		LoadBalancerArn:    "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/net/eks-alpha/lb-legacy",
		TargetGroupArn:     "arn:aws:elasticloadbalancing:us-east-1:111122223333:targetgroup/eks-alpha-cp/tg-legacy",
		KonnTargetGroupArn: "arn:aws:elasticloadbalancing:us-east-1:111122223333:targetgroup/eks-alpha-konn/tg-legacy",
	}
	nlbp.lbByName["eks-alpha"] = &elbv2.LoadBalancer{LoadBalancerArn: aws.String(recorded.LoadBalancerArn)}
	nlbp.tgByName["eks-alpha-cp"] = &elbv2.TargetGroup{TargetGroupArn: aws.String(recorded.TargetGroupArn)}
	nlbp.tgByName["eks-alpha-konn"] = &elbv2.TargetGroup{TargetGroupArn: aws.String(recorded.KonnTargetGroupArn)}

	require.NoError(t, DeleteClusterNLB(context.Background(), nlbp, "111122223333", recorded))
	assert.Empty(t, nlbp.lbByName)
	assert.Empty(t, nlbp.tgByName)
}

func assertELBv2TaggedAsEKS(t *testing.T, tgs []*elbv2.Tag, clusterName string) {
	t.Helper()
	got := map[string]string{}
	for _, tg := range tgs {
		if tg == nil || tg.Key == nil || tg.Value == nil {
			continue
		}
		got[*tg.Key] = *tg.Value
	}
	assert.Equal(t, tags.ManagedByEKS, got[tags.ManagedByKey])
	assert.Equal(t, clusterName, got[clusterEKSClusterTagKey])
	assert.Equal(t, testAccountID, got[clusterEKSAccountTagKey])
}

// seedLBCALB registers an LBC-style ALB in the fake with the given VPC and an
// optional ownership-tag cluster value (empty = untagged); returns its ARN.
func (f *fakeNLBProvisioner) seedLBCALB(name, vpcID, ownerCluster string) string {
	arn := "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/app/" + name + "/lbc-" + name
	f.lbByName[name] = &elbv2.LoadBalancer{
		LoadBalancerArn:  aws.String(arn),
		LoadBalancerName: aws.String(name),
		VpcId:            aws.String(vpcID),
	}
	if ownerCluster != "" {
		f.tagsByArn[arn] = []*elbv2.Tag{{
			Key:   aws.String(lbcClusterOwnershipTagKey),
			Value: aws.String(ownerCluster),
		}}
	}
	return arn
}

// Only an LBC ALB in the customer VPC carrying this cluster's ownership tag is
// reaped — a different VPC, a different cluster, or no ownership tag is left alone.
func TestReapLBCLoadBalancers_DeletesOnlyOwnedInVPC(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	owned := nlbp.seedLBCALB("k8s-toc-owned", "vpc-cust", "alpha")
	nlbp.seedLBCALB("k8s-toc-othervpc", "vpc-other", "alpha")   // wrong VPC
	nlbp.seedLBCALB("k8s-toc-othercluster", "vpc-cust", "beta") // wrong cluster
	nlbp.seedLBCALB("k8s-toc-untagged", "vpc-cust", "")         // no ownership tag

	require.NoError(t, ReapLBCLoadBalancers(context.Background(), nlbp, "111122223333", "alpha", "vpc-cust"))

	require.Len(t, nlbp.deleteLBCalls, 1)
	assert.Equal(t, owned, aws.StringValue(nlbp.deleteLBCalls[0].LoadBalancerArn))
}

// Empty cluster name or VPC id is a no-op (nothing to scope the reap to).
func TestReapLBCLoadBalancers_EmptyArgsNoop(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.seedLBCALB("k8s-toc-owned", "vpc-cust", "alpha")

	require.NoError(t, ReapLBCLoadBalancers(context.Background(), nlbp, "111122223333", "", "vpc-cust"))
	require.NoError(t, ReapLBCLoadBalancers(context.Background(), nlbp, "111122223333", "alpha", ""))
	assert.Empty(t, nlbp.deleteLBCalls)
}

// A delete failure surfaces so the teardown backstop retries rather than leaking
// the ALB (which would pin the VPC undeletable).
func TestReapLBCLoadBalancers_DeleteErrorSurfaces(t *testing.T) {
	t.Parallel()
	nlbp := newFakeNLBProvisioner()
	nlbp.seedLBCALB("k8s-toc-owned", "vpc-cust", "alpha")
	nlbp.deleteLBErr = errors.New("boom")

	err := ReapLBCLoadBalancers(context.Background(), nlbp, "111122223333", "alpha", "vpc-cust")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}
