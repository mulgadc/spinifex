package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verifies: ADR-0006:S5.
func TestInterfaceRouteDrainFailsBeforeConnect(t *testing.T) {
	t.Parallel()
	_, err := (&interfaceRouteDrain{}).check(t.Context())
	require.Error(t, err)
}

// Verifies: ADR-0006:S5.
func TestInterfaceRouteDrainSumsAndNamesEachCount(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	d := &interfaceRouteDrain{routes: counted(2), disabled: counted(3), rows: nbRows(4, 1, 1), out: &out}

	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 11, n)
	assert.Contains(t, out.String(), "2 route(s) naming a network interface, 3 interface(s)")
	assert.Contains(t, out.String(), "4 interface-route row(s), 1 source/destination guard(s), 1 port(s) with only a MAC lock")
	assert.Contains(t, out.String(), "Delete every route to a network interface")
	assert.Contains(t, out.String(), "Set SourceDestCheck to true")

	out.Reset()
	d = &interfaceRouteDrain{routes: counted(0), disabled: counted(0), rows: nbRows(0, 0, 0), out: &out}
	n, err = d.check(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.NotContains(t, out.String(), "before rolling back")
}

// A count that cannot be read must fail the drain, never read as zero.
// Verifies: ADR-0006:S5.
func TestInterfaceRouteDrainReturnsEachCountError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	failed := func(context.Context) (int, error) { return 0, boom }
	failedRows := func(context.Context) (projection.EndpointProxyStatus, error) {
		return projection.EndpointProxyStatus{}, boom
	}
	for name, d := range map[string]*interfaceRouteDrain{
		"count interface routes":                   {routes: failed, disabled: counted(0), rows: nbRows(0, 0, 0)},
		"count disabled source/destination checks": {routes: counted(0), disabled: failed, rows: nbRows(0, 0, 0)},
		"count interface-route rows":               {routes: counted(0), disabled: counted(0), rows: failedRows},
	} {
		n, err := d.check(t.Context())
		require.ErrorIs(t, err, boom, name)
		assert.Contains(t, err.Error(), name)
		assert.Zero(t, n, name)
	}
}

// A stored route naming an interface and an interface with the check false
// each count; other routes, an explicit true and an absent field do not.
// Verifies: ADR-0006:S5.
func TestInterfaceRouteDrainCountsStoredRecords(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	const acct = "000000000042"

	putRaw(t, js, routetable.KVBucketRouteTables, acct+".rtb-1", `{"routes":[{"destination_cidr_block":"10.0.0.0/16","gateway_id":"local"},{"destination_cidr_block":"0.0.0.0/0","network_interface_id":"eni-1"},{"destination_cidr_block":"10.1.0.0/16","transit_gateway_id":"tgw-1"}]}`)
	putRaw(t, js, ec2vpc.KVBucketENIs, acct+".eni-1", `{"network_interface_id":"eni-1","source_dest_check":false}`)
	putRaw(t, js, ec2vpc.KVBucketENIs, acct+".eni-2", `{"network_interface_id":"eni-2","source_dest_check":true}`)
	putRaw(t, js, ec2vpc.KVBucketENIs, acct+".eni-3", `{"network_interface_id":"eni-3"}`)

	var out bytes.Buffer
	d := &interfaceRouteDrain{}
	d.connect(js, nil, nil, &out)
	d.rows = nbRows(0, 0, 0)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Contains(t, out.String(), "1 route(s) naming a network interface, 1 interface(s)")
}

// A formation that never created the buckets has nothing to drain, and the
// drain must not create them. Verifies: ADR-0006:S5.
func TestInterfaceRouteDrainMissingBucketsAreEmpty(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	d := &interfaceRouteDrain{}
	d.connect(js, nil, nil, nil)
	d.rows = nbRows(0, 0, 0)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	_, err = js.KeyValue(t.Context(), ec2vpc.KVBucketENIs)
	assert.ErrorIs(t, err, jetstream.ErrBucketNotFound)
}

func nbRows(routes, guards, relaxed int) func(context.Context) (projection.EndpointProxyStatus, error) {
	return func(context.Context) (projection.EndpointProxyStatus, error) {
		return projection.EndpointProxyStatus{InterfaceRouteRows: routes, SourceDestGuards: guards, RelaxedPorts: relaxed}, nil
	}
}

// Rows that outlive their records still block the rollback, and the operator
// is told to run it again rather than to delete anything. Verifies: ADR-0006:S5.
func TestInterfaceRouteDrainBlocksOnRowsWithoutRecords(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	d := &interfaceRouteDrain{routes: counted(0), disabled: counted(0), rows: nbRows(2, 0, 1), out: &out}
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Contains(t, out.String(), "run the rollback again")
	assert.NotContains(t, out.String(), "Delete every route")
}

// The first vpcd at the level answers for the cluster; a node that does not
// answer or runs an older build is passed over, and no answer at all fails.
// Verifies: ADR-0006:S5.
func TestFirstVpcdCountPassesOverUnreadNodes(t *testing.T) {
	t.Parallel()
	replies := map[string]projection.EndpointProxyStatus{
		"n2": {Build: featurelevel.InterfaceRoutes - 1},
		"n3": {Build: featurelevel.InterfaceRoutes, InterfaceRouteRows: 7},
		"n4": {Build: featurelevel.InterfaceRoutes, InterfaceRouteRows: 9},
	}
	var asked []string
	ask := func(_ context.Context, node string) (projection.EndpointProxyStatus, error) {
		asked = append(asked, node)
		st, ok := replies[node]
		if !ok {
			return st, errors.New("no responders")
		}
		return st, nil
	}
	st, err := firstVpcdCount([]string{"n1", "n2", "n3", "n4"}, ask)(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 7, st.InterfaceRouteRows)
	assert.Equal(t, []string{"n1", "n2", "n3"}, asked)

	_, err = firstVpcdCount([]string{"n1", "n2"}, ask)(t.Context())
	require.ErrorContains(t, err, "vpcd on n1: no responders")
	require.ErrorContains(t, err, "vpcd on n2: reports build")
}
