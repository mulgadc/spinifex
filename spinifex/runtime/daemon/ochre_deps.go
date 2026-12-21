package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/nats-io/nats.go/jetstream"
)

// ochreApplianceLaunchTimeout bounds the platform Postgres appliance's whole
// create-and-poll-to-available launch: generous enough for a cold RDS VM
// boot plus initdb on the smallest instance class.
const ochreApplianceLaunchTimeout = 10 * time.Minute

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

// startOchreVector wires the Ochre vector store's VectorService when
// config.OchreVectorConfig.Enabled is set. Disabled (the default) leaves
// d.ochreVectorService nil, so subscribeAll registers no ochre.vector.*
// subject and daemon behavior is byte-for-byte unchanged. Any failure below
// — JetStream, the master key, or the platform appliance itself — is logged
// and leaves d.ochreVectorService nil rather than failing startCluster: the
// vector store is a feature dependency, never a daemon-boot one.
func (d *Daemon) startOchreVector() {
	cfg := d.config.OchreVector
	if !cfg.Enabled {
		return
	}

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

	launcher := ochrevector.NewRDSApplianceLauncher(d.natsConn, ochreApplianceLaunchTimeout)
	appliance, err := ochrevector.NewAppliance(js, masterKey, launcher)
	if err != nil {
		slog.Warn("Ochre vector store disabled: appliance construction failed", "err", err)
		return
	}
	// Give the daemon a routed presence in the appliance's system-VPC subnet
	// before Connect dials it: a tag-filtered ENI describe resolves the real
	// dial IP and subnet, never the unroutable vanity endpoint hostname.
	appliance.WithHostPort(ochrevector.HostPortDeps{
		VPC:      d.vpcService,
		HostPort: host.NewOVSPlumber(),
		NodeID:   d.node,
	})

	// registry, jobs, kb and ds need only js, never a live backend, so they
	// are built (and attached) here rather than after Connect: Teardown must
	// be able to purge them even for an appliance that never comes up.
	// registry/jobs are reused below, once connected, rather than
	// reconstructed; kb/ds are gateway-owned metadata this daemon never reads
	// or writes itself -- they exist here solely so Teardown can purge them
	// alongside registry/jobs.
	registry := ochrevector.NewRegistry(js)
	jobs := ochrevector.NewJobStore(js)
	appliance.WithStores(registry, jobs)
	kbs, dataSources := ochrevector.NewKBStore(js), ochrevector.NewDataSourceStore(js)
	appliance.WithKBStores(kbs, dataSources)

	// Publish the appliance and register the operator teardown subject BEFORE
	// Connect: recovering a broken singleton is teardown's whole purpose, so it
	// must stay reachable even when the appliance is unreachable and the connect
	// loop below fails. Teardown needs only js+launcher+KV, never a live backend.
	d.mu.Lock()
	d.ochreAppliance = appliance
	d.mu.Unlock()
	if err := d.registerNatsSubs([]natsSub{
		{ochrevector.SubjectTeardownAppliance, handleNATSRequest(d.node, d.handleOchreApplianceTeardown), "spinifex-workers"},
	}); err != nil {
		slog.Error("Ochre vector store: failed to register appliance teardown subject", "err", err)
	}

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
	// for the shared appliance: the backend reaches the customer's instance
	// through its guest agent, under the execution role's policy.
	storeFactory, storeAuthorizer := d.ochreRoleGates(d.ctx, js, masterKey)
	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: jobs, KBs: kbs, DataSources: dataSources, Agent: d.ochreKnowledgeBaseAgent(),
		Region: d.config.Region, Embedder: embedder, Reranker: reranker,
		StoreFactory: storeFactory, Authorizer: storeAuthorizer,
	})
	backend, ingest, vectorService, reaper := serving.backend, serving.ingest, serving.service, serving.reaper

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

	// Reconcile before the scheduler starts sweeping, so a job this pass
	// enqueues for a rebuilt index is already PENDING for the scheduler's
	// first Sweep rather than waiting for its next tick.
	d.reconcileOchreIndexes(d.ctx, registry, backend, ingest)

	go d.runOchreIngestScheduler(ingest, reaper, ochreIngestSweepInterval)
	slog.Info("Ochre vector store enabled")
}

