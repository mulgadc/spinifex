package vpcd

import (
	"context"
	"errors"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rowsFor is one gateway port's rows with the given priorities.
func rowsFor(vpcID string, prio map[string]int) []nbdb.GatewayChassis {
	lrp := topology.GatewayRouterPort(vpcID)
	var out []nbdb.GatewayChassis
	for c, p := range prio {
		out = append(out, nbdb.GatewayChassis{Name: lrp + "-" + c, ChassisName: c, Priority: p})
	}
	return out
}

// A port counts as pending until every row holds the order of the current
// view, in both directions; rows of other ports are ignored.
func TestGatewayOrderPending(t *testing.T) {
	chassis := []string{"node4", "node2", "node3", "node1"}
	legacy := topology.GatewayChassisPriorities("vpc-a", chassis, false)
	perVPC := topology.GatewayChassisPriorities("vpc-b", chassis, true)
	rows := append(rowsFor("vpc-a", legacy), rowsFor("vpc-b", perVPC)...)
	rows = append(rows, nbdb.GatewayChassis{Name: "lrp-other-node4", ChassisName: "node4", Priority: 1})
	list := func(context.Context) ([]nbdb.GatewayChassis, error) { return rows, nil }

	n, err := gatewayOrderPending(list, chassis, func() bool { return false })(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "below level 4, the per-VPC port is pending")

	n, err = gatewayOrderPending(list, chassis, func() bool { return true })(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "at level 4, the legacy port is pending")

	fail := func(context.Context) ([]nbdb.GatewayChassis, error) { return nil, errors.New("nb down") }
	_, err = gatewayOrderPending(fail, chassis, func() bool { return false })(t.Context())
	require.Error(t, err)
}
