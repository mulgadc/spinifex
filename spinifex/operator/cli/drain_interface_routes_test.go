package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInterfaceRouteDrainFailsBeforeConnect(t *testing.T) {
	t.Parallel()
	_, err := (&interfaceRouteDrain{}).check(t.Context())
	require.Error(t, err)
}

func TestInterfaceRouteDrainSumsAndNamesEachCount(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	d := &interfaceRouteDrain{routes: counted(2), disabled: counted(3), out: &out}

	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	assert.Contains(t, out.String(), "2 route(s) naming a network interface, 3 interface(s)")
	assert.Contains(t, out.String(), "Delete every route to a network interface")
	assert.Contains(t, out.String(), "Set SourceDestCheck to true")

	out.Reset()
	d = &interfaceRouteDrain{routes: counted(0), disabled: counted(0), out: &out}
	n, err = d.check(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.NotContains(t, out.String(), "before rolling back")
}

// A count that cannot be read must fail the drain, never read as zero.
func TestInterfaceRouteDrainReturnsEachCountError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	failed := func(context.Context) (int, error) { return 0, boom }
	for name, d := range map[string]*interfaceRouteDrain{
		"count interface routes":                   {routes: failed, disabled: counted(0)},
		"count disabled source/destination checks": {routes: counted(0), disabled: failed},
	} {
		n, err := d.check(t.Context())
		require.ErrorIs(t, err, boom, name)
		assert.Contains(t, err.Error(), name)
		assert.Zero(t, n, name)
	}
}

// Against the stored records: a route naming an interface and an interface
// with the check false each count; other routes, an explicit true and an
// absent field do not.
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
	d.connect(js, &out)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Contains(t, out.String(), "1 route(s) naming a network interface, 1 interface(s)")
}

// A formation that never created the buckets has nothing to drain, and the
// drain must not create them.
func TestInterfaceRouteDrainMissingBucketsAreEmpty(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	d := &interfaceRouteDrain{}
	d.connect(js, nil)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	_, err = js.KeyValue(t.Context(), ec2vpc.KVBucketENIs)
	assert.ErrorIs(t, err, jetstream.ErrBucketNotFound)
}
