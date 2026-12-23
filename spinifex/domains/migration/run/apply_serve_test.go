package run

import (
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	resFront = tofuRes{kind: "aws_lb", name: "front", attrs: map[string]any{"dns_name": "front-1.elb.example"}}
	resBack  = tofuRes{kind: "aws_lb", name: "back", attrs: map[string]any{"dns_name": "back-1.elb.example"}}
	resBare  = tofuRes{kind: "aws_lb", name: "front"}
)

// The endpoint is the DNS name of the first load balancer of the project,
// read from the final state of a generation that succeeds.
func TestTheDaemonSetsTheEndpointFromTheState(t *testing.T) {
	lbs := []generate.Planned{{Address: "aws_lb.front", Kind: "LoadBalancer"}, {Address: "aws_lb.back", Kind: "LoadBalancer"}}
	cases := []struct {
		name      string
		planned   []generate.Planned
		want      []tofuRes
		failApply bool
		endpoint  string
		status    string
	}{
		{name: "first load balancer", planned: lbs, want: []tofuRes{resWeb, resBack, resFront}, endpoint: "front-1.elb.example", status: StatusSucceeded},
		{name: "no load balancer", want: []tofuRes{resWeb}, status: StatusSucceeded},
		{name: "no DNS name", planned: lbs[:1], want: []tofuRes{resWeb, resBare}, status: StatusSucceeded},
		{name: "failed generation", planned: lbs, want: []tofuRes{resWeb, resFront}, failApply: true, status: StatusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.plan.Resources = append([]generate.Planned{{Address: "aws_instance.web", Kind: "Instance"}}, tc.planned...)
			e, w := applyExecutor(t, h, "node-a")
			m := newTofuModel(newFakeDest(), w, tc.want...)
			m.failApply = tc.failApply
			copiedRoleJob(h)

			scanAndJoin(t.Context(), e)

			rec := h.record()
			assert.Equal(t, tc.status, rec.Status)
			require.NotNil(t, rec.Checkpoint, "the generation settles with a checkpoint")
			assert.Equal(t, tc.endpoint, rec.Endpoint)
		})
	}
}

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
