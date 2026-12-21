package daemon

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/nats-io/nats.go/jetstream"
)

var _ ochrevector.KnowledgeBaseAgent = (*rdsinstance.Service)(nil)

// ochreServing is what the vector subjects serve from.
type ochreServing struct {
	backend ochrevector.VectorBackend
	ingest  *ochrevector.IngestService
	service ochrevector.VectorService
	reaper  *ochrevector.DeletionReaper
}

// ochreServingDeps are the parts newOchreServing assembles.
type ochreServingDeps struct {
	JS           jetstream.JetStream
	Registry     *ochrevector.Registry
	Jobs         *ochrevector.JobStore
	KBs          *ochrevector.KBStore
	DataSources  *ochrevector.DataSourceStore
	Agent        ochrevector.KnowledgeBaseAgent
	Region       string
	Embedder     ochrevector.Embedder
	Reranker     ochrevector.Reranker
	StoreFactory ochrevector.StoreFactory
	Authorizer   ochrevector.Authorizer
}

// newOchreServing builds the vector service over the customer-table backend.
// A nil StoreFactory fails every ingest job and a nil Authorizer denies every
// store operation.
func newOchreServing(deps ochreServingDeps) ochreServing {
	backend := ochrevector.NewAgentBackend(deps.Agent, deps.Registry, deps.Region, deps.Authorizer)
	ingest := ochrevector.NewIngestService(deps.Jobs, deps.Registry, backend, deps.StoreFactory, deps.Embedder)
	indexes := ochrevector.NewService(deps.Registry, backend)
	service := ochrevector.NewVectorService(indexes, ingest, deps.Jobs, deps.Registry, backend, deps.Embedder, deps.Reranker)
	ingest.DataSources = deps.DataSources
	reaper := &ochrevector.DeletionReaper{KBs: deps.KBs, DataSources: deps.DataSources, Jobs: deps.Jobs, Backend: backend, Indexes: indexes}
	return ochreServing{backend: backend, ingest: ingest, service: service, reaper: reaper}
}

// ochreKnowledgeBaseAgent is the RDS service that carries the guest agent
// calls: the daemon's own when it has one, else one over the same bus.
func (d *Daemon) ochreKnowledgeBaseAgent() ochrevector.KnowledgeBaseAgent {
	if d.rdsService != nil {
		return d.rdsService
	}
	return rdsinstance.NewService(d.natsConn, d.config.Region)
}

