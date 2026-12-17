package vpcendpointservice

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func connection(svcID, endpointID string) *ConnectionRecord {
	return &ConnectionRecord{ConnectionID: "vpce-con-" + endpointID, ServiceID: svcID, EndpointID: endpointID,
		State: ConnectionPending, GatewayLoadBalancerArns: []string{lbA}, LoadBalancerSubnet: "subnet-a"}
}

// Each endpoint of a node gets its own tag on the node's trunk. A repeated
// connect keeps the tag, and a disconnect frees it for the next endpoint.
func TestConnect_OneVLANPerEndpointOfANode(t *testing.T) {
	s, _, _ := newTestService(t)
	svcID := *create(t, s, lbA).ServiceId

	first, err := s.Connect(t.Context(), connection(svcID, "vpce-1"))
	require.NoError(t, err)
	second, err := s.Connect(t.Context(), connection(svcID, "vpce-2"))
	require.NoError(t, err)
	assert.NotZero(t, first.VLAN)
	assert.NotZero(t, second.VLAN)
	assert.NotEqual(t, first.VLAN, second.VLAN)

	again, err := s.Connect(t.Context(), connection(svcID, "vpce-1"))
	require.NoError(t, err)
	assert.Equal(t, first.VLAN, again.VLAN, "a redelivered connect keeps its tag")

	require.NoError(t, s.Disconnect(t.Context(), svcID, "vpce-1"))
	third, err := s.Connect(t.Context(), connection(svcID, "vpce-3"))
	require.NoError(t, err)
	assert.Equal(t, first.VLAN, third.VLAN, "the freed tag is used again")
}

// An endpoint with no subnet has no node, so it takes no tag.
func TestConnect_NoNodeNoVLAN(t *testing.T) {
	s, _, _ := newTestService(t)
	svcID := *create(t, s, lbA).ServiceId
	c := connection(svcID, "vpce-1")
	c.GatewayLoadBalancerArns, c.LoadBalancerSubnet = nil, ""
	got, err := s.Connect(t.Context(), c)
	require.NoError(t, err)
	assert.Zero(t, got.VLAN)
}
