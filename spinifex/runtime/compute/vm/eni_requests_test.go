package vm

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func marshalENIState(t *testing.T, v *VM) eniRequestsWire {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	var out struct {
		ENIRequests eniRequestsWire `json:"eni_requests"`
	}
	require.NoError(t, json.Unmarshal(data, &out))
	return out.ENIRequests
}

// A state write marshals the VM while attaches change its slot map.
func TestENIRequests_MarshalDuringAttach(t *testing.T) {
	v := &VM{ID: "i-1"}
	v.ENIRequests.Lock()
	v.ENIRequests.AvailableSlots = []int{1, 2, 3}
	v.ENIRequests.AttachedByENIID = map[string]int{}
	v.ENIRequests.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2000 {
			id := fmt.Sprintf("eni-%d", i%3)
			v.ENIRequests.Lock()
			if _, ok := v.ENIRequests.AttachedByENIID[id]; ok {
				delete(v.ENIRequests.AttachedByENIID, id)
			} else {
				v.ENIRequests.AttachedByENIID[id] = i%3 + 1
			}
			v.ENIRequests.Unlock()
		}
	}()
	for range 2000 {
		marshalENIState(t, v)
	}
	<-done
}

// A hot-plug holds the lock through QMP; a state write must not wait for it,
// and writes the state of the last completed change.
func TestENIRequests_MarshalWhileLockedUsesPublished(t *testing.T) {
	v := &VM{ID: "i-1"}
	v.ENIRequests.Lock()
	v.ENIRequests.AvailableSlots = []int{2}
	v.ENIRequests.AttachedByENIID = map[string]int{"eni-a": 1}
	v.ENIRequests.Unlock()

	v.ENIRequests.Lock()
	v.ENIRequests.AttachedByENIID["eni-b"] = 2
	v.ENIRequests.AvailableSlots = nil
	got := marshalENIState(t, v)
	v.ENIRequests.Unlock()

	assert.Equal(t, map[string]int{"eni-a": 1}, got.AttachedByENIID)
	assert.Equal(t, []int{2}, got.AvailableSlots)
	assert.Equal(t, map[string]int{"eni-a": 1, "eni-b": 2}, marshalENIState(t, v).AttachedByENIID)
}

// Local state written before this change decodes into the same slots.
func TestENIRequests_DecodesStoredForm(t *testing.T) {
	var v VM
	require.NoError(t, json.Unmarshal([]byte(`{"eni_requests":{"available_slots":[3],"attached_by_eni_id":{"eni-a":1}}}`), &v))
	slots, attached := v.ENIRequests.Published()
	assert.Equal(t, []int{3}, slots)
	assert.Equal(t, map[string]int{"eni-a": 1}, attached)
	assert.True(t, v.ENIRequests.TryLock(), "a decoded VM's lock arrives unheld")
}
