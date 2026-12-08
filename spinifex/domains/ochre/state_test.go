package ochre

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateTransition(t *testing.T) {
	allStates := []EndpointState{StateAbsent, StateStarting, StateReady, StateDraining}

	legal := map[EndpointState]map[EndpointState]bool{
		StateAbsent:   {StateStarting: true},
		StateStarting: {StateReady: true, StateAbsent: true},
		StateReady:    {StateDraining: true},
		StateDraining: {StateAbsent: true},
	}

	for _, from := range allStates {
		for _, to := range allStates {
			t.Run(string(from)+"->"+string(to), func(t *testing.T) {
				err := validateTransition(from, to)
				if legal[from][to] {
					assert.NoError(t, err)
				} else {
					assert.Error(t, err)
					assert.ErrorIs(t, err, ErrIllegalTransition)
				}
			})
		}
	}
}

