package vm

// StateStore persists VM state to the per-node "running" bucket and the
// cluster-shared "stopped"/"terminated" buckets. The live implementation is a
// JetStream adapter in the daemon package; tests inject an in-memory fake.
type StateStore interface {
	// SaveRunningState writes the VMs currently running on the given node.
	// view runs its argument on the live map under the manager lock: copy
	// what is written inside it, and do every write after it returns.
	SaveRunningState(nodeID string, view func(func(map[string]*VM))) error
	// LoadRunningState returns the VMs persisted for the given node. The
	// bool reports whether a record exists: "no record" and "a record
	// holding no instances" both come back as an empty map, and only the
	// second is evidence that the node runs nothing.
	LoadRunningState(nodeID string) (map[string]*VM, bool, error)

	WriteStoppedInstance(id string, v *VM) error
	LoadStoppedInstance(id string) (*VM, error)
	DeleteStoppedInstance(id string) error
	ListStoppedInstances() ([]*VM, error)
	// ClaimStoppedInstance atomically removes id's record from the shared
	// store and returns the VM it held, so that at most one caller across
	// the cluster can ever win a race to (re)launch the same stopped
	// instance. Returns ErrStoppedInstanceClaimed if a concurrent caller
	// already claimed (or otherwise removed) the record.
	ClaimStoppedInstance(id string) (*VM, error)

	WriteTerminatedInstance(id string, v *VM) error
	ListTerminatedInstances() ([]*VM, error)
	DeleteTerminatedInstance(id string) error
	// UpdateTerminatedInstance atomically applies mutate to the current
	// record for id and writes it back using optimistic concurrency (CAS),
	// so a concurrent writer to the same record (e.g. two teardown-reaper
	// sweeps advancing different dependents) cannot clobber the other's
	// progress. Reports kvstore.ErrNotFound if no record exists for id, rather
	// than creating one: a record the reaper already retired must stay retired.
	UpdateTerminatedInstance(id string, mutate func(*VM)) (*VM, error)
}
