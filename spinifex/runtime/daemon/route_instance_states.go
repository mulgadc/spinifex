package daemon

import (
	"context"
	"errors"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// instanceStateReader is the instance-domain state query that an interface
// route needs. JetStreamManager implements it.
type instanceStateReader interface {
	InstanceStateOf(instanceID string) (state vm.InstanceState, accountID string, found bool, err error)
}

// routeInstanceStates answers whether the instance behind an interface route
// cannot forward: it is stopped, stopping, terminated or has no record.
type routeInstanceStates struct {
	states instanceStateReader
}

var _ ec2routetable.InstanceStateLookup = routeInstanceStates{}

func (r routeInstanceStates) InstanceStopped(_ context.Context, instanceID string) (bool, error) {
	if r.states == nil {
		return false, errors.New("instance records not ready")
	}
	state, _, found, err := r.states.InstanceStateOf(instanceID)
	if err != nil {
		return false, err
	}
	if !found {
		return true, nil
	}
	switch state {
	case vm.StateStopped, vm.StateStopping, vm.StateShuttingDown, vm.StateTerminated:
		return true, nil
	case vm.StateProvisioning, vm.StatePending, vm.StateRunning, vm.StateError:
		return false, nil
	}
	return false, nil
}
