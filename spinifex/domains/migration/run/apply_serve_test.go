package run

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The daemon writes the results snapshots of its apply: an earlier write of
// the apply and then the final record.
func TestTheDaemonWritesTheResultsOfItsApply(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	dest := newFakeDest()
	newTofuModel(dest, w, resWeb)
	copiedRoleJob(h)

	scanAndJoin(t.Context(), e)

	rev, _ := h.revisions()
	require.Eventually(t, func() bool {
		st, err := h.store.GetMigrationStatus(t.Context(), testAccount, testMigID)
		return err == nil && st.ResultsRevision == rev
	}, 5*time.Second, 5*time.Millisecond, "the final record is written")
	st, err := h.store.GetMigrationStatus(t.Context(), testAccount, testMigID)
	require.NoError(t, err)
	assert.Equal(t, StatusSucceeded, st.Status)
	assert.NotZero(t, st.PrevRevision, "an earlier write of the apply was written before the final one")
	assert.Less(t, st.PrevRevision, rev)
	page, err := h.store.GetResultsPage(t.Context(), testAccount, testMigID, "")
	require.NoError(t, err)
	assert.Equal(t, rev, page.Revision)
	require.Len(t, page.Applied, 1)
	assert.Equal(t, resWeb.addr(), page.Applied[0].Address)
	assert.NotEmpty(t, page.Applied[0].ID)
	assert.Equal(t, 1, dest.createCount(resWeb.addr()))
}
