//test:in-package — the cases drive the unexported distribution functions and the
// spread and NATS fixtures of this package.

package instance

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	types "github.com/mulgadc/spinifex/contracts/cluster/v1"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nodeReply encodes err as a node daemon answers a refused launch.
func nodeReply(err error) []byte {
	_, message, _ := awserrors.ResolveErrorDetail(err)
	return awserrors.GenerateErrorPayloadWithMessage(awserrors.ValidErrorCodeFromError(err), message)
}

var (
	amiReadReply     = nodeReply(ebsmetadata.AMIReadError())
	legacyAMIReply   = awserrors.GenerateErrorPayload(awserrors.ErrorServerInternal)
	unavailableReply = awserrors.GenerateErrorPayload(awserrors.ErrorServiceUnavailable)
	otherInternal    = nodeReply(awserrors.Errorf(awserrors.ErrorServerInternal, "The volume service did not answer."))
	subnetReply      = awserrors.GenerateErrorPayload(awserrors.ErrorInvalidSubnetIDNotFound)
	notFoundReply    = awserrors.GenerateErrorPayload(awserrors.ErrorInvalidAMIIDNotFound)
	capacityReply    = awserrors.GenerateErrorPayload(awserrors.ErrorInsufficientInstanceCapacity)
	keyPairReply     = awserrors.GenerateErrorPayload(awserrors.ErrorInvalidKeyPairNotFound)
)

func amiReadMessage(t *testing.T) string {
	t.Helper()
	_, message, ok := awserrors.ResolveErrorDetail(ebsmetadata.AMIReadError())
	require.True(t, ok)
	require.NotEmpty(t, message)
	return message
}

// twoNodeCluster serves node-a with two free slots and node-b with one, so
// default placement collects node-a's reply first. A nil reply leaves that
// node with no launch subscriber. It records launches and rollbacks.
type twoNodeCluster struct {
	mu         sync.Mutex
	launches   map[string]int
	terminated []string
}

