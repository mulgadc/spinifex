package vector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// IndexDeleter removes an index record. *Service implements it.
type IndexDeleter interface {
	DeleteIndex(ctx context.Context, accountID, indexID string) error
}

var _ IndexDeleter = (*Service)(nil)

// DeletionReaper finishes the deletes that DeleteDataSource and
// DeleteKnowledgeBase only record, so a request never waits for work that grows
// with the number of rows. A record whose status is DELETING is a pending
// delete, and so is every data source of a DELETING knowledge base. It stays until its data source has no pending or running job and its
// rows are removed (none for a RETAIN source); a failed removal stays pending
// and runs again on the next call.
type DeletionReaper struct {
	KBs         *KBStore
	DataSources *DataSourceStore
	Jobs        *JobStore
	Backend     VectorBackend
	Indexes     IndexDeleter
}

// Run applies every pending delete once and returns the failures it met.
func (r *DeletionReaper) Run(ctx context.Context) error {
	sources, err := r.DataSources.ListAll(ctx)
	if err != nil {
		return fmt.Errorf("ochrevector: deletion reaper: list data sources: %w", err)
	}
	kbs, err := r.KBs.ListAll(ctx)
	if err != nil {
		return fmt.Errorf("ochrevector: deletion reaper: list knowledge bases: %w", err)
	}
	jobs, err := r.Jobs.ListAll(ctx)
	if err != nil {
		return fmt.Errorf("ochrevector: deletion reaper: list jobs: %w", err)
	}

	busy := map[string]bool{}
	for _, job := range jobs {
		if job.DataSourceID != "" && (job.State == JobStatePending || job.State == JobStateRunning) {
			busy[job.AccountID+"/"+job.DataSourceID] = true
		}
	}
	indexOf := map[string]string{}
	deletingKB := map[string]bool{}
	for _, kb := range kbs {
		indexOf[kb.AccountID+"/"+kb.ID] = kb.IndexID
		if kb.Status == StateDeleting {
			deletingKB[kb.AccountID+"/"+kb.ID] = true
		}
	}

	var errs []error
	remaining := map[string]int{}
	for _, source := range sources {
		key := source.AccountID + "/" + source.ID
		if source.Status != StateDeleting && !deletingKB[source.AccountID+"/"+source.KnowledgeBaseID] {
			remaining[source.AccountID+"/"+source.KnowledgeBaseID]++
			continue
		}
		if source.Status != StateDeleting {
			// The request marks only the knowledge base; marking the source here
			// stops new ingest jobs for it.
			if err := r.DataSources.MarkDeleting(ctx, source.AccountID, source.ID); err != nil {
				errs = append(errs, fmt.Errorf("data source %s: %w", source.ID, err))
				remaining[source.AccountID+"/"+source.KnowledgeBaseID]++
				continue
			}
		}
		if busy[key] {
			remaining[source.AccountID+"/"+source.KnowledgeBaseID]++
			continue
		}
		if indexID, ok := indexOf[source.AccountID+"/"+source.KnowledgeBaseID]; ok {
			_, err := RemoveDataSourceRows(ctx, r.Backend, source.AccountID, indexID, source)
			if errors.Is(err, ErrStoreInstanceGone) {
				slog.Info("ochrevector: the store instance is gone, so the data source has no rows to remove",
					"account", source.AccountID, "dataSource", source.ID)
				err = nil
			}
			if err != nil && !errors.Is(err, ErrIndexNotFound) {
				slog.Warn("ochrevector: removing a deleted data source's rows failed; will retry",
					"account", source.AccountID, "dataSource", source.ID, "err", err)
				errs = append(errs, fmt.Errorf("data source %s: %w", source.ID, err))
				remaining[source.AccountID+"/"+source.KnowledgeBaseID]++
				continue
			}
		}
		if err := r.DataSources.Delete(ctx, source.AccountID, source.ID); err != nil {
			errs = append(errs, err)
			remaining[source.AccountID+"/"+source.KnowledgeBaseID]++
		}
	}

	for _, kb := range kbs {
		if kb.Status != StateDeleting || remaining[kb.AccountID+"/"+kb.ID] > 0 {
			continue
		}
		if err := r.Indexes.DeleteIndex(ctx, kb.AccountID, kb.IndexID); err != nil && !errors.Is(err, ErrIndexNotFound) {
			slog.Warn("ochrevector: removing a deleted knowledge base's index failed; will retry",
				"account", kb.AccountID, "knowledgeBase", kb.ID, "err", err)
			errs = append(errs, fmt.Errorf("knowledge base %s: %w", kb.ID, err))
			continue
		}
		if err := r.KBs.Delete(ctx, kb.AccountID, kb.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
