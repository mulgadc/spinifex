//go:build e2e

package multinode

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeClock advances only when the code under test pauses or a probe costs time.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func TestPingUntilExcludesFirstFailHook(t *testing.T) {
	clk := &fakeClock{now: time.Unix(0, 0)}
	calls := 0
	res := pingUntil(45*time.Second, func(time.Duration) (string, bool) {
		calls++
		clk.Advance(3 * time.Second)
		return "out", calls == 3
	}, func() { clk.Advance(60 * time.Second) }, clk.Now, clk.Advance)
	assert.True(t, res.converged, "a 60 s diagnostic must not eat the 45 s datapath budget")
	assert.Equal(t, 3, res.attempts)
	assert.Equal(t, 13*time.Second, res.elapsed, "3 attempts of 3 s and 2 pauses of 2 s, without the hook")
}

func TestPingUntilRejectsLateSuccess(t *testing.T) {
	clk := &fakeClock{now: time.Unix(0, 0)}
	var lefts []time.Duration
	res := pingUntil(10*time.Second, func(left time.Duration) (string, bool) {
		lefts = append(lefts, left)
		if len(lefts) == 1 {
			clk.Advance(7 * time.Second)
			return "loss", false
		}
		clk.Advance(5 * time.Second)
		return "ok", true
	}, nil, clk.Now, clk.Advance)
	assert.False(t, res.converged, "a success that completes after the deadline does not count")
	assert.Equal(t, []time.Duration{10 * time.Second, time.Second}, lefts, "each attempt gets only the time left")
	assert.Equal(t, 2, res.attempts, "no attempt starts once the budget is spent")
}
