package vector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// Embedder is the local seam for batch text embedding: the same method set
// as ochre.Embedder, restated here rather than imported so this
// package never depends on the gateway. The real embedder (an
// *ochre adapter) satisfies this structurally; wiring it in is a
// later stage's job.
type Embedder interface {
	Embed(ctx context.Context, modelID string, inputs []string) ([][]float32, error)
}

// TokenLimiter is the local seam for embedder token-budget introspection:
// the same method set as ochre.TokenLimiter's MaxInputLength,
// restated here rather than imported so this package never depends on the
// gateway. It is optional -- ingestObject type-asserts s.Embedder against
// it rather than requiring it on Embedder, so a test double Embedder still
// satisfies Embedder alone and falls back to DefaultMaxInputTokens.
type TokenLimiter interface {
	MaxInputLength(ctx context.Context, modelID string) int
}

const (
	// ingestListPageSize bounds each ListObjectsV2 page; StartIngest's caller
	// may point a job at a bucket/prefix far larger than fits in memory at
	// once, so RunJob pages through it via ContinuationToken.
	ingestListPageSize = 1000

	// maxIngestObjectBytes bounds a single source object read into memory
	// during ingestion. An object over this size is a per-document failure
	// (recorded, not fatal to the job), not an unbounded read.
	maxIngestObjectBytes = 32 * 1024 * 1024

	// ingestMaxEmbedRetries bounds the retry attempts for one document's
	// embed call before it counts as a failure -- the "bounded retry" D7
	// requires before a fully-down embedder fails the job.
	ingestMaxEmbedRetries = 3

	// jobStaleAfter bounds how long a RUNNING job may sit before Reconcile
	// treats it as abandoned by a crashed worker and re-drives it from the
	// start -- safe because ReplaceDocument makes reprocessing an
	// already-done document a no-op (D7).
	jobStaleAfter = 5 * time.Minute
)

// ingestRetryBackoff paces retries between embed attempts. A var, not a
// const, so tests can shrink it rather than paying the real delay.
var ingestRetryBackoff = 200 * time.Millisecond

// ingestPerDocTimeout bounds one document's ingestObject call (embed calls
// plus both ReplaceDocument calls) against a dead backend, so a document
// fails fast rather than hanging on the caller's root ctx indefinitely -- a
// var, not a const, so tests can shrink it rather than paying the real delay,
// mirroring ingestRetryBackoff.
var ingestPerDocTimeout = 30 * time.Second

// IngestService orchestrates the ingestion job lifecycle: claiming a job,
// listing a source bucket/prefix, chunking and embedding each object, and
// replacing its rows in the vector backend.
type IngestService struct {
	Jobs     *JobStore
	Registry *Registry
	Backend  VectorBackend
	Embedder Embedder

	// StoreFor gives each job a store that reads as the index's execution role;
	// a nil StoreFor fails every job. Now is the clock for renewing it.
	StoreFor StoreFactory
	Now      func() time.Time

	// DataSources, when set, lets RunJob stop a job whose data source is being
	// deleted before it writes anything.
	DataSources *DataSourceStore

	// cancelMu guards cancelFuncs, the live-run cancel registry StopJob
	// consults.
	cancelMu    sync.Mutex
	cancelFuncs map[string]context.CancelFunc
}

// StoreFactory returns an object store that reads as the execution role, and the
// time its credentials end. The session name identifies the job and never holds
// a credential.
type StoreFactory func(ctx context.Context, accountID, roleArn, sessionName string) (objectstore.ObjectStore, time.Time, error)

// credentialRenewMargin is how long before expiry a job takes new credentials.
const credentialRenewMargin = 120 * time.Second

