package daemon

import (
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An interface route forwards only through a running instance: a stopped,
// stopping or terminated one, or one with no record, cannot forward.
func TestRouteInstanceStates(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, jsm.InitKVBucket())
	require.NoError(t, jsm.InitTerminatedInstanceBucket())
	r := routeInstanceStates{states: jsm}

	for state, want := range map[vm.InstanceState]bool{
		vm.StateRunning: false, vm.StatePending: false,
		vm.StateStopping: true, vm.StateStopped: true, vm.StateTerminated: true,
	} {
		id := "i-" + string(state)
		rec := &vm.InstanceRecord{}
		rec.Metadata.Name = id
		rec.Status.Status = state
		require.NoError(t, jsm.WriteInstanceRecord(id, rec))
		got, err := r.InstanceStopped(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, got, state)
	}

	got, err := r.InstanceStopped(t.Context(), "i-absent")
	require.NoError(t, err)
	assert.True(t, got)

	_, err = routeInstanceStates{}.InstanceStopped(t.Context(), "i-x")
	require.Error(t, err)
}
