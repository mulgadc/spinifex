package daemon

import "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"

//test:in-package — an export_test.go is in-package by definition; that is the
//whole of what it does. The tests using these live in daemon_test.

// The membership predicates, exported for the external test package. They are
// unexported in production because nothing outside the package should be
// deciding which set an instance is in, but they are worth testing directly:
// the key prefix used to answer this and could not be wrong, and these can.
var (
	OperatorStopped = operatorStopped
	RunsOn          = runsOn
)

// WriteRunningSetOf snapshots vms and writes the snapshot, for tests that hold
// no manager lock around vms.
func (m *JetStreamManager) WriteRunningSetOf(nodeID, az string, vms map[string]*vm.VM) RunningSetResult {
	return m.WriteRunningSet(nodeID, snapshotRunningSet(nodeID, az, vms))
}