// sessionNameRegex is the syntax of a session name the role service accepts.
var sessionNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,62}$`)

// ingestSessionName is the job ID when it is a valid session name, or a fixed
// prefix and the job ID's safe characters cut to fit.
func ingestSessionName(jobID string) string {
	if sessionNameRegex.MatchString(jobID) {
		return jobID
	}
	safe := strings.Map(func(r rune) rune {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return r
		}
		return -1
	}, jobID)
	name := "ingest-" + safe
	if len(name) > 63 {
		name = name[:63]
	}
	return name
}

// jobSource is the store one job reads from, renewed before its credentials end.
type jobSource struct {
	svc     *IngestService
	account string
	roleArn string
	session string
	store   objectstore.ObjectStore
	expires time.Time
}

func (s *IngestService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// openSource builds the job's store. With a factory the job reads as the index's
// execution role and fails when there is none or no factory.
func (s *IngestService) openSource(ctx context.Context, job JobRecord) (*jobSource, error) {
	if s.StoreFor == nil {
		return nil, errors.New("ochrevector: no execution role store is configured")
	}
	rec, err := s.Registry.Get(ctx, job.AccountID, job.IndexID)
	if err != nil {
		return nil, fmt.Errorf("read index %s: %w", job.IndexID, err)
	}
	if rec == nil {
		return nil, ErrIndexNotFound
	}
	if rec.RoleArn == "" {
		return nil, fmt.Errorf("index %s has no execution role", job.IndexID)
	}
	src := &jobSource{svc: s, account: job.AccountID, roleArn: rec.RoleArn, session: ingestSessionName(job.ID)}
	if err := src.renew(ctx); err != nil {
		return nil, err
	}
	return src, nil
}

func (j *jobSource) renew(ctx context.Context) error {
	store, expires, err := j.svc.StoreFor(ctx, j.account, j.roleArn, j.session)
	if err != nil {
		return fmt.Errorf("execution role credentials: %w", err)
	}
	if store == nil {
		return errors.New("execution role credentials: no store")
	}
	j.store, j.expires = store, expires
	return nil
}

// current is the store to read with, after taking new credentials when fewer
// than credentialRenewMargin remain.
func (j *jobSource) current(ctx context.Context) (objectstore.ObjectStore, error) {
	if j.expires.Sub(j.svc.now()) < credentialRenewMargin {
		if err := j.renew(ctx); err != nil {
			return nil, err
		}
	}
	return j.store, nil
}

// NewIngestService constructs an IngestService over its dependencies.
func NewIngestService(jobs *JobStore, registry *Registry, backend VectorBackend, storeFor StoreFactory, embedder Embedder) *IngestService {
	return &IngestService{
		Jobs: jobs, Registry: registry, Backend: backend, StoreFor: storeFor, Embedder: embedder,
		cancelFuncs: map[string]context.CancelFunc{},
	}
}

// registerRunCancel records cancel as the way to stop job's in-flight run,
// so a concurrent StopJob call can find it. Overwrites any previous entry
// for the same key -- a job never has two runs in flight at once (Sweep is
// the only caller, and it runs jobs one at a time).
func (s *IngestService) registerRunCancel(accountID, jobID string, cancel context.CancelFunc) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	s.cancelFuncs[jobKey(accountID, jobID)] = cancel
}

// deregisterRunCancel removes job's cancel entry once its run has returned,
// so a later StopJob call for the same (now-finished) job id finds nothing
// to cancel rather than a stale func for a run that already ended.
func (s *IngestService) deregisterRunCancel(accountID, jobID string) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	delete(s.cancelFuncs, jobKey(accountID, jobID))
}

// StartIngest validates indexID exists for accountID, then reserves a new
// PENDING job for source, tagged with dataSourceID (empty when the caller has
// no bedrock-agent DataSource, e.g. a direct ochre.vector.ingest call). It
// does not run the job -- a scheduler/daemon calls RunJob later (Stage 4);
// tests call RunJob directly.
func (s *IngestService) StartIngest(ctx context.Context, accountID, indexID string, source SourceSpec, dataSourceID string) (*JobRecord, error) {
	idxRec, err := s.Registry.Get(ctx, accountID, indexID)
	if err != nil {
		return nil, err
	}
	if idxRec == nil {
		return nil, ErrIndexNotFound
	}

	now := time.Now().UTC()
	rec := JobRecord{
		ID:           awsidentifiers.GenerateResourceID("job"),
		IndexID:      indexID,
		DataSourceID: dataSourceID,
		Source:       source,
		State:        JobStatePending,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.Jobs.Reserve(ctx, accountID, rec); err != nil {
		return nil, err
	}
	rec.AccountID = accountID
	return &rec, nil
}

// ReconcileFromSource enqueues a PENDING ingest job for accountID/indexID
// from a persisted SourceSpec -- the entry point a startup reconcile pass
// calls to re-populate an index whose backing table survived only in the
// registry, not the freshly-provisioned Postgres. StartIngest's own
// reservation makes a repeat call safe: Sweep/RunJob never double-write.
func (s *IngestService) ReconcileFromSource(ctx context.Context, accountID, indexID string, source SourceSpec) (*JobRecord, error) {
	return s.StartIngest(ctx, accountID, indexID, source, "")
}

// RunJob is the synchronous ingestion worker: lists job.Source, and for each
// object, reads/chunks/embeds/replaces its rows. A per-document failure
// (unreadable object, oversize, exhausted embed retries, a per-document
// timeout against a dead backend) is skipped and recorded rather than
// failing the whole job; a fully-unavailable embedder (every attempted
// document's embed calls exhaust retries) fails the job instead of reaching
// READY with everything skipped (D7). Progress (DocumentsDone/
// FailedDocuments) is persisted after every document, so a job on a dead
// backend is visibly making (or not making) progress rather than sitting
// silently IN_PROGRESS. On success, the job's source spec is recorded on the
// index registry record (D4).
//
// runCtx, derived from ctx, is registered so a concurrent StopJob call can
// cancel exactly this run: cancelling it stops the job at JobStateStopped,
// distinct from a per-document timeout (a child of runCtx, scoped to one
// document) reaching JobStateFailed the ordinary per-document way. Every
// JobStore write in this method uses ctx, not runCtx, so the terminal write
// recording a stop is never itself blocked by the cancellation it records.
func (s *IngestService) RunJob(ctx context.Context, job JobRecord) error {
	if job.AccountID == "" {
		return errors.New("ochrevector: ingest needs the job account to check the source bucket owner")
	}
	if gone, err := s.dataSourceBeingDeleted(ctx, job); err != nil {
		return err
	} else if gone {
		return s.stopJobRecord(ctx, job, 0, 0, nil)
	}
	if err := s.Jobs.SetState(ctx, job.AccountID, job.ID, JobStateRunning); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.registerRunCancel(job.AccountID, job.ID, cancel)
	defer func() {
		s.deregisterRunCancel(job.AccountID, job.ID)
		cancel()
	}()

	source, err := s.openSource(runCtx, job)
	if err != nil {
		if runCtx.Err() != nil {
			return s.stopJobRecord(ctx, job, 0, 0, nil)
		}
		return s.failJob(ctx, job, fmt.Errorf("open source store: %w", err))
	}
	listStore, err := source.current(runCtx)
	if err != nil {
		return s.failJob(ctx, job, fmt.Errorf("open source store: %w", err))
	}
	keys, err := s.listObjectKeys(runCtx, listStore, job.AccountID, job.Source)
	if err != nil {
		if runCtx.Err() != nil {
			return s.stopJobRecord(ctx, job, 0, 0, nil)
		}
		return s.failJob(ctx, job, fmt.Errorf("list source objects: %w", err))
	}

	var failedDocs []FailedDoc
	done := 0
	embedFailures := 0

	for _, key := range keys {
		if runCtx.Err() != nil {
			return s.stopJobRecord(ctx, job, done, len(keys), failedDocs)
		}

		docStore, storeErr := source.current(runCtx)
		if storeErr != nil {
			if runCtx.Err() != nil {
				return s.stopJobRecord(ctx, job, done, len(keys), failedDocs)
			}
			return s.failJob(ctx, job, fmt.Errorf("renew source store: %w", storeErr))
		}
		docCtx, docCancel := context.WithTimeout(runCtx, ingestPerDocTimeout)
		docErr := s.ingestObject(docCtx, docStore, job.AccountID, job.IndexID, job.DataSourceID, key, job.Source)
		docCancel()

		if docErr != nil && runCtx.Err() != nil {
			// A Stop was requested mid-document: the failure is cancellation
			// noise, not a real per-document failure to record.
			return s.stopJobRecord(ctx, job, done, len(keys), failedDocs)
		}

		if docErr != nil {
			slog.WarnContext(ctx, "ochrevector: ingest document failed", "job", job.ID, "key", key, "err", docErr.err)
			failedDocs = append(failedDocs, FailedDoc{SourceKey: key, Reason: docErr.Error()})
			if docErr.fromEmbedder {
				embedFailures++
			}
		} else {
			done++
		}

		if updErr := s.Jobs.Update(ctx, job.AccountID, job.ID, func(rec *JobRecord) {
			rec.DocumentsTotal = len(keys)
			rec.DocumentsDone = done
			rec.FailedDocuments = failedDocs
		}); updErr != nil {
			slog.WarnContext(ctx, "ochrevector: persist mid-run ingest progress failed", "job", job.ID, "key", key, "err", updErr)
		}
	}

	// A job that ingests nothing must not report READY, regardless of why:
	// an all-embedder-down job gets the specific message, but any other
	// all-failing reason (every GetObject failing, etc.) fails the job too
	// rather than reaching READY with done==0.
	if len(keys) > 0 && done == 0 {
		if embedFailures == len(keys) {
			return s.failJob(ctx, job, fmt.Errorf("ochrevector: embedder unavailable for all %d documents", len(keys)))
		}
		return s.failJob(ctx, job, fmt.Errorf("ochrevector: no documents ingested out of %d", len(keys)))
	}

	if err := s.Registry.AppendSourceSpec(ctx, job.AccountID, job.IndexID, job.Source); err != nil {
		return s.failJob(ctx, job, fmt.Errorf("record source spec: %w", err))
	}

	return s.Jobs.Update(ctx, job.AccountID, job.ID, func(rec *JobRecord) {
		rec.State = JobStateReady
		rec.DocumentsTotal = len(keys)
		rec.DocumentsDone = done
		rec.FailedDocuments = failedDocs
		rec.Error = ""
	})
}

// stopJobRecord transitions job to JobStateStopped with whatever progress it
// made before its run was cancelled.
func (s *IngestService) stopJobRecord(ctx context.Context, job JobRecord, done, total int, failedDocs []FailedDoc) error {
	return s.Jobs.Update(ctx, job.AccountID, job.ID, func(rec *JobRecord) {
		rec.State = JobStateStopped
		rec.DocumentsTotal = total
		rec.DocumentsDone = done
		rec.FailedDocuments = failedDocs
	})
}

// StopJob cancels jobID's in-flight run, if one is currently registered
// (RunJob registers its cancel func for exactly as long as it is running),
// and returns the job's record as of the call -- the run itself finishes the
// transition to JobStateStopped asynchronously, from wherever it currently
// is in RunJob's loop. A job with no registered cancel func -- never
// started, or already finished by the time Stop was requested -- is
// reported back unchanged rather than as an error, so a caller racing the
// job's own natural completion still gets a sane answer.
func (s *IngestService) StopJob(ctx context.Context, accountID, jobID string) (*JobRecord, error) {
	job, err := s.Jobs.Get(ctx, accountID, jobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, ErrJobNotFound
	}

	s.cancelMu.Lock()
	cancel, ok := s.cancelFuncs[jobKey(accountID, jobID)]
	s.cancelMu.Unlock()
	if ok {
		cancel()
	}

	return job, nil
}

// failJob transitions job to FAILED with cause recorded, and returns cause
// (joined with any error updating the record itself) so the caller sees why.
// dataSourceBeingDeleted reports whether the job's data source has a pending
// delete or no longer exists, in which case the job writes nothing.
func (s *IngestService) dataSourceBeingDeleted(ctx context.Context, job JobRecord) (bool, error) {
	if s.DataSources == nil || job.DataSourceID == "" {
		return false, nil
	}
	rec, err := s.DataSources.Get(ctx, job.AccountID, job.DataSourceID)
	if err != nil {
		return false, fmt.Errorf("ochrevector: read data source %s: %w", job.DataSourceID, err)
	}
	return rec == nil || rec.Status == StateDeleting, nil
}

func (s *IngestService) failJob(ctx context.Context, job JobRecord, cause error) error {
	if updErr := s.Jobs.Update(ctx, job.AccountID, job.ID, func(rec *JobRecord) {
		rec.State = JobStateFailed
		rec.Error = cause.Error()
	}); updErr != nil {
		return errors.Join(cause, updErr)
	}
	return cause
}

// Reconcile re-drives every RUNNING job stale past jobStaleAfter -- the
// crash-recovery sweep a scheduler calls on a timer (no scheduler here).
// Re-running RunJob from the start is safe: ReplaceDocument makes
// reprocessing any already-done document a no-op (D7).
func (s *IngestService) Reconcile(ctx context.Context) error {
	jobs, err := s.Jobs.ListAll(ctx)
	if err != nil {
		return fmt.Errorf("ochrevector: reconcile ingest jobs: list all: %w", err)
	}
	now := time.Now().UTC()
	var errs []error
	for _, job := range jobs {
		if job.State != JobStateRunning {
			continue
		}
		if now.Sub(job.UpdatedAt) < jobStaleAfter {
			continue
		}
		if err := s.RunJob(ctx, job); err != nil {
			errs = append(errs, fmt.Errorf("ochrevector: reconcile job %s: %w", job.ID, err))
		}
	}
	return errors.Join(errs...)
}

// Sweep is the scheduler tick the daemon runs on a timer: it claims and runs
// every PENDING job, and re-drives any RUNNING job a crashed worker abandoned
// (stale past jobStaleAfter). RunJob is idempotent, so a re-run never
// double-writes a document. Reconcile stays the narrower crash-recovery method.
func (s *IngestService) Sweep(ctx context.Context) error {
	jobs, err := s.Jobs.ListAll(ctx)
	if err != nil {
		return fmt.Errorf("ochrevector: sweep ingest jobs: list all: %w", err)
	}
	now := time.Now().UTC()
	var errs []error
	for _, job := range jobs {
		switch {
		case job.State == JobStatePending:
		case job.State == JobStateRunning && now.Sub(job.UpdatedAt) >= jobStaleAfter:
		default:
			continue
		}
		if err := s.RunJob(ctx, job); err != nil {
			errs = append(errs, fmt.Errorf("ochrevector: sweep job %s: %w", job.ID, err))
		}
	}
	return errors.Join(errs...)
}

// ingestDocError is one document's ingestion failure, tagged with whether it
// originated from the embedder (after exhausted retries) so RunJob can tell
// an isolated per-doc miss from every document failing the same way.
type ingestDocError struct {
	err          error
	fromEmbedder bool
}

func (e *ingestDocError) Error() string { return e.err.Error() }
func (e *ingestDocError) Unwrap() error { return e.err }

// ingestObject reads, chunks, embeds and replaces one source object's rows.
func (s *IngestService) ingestObject(ctx context.Context, store objectstore.ObjectStore, accountID, indexID, dataSourceID, key string, source SourceSpec) *ingestDocError {
	obj, err := store.GetObject(ctx, &s3.GetObjectInput{
		Bucket:              aws.String(source.Bucket),
		Key:                 aws.String(key),
		ExpectedBucketOwner: aws.String(accountID),
	})
	if err != nil {
		return &ingestDocError{err: fmt.Errorf("get object: %w", err)}
	}
	defer obj.Body.Close()

	data, err := io.ReadAll(io.LimitReader(obj.Body, maxIngestObjectBytes+1))
	if err != nil {
		return &ingestDocError{err: fmt.Errorf("read object body: %w", err)}
	}
	if len(data) > maxIngestObjectBytes {
		return &ingestDocError{err: fmt.Errorf("object exceeds max ingest size (%d bytes)", maxIngestObjectBytes)}
	}

	maxInputTokens := DefaultMaxInputTokens
	if tl, ok := s.Embedder.(TokenLimiter); ok {
		maxInputTokens = tl.MaxInputLength(ctx, source.EmbeddingModel)
	}
	// source.ChunkSize (from Bedrock's FixedSizeChunkingConfiguration.MaxTokens,
	// D3) is an operator token budget, not a rune count; honor it only when
	// it asks for something tighter than the served embedder's real limit --
	// a looser or unset value clamps down to what the embedder actually
	// accepts, so operator config can never reopen the 413 this closes.
	if source.ChunkSize > 0 && source.ChunkSize < maxInputTokens {
		maxInputTokens = source.ChunkSize
	}
	overlapTokens := source.ChunkOverlap
	if overlapTokens < 0 {
		overlapTokens = DefaultChunkOverlapTokens
	}

	var counter TokenCounter
	if tc, ok := s.Embedder.(TokenCounter); ok {
		counter = tc
	}

	chunks := ChunkTextForModel(ctx, string(data), source.EmbeddingModel, maxInputTokens, overlapTokens, counter)
	if len(chunks) == 0 {
		// An empty/whitespace-only document is not an error, but any
		// previously-ingested rows for this key must still be cleared.
		if err := s.Backend.ReplaceDocument(ctx, accountID, indexID, dataSourceID, key, nil); err != nil {
			return &ingestDocError{err: fmt.Errorf("replace document: %w", err)}
		}
		return nil
	}

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}

	vectors, err := s.embedWithRetry(ctx, source.EmbeddingModel, texts)
	if err != nil {
		return &ingestDocError{err: fmt.Errorf("embed: %w", err), fromEmbedder: true}
	}
	if len(vectors) != len(chunks) {
		return &ingestDocError{err: fmt.Errorf("embed: vector count mismatch (%d vectors for %d chunks)", len(vectors), len(chunks)), fromEmbedder: true}
	}

	rows := make([]VectorRow, len(chunks))
	for i, c := range chunks {
		rows[i] = VectorRow{Embedding: vectors[i], Chunk: c.Text, Metadata: rowMetadata(source, key), SourceOffset: c.Offset}
	}

	if err := s.Backend.ReplaceDocument(ctx, accountID, indexID, dataSourceID, key, rows); err != nil {
		return &ingestDocError{err: fmt.Errorf("replace document: %w", err)}
	}
	return nil
}

// embedWithRetry retries a batch Embed call up to ingestMaxEmbedRetries
// times, the bounded retry D7 requires before a document's embed failure
// counts against the job.
func (s *IngestService) embedWithRetry(ctx context.Context, modelID string, inputs []string) ([][]float32, error) {
	var lastErr error
	for attempt := range ingestMaxEmbedRetries {
		vectors, err := s.Embedder.Embed(ctx, modelID, inputs)
		if err == nil {
			return vectors, nil
		}
		lastErr = err
		if attempt == ingestMaxEmbedRetries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(ingestRetryBackoff):
		}
	}
	return nil, lastErr
}

// rowMetadata stamps source's static per-source tags onto one ingested
// row's metadata, plus the originating source key -- without this, D9
// filters have nothing to match against, since a row's metadata would
// otherwise always be empty. Returns a fresh map per call so rows never
// alias the same underlying map.
func rowMetadata(source SourceSpec, key string) map[string]any {
	meta := make(map[string]any, len(source.Metadata)+1)
	for k, v := range source.Metadata {
		meta[k] = v
	}
	meta["sourceKey"] = key
	return meta
}

// listObjectKeys pages through source's bucket/prefix via ContinuationToken.
// The platform key can read every bucket, so each page names accountID as
// the expected owner and the store refuses a bucket of another account.
func (s *IngestService) listObjectKeys(ctx context.Context, store objectstore.ObjectStore, accountID string, source SourceSpec) ([]string, error) {
	var keys []string
	var token *string
	for {
		out, err := store.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:              aws.String(source.Bucket),
			Prefix:              aws.String(source.Prefix),
			MaxKeys:             aws.Int64(ingestListPageSize),
			ContinuationToken:   token,
			ExpectedBucketOwner: aws.String(accountID),
		})
		if err != nil {
			return nil, err
		}
		for _, obj := range out.Contents {
			keys = append(keys, aws.StringValue(obj.Key))
		}
		if out.IsTruncated == nil || !*out.IsTruncated || out.NextContinuationToken == nil {
			break
		}
		token = out.NextContinuationToken
	}
	return keys, nil
}
