package cli

import (
	"context"
	"errors"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// newSpreadDrain is a two-node formation rolling back from level 4 to 3, with
// each vpcd answering status from statuses.
func newSpreadDrain(t *testing.T, statuses func(rev uint64) map[string]projection.EndpointProxyStatus) *gatewaySpreadDrain {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "feature-level-spread-test"})
	require.NoError(t, err)
	store := featurelevel.NewStore(kv)
	members := []featurelevel.Member{
		{Node: "n1", Level: featurelevel.GatewaySpread, Current: true},
		{Node: "n2", Level: featurelevel.GatewaySpread, Current: true},
	}
	_, _, err = store.Advance(t.Context(), members)
	require.NoError(t, err)
	_, rev, err := store.StartRollback(t.Context(), featurelevel.GatewaySpread-1, featurelevel.Build)
	require.NoError(t, err)
	byNode := statuses(rev)
	return &gatewaySpreadDrain{store: store, nodes: []string{"n1", "n2"},
		proxy: func(_ context.Context, node string) (projection.EndpointProxyStatus, error) {
			st, ok := byNode[node]
			if !ok {
				return projection.EndpointProxyStatus{}, errors.New("no reply")
			}
			return st, nil
		}}
}

func TestGatewaySpreadDrain_DrainsOnceEveryVpcdObservedTheRollback(t *testing.T) {
	t.Parallel()
	d := newSpreadDrain(t, func(rev uint64) map[string]projection.EndpointProxyStatus {
		return map[string]projection.EndpointProxyStatus{"n1": {Node: "n1", LevelRevision: rev}, "n2": {Node: "n2", LevelRevision: rev}}
	})
	n, err := d.check(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
}

// A vpcd that has not observed the rollback may still write per-VPC
// priorities, so the rollback must not finish; a silent vpcd is the same.
func TestGatewaySpreadDrain_FailsWhileAVpcdIsBehindOrSilent(t *testing.T) {
	t.Parallel()
	cases := map[string]func(rev uint64) map[string]projection.EndpointProxyStatus{
		"behind": func(rev uint64) map[string]projection.EndpointProxyStatus {
			return map[string]projection.EndpointProxyStatus{"n1": {Node: "n1", LevelRevision: rev}, "n2": {Node: "n2", LevelRevision: rev - 1}}
		},
		"gateway ports outside the legacy order": func(rev uint64) map[string]projection.EndpointProxyStatus {
			return map[string]projection.EndpointProxyStatus{"n1": {Node: "n1", LevelRevision: rev}, "n2": {Node: "n2", LevelRevision: rev, GatewayOrderPending: 2}}
		},
		"silent": func(rev uint64) map[string]projection.EndpointProxyStatus {
			return map[string]projection.EndpointProxyStatus{"n1": {Node: "n1", LevelRevision: rev}}
		},
	}
	for name, statuses := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := newSpreadDrain(t, statuses).check(t.Context())
			require.Error(t, err)
		})
	}
}

func TestGatewaySpreadDrain_UnconnectedFails(t *testing.T) {
	t.Parallel()
	_, err := (&gatewaySpreadDrain{}).check(t.Context())
	require.Error(t, err)
}

// vpcds with different chassis orders cannot agree on the legacy priorities, so
// the drain fails and names them rather than waiting forever.
func TestGatewaySpreadDrain_FailsOnDifferentChassisOrders(t *testing.T) {
	t.Parallel()
	d := newSpreadDrain(t, func(rev uint64) map[string]projection.EndpointProxyStatus {
		return map[string]projection.EndpointProxyStatus{
			"n1": {Node: "n1", LevelRevision: rev, GatewayChassis: []string{"a", "b"}},
			"n2": {Node: "n2", LevelRevision: rev, GatewayChassis: []string{"stale", "a", "b"}},
		}
	})
	_, err := d.check(t.Context())
	require.ErrorContains(t, err, "chassis order")
}

// Before a rollback below level 4 is recorded, every vpcd must answer with the
// same chassis order; a silent vpcd or a differing order refuses to start.
func TestGatewaySpreadDrain_Precheck(t *testing.T) {
	t.Parallel()
	ok := newSpreadDrain(t, func(uint64) map[string]projection.EndpointProxyStatus {
		return map[string]projection.EndpointProxyStatus{"n1": {GatewayChassis: []string{"a", "b"}}, "n2": {GatewayChassis: []string{"a", "b"}}}
	})
	require.NoError(t, ok.precheck(t.Context()))

	differ := newSpreadDrain(t, func(uint64) map[string]projection.EndpointProxyStatus {
		return map[string]projection.EndpointProxyStatus{"n1": {GatewayChassis: []string{"a", "b"}}, "n2": {GatewayChassis: []string{"x", "a", "b"}}}
	})
	require.ErrorContains(t, differ.precheck(t.Context()), "chassis order")

	silent := newSpreadDrain(t, func(uint64) map[string]projection.EndpointProxyStatus {
		return map[string]projection.EndpointProxyStatus{"n1": {GatewayChassis: []string{"a"}}}
	})
	require.Error(t, silent.precheck(t.Context()))
	require.Error(t, (&gatewaySpreadDrain{}).precheck(t.Context()))
}
