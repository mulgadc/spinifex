package elbv2

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replicaKV answers a Get as a replica that is behind the stream leader. A key
// given to lag is absent for one Get, and a key given to keep answers its old
// entry for one Get. Every other call passes through.
type replicaKV struct {
	jetstream.KeyValue

	// lagPuts names a key prefix: the Get that follows each Put of such a key is absent.
	lagPuts string

	mu     sync.Mutex
	absent map[string]bool
	stale  map[string]jetstream.KeyValueEntry
}

func behindReplica(svc *ELBv2ServiceImpl) *replicaKV {
	k := &replicaKV{KeyValue: svc.store.kv, absent: map[string]bool{}, stale: map[string]jetstream.KeyValueEntry{}}
	svc.store.kv = k
	return k
}

func (k *replicaKV) lag(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.absent[key] = true
}

func (k *replicaKV) keep(key string, old jetstream.KeyValueEntry) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.stale[key] = old
}

func (k *replicaKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	rev, err := k.KeyValue.Put(ctx, key, value)
	if err == nil && k.lagPuts != "" && strings.HasPrefix(key, k.lagPuts) {
		k.lag(key)
	}
	return rev, err
}

func (k *replicaKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	absent, old := k.absent[key], k.stale[key]
	delete(k.absent, key)
	delete(k.stale, key)
	k.mu.Unlock()
	switch {
	case absent:
		return nil, jetstream.ErrKeyNotFound
	case old != nil:
		return old, nil
	}
	return k.KeyValue.Get(ctx, key)
}

// lastSegment is the short ID at the end of an ELBv2 ARN.
func lastSegment(arn *string) string {
	return (*arn)[strings.LastIndex(*arn, "/")+1:]
}

func forwardTo(tgArn *string) []*elbv2.Action {
	return []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tgArn}}
}

// The nightly failure, through the NATS subject the gateway calls: a load
// balancer that CreateLoadBalancer returned takes a listener at once, also
// when the replica that answers a direct get has not applied the create.
func TestCreateListenerOverNATS_LoadBalancerVisibleBehindLaggingReplica(t *testing.T) {
	client, backend := setupNATSELBv2Test(t)
	replica := behindReplica(backend)
	ctx := t.Context()

	tgOut, err := client.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{Name: aws.String("lag-tg")}, testAccountID)
	require.NoError(t, err)
	lbOut, err := client.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{Name: aws.String("lag-lb")}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	replica.lag(KeyPrefixLB + lastSegment(lbArn))
	_, err = client.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lbArn,
		Protocol:        aws.String("HTTP"),
		Port:            aws.Int64(80),
		DefaultActions:  forwardTo(tgOut.TargetGroups[0].TargetGroupArn),
	}, testAccountID)
	require.NoError(t, err)
}

// Each call that follows a create finds the record that the create returned,
// also when the replica that answers a direct get has not applied the create.
func TestCallAfterCreate_RecordVisibleBehindLaggingReplica(t *testing.T) {
	type fixture struct {
		svc                    *ELBv2ServiceImpl
		lbArn, tgArn, listener *string
	}
	setup := func(t *testing.T) (fixture, *replicaKV) {
		svc := setupTestService(t)
		replica := behindReplica(svc)
		ctx := t.Context()
		lbOut, err := svc.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{Name: aws.String("lag-lb")}, testAccountID)
		require.NoError(t, err)
		tgOut, err := svc.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{Name: aws.String("lag-tg")}, testAccountID)
		require.NoError(t, err)
		f := fixture{svc: svc, lbArn: lbOut.LoadBalancers[0].LoadBalancerArn, tgArn: tgOut.TargetGroups[0].TargetGroupArn}
		lOut, err := svc.CreateListener(ctx, &elbv2.CreateListenerInput{
			LoadBalancerArn: f.lbArn, Protocol: aws.String("HTTP"), Port: aws.Int64(80), DefaultActions: forwardTo(f.tgArn),
		}, testAccountID)
		require.NoError(t, err)
		f.listener = lOut.Listeners[0].ListenerArn
		return f, replica
	}

	tests := []struct {
		name string
		key  func(f fixture) string
		call func(ctx context.Context, f fixture) error
	}{
		{
			name: "CreateListener finds the target group",
			key:  func(f fixture) string { return KeyPrefixTG + lastSegment(f.tgArn) },
			call: func(ctx context.Context, f fixture) error {
				_, err := f.svc.CreateListener(ctx, &elbv2.CreateListenerInput{
					LoadBalancerArn: f.lbArn, Protocol: aws.String("HTTP"), Port: aws.Int64(81), DefaultActions: forwardTo(f.tgArn),
				}, testAccountID)
				return err
			},
		},
		{
			name: "CreateRule finds the listener",
			key:  func(f fixture) string { return KeyPrefixListener + lastSegment(f.listener) },
			call: func(ctx context.Context, f fixture) error {
				_, err := f.svc.CreateRule(ctx, &elbv2.CreateRuleInput{
					ListenerArn: f.listener,
					Priority:    aws.Int64(10),
					Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: []*string{aws.String("/a/*")}}},
					Actions:     forwardTo(f.tgArn),
				}, testAccountID)
				return err
			},
		},
		{
			name: "DescribeListeners finds the load balancer",
			key:  func(f fixture) string { return KeyPrefixLB + lastSegment(f.lbArn) },
			call: func(ctx context.Context, f fixture) error {
				_, err := f.svc.DescribeListeners(ctx, &elbv2.DescribeListenersInput{LoadBalancerArn: f.lbArn}, testAccountID)
				return err
			},
		},
		{
			name: "DescribeTargetHealth finds the target group",
			key:  func(f fixture) string { return KeyPrefixTG + lastSegment(f.tgArn) },
			call: func(ctx context.Context, f fixture) error {
				_, err := f.svc.DescribeTargetHealth(ctx, &elbv2.DescribeTargetHealthInput{TargetGroupArn: f.tgArn}, testAccountID)
				return err
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, replica := setup(t)
			replica.lag(tc.key(f))
			require.NoError(t, tc.call(t.Context(), f))
		})
	}
}

