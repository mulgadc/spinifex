package accountlifecycle

import (
	"context"

	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/nats-io/nats.go/jetstream"
)

// OchreReapers returns the reapers for an account's knowledge base records.
//
// They remove records only. A knowledge base's rows live in the customer's own
// RDS instance, which the RDS reapers terminate, so nothing here calls the
// agent or removes a row. Jobs go first so no job outlives its data source.
func OchreReapers(js jetstream.JetStream) []Reaper {
	return []Reaper{
		&kbJobReaper{store: ochrevector.NewJobStore(js)},
		&kbDataSourceReaper{store: ochrevector.NewDataSourceStore(js)},
		&kbReaper{store: ochrevector.NewKBStore(js)},
		&kbIndexReaper{registry: ochrevector.NewRegistry(js)},
	}
}

type kbJobReaper struct{ store *ochrevector.JobStore }

func (r *kbJobReaper) Kind() string { return "bedrock-ingestion-job" }
func (r *kbJobReaper) Stage() Stage { return StagePlatform }

func (r *kbJobReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	jobs, err := r.store.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	found := make([]Resource, 0, len(jobs))
	for _, j := range jobs {
		found = append(found, Resource{Kind: r.Kind(), ID: j.ID, Detail: j.State})
	}
	return found, nil
}

func (r *kbJobReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	return r.store.Delete(ctx, accountID, resource.ID)
}

type kbDataSourceReaper struct{ store *ochrevector.DataSourceStore }

func (r *kbDataSourceReaper) Kind() string { return "bedrock-data-source" }
func (r *kbDataSourceReaper) Stage() Stage { return StagePlatform }

func (r *kbDataSourceReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	sources, err := r.store.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	found := make([]Resource, 0, len(sources))
	for _, s := range sources {
		found = append(found, Resource{Kind: r.Kind(), ID: s.ID, Detail: s.Status})
	}
	return found, nil
}

func (r *kbDataSourceReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	return r.store.Delete(ctx, accountID, resource.ID)
}

type kbReaper struct{ store *ochrevector.KBStore }

func (r *kbReaper) Kind() string { return "bedrock-knowledge-base" }
func (r *kbReaper) Stage() Stage { return StagePlatform }

func (r *kbReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	kbs, err := r.store.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	found := make([]Resource, 0, len(kbs))
	for _, k := range kbs {
		found = append(found, Resource{Kind: r.Kind(), ID: k.ID, Detail: k.Status})
	}
	return found, nil
}

func (r *kbReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	return r.store.Delete(ctx, accountID, resource.ID)
}

type kbIndexReaper struct{ registry *ochrevector.Registry }

func (r *kbIndexReaper) Kind() string { return "bedrock-index" }
func (r *kbIndexReaper) Stage() Stage { return StagePlatform }

func (r *kbIndexReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	records, err := r.registry.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	found := make([]Resource, 0, len(records))
	for _, rec := range records {
		found = append(found, Resource{Kind: r.Kind(), ID: rec.ID, Detail: rec.State})
	}
	return found, nil
}

func (r *kbIndexReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	return r.registry.Delete(ctx, accountID, resource.ID)
}