// reconcileOchreIndexes re-creates and re-ingests every registry index whose
// backing Postgres table is missing -- the state left by a teardown that
// preserved metadata (registry/KB/DataSource) but destroyed the RDS
// instance, once Ensure has connected to a freshly-provisioned replacement.
// An index whose table survived (a plain restart) is left alone: no
// EnsureAccount/CreateIndex call and no ingest job for it. Best-effort: a
// failure on one record is logged and the pass continues to the rest rather
// than failing the appliance connect that already succeeded.
func (d *Daemon) reconcileOchreIndexes(ctx context.Context, registry *ochrevector.Registry, backend ochrevector.VectorBackend, ingest *ochrevector.IngestService) {
	recs, err := registry.ListAll(ctx)
	if err != nil {
		slog.Warn("Ochre vector store: reconcile indexes: list registry failed", "err", err)
		return
	}
	for _, rec := range recs {
		exists, err := backend.IndexExists(ctx, rec.AccountID, rec.ID)
		if err != nil {
			slog.Warn("Ochre vector store: reconcile indexes: check exists failed",
				"account", rec.AccountID, "index", rec.ID, "err", err)
			continue
		}
		if exists {
			continue
		}
		if err := backend.EnsureAccount(ctx, rec.AccountID); err != nil {
			slog.Warn("Ochre vector store: reconcile indexes: ensure account failed",
				"account", rec.AccountID, "index", rec.ID, "err", err)
			continue
		}
		spec := ochrevector.IndexSpec{ID: rec.ID, Dimension: rec.Dimension}
		if err := backend.CreateIndex(ctx, rec.AccountID, spec); err != nil {
			slog.Warn("Ochre vector store: reconcile indexes: create index failed",
				"account", rec.AccountID, "index", rec.ID, "err", err)
			continue
		}
		for _, source := range rec.SourceSpecs {
			if _, err := ingest.ReconcileFromSource(ctx, rec.AccountID, rec.ID, source); err != nil {
				slog.Warn("Ochre vector store: reconcile indexes: enqueue ingest failed",
					"account", rec.AccountID, "index", rec.ID, "err", err)
			}
		}
		slog.Info("Ochre vector store: reconcile indexes: re-created index absent from fresh appliance",
			"account", rec.AccountID, "index", rec.ID, "sources", len(rec.SourceSpecs))
	}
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

// handleOchreApplianceTeardown answers SubjectTeardownAppliance: destroys the
// platform appliance singleton, then clears this daemon's own references so
// nothing keeps issuing queries against a torn-down backend. A daemon whose
// appliance never came up (disabled, still starting, or already torn down by
// an earlier call) has nothing to act on, which is reported as an error
// rather than silently accepted -- an operator asking to tear down expects
// one to have existed.
func (d *Daemon) handleOchreApplianceTeardown(ctx context.Context, req *ochrevector.TeardownApplianceRequest, _ string) (*ochrevector.TeardownApplianceResponse, error) {
	d.mu.Lock()
	appliance := d.ochreAppliance
	d.mu.Unlock()
	if appliance == nil {
		return nil, errors.New("ochrevector: platform appliance is not enabled or not up on this node")
	}

	purgeMetadata := req != nil && req.PurgeMetadata
	if err := appliance.Teardown(ctx, purgeMetadata); err != nil {
		return nil, fmt.Errorf("ochrevector: teardown platform appliance: %w", err)
	}

	d.mu.Lock()
	d.ochreAppliance = nil
	d.ochreVectorService = nil
	d.ochreBackupService = nil
	d.mu.Unlock()

	return &ochrevector.TeardownApplianceResponse{}, nil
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
