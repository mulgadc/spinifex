package daemon

import (
	"context"
	"errors"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// routeInstanceStates answers whether the instance behind an interface route
// cannot forward: it is stopped, stopping, terminated or has no record.
type routeInstanceStates struct {
	jsm *JetStreamManager
}

var _ ec2routetable.InstanceStateLookup = routeInstanceStates{}

func (r routeInstanceStates) InstanceStopped(_ context.Context, instanceID string) (bool, error) {
	if r.jsm == nil {
		return false, errors.New("instance records not ready")
	}
	rec, err := r.jsm.LoadInstanceRecord(instanceID)
	if err != nil {
		return false, err
	}
	if rec == nil {
		return true, nil
	}
	switch rec.Status.Status {
	case vm.StateStopped, vm.StateStopping, vm.StateShuttingDown, vm.StateTerminated:
		return true, nil
	}
	return false, nil
}
