package vm

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
)

// errNoENISubnet is returned when a hot-plugged ENI has no subnet: its
// datapath answers with the subnet router's MAC, so it cannot be installed.
var errNoENISubnet = errors.New("ENI has no subnet")

// hotENIFact is what a hot-plugged ENI's datapath needs for a repair. It is
// kept in memory only; the daemon's ENI reconciler sets it again after a
// restart from the ENI records.
type hotENIFact struct {
	instanceID string
	mac        string
	subnetID   string
}

// hotENIFacts maps ENI ID to the facts of each hot-plugged ENI whose datapath
// is installed. Entries change only under the ENI's IMDS lock.
type hotENIFacts struct {
	mu    sync.Mutex
	byENI map[string]hotENIFact
}

func (f *hotENIFacts) set(eniID string, fact hotENIFact) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byENI == nil {
		f.byENI = make(map[string]hotENIFact)
	}
	f.byENI[eniID] = fact
}

func (f *hotENIFacts) drop(eniID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byENI, eniID)
}

func (f *hotENIFacts) get(eniID string) (hotENIFact, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fact, ok := f.byENI[eniID]
	return fact, ok
}

func (f *hotENIFacts) snapshot() map[string]hotENIFact {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.byENI)
}

// setupHotENITap puts a hot-plugged ENI's tap on br-imds with build, then
// installs its datapath. A failed install removes the tap again. A nil
// plumber (unit-test managers) is a noop.
func (m *Manager) setupHotENITap(instanceID, eniID, mac, subnetID string, build func(TapSpec) error, spec TapSpec) error {
	if m.deps.NetworkPlumber == nil {
		return nil
	}
	if subnetID == "" {
		return fmt.Errorf("%w: %s", errNoENISubnet, eniID)
	}
	if err := m.deps.NetworkPlumber.EnsureIMDSDatapathBridge(); err != nil {
		return fmt.Errorf("ensure IMDS bridge: %w", err)
	}
	if err := build(spec); err != nil {
		return fmt.Errorf("setup tap %s for eni %s on instance %s: %w", spec.Name, eniID, instanceID, err)
	}
	unlock := m.imdsLocks.lock(eniID)
	err := m.deps.NetworkPlumber.AttachIMDSDatapath(eniID, mac, subnetID)
	if err == nil {
		m.hotENIs.set(eniID, hotENIFact{instanceID: instanceID, mac: mac, subnetID: subnetID})
	}
	unlock()
	if err != nil {
		m.cleanupENITap(instanceID, eniID, spec.Name)
		return fmt.Errorf("install datapath for eni %s on instance %s: %w", eniID, instanceID, err)
	}
	return nil
}

// teardownENITap removes a hot-plugged ENI's datapath, then its tap, under the
// ENI's IMDS lock so a repair cannot re-create them. The detach is idempotent,
// so a tap that never had a datapath is safe.
func (m *Manager) teardownENITap(eniID, tapName string) error {
	if m.deps.NetworkPlumber == nil {
		return nil
	}
	unlock := m.imdsLocks.lock(eniID)
	defer unlock()
	m.hotENIs.drop(eniID)
	if err := m.deps.NetworkPlumber.DetachIMDSDatapath(eniID); err != nil {
		slog.Warn("IMDS: hot-plugged ENI datapath detach failed (continuing)", "eni", eniID, "err", err)
	}
	return m.deps.NetworkPlumber.CleanupTap(tapName)
}

// NoteHotENI records the facts of an attached hot-plugged ENI, so the repair
// loop can re-install its datapath. The daemon calls it after a restart, when
// the in-memory facts are gone.
func (m *Manager) NoteHotENI(instance *VM, eniID, mac, subnetID string) {
	if instance == nil || m.deps.NetworkPlumber == nil || mac == "" || subnetID == "" {
		return
	}
	unlock := m.imdsLocks.lock(eniID)
	defer unlock()
	m.hotENIs.set(eniID, hotENIFact{instanceID: instance.ID, mac: mac, subnetID: subnetID})
}