func serveTwoNodes(t *testing.T, nc *nats.Conn, first, second []byte) *twoNodeCluster {
	t.Helper()
	c := &twoNodeCluster{launches: map[string]int{}}
	statusSub, err := nc.Subscribe("spinifex.node.status", func(msg *nats.Msg) {
		for node, avail := range map[string]int{"node-a": 2, "node-b": 1} {
			data, _ := json.Marshal(types.NodeStatusResponse{
				Node:          node,
				InstanceTypes: []types.InstanceTypeCap{{Name: "t3.micro", Available: avail}},
			})
			_ = nc.Publish(msg.Reply, data)
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = statusSub.Unsubscribe() })
	for node, reply := range map[string][]byte{"node-a": first, "node-b": second} {
		if reply == nil {
			continue
		}
		sub, err := nc.Subscribe("ec2.RunInstances.t3.micro."+node, func(msg *nats.Msg) {
			c.mu.Lock()
			c.launches[node]++
			c.mu.Unlock()
			_ = msg.Respond(reply)
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	termSub, err := nc.Subscribe("ec2.terminate", func(msg *nats.Msg) {
		var req terminateStoppedInstanceRequest
		if json.Unmarshal(msg.Data, &req) == nil {
			c.mu.Lock()
			c.terminated = append(c.terminated, req.InstanceID)
			c.mu.Unlock()
		}
		_ = msg.Respond([]byte(`{}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = termSub.Unsubscribe() })
	require.NoError(t, nc.Flush())
	return c
}

func amiReadInput(minCount, maxCount int64) *ec2.RunInstancesInput {
	return &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-0123456789abcdef0"),
		InstanceType: aws.String("t3.micro"),
		MinCount:     aws.Int64(minCount),
		MaxCount:     aws.Int64(maxCount),
	}
}

// Below MinCount, a node's AMI read failure answers ahead of any other node
// failure that would answer 5xx, in either order. Recognised client errors, an
// earlier 4xx and a legacy bare ServerInternal keep their previous answer.
func TestDistributeInstances_AMIReadFailurePrecedence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		first, second []byte
		wantCode      string
		wantAMIRead   bool
	}{
		{name: "unavailable then AMI read", first: unavailableReply, second: amiReadReply, wantAMIRead: true},
		{name: "AMI read then unavailable", first: amiReadReply, second: unavailableReply, wantAMIRead: true},
		{name: "other ServerInternal message then AMI read", first: otherInternal, second: amiReadReply, wantAMIRead: true},
		{name: "AMI read then other ServerInternal message", first: amiReadReply, second: otherInternal, wantAMIRead: true},
		{name: "bare ServerInternal then AMI read", first: legacyAMIReply, second: amiReadReply, wantAMIRead: true},
		{name: "undecodable reply then AMI read", first: []byte("not json"), second: amiReadReply, wantAMIRead: true},
		{name: "no launch subscriber then AMI read", first: nil, second: amiReadReply, wantAMIRead: true},
		{name: "unavailable then legacy bare AMI read", first: unavailableReply, second: legacyAMIReply, wantCode: awserrors.ErrorServiceUnavailable},
		{name: "unavailable with no launch subscriber", first: unavailableReply, second: nil, wantCode: awserrors.ErrorServiceUnavailable},
		{name: "subnet not found then AMI read", first: subnetReply, second: amiReadReply, wantCode: awserrors.ErrorInvalidSubnetIDNotFound},
		{name: "AMI read then subnet not found", first: amiReadReply, second: subnetReply, wantAMIRead: true},
		{name: "AMI not found then AMI read", first: notFoundReply, second: amiReadReply, wantCode: awserrors.ErrorInvalidAMIIDNotFound},
		{name: "AMI read then AMI not found", first: amiReadReply, second: notFoundReply, wantCode: awserrors.ErrorInvalidAMIIDNotFound},
		{name: "capacity then AMI read", first: capacityReply, second: amiReadReply, wantCode: awserrors.ErrorInsufficientInstanceCapacity},
		{name: "AMI read then capacity", first: amiReadReply, second: capacityReply, wantCode: awserrors.ErrorInsufficientInstanceCapacity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, nc := startTestNATSServer(t)
			cluster := serveTwoNodes(t, nc, tc.first, tc.second)

			_, err := distributeInstances(context.Background(), amiReadInput(2, 2), nc, "test-account", 2)

			require.Error(t, err)
			code, message, ok := awserrors.ResolveErrorDetail(err)
			require.True(t, ok, "unresolvable error: %v", err)
			assert.Equal(t, tc.wantAMIRead, ebsmetadata.IsAMIReadError(err), "selected %v", err)
			if tc.wantAMIRead {
				assert.Equal(t, awserrors.ErrorServerInternal, code)
				assert.Equal(t, amiReadMessage(t), message)
			} else {
				assert.Equal(t, tc.wantCode, code)
			}
			cluster.mu.Lock()
			defer cluster.mu.Unlock()
			for node, reply := range map[string][]byte{"node-a": tc.first, "node-b": tc.second} {
				if reply != nil {
					assert.Equal(t, 1, cluster.launches[node], "one launch on %s", node)
				}
			}
		})
	}
}

// A launch that meets MinCount succeeds despite a node's AMI read failure. One
// that falls short rolls back the launched instance and answers the read failure.
func TestDistributeInstances_AMIReadFailureMinCount(t *testing.T) {
	t.Parallel()
	launched := spreadReservation(t, "r-a", "i-0123456789abcdef0")
	cases := []struct {
		name       string
		minCount   int64
		wantErr    bool
		wantRolled []string
	}{
		{name: "meets MinCount", minCount: 1},
		{name: "below MinCount", minCount: 2, wantErr: true, wantRolled: []string{"i-0123456789abcdef0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, nc := startTestNATSServer(t)
			cluster := serveTwoNodes(t, nc, launched, amiReadReply)

			reservation, err := distributeInstances(context.Background(), amiReadInput(tc.minCount, 2), nc, "test-account", 2)

			if tc.wantErr {
				require.Error(t, err)
				assert.True(t, ebsmetadata.IsAMIReadError(err), "selected %v", err)
			} else {
				require.NoError(t, err)
				require.Len(t, reservation.Instances, 1)
				assert.Equal(t, "i-0123456789abcdef0", aws.StringValue(reservation.Instances[0].InstanceId))
			}
			cluster.mu.Lock()
			defer cluster.mu.Unlock()
			assert.Equal(t, tc.wantRolled, cluster.terminated)
			assert.Equal(t, map[string]int{"node-a": 1, "node-b": 1}, cluster.launches)
		})
	}
}

// Spread placement applies the same selection in reserved-node order, and
// still rolls back and releases every reserved node.
func TestDistributeInstancesSpread_AMIReadFailurePrecedence(t *testing.T) {
	t.Parallel()
	launched := spreadReservation(t, "r-a", "i-0123456789abcdef0")
	cases := []struct {
		name          string
		first, second []byte
		wantCode      string
		wantAMIRead   bool
		wantRolled    []string
	}{
		{name: "unavailable then AMI read", first: unavailableReply, second: amiReadReply, wantAMIRead: true},
		{name: "AMI read then other ServerInternal message", first: amiReadReply, second: otherInternal, wantAMIRead: true},
		{name: "other ServerInternal message then AMI read", first: otherInternal, second: amiReadReply, wantAMIRead: true},
		{name: "launched then AMI read", first: launched, second: amiReadReply, wantAMIRead: true, wantRolled: []string{"i-0123456789abcdef0"}},
		{name: "unavailable then legacy bare AMI read", first: unavailableReply, second: legacyAMIReply, wantCode: awserrors.ErrorServiceUnavailable},
		{name: "subnet not found then AMI read", first: subnetReply, second: amiReadReply, wantCode: awserrors.ErrorInvalidSubnetIDNotFound},
		{name: "key pair not found then AMI read", first: keyPairReply, second: amiReadReply, wantCode: awserrors.ErrorInvalidKeyPairNotFound},
		{name: "AMI read then key pair not found", first: amiReadReply, second: keyPairReply, wantCode: awserrors.ErrorInvalidKeyPairNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, nc := startTestNATSServer(t)
			h := mockSpreadCluster(t, nc,
				map[string]int{"node-1": 2, "node-2": 2},
				[]string{"node-1", "node-2"},
				map[string][]byte{"node-1": tc.first, "node-2": tc.second}, "")

			_, err := distributeInstancesSpread(context.Background(), spreadInput(2, 2), nc, "test-account", "my-spread", 2)

			require.Error(t, err)
			code, message, ok := awserrors.ResolveErrorDetail(err)
			require.True(t, ok, "unresolvable error: %v", err)
			assert.Equal(t, tc.wantAMIRead, ebsmetadata.IsAMIReadError(err), "selected %v", err)
			if tc.wantAMIRead {
				assert.Equal(t, amiReadMessage(t), message)
			} else {
				assert.Equal(t, tc.wantCode, code)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			assert.False(t, h.finalizeCalled, "a short launch must not be finalized")
			assert.Equal(t, tc.wantRolled, h.terminatedIDs)
			require.Len(t, h.releaseInputs, 1)
			assert.Equal(t, []string{"node-1", "node-2"}, h.releaseInputs[0].Nodes)
			assert.Equal(t, map[string]int64{"node-1": 1, "node-2": 1}, h.launchCounts)
		})
	}
}

// A cluster placement group launches on one node and passes its AMI read
// failure through with the fixed reason.
func TestDistributeInstancesCluster_PassesAMIReadFailureThrough(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)
	statusSub, err := nc.Subscribe("spinifex.node.status", func(msg *nats.Msg) {
		data, _ := json.Marshal(types.NodeStatusResponse{Node: "node-1", InstanceTypes: []types.InstanceTypeCap{{Name: "t3.micro", Available: 2}}})
		_ = nc.Publish(msg.Reply, data)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = statusSub.Unsubscribe() })
	reserveSub, err := nc.QueueSubscribe("ec2.ReserveClusterNode", "spinifex-workers", func(msg *nats.Msg) {
		_ = msg.Respond([]byte(`{"target_node":"node-1"}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reserveSub.Unsubscribe() })
	launchSub, err := nc.Subscribe("ec2.RunInstances.t3.micro.node-1", func(msg *nats.Msg) {
		_ = msg.Respond(amiReadReply)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = launchSub.Unsubscribe() })
	require.NoError(t, nc.Flush())

	_, err = distributeInstancesCluster(context.Background(), amiReadInput(1, 1), nc, "test-account", "my-cluster-group", 1)

	require.Error(t, err)
	assert.True(t, ebsmetadata.IsAMIReadError(err), "selected %v", err)
	_, message, _ := awserrors.ResolveErrorDetail(err)
	assert.Equal(t, amiReadMessage(t), message)
}
