package viperblock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// surrenderAndFence lapses the lease on cfg's only export with no other node
// involved, as a stalled lease store does, and waits for the fence to finish.
func surrenderAndFence(t *testing.T, cfg *Config) uint64 {
	t.Helper()
	lease := cfg.MountedVolumes[0].Lease
	generation := lease.generation
	lease.surrender(t.Context())
	require.Eventually(t, func() bool {
		cfg.mu.Lock()
		defer cfg.mu.Unlock()
		return len(cfg.MountedVolumes) == 0
	}, 10*time.Second, 10*time.Millisecond, "the surrender must fence the export")
	return generation
}

// After a surrender that no other node followed, the fencing node still holds
// the volume's unsealed writes and can take the lease again at a later
// generation. These are the two facts a restart in place depends on.
func TestVolumeFence_ASurrenderWithNoNewOwnerCanBeReacquiredHere(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	const volumeName = "vol-surrendered"
	cfg := fencedConfig(t, natsURL, "node-a", volumeName)

	before := surrenderAndFence(t, cfg)

	held, err := cfg.unsealedWritesHeld(t.Context(), []string{volumeName})
	require.NoError(t, err)
	assert.Equal(t, []string{volumeName}, held, "the marker still names this node, so no other node mounted the volume")

	again, err := cfg.acquireVolumeLease(t.Context(), volumeName)
	require.NoError(t, err, "a lease nobody else took is this node's to take again")
	assert.Greater(t, again.generation, before, "the restart writes under a newer generation than the fenced writer")
	cfg.releaseVolumeLease(t.Context(), again)
}

// When another node took the lease after the surrender, the fencing node's
// acquire is refused, so a restart here cannot become a second writer.
func TestVolumeFence_ASurrenderAnotherNodeFollowedIsNotReacquiredHere(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	const volumeName = "vol-surrendered-taken"
	cfg := fencedConfig(t, natsURL, "node-a", volumeName)

	surrenderAndFence(t, cfg)
	winner := newTestLeases(t, natsURL, "node-b")
	require.NoError(t, winner.kv.Delete(t.Context(), volumeName), "the entry expires on its TTL")
	won, err := winner.acquire(t.Context(), volumeName)
	require.NoError(t, err)
	t.Cleanup(func() { winner.release(t.Context(), won) })

	_, err = cfg.acquireVolumeLease(t.Context(), volumeName)
	assert.ErrorIs(t, err, errVolumeLeaseHeld)
}
