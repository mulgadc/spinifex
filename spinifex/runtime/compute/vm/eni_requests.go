package vm

import (
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
)

// ENIRequests tracks PCIe hot-plug slot allocation for a VM's hot-plugged ENIs.
// AvailableSlots is the free-list; AttachedByENIID maps eniID → slot for detach
// and post-restart reconciliation. Boot-time ENIs use fixed slots outside this pool.
//
// Read and change the fields only between Lock and Unlock. Unlock publishes a
// copy, and persistence reads only that copy, so a state write never waits for
// a hot-plug in progress and never reads a map that a hot-plug changes.
type ENIRequests struct {
	mu              sync.Mutex
	AvailableSlots  []int
	AttachedByENIID map[string]int

	saved atomic.Pointer[eniRequestsWire]
}

type eniRequestsWire struct {
	AvailableSlots  []int          `json:"available_slots"`
	AttachedByENIID map[string]int `json:"attached_by_eni_id"`
}

func (r *ENIRequests) Lock() { r.mu.Lock() }

func (r *ENIRequests) TryLock() bool { return r.mu.TryLock() }

// Unlock publishes the current slot state, then releases the lock.
func (r *ENIRequests) Unlock() {
	r.saved.Store(&eniRequestsWire{
		AvailableSlots:  slices.Clone(r.AvailableSlots),
		AttachedByENIID: maps.Clone(r.AttachedByENIID),
	})
	r.mu.Unlock()
}

// resetLock gives a deserialised VM an unheld lock.
func (r *ENIRequests) resetLock() { r.mu = sync.Mutex{} }

// Published returns copies of the slot state as of the last Unlock. A value
// that was never locked returns its fields, which are set only before the VM
// is shared.
func (r *ENIRequests) Published() (slots []int, attached map[string]int) {
	if w := r.saved.Load(); w != nil {
		return slices.Clone(w.AvailableSlots), maps.Clone(w.AttachedByENIID)
	}
	return slices.Clone(r.AvailableSlots), maps.Clone(r.AttachedByENIID)
}

func (r *ENIRequests) MarshalJSON() ([]byte, error) {
	slots, attached := r.Published()
	return json.Marshal(eniRequestsWire{AvailableSlots: slots, AttachedByENIID: attached})
}

func (r *ENIRequests) UnmarshalJSON(data []byte) error {
	var w eniRequestsWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	r.Lock()
	r.AvailableSlots = w.AvailableSlots
	r.AttachedByENIID = w.AttachedByENIID
	r.Unlock()
	return nil
}

// SlotHeld reports whether a hot-plugged ENI holds slot, which is also the
// device index the ENI's record reports.
func (r *ENIRequests) SlotHeld(slot int64) bool {
	r.Lock()
	defer r.Unlock()
	for _, held := range r.AttachedByENIID {
		if int64(held) == slot {
			return true
		}
	}
	return false
}
