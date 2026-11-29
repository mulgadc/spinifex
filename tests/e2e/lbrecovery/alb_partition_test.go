//go:build e2e

package lbrecovery

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partitionSettle is how long the healed cluster is watched before the count is
// final. Two record repair sweeps and several reconcile passes fit in it, so a
// rejoining node that keeps a copy it no longer owns is still running it here.
const partitionSettle = 3 * time.Minute

// lbVMPollInterval is how often the two-copies watch samples every node.
const lbVMPollInterval = 3 * time.Second

// runALBSurvivesItsHostPartitioned cuts the load balancer's node off the
// cluster's NATS while its services, its QEMU and the data plane stay up.
//
// The LB VM has no EBS volume, so no volume lease stops it on the cut-off node.
// Survivors relaunch it, and the question is whether two copies with one MAC
// address ever serve at once: during the cut, or for good after the heal.
func runALBSurvivesItsHostPartitioned(t *testing.T, fix *Fixture) {
	harness.Phase(t, "A Load Balancer Survives Its Host Being Partitioned")

	f := setupALBFixture(t, fix)
	victim := f.Host
	observer := lbrSurvivor(t, fix, victim)
	harness.Detail(t, "victim_node", victim.Name, "observer_node", observer.Name)

	harness.Step(t, "prove the name serves traffic before anything is broken")
	lbrRequireServing(t, fix, observer, harness.Node{}, f, "before the partition", 90*time.Second)

	watch := newLBVMWatch(t, fix, f.SysInstanceID)
	defer watch.stop()

	heal := harness.PartitionPeerPorts(t, fix.Cluster, victim, harness.NATSPorts)
	healed := false
	t.Cleanup(func() {
		if !healed {
			heal()
		}
	})

	harness.Step(t, "wait for a survivor to claim and relaunch the load balancer")
	var hosting []harness.Node
	require.Eventuallyf(t, func() bool {
		hosting = harness.InstanceHostingNodes(t, fix.Cluster, f.SysInstanceID, []string{victim.Name})
		return len(hosting) > 0
	}, albRecoveryBudget, 15*time.Second,
		"the load balancer's guest %s never came back on a survivor while %s was partitioned\n%s",
		f.SysInstanceID, victim.Name, lbrWhy(t, fix, victim, f))
	require.Lenf(t, hosting, 1, "the load balancer is running on more than one survivor: %v",
		lbrNodeNames(hosting))
	harness.Detail(t, "recovered_onto", hosting[0].Name)

	harness.Step(t, "heal the partition")
	heal()
	healed = true
	fix.Cluster.WaitNATSPeers(t, len(fix.Cluster.Nodes)-1,
		harness.WithTimeout(3*time.Minute), harness.WithPoll(2*time.Second))

	harness.Step(t, "watch the healed cluster for %s and require one copy of %s", partitionSettle, f.SysInstanceID)
	time.Sleep(partitionSettle)
	after := harness.InstanceHostingNodes(t, fix.Cluster, f.SysInstanceID, nil)
	require.Lenf(t, after, 1,
		"the load balancer %s runs on %v after %s rejoined; a rejoining node must stop a copy the record assigns elsewhere",
		f.SysInstanceID, lbrNodeNames(after), victim.Name)
	assert.NotEqualf(t, victim.Name, after[0].Name,
		"the load balancer is on %s again, so the survivor's copy was the one dropped", victim.Name)

	lbrRequireNoStaleTap(t, victim, f)

	harness.Step(t, "the name still serves traffic with %s back in the cluster", victim.Name)
	lbrRequireServing(t, fix, observer, harness.Node{}, f, "after the partition healed", 3*time.Minute)

	watch.stop()
	watch.requireNeverTwoCopies(t)
}

// lbVMWatch samples which nodes run a guest for as long as the scenario lasts,
// because a point-in-time count cannot see a second copy between its samples.
type lbVMWatch struct {
	stopOnce sync.Once
	done     chan struct{}
	finished chan struct{}

	mu         sync.Mutex
	worst      []string
	samples    int
	failures   int
	unobserved int
	silent     map[string]int
}

func newLBVMWatch(t *testing.T, fix *Fixture, instanceID string) *lbVMWatch {
	t.Helper()
	w := &lbVMWatch{done: make(chan struct{}), finished: make(chan struct{}), silent: map[string]int{}}
	go func() {
		defer close(w.finished)
		ticker := time.NewTicker(lbVMPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-ticker.C:
				hosting, unanswered := harness.InstanceHostingNodesObserved(fix.Cluster, instanceID)
				w.mu.Lock()
				w.samples++
				if len(unanswered) > 0 {
					w.unobserved++
					for _, name := range unanswered {
						w.silent[name]++
					}
				}
				if len(hosting) > 1 {
					w.failures++
					if len(hosting) > len(w.worst) {
						w.worst = lbrNodeNames(hosting)
					}
				}
				w.mu.Unlock()
			}
		}
	}()
	return w
}

func (w *lbVMWatch) stop() {
	w.stopOnce.Do(func() {
		close(w.done)
		<-w.finished
	})
}

func (w *lbVMWatch) requireNeverTwoCopies(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	require.Positivef(t, w.samples, "the two-copies watch took no samples, so it proved nothing")
	harness.Detail(t, "two_copies_samples", fmt.Sprintf("%d", w.samples),
		"two_copies_unobserved", fmt.Sprintf("%d", w.unobserved))
	// A sample missing a node cannot show two copies, so too many of them would
	// pass the watch without evidence. One in twenty allows for SSH noise.
	require.LessOrEqualf(t, w.unobserved*20, w.samples,
		"%d of %d samples missed a node (%v), so the watch cannot show the LB VM never ran twice",
		w.unobserved, w.samples, w.silent)
	require.Zerof(t, w.failures,
		"the load balancer ran on more than one node in %d of %d samples, worst case %v; "+
			"two LB VMs with one MAC address split the data path",
		w.failures, w.samples, w.worst)
}
