package viperblock

import (
	"os"
	"testing"
	"time"
)

// productionLeaseReplyGrace is the grace before TestMain shortens it.
var productionLeaseReplyGrace = leaseReplyGrace

// An embedded server answers a lease read once, so every read would wait out
// the whole grace for a second answer. Set before any test runs, so no test
// races the write; a test that needs another grace sets it with overrideWait.
func TestMain(m *testing.M) {
	leaseReplyGrace = 20 * time.Millisecond
	os.Exit(m.Run())
}

// overrideWait sets a package timing variable for one test and restores it
// after. Never call it from a parallel test, or for a variable that a goroutine
// left behind by an earlier test can still read.
func overrideWait(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	was := *v
	*v = d
	t.Cleanup(func() { *v = was })
}