// startOchreVector wires the Ochre vector store's VectorService and registers
// its NATS subjects. A failure below is logged and leaves d.ochreVectorService
// nil rather than failing startCluster: the vector store is a feature
// dependency, never a daemon-boot one.
func (d *Daemon) startOchreVector() {
	cfg := d.config.OchreVector

	js, err := jetstream.New(d.natsConn)
	if err != nil {
		slog.Warn("Ochre vector store disabled: JetStream unavailable", "err", err)
		return
	}

	masterKey, err := masterkey.ReadShared(filepath.Join(filepath.Dir(d.configPath), "master.key"))
	if err != nil {
		slog.Warn("Ochre vector store disabled: master key unavailable", "err", err)
		return
	}

	registry := ochrevector.NewRegistry(js)
	jobs := ochrevector.NewJobStore(js)
	kbs, dataSources := ochrevector.NewKBStore(js), ochrevector.NewDataSourceStore(js)

	// Embedder/reranker are bundle members: DynamicEndpointResolver resolves
	// each model id to the co-resident bundle VM's own port, in-process
	// against d.bedrockService rather than a NATS round trip to itself.
	endpointResolver := ochre.NewDynamicEndpointResolver(d.bedrockService, nil, 0)
	embedder := ochre.NewEmbedder(endpointResolver)

	// RerankModel unset leaves reranker nil: Query degrades to plain KNN
	// rather than resolving a default rerank model nobody asked for.
	var reranker ochrevector.Reranker
	if cfg.RerankModel != "" {
		reranker = ochre.NewReranker(endpointResolver, cfg.RerankModel)
	}

	// The vectors live in each customer's own RDS table, so nothing here waits
	// for a platform store: the backend reaches the customer's instance
	// through its guest agent, under the execution role's policy.
	storeFactory, storeAuthorizer := d.ochreRoleGates(d.ctx, js, masterKey)
	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: jobs, KBs: kbs, DataSources: dataSources, Agent: d.ochreKnowledgeBaseAgent(),
		Region: d.config.Region, Embedder: embedder, Reranker: reranker,
		StoreFactory: storeFactory, Authorizer: storeAuthorizer,
	})
	ingest, vectorService, reaper := serving.ingest, serving.service, serving.reaper

	// Nothing is registered yet, so a shutdown here leaves nothing to unwind;
	// the check only skips a subscribe that would fail on a closing connection.
	if d.ctx.Err() != nil {
		slog.Warn("Ochre vector store: daemon shutting down; not registering subjects")
		return
	}

	// Registered here rather than in subscribeAll, after the service exists.
	// registerNatsSubs is the same mechanism subscribeAll uses, so a queue-group
	// registration here is the same as one made at boot.
	subs := []natsSub{
		{ochrevector.SubjectCreateIndex, handleNATSRequest(d.node, vectorService.CreateIndex), "spinifex-workers"},
		{ochrevector.SubjectDeleteIndex, handleNATSRequest(d.node, vectorService.DeleteIndex), "spinifex-workers"},
		{ochrevector.SubjectListIndexes, handleNATSRequest(d.node, vectorService.ListIndexes), "spinifex-workers"},
		{ochrevector.SubjectIngest, handleNATSRequest(d.node, vectorService.Ingest), "spinifex-workers"},
		{ochrevector.SubjectDescribeJob, handleNATSRequest(d.node, vectorService.DescribeJob), "spinifex-workers"},
		{ochrevector.SubjectQuery, handleNATSRequest(d.node, vectorService.Query), "spinifex-workers"},
		{ochrevector.SubjectListJobs, handleNATSRequest(d.node, vectorService.ListJobs), "spinifex-workers"},
		{ochrevector.SubjectStopJob, handleNATSRequest(d.node, vectorService.StopJob), "spinifex-workers"},
	}

	if err := d.registerNatsSubs(subs); err != nil {
		slog.Error("Ochre vector store: failed to register NATS subjects", "err", err)
		return
	}

	// Assigned last, and only after every subject above is live: a reader
	// (there is none today beyond observability) must never see a non-nil
	// service whose subjects are not yet actually serving.
	d.ochreVectorService = vectorService

	go d.runOchreIngestScheduler(ingest, reaper, ochreIngestSweepInterval)
	slog.Info("Ochre vector store enabled")
}

// ochreIngestSweepInterval paces the scheduler tick that drives PENDING ingest
// jobs and re-drives stale RUNNING ones.
const ochreIngestSweepInterval = 15 * time.Second

// ochreSweepOnce drives pending ingest jobs, then finishes the pending deletes.
// The order lets a job of a deleted data source stop before the reaper looks
// for jobs still using it.
func ochreSweepOnce(ctx context.Context, ingest *ochrevector.IngestService, reaper *ochrevector.DeletionReaper) {
	if err := ingest.Sweep(ctx); err != nil {
		slog.Warn("Ochre vector store: ingest sweep", "err", err)
	}
	if err := reaper.Run(ctx); err != nil {
		slog.Warn("Ochre vector store: pending deletes", "err", err)
	}
}

// runOchreIngestScheduler runs the sweep on a timer until the daemon context is
// cancelled. An initial pass keeps submit latency low and finishes deletes left
// by a restart; the ticker then re-drives PENDING and crash-abandoned RUNNING
// jobs and retries pending deletes.
func (d *Daemon) runOchreIngestScheduler(ingest *ochrevector.IngestService, reaper *ochrevector.DeletionReaper, every time.Duration) {
	ochreSweepOnce(d.ctx, ingest, reaper)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			ochreSweepOnce(d.ctx, ingest, reaper)
		}
	}
}

// retryUntilContext calls attempt until it succeeds or ctx is cancelled,
// sleeping a doubling backoff (capped at maxBackoff) between failures and
// reporting each to log. No attempt ceiling: ctx cancellation is the only exit.
func retryUntilContext[T any](ctx context.Context, initialBackoff, maxBackoff time.Duration,
	log func(attempt int, backoff time.Duration, err error), attempt func() (T, error)) (T, error) {
	backoff := initialBackoff
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		v, err := attempt()
		if err == nil {
			return v, nil
		}
		log(n, backoff, err)
		select {
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}
