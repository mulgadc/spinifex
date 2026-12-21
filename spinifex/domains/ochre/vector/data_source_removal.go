package vector

import (
	"context"
	"fmt"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
)

// RemoveDataSourceRows removes every row of one data source from the index's
// store, a batch at a time, and returns how many it removed. A RETAIN data
// source keeps its rows, so nothing is sent. A batch that reports more rows but
// removed none stops the loop with an error, so it cannot spin.
func RemoveDataSourceRows(ctx context.Context, backend VectorBackend, accountID, indexID string, source DataSourceRecord) (int, error) {
	if source.EffectiveDataDeletionPolicy() != DataDeletionPolicyDelete {
		return 0, nil
	}
	total := 0
	for {
		removed, more, err := backend.RemoveDataSource(ctx, accountID, indexID, source.ID, rdsinstance.DefaultKBRemoveBatch)
		if err != nil {
			return total, err
		}
		total += removed
		if !more {
			return total, nil
		}
		if removed == 0 {
			return total, fmt.Errorf("ochrevector: removing data source %s made no progress with rows remaining", source.ID)
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}
