package vpcd

import (
	"context"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// gatewayOrderPending counts the VPC gateway ports whose Gateway_Chassis
// priorities differ from the order vpcd's current level view writes. The
// level-4 rollback drain finishes only when it is 0 on every vpcd.
func gatewayOrderPending(list func(ctx context.Context) ([]nbdb.GatewayChassis, error), chassis []string, spread func() bool) func(ctx context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		rows, err := list(ctx)
		if err != nil {
			return 0, err
		}
		want := map[string]map[string]int{}
		pending := map[string]bool{}
		prefix := topology.GatewayRouterPort("")
		for _, r := range rows {
			lrp, ok := strings.CutSuffix(r.Name, "-"+r.ChassisName)
			if !ok || !strings.HasPrefix(lrp, prefix) {
				continue
			}
			if want[lrp] == nil {
				want[lrp] = topology.GatewayChassisPriorities(strings.TrimPrefix(lrp, prefix), chassis, spread())
			}
			if p, known := want[lrp][r.ChassisName]; known && p != r.Priority {
				pending[lrp] = true
			}
		}
		return len(pending), nil
	}
}
