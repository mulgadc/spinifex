package cli

import (
	"bytes"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	"github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verifies: ADR-0006:S5.
func TestGatewayLBDrainFailsBeforeConnect(t *testing.T) {
	t.Parallel()
	_, err := (&gatewayLBDrain{}).check(t.Context())
	require.Error(t, err)
}

// Only a gateway load balancer and a GENEVE target group count; an NLB, a TCP
// group, a listener and the name claim do not. Verifies: ADR-0006:S5.
func TestGatewayLBDrainCountsStoredRecords(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	putRaw(t, js, elbv2.KVBucketELBv2, "lb.lb-1", `{"type":"gateway"}`)
	putRaw(t, js, elbv2.KVBucketELBv2, "lb.lb-2", `{"type":"network"}`)
	putRaw(t, js, elbv2.KVBucketELBv2, "tg.tg-1", `{"protocol":"GENEVE"}`)
	putRaw(t, js, elbv2.KVBucketELBv2, "tg.tg-2", `{"protocol":"TCP"}`)
	putRaw(t, js, elbv2.KVBucketELBv2, "listener.l-1", `{"type":"gateway","protocol":"GENEVE"}`)
	putRaw(t, js, elbv2.KVBucketELBv2, "lbname.x", `lb-1`)

	var out bytes.Buffer
	d := &gatewayLBDrain{}
	d.connect(js, &out)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Contains(t, out.String(), "1 load balancer(s), 1 GENEVE target group(s)")
	assert.Contains(t, out.String(), "before rolling back")
}

// A record that cannot be decoded fails the drain rather than reading as zero.
// Verifies: ADR-0006:S5.
func TestGatewayLBDrainFailsOnUndecodableRecord(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	putRaw(t, js, elbv2.KVBucketELBv2, "lb.lb-1", `not json`)
	d := &gatewayLBDrain{}
	d.connect(js, nil)
	n, err := d.check(t.Context())
	require.ErrorContains(t, err, "decode lb.lb-1")
	assert.Zero(t, n)
}

// A formation that never created the bucket has nothing to drain, and the
// drain must not create it. Verifies: ADR-0006:S5.
func TestGatewayLBDrainMissingBucketIsEmpty(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	d := &gatewayLBDrain{}
	d.connect(js, nil)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	_, err = js.KeyValue(t.Context(), elbv2.KVBucketELBv2)
	assert.ErrorIs(t, err, jetstream.ErrBucketNotFound)
	for _, bucket := range []string{vpcendpointservice.KVBucketEndpointServices, vpcendpoint.KVBucketVpcEndpoints, routetable.KVBucketRouteTables} {
		_, err = js.KeyValue(t.Context(), bucket)
		assert.ErrorIs(t, err, jetstream.ErrBucketNotFound, bucket)
	}
}

// An endpoint service and each of its connections hold the rollback, also
// after every load balancer is gone. Verifies: ADR-0006:S5.
func TestGatewayLBDrainCountsEndpointServices(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	putRaw(t, js, vpcendpointservice.KVBucketEndpointServices, "svc.vpce-svc-1", `{"service_id":"vpce-svc-1"}`)
	putRaw(t, js, vpcendpointservice.KVBucketEndpointServices, "conn.vpce-svc-1.vpce-1", `{"endpoint_id":"vpce-1"}`)
	putRaw(t, js, vpcendpointservice.KVBucketEndpointServices, "conn.vpce-svc-1.vpce-2", `{"endpoint_id":"vpce-2"}`)

	var out bytes.Buffer
	d := &gatewayLBDrain{}
	d.connect(js, &out)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Contains(t, out.String(), "1 endpoint service(s), 2 endpoint connection(s)")
}

// A gateway load balancer endpoint holds the rollback in any state, also with
// no connection left; an interface endpoint, a claim and a token do not.
// Verifies: ADR-0006:S5.
func TestGatewayLBDrainCountsEndpoints(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	putRaw(t, js, vpcendpoint.KVBucketVpcEndpoints, "acct.vpce-1", `{"id":"vpce-1","type":"GatewayLoadBalancer","state":"available"}`)
	putRaw(t, js, vpcendpoint.KVBucketVpcEndpoints, "acct.vpce-2", `{"id":"vpce-2","type":"GatewayLoadBalancer","state":"deleting"}`)
	putRaw(t, js, vpcendpoint.KVBucketVpcEndpoints, "acct.vpce-3", `{"id":"vpce-3","type":"Interface","state":"available"}`)
	putRaw(t, js, vpcendpoint.KVBucketVpcEndpoints, "token.acct.ab", `{"vpce_id":"vpce-1"}`)

	var out bytes.Buffer
	d := &gatewayLBDrain{}
	d.connect(js, &out)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Contains(t, out.String(), "2 endpoint(s)")
}

// A route that names an endpoint and an internet gateway association hold the
// rollback; other routes and subnet associations do not. Verifies: ADR-0006:S5.
func TestGatewayLBDrainCountsEndpointRouting(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	putRaw(t, js, routetable.KVBucketRouteTables, "acct.rtb-1", `{"routes":[{"gateway_id":"local"},{"vpc_endpoint_id":"vpce-1"},{"vpc_endpoint_id":"vpce-1"}],"associations":[{"subnet_id":"subnet-1"}]}`)
	putRaw(t, js, routetable.KVBucketRouteTables, "acct.rtb-2", `{"routes":[{"gateway_id":"igw-1"}],"associations":[{"gateway_id":"igw-1"}]}`)

	var out bytes.Buffer
	d := &gatewayLBDrain{}
	d.connect(js, &out)
	n, err := d.check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Contains(t, out.String(), "2 endpoint route(s), 1 gateway route table association(s)")
}

// An undecodable route table fails the drain rather than reading as zero.
// Verifies: ADR-0006:S5.
func TestGatewayLBDrainFailsOnUndecodableRouteTable(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	putRaw(t, js, routetable.KVBucketRouteTables, "acct.rtb-1", `not json`)
	d := &gatewayLBDrain{}
	d.connect(js, nil)
	_, err := d.check(t.Context())
	require.ErrorContains(t, err, "decode route table acct.rtb-1")
}
