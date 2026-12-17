package daemon

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A gateway load balancer write is admitted at the feature level on any
// underlay, and below it answers as a release without them does.
func TestGatewayLBAdmission_FollowsTheLevel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, below := levelManager(t)
	done, ok, err := gatewayLBAdmission(featurelevel.NewGate(below))(ctx)
	require.NoError(t, err)
	done()
	assert.False(t, ok)

	_, store := levelManager(t)
	rec, _, err := store.Advance(ctx, []featurelevel.Member{{Node: "a", Level: featurelevel.GatewayLoadBalancers, Current: true}})
	require.NoError(t, err)
	require.GreaterOrEqual(t, rec.Level, featurelevel.GatewayLoadBalancers)
	done, ok, err = gatewayLBAdmission(featurelevel.NewGate(store))(ctx)
	require.NoError(t, err)
	done()
	assert.True(t, ok)
}
