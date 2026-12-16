package daemon

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// At the level, a gateway load balancer write is admitted only on an underlay
// that carries an internet-sized guest packet after encapsulation.
func TestGatewayLBAdmission_NeedsTheUnderlay(t *testing.T) {
	t.Parallel()
	_, store := levelManager(t)
	ctx := t.Context()
	rec, _, err := store.Advance(ctx, []featurelevel.Member{{Node: "a", Level: featurelevel.GatewayLoadBalancers, Current: true}})
	require.NoError(t, err)
	require.GreaterOrEqual(t, rec.Level, featurelevel.GatewayLoadBalancers)
	gate := featurelevel.NewGate(store)

	done, ok, err := gatewayLBAdmission(gate, true)(ctx)
	require.NoError(t, err)
	done()
	assert.True(t, ok)

	done, ok, err = gatewayLBAdmission(gate, false)(ctx)
	require.NoError(t, err)
	done()
	assert.False(t, ok)
}

func TestGatewayLBUnderlayFits(t *testing.T) {
	t.Parallel()
	assert.False(t, (&Daemon{}).gatewayLBUnderlayFits(), "no cluster config means a 1500-byte underlay")
	d := &Daemon{clusterConfig: &config.ClusterConfig{}}
	d.clusterConfig.Network.UnderlayMTU = 1626
	assert.True(t, d.gatewayLBUnderlayFits())
	d.clusterConfig.Network.IPSecEnabled = true
	assert.False(t, d.gatewayLBUnderlayFits())
}