// A deleted load balancer takes no listener, also when the replica that
// answers a direct get still holds its record.
func TestCreateListener_DeletedLoadBalancerRefusedBehindLaggingReplica(t *testing.T) {
	svc := setupTestService(t)
	replica := behindReplica(svc)
	ctx := t.Context()

	tgOut, err := svc.CreateTargetGroup(ctx, &elbv2.CreateTargetGroupInput{Name: aws.String("gone-tg")}, testAccountID)
	require.NoError(t, err)
	lbOut, err := svc.CreateLoadBalancer(ctx, &elbv2.CreateLoadBalancerInput{Name: aws.String("gone-lb")}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn
	key := KeyPrefixLB + lastSegment(lbArn)
	old, err := replica.KeyValue.Get(ctx, key)
	require.NoError(t, err)
	_, err = svc.DeleteLoadBalancer(ctx, &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)

	replica.keep(key, old)
	_, err = svc.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: lbArn, Protocol: aws.String("HTTP"), Port: aws.Int64(80), DefaultActions: forwardTo(tgOut.TargetGroups[0].TargetGroupArn),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorELBv2LoadBalancerNotFound)

	listeners, err := svc.store.ListListenersByLB(ctx, *lbArn)
	require.NoError(t, err)
	assert.Empty(t, listeners, "no listener is stored for a deleted load balancer")
}

// The second failure of the nightly: the reload after the VM launch finds the
// record, so the launch result is stored and the load balancer is not rolled back.
func TestCreateLoadBalancerSync_LaunchResultStoredBehindLaggingReplica(t *testing.T) {
	svc, vpcSvc, mock := setupSubnetTestService(t)
	mock.launchResult.PublicIP = "203.0.113.10"
	sub := getTestSubnetID(t, vpcSvc, vpcID(t, vpcSvc), "10.0.32.0/24", "us-east-1a")
	replica := behindReplica(svc)
	replica.lagPuts = KeyPrefixLB

	out, err := svc.CreateLoadBalancerSync(&elbv2.CreateLoadBalancerInput{
		Name:    aws.String("lag-launch"),
		Type:    aws.String("network"),
		Scheme:  aws.String(elbv2.LoadBalancerSchemeEnumInternetFacing),
		Subnets: []*string{aws.String(sub)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	assert.Equal(t, "203.0.113.10", frontendPublicIP(out.LoadBalancers[0]))

	entry, err := replica.KeyValue.Get(t.Context(), KeyPrefixLB+lastSegment(out.LoadBalancers[0].LoadBalancerArn))
	require.NoError(t, err, "the record is not rolled back")
	var stored LoadBalancerRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &stored))
	assert.NotEmpty(t, stored.InstanceID, "the launch result is stored")
}

// elbv2APISubjects records the JetStream API subjects that run sends for the
// ELBv2 bucket's point reads: a direct get or a stream message get.
func elbv2APISubjects(t *testing.T, nc *nats.Conn, run func()) []string {
	t.Helper()
	sub, err := nc.SubscribeSync("$JS.API.>")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	require.NoError(t, nc.Flush())
	run()
	// The flush round trip delivers every earlier message to sub first.
	require.NoError(t, nc.Flush())
	n, _, err := sub.Pending()
	require.NoError(t, err)
	var subjects []string
	for range n {
		msg, err := sub.NextMsg(time.Second)
		require.NoError(t, err)
		if strings.HasPrefix(msg.Subject, "$JS.API.DIRECT.GET.KV_"+KVBucketELBv2) || msg.Subject == elbv2LeaderGet {
			subjects = append(subjects, msg.Subject)
		}
	}
	return subjects
}

const elbv2LeaderGet = "$JS.API.STREAM.MSG.GET.KV_" + KVBucketELBv2

// A read of one load balancer, target group or listener is one stream message
// get, which only the stream leader answers, and no direct get.
func TestStorePointReads_AskTheStreamLeader(t *testing.T) {
	svc := setupTestService(t)
	ctx := t.Context()
	require.NoError(t, svc.store.PutLoadBalancer(ctx, &LoadBalancerRecord{LoadBalancerID: "lb-1"}))
	require.NoError(t, svc.store.PutTargetGroup(ctx, &TargetGroupRecord{TargetGroupID: "tg-1"}))
	require.NoError(t, svc.store.PutListener(ctx, &ListenerRecord{ListenerID: "l-1"}))

	reads := map[string]func() (found bool, err error){
		"load balancer": func() (bool, error) { r, err := svc.store.GetLoadBalancer(ctx, "lb-1"); return r != nil, err },
		"target group":  func() (bool, error) { r, err := svc.store.GetTargetGroup(ctx, "tg-1"); return r != nil, err },
		"listener":      func() (bool, error) { r, err := svc.store.GetListener(ctx, "l-1"); return r != nil, err },
	}
	for name, read := range reads {
		subjects := elbv2APISubjects(t, svc.nc, func() {
			found, err := read()
			require.NoError(t, err, name)
			require.True(t, found, name)
		})
		assert.Equal(t, []string{elbv2LeaderGet}, subjects, name)
	}
}
