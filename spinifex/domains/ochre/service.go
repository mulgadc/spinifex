package ochre

import (
	"context"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// EndpointService is the serving-endpoint lifecycle surface, implemented both
// by the daemon-side Service (the sole KV writer, D2) and by
// NATSEndpointService (the NATS-forwarding client gateway-side code and tests
// use instead of importing this package's JetStream/launch dependencies).
type EndpointService interface {
	Ensure(ctx context.Context, in *EnsureEndpointInput, accountID string) (*EnsureEndpointOutput, error)
	Describe(ctx context.Context, in *DescribeEndpointInput, accountID string) (*DescribeEndpointOutput, error)
	List(ctx context.Context, in *ListEndpointsInput, accountID string) (*ListEndpointsOutput, error)
	Delete(ctx context.Context, in *DeleteEndpointInput, accountID string) (*DeleteEndpointOutput, error)
}

// ServiceDeps are the daemon-supplied collaborators the Service needs beyond
// NATS: the launch/VPC/volume plumbing and the GPU capacity view.
type ServiceDeps struct {
	Config *config.Config
	Launch LaunchDeps
	GPU    gpuSnapshotter
	// NodeID identifies which daemon replica's node a launched VM lands on
	// (stamped into EndpointRecord.NodeID).
	NodeID string
	// StartupTimeout bounds the readiness probe; zero takes defaultStartupTimeout.
	StartupTimeout time.Duration
	// HTTPClient is the readiness-probe client; nil takes a zero-value
	// *http.Client (context-deadline-bound, no extra per-request timeout needed).
	HTTPClient *http.Client
	// PollInterval overrides readinessPollInterval; zero takes the default.
	// Test-only knob so a readiness test does not wait out the production cadence.
	PollInterval time.Duration
	// Replicas sizes the bedrock-endpoints KV bucket on first create.
	Replicas int
	// MinResidency protects a freshly READY endpoint from eviction; zero takes
	// defaultMinResidency.
	MinResidency time.Duration
}

// Service is the daemon-side, KV-backed handler set for the serving-endpoint
// lifecycle. One per daemon; every replica subscribes the same NATS subjects
// on a shared queue group, so exactly one replica handles a given request, but
// any replica may read/write any key — hence the KV CAS layer beneath the
// local per-key mutex (see ensureMu).
type Service struct {
	nc    *nats.Conn
	deps  ServiceDeps
	store *endpointStore

	// ensureMu collapses concurrent Ensure calls FOR THE SAME KEY on THIS
	// replica into one KV round trip: without it, N concurrent local callers
	// all hit kv.Create and only the loser count changes, wasting N-1 network
	// round trips on every burst. It does nothing for concurrent Ensures
	// landing on different replicas — that race is only ever resolved by the
	// KV Create/CAS below, which is why both layers are required.
	ensureMu keyMutex

	// launchWG tracks in-flight async launches for test determinism (WaitLaunches).
	launchWG sync.WaitGroup

	// afterEvictionSelect, nil outside tests, runs between choosing an
	// eviction victim and its guarded teardown.
	afterEvictionSelect func(EndpointRecord)
}

var _ EndpointService = (*Service)(nil)

// NewService constructs a Service bound to nc, using deps for launch/capacity.
// The endpoints bucket is resolved lazily but memoised, so the get-or-create round
// trip is paid once for the daemon rather than once per KV call.
func NewService(nc *nats.Conn, deps ServiceDeps) *Service {
	js := serviceJetStream(nc)
	return &Service{
		nc:    nc,
		deps:  deps,
		store: newEndpointStore(js),
	}
}

// serviceJetStream derives a JetStream client from nc, or nil when there is no
// connection to derive one from. kvstore reports a nil client as
// missingJetStream, which is the error the accessors used to raise themselves.
func serviceJetStream(nc *nats.Conn) jetstream.JetStream {
	if nc == nil {
		return nil
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return nil
	}
	return js
}

// WaitLaunches blocks until every async launch this Service has started so
// far has finished. Test-only.
func (s *Service) WaitLaunches() { s.launchWG.Wait() }

func (s *Service) startupTimeout() time.Duration {
	if s.deps.StartupTimeout > 0 {
		return s.deps.StartupTimeout
	}
	return defaultStartupTimeout
}

func (s *Service) pollInterval() time.Duration {
	if s.deps.PollInterval > 0 {
		return s.deps.PollInterval
	}
	return readinessPollInterval
}

func (s *Service) minResidency() time.Duration {
	if s.deps.MinResidency > 0 {
		return s.deps.MinResidency
	}
	return defaultMinResidency
}

func (s *Service) httpClient() *http.Client {
	if s.deps.HTTPClient != nil {
		return s.deps.HTTPClient
	}
	return &http.Client{}
}

// resolveAccountID returns accountID, or awsidentifiers.GlobalAccountID for the zero
// value, so every existing Ensure/Describe/Delete caller that leaves the
// input's AccountID unset keeps resolving to the shared platform endpoint.
func resolveAccountID(accountID string) string {
	if accountID == "" {
		return awsidentifiers.GlobalAccountID
	}
	return accountID
}

// Ensure idempotently guarantees modelID's co-serve bundle has a running or
// starting endpoint. A model with no serving spec (unknown, or a provider
// entry) is rejected before any KV touch. Every member of a bundle resolves
// to the SAME key (see resolveKey), so a bundle is launched once for the
// whole group regardless of which member's Ensure got there first — the
// returned record always reports the state of that one shared launch, and
// its ModelID mirrors the model actually asked for rather than whichever
// member first created the record. Capacity is admission-checked before the
// claim so a refusal never leaves a STARTING record for a concurrent caller
// to observe.
func (s *Service) Ensure(ctx context.Context, in *EnsureEndpointInput, _ string) (*EnsureEndpointOutput, error) {
	if in == nil || in.ModelID == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	spec, specFound, selfHost := LookupCoServeGroup(in.ModelID)
	if !specFound || !selfHost {
		return nil, errors.New(awserrors.ErrorResourceNotFoundException)
	}

	// Serving endpoints are shared platform infra by default: an Ensure with
	// no AccountID converges on one shared VM stored under the system
	// account. A caller that supplies its own AccountID (a pinned,
	// account-scoped endpoint) gets a distinct key instead.
	storeAccountID := resolveAccountID(in.AccountID)
	key := EndpointKey(storeAccountID, spec.GroupID)

	unlock := s.ensureMu.lock(key)
	defer unlock()

	existing, found, err := s.store.get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("bedrock: read endpoint %s: %w", in.ModelID, err)
	}
	if found {
		switch existing.State {
		case StateStarting, StateReady:
			existing.ModelID = in.ModelID
			return &EnsureEndpointOutput{Endpoint: existing}, nil
		case StateDraining:
			return nil, awserrors.Errorf(awserrors.ErrorModelNotReadyException,
				"bedrock: endpoint for %s is draining", in.ModelID)
		case StateAbsent:
			// An absent record is launched afresh below.
		}
	}

	if err := admitBundleCapacity(s.deps.GPU, in.ModelID); err != nil {
		// No free device. A GPU held by a model nobody is calling is not a
		// reason to refuse this one, so make room and re-check — but return the
		// original refusal, unchanged, when nothing can be given up.
		if !s.evictForCapacity(ctx, in.ModelID, spec.TotalMinVRAMMiB) {
			return nil, err
		}
		if retryErr := admitBundleCapacity(s.deps.GPU, in.ModelID); retryErr != nil {
			return nil, retryErr
		}
	}
	if err := validateTransition(StateAbsent, StateStarting); err != nil {
		return nil, err
	}

	rec := EndpointRecord{
		AccountID:  storeAccountID,
		ModelID:    in.ModelID,
		State:      StateStarting,
		NodeID:     s.deps.NodeID,
		CreatedAt:  time.Now().UTC(),
		Generation: 1,
		Pinned:     in.Pinned,

		OperatorReserved: in.Pinned && in.OperatorReserved,
	}
	claimRev, err := s.store.Create(ctx, key, &rec)
	if err != nil {
		if errors.Is(err, kvstore.ErrExists) {
			// Lost the cross-replica race after the read above: some other
			// replica's Ensure claimed the key in between. Its record is the
			// answer, not an error.
			if winner, ok, gerr := s.store.get(ctx, key); gerr == nil && ok {
				winner.ModelID = in.ModelID
				return &EnsureEndpointOutput{Endpoint: winner}, nil
			}
		}
		return nil, fmt.Errorf("bedrock: claim endpoint %s: %w", in.ModelID, err)
	}

	// The launch outlives the request, so it runs on its own background
	// context rather than the caller's, which is cancelled once this reply is
	// written.
	launchCtx := context.Background()
	s.launchWG.Go(func() {
		staged := false
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(launchCtx, "bedrock: launch panic", "model", in.ModelID, "staged", staged, "panic", r)
				// A claim that names any resource keeps it.
				if !staged {
					s.abortLaunch(launchCtx, key, in.ModelID, claimRev)
				}
			}
		}()
		s.runLaunch(launchCtx, key, rec, claimRev, spec, &staged)
	})

	return &EnsureEndpointOutput{Endpoint: rec}, nil
}

// evictForCapacity stops the least recently used evictable endpoint so a
// pending launch can have its device, reporting whether one was stopped. The
// eviction goes through Delete, so the device is released by the same
// DRAINING -> terminate -> release path an operator delete takes rather than
// being taken from underneath a running process.
//
// wantModelID is excluded defensively: a caller that reached the capacity
// check has no endpoint of its own to evict, and stopping one to launch it
// again would be a no-op at best.
//
// Delete takes the per-key mutex for the victim while Ensure holds it for
// wantModelID. The two can never be the same key, so the locks are disjoint.
func (s *Service) evictForCapacity(ctx context.Context, wantModelID string, minVRAMMiB int) bool {
	recs, err := s.store.list(ctx, awsidentifiers.GlobalAccountID)
	if err != nil {
		slog.ErrorContext(ctx, "bedrock: list endpoints for eviction failed", "model", wantModelID, "err", err)
		return false
	}
	candidates := make([]EndpointRecord, 0, len(recs))
	for _, rec := range recs {
		if rec.ModelID != wantModelID {
			candidates = append(candidates, rec)
		}
	}

	victim, found := selectEvictable(candidates, s.deps.NodeID, s.minResidency(), time.Now().UTC())
	if !found {
		slog.InfoContext(ctx, "bedrock: no free GPU and nothing evictable",
			"model", wantModelID, "minVRAMMiB", minVRAMMiB, "endpoints", len(recs))
		return false
	}

	slog.InfoContext(ctx, "bedrock: evicting an idle endpoint to make room",
		"evicting", victim.ModelID, "instanceId", victim.InstanceID, "for", wantModelID,
		"idleSince", victim.LastActive())
	if s.afterEvictionSelect != nil {
		s.afterEvictionSelect(victim)
	}
	// Re-checked under the key's lock: a selection gone stale (replaced,
	// pinned, or otherwise moved on) is not torn down.
	admit := func(current EndpointRecord) bool {
		return current.State == StateReady && !current.Pinned && sameIncarnation(current, victim) &&
			current.Generation == victim.Generation
	}
	key := resolveKey(resolveAccountID(victim.AccountID), victim.ModelID)
	if _, err := s.deleteEndpoint(ctx, key, victim.ModelID, admit); errors.Is(err, errReclaimSuperseded) {
		slog.InfoContext(ctx, "bedrock: eviction victim changed since selection; not evicting",
			"evicting", victim.ModelID, "for", wantModelID)
		return false
	} else if err != nil {
		slog.ErrorContext(ctx, "bedrock: eviction failed; the pending launch keeps its capacity refusal",
			"evicting", victim.ModelID, "for", wantModelID, "err", err)
		return false
	}
	return true
}

// runLaunch launches the group's VM once, records it, and probes readiness.
// Each write is a CAS on the previous write's revision, from claimRev, so a
// superseded claim is never overwritten. staged is set once the claim names any resource.
func (s *Service) runLaunch(ctx context.Context, key string, rec EndpointRecord, claimRev uint64, spec CoServeGroupSpec, staged *bool) {
	members := make([]LaunchMemberInput, 0, len(spec.Members))
	for _, m := range spec.Members {
		members = append(members, LaunchMemberInput{ModelID: m.ModelID, Family: m.Family, VLLMArgs: m.VLLMArgs})
	}
	rev := claimRev
	out, err := LaunchServingVM(ctx, s.deps.Launch, LaunchInput{
		GroupID:      spec.GroupID,
		InstanceType: spec.InstanceType,
		Members:      members,
		AcknowledgeENI: func(ctx context.Context, eniID, subnetID string) error {
			pendingRec := rec
			pendingRec.PendingENI = &PendingENI{ID: eniID, SubnetID: subnetID}
			pendingRec.Generation++
			next, err := s.store.CompareAndSet(ctx, key, &pendingRec, rev)
			if err != nil {
				return err
			}
			rec, rev = pendingRec, next
			*staged = true
			return nil
		},
		AcknowledgeWeights: func(ctx context.Context, member LaunchMemberOutput, modelID string) error {
			ackRec := rec
			ackRec.Members = maps.Clone(rec.Members)
			if ackRec.Members == nil {
				ackRec.Members = map[string]MemberEndpoint{}
			}
			ackRec.Members[modelID] = MemberEndpoint(member)
			ackRec.Generation++
			next, err := s.store.CompareAndSet(ctx, key, &ackRec, rev)
			if err != nil {
				return err
			}
			rec, rev = ackRec, next
			*staged = true
			return nil
		},
		WeightsParent: "bedrock-endpoint/" + key + "@" + rec.CreatedAt.Format(time.RFC3339Nano),
		Stage: func(ctx context.Context, known *LaunchOutput) error {
			stagedRec := rec
			applyLaunchOutput(&stagedRec, known)
			stagedRec.PendingENI = nil
			stagedRec.Generation++
			next, err := s.store.CompareAndSet(ctx, key, &stagedRec, rev)
			if err != nil {
				return err
			}
			rec, rev = stagedRec, next
			*staged = true
			return nil
		},
	})
	if out == nil {
		if err == nil {
			err = errors.New("launcher returned no output")
		}
		slog.ErrorContext(ctx, "bedrock: launch serving VM failed", "group", spec.GroupID, "err", err)
		s.abortLaunch(ctx, key, rec.ModelID, rev)
		return
	}
	if out.InstanceID == "" {
		notLaunched := errors.Is(err, systeminstance.ErrSystemInstanceNotLaunched)
		var msg string
		switch {
		case rec.PendingENI != nil && rec.PendingENI.ID == out.ENIID && (len(out.Members) > 0 || len(rec.Members) > 0) &&
			(errors.Is(err, errRollbackIncomplete) || errors.Is(err, errWeightsUncertain) || errors.Is(err, errENIFencePending)):
			s.recordUnreleasedVolumes(ctx, key, rec, rev, spec.GroupID, out, err)
			return
		case errors.Is(err, errRollbackIncomplete):
			msg = "bedrock: launch stopped before any guest started but rollback is incomplete; keeping the claim and its resources"
		case errors.Is(err, errENIFencePending):
			// Any weights volumes were released, so only the ENI is logged.
			slog.ErrorContext(ctx, "bedrock: launch stopped before any guest started; keeping the claim and its confirmed serving ENI until its port withdrawal is proved",
				"group", spec.GroupID, "eni", out.ENIID, "eniIp", out.PrivateIP, "notLaunched", notLaunched, "err", err)
			return
		case rec.PendingENI != nil:
			msg = "bedrock: serving ENI create outcome unknown; keeping the claim and its acknowledged interface"
		default:
			msg = "bedrock: serving VM launch outcome unknown; keeping the claim and its resources"
		}
		slog.ErrorContext(ctx, msg, "group", spec.GroupID, "eni", rec.ENIID, "pendingEni", rec.PendingENI,
			"weightsVolumes", memberVolumeIDs(rec.Members), "notLaunched", notLaunched, "err", err)
		return
	}

	baseURL := applyLaunchOutput(&rec, out)

	// The VM has started: no later failure removes it, its children or its record.
	launchErr := err
	rec.Generation++
	identityRev, writeErr := s.store.CompareAndSet(ctx, key, &rec, rev)
	if launchErr != nil {
		slog.ErrorContext(ctx, "bedrock: serving VM launch failed after the VM started; keeping the VM and its resources",
			"group", spec.GroupID, "instanceId", rec.InstanceID, "eni", rec.ENIID,
			"weightsVolumes", memberVolumeIDs(rec.Members), "err", launchErr, "identityWriteErr", writeErr)
		return
	}
	if writeErr != nil {
		slog.ErrorContext(ctx, "bedrock: recording the started serving VM failed; keeping the VM and its resources",
			"group", spec.GroupID, "instanceId", rec.InstanceID, "eni", rec.ENIID, "err", writeErr)
		return
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, s.startupTimeout())
	defer cancel()
	if err := waitReadyAll(timeoutCtx, s.httpClient(), out.MemberReadinessTargets(), s.pollInterval()); err != nil {
		slog.ErrorContext(ctx, "bedrock: readiness probe failed; keeping the started serving VM and its resources",
			"group", spec.GroupID, "instanceId", rec.InstanceID, "err", err)
		return
	}

	if err := validateTransition(StateStarting, StateReady); err != nil {
		slog.ErrorContext(ctx, "bedrock: illegal transition to READY", "group", spec.GroupID, "err", err)
		return
	}
	rec.State = StateReady
	rec.BaseURL = baseURL
	rec.ReadyAt = time.Now().UTC()
	rec.Generation++

	if _, err := s.store.CompareAndSet(ctx, key, &rec, identityRev); err != nil {
		slog.ErrorContext(ctx, "bedrock: CAS write of READY state failed; keeping the started serving VM",
			"group", spec.GroupID, "instanceId", rec.InstanceID, "err", err)
	}
}

// recordUnreleasedVolumes sets the pending claim's members to exactly those
// whose clone is unconfirmed or whose undo failed, at its acknowledged revision.
func (s *Service) recordUnreleasedVolumes(ctx context.Context, key string, rec EndpointRecord, rev uint64, groupID string, out *LaunchOutput, launchErr error) {
	pending := rec
	pending.Members = make(map[string]MemberEndpoint, len(out.Members))
	for modelID, m := range out.Members {
		pending.Members[modelID] = MemberEndpoint(m)
	}
	pending.Generation++
	volumes := memberVolumeIDs(pending.Members)
	if _, err := s.store.CompareAndSet(ctx, key, &pending, rev); err != nil {
		slog.ErrorContext(ctx, "bedrock: launch stopped before any guest started and the claim write naming the unreleased weights volumes could not be confirmed",
			"group", groupID, "pendingEni", rec.PendingENI, "weightsVolumes", volumes, "acknowledgedVolumes", memberVolumeIDs(rec.Members),
			"err", err, "launchErr", launchErr)
		return
	}
	msg := "bedrock: launch stopped before any guest started; the claim keeps its pending ENI and no weights volume"
	switch {
	case errors.Is(launchErr, errWeightsUncertain):
		msg = "bedrock: launch stopped with an unconfirmed weights clone; the claim keeps its pending ENI and names the unresolved volumes"
	case errors.Is(launchErr, errRollbackIncomplete):
		msg = "bedrock: launch stopped before any guest started but weights rollback is incomplete; the claim keeps its pending ENI and names the unreleased volumes"
	}
	slog.ErrorContext(ctx, msg, "group", groupID, "pendingEni", rec.PendingENI, "weightsVolumes", volumes, "err", launchErr)
}

// applyLaunchOutput copies out's resources onto rec and returns the primary
// member's URL. BaseURL itself is published only at READY.
func applyLaunchOutput(rec *EndpointRecord, out *LaunchOutput) string {
	rec.InstanceID = out.InstanceID
	rec.ENIID = out.ENIID
	rec.PrivateIP = out.PrivateIP
	rec.Members = make(map[string]MemberEndpoint, len(out.Members))
	for modelID, m := range out.Members {
		rec.Members[modelID] = MemberEndpoint(m)
	}
	// WeightsVolumeID mirrors the generative member for callers that only use
	// the primary model (the reaper's scrape, the CLI summary).
	primary, ok := out.Members[out.PrimaryModelID]
	if !ok {
		return ""
	}
	rec.WeightsVolumeID = primary.WeightsVolumeID
	return "http://" + net.JoinHostPort(out.PrivateIP, strconv.Itoa(primary.Port))
}

// memberVolumeIDs lists the members' weights volumes in a stable order.
func memberVolumeIDs(members map[string]MemberEndpoint) []string {
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.WeightsVolumeID)
	}
	slices.Sort(ids)
	return ids
}

// resolveKey derives the bundle's KV storage key for modelID: the shared
// group key when modelID belongs to a catalog co-serve group, or a literal
// per-model key otherwise. The fallback covers both an uncatalogued model id
// (a test fixture) and keeps a standalone model's key identical to what
// EndpointKey(accountID, modelID) always produced, so today's behaviour is
// unchanged for a non-grouped model.
func resolveKey(accountID, modelID string) string {
	spec, found, selfHost := LookupCoServeGroup(modelID)
	if !found || !selfHost {
		return EndpointKey(accountID, modelID)
	}
	return EndpointKey(accountID, spec.GroupID)
}

// abortLaunch releases the failed launch claim if its revision still matches.
// A retry can then claim the endpoint.
func (s *Service) abortLaunch(ctx context.Context, key, modelID string, claimRev uint64) {
	if err := validateTransition(StateStarting, StateAbsent); err != nil {
		slog.ErrorContext(ctx, "bedrock: illegal abort transition", "model", modelID, "err", err)
		return
	}
	err := s.store.CompareAndDelete(ctx, key, claimRev)
	switch {
	case errors.Is(err, kvstore.ErrConflict):
		slog.InfoContext(ctx, "bedrock: failed launch claim is no longer current", "model", modelID)
	case err != nil:
		slog.ErrorContext(ctx, "bedrock: revert of failed launch failed; record may be stuck STARTING",
			"model", modelID, "err", err)
	}
}

// Describe returns modelID's current endpoint record, or a synthetic ABSENT
// record when none exists — never an error, since "not provisioned" is a
// normal answer, not a fault.
func (s *Service) Describe(ctx context.Context, in *DescribeEndpointInput, _ string) (*DescribeEndpointOutput, error) {
	if in == nil || in.ModelID == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	storeAccountID := resolveAccountID(in.AccountID)
	rec, found, err := s.store.get(ctx, resolveKey(storeAccountID, in.ModelID))
	if err != nil {
		return nil, fmt.Errorf("bedrock: describe endpoint %s: %w", in.ModelID, err)
	}
	if !found {
		rec = EndpointRecord{AccountID: storeAccountID, ModelID: in.ModelID, State: StateAbsent}
	} else {
		rec.ModelID = in.ModelID
	}
	return &DescribeEndpointOutput{Endpoint: rec}, nil
}

// List returns every endpoint record in the shared endpoints bucket, across
// every account: an operator listing must see a pinned, account-scoped
// endpoint alongside the shared platform ones, not just the latter.
func (s *Service) List(ctx context.Context, _ *ListEndpointsInput, _ string) (*ListEndpointsOutput, error) {
	recs, err := s.store.listAll(ctx)
	if err != nil {
		return nil, err
	}
	return &ListEndpointsOutput{Endpoints: recs}, nil
}

// Delete moves a READY endpoint to DRAINING, tears down its VM/ENI/weights
// volume, then deletes the record. Runs synchronously: unlike Ensure this is
// an explicit, infrequent operator action, so there is no client-latency
// reason to background it. An already-ABSENT endpoint is a no-op success, and
// a DRAINING one resumes: a teardown that failed partway must be retryable,
// or the record is stranded in a state nothing else clears.
func (s *Service) Delete(ctx context.Context, in *DeleteEndpointInput, _ string) (*DeleteEndpointOutput, error) {
	if in == nil || in.ModelID == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return s.deleteEndpoint(ctx, resolveKey(resolveAccountID(in.AccountID), in.ModelID), in.ModelID, nil)
}

// errReclaimSuperseded reports a reclaim refused because the endpoint is no
// longer the one its caller observed, or the caller no longer leads.
var errReclaimSuperseded = errors.New("bedrock: reclaim superseded")

// reclaim is the reaper's Delete. It tears the endpoint down only if, once the
// key is locked, the record is still the READY one observed and stillLeads
// holds; the READY-to-DRAINING CAS then makes the teardown this caller's alone.
func (s *Service) reclaim(ctx context.Context, observed EndpointRecord, stillLeads func() bool) error {
	admit := func(current EndpointRecord) bool {
		return current.State == StateReady && sameIncarnation(current, observed) &&
			current.Generation == observed.Generation && stillLeads()
	}
	_, err := s.deleteEndpoint(ctx, resolveKey(resolveAccountID(observed.AccountID), observed.ModelID), observed.ModelID, admit)
	return err
}

// deleteEndpoint is Delete for key. A non-nil admit is asked about the record
// read under the key's mutex; a false answer, no record, or a record moved
// before the draining CAS returns errReclaimSuperseded and changes nothing.
func (s *Service) deleteEndpoint(ctx context.Context, key, modelID string, admit func(EndpointRecord) bool) (*DeleteEndpointOutput, error) {
	unlock := s.ensureMu.lock(key)
	defer unlock()

	rec, rev, found, err := s.store.getRevision(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("bedrock: read endpoint %s: %w", modelID, err)
	}
	if admit != nil && (!found || !admit(rec)) {
		return nil, errReclaimSuperseded
	}
	if !found {
		return &DeleteEndpointOutput{Removed: false}, nil
	}
	if rec.State != StateReady && rec.State != StateDraining {
		return nil, awserrors.Errorf(awserrors.ErrorModelNotReadyException,
			"bedrock: endpoint for %s cannot be deleted (state=%s)", modelID, rec.State)
	}
	if rec.State == StateReady {
		if err := validateTransition(rec.State, StateDraining); err != nil {
			return nil, err
		}
		rec.State = StateDraining
		rec.Generation++
		next, err := s.store.CompareAndSet(ctx, key, &rec, rev)
		if err != nil {
			// A record moved since admission belongs to whoever moved it.
			if admit != nil && errors.Is(err, kvstore.ErrConflict) {
				return nil, errReclaimSuperseded
			}
			return nil, fmt.Errorf("bedrock: mark endpoint %s draining: %w", modelID, err)
		}
		rev = next
	}

	if err := TerminateServingVM(ctx, s.deps.Launch, rec); err != nil {
		return nil, fmt.Errorf("bedrock: delete endpoint %s: %w", modelID, err)
	}
	if err := validateTransition(StateDraining, StateAbsent); err != nil {
		return nil, err
	}
	// Guarded on the draining revision: another daemon may have finished this
	// teardown and claimed the key for a new endpoint, whose record stays.
	if err := s.store.CompareAndDelete(ctx, key, rev); err != nil {
		if !errors.Is(err, kvstore.ErrConflict) {
			return nil, fmt.Errorf("bedrock: remove endpoint %s record: %w", modelID, err)
		}
		slog.InfoContext(ctx, "bedrock: endpoint record replaced during teardown; leaving the replacement",
			"model", modelID, "instanceId", rec.InstanceID)
	}
	return &DeleteEndpointOutput{Removed: true}, nil
}

// sameIncarnation reports whether a and b are one launch of an endpoint. The
// generation restarts with every launch, so it cannot tell two apart alone.
func sameIncarnation(a, b EndpointRecord) bool {
	return a.InstanceID == b.InstanceID && a.CreatedAt.Equal(b.CreatedAt)
}

// keyMutex hands out a per-key *sync.Mutex, creating it on first use. Entries
// are never removed: the key space is the model catalog, which is small and
// static, so the map cannot grow unbounded.
type keyMutex struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// lock blocks until key's mutex is held and returns the matching unlock func.
func (k *keyMutex) lock(key string) func() {
	k.mu.Lock()
	m, ok := k.locks[key]
	if !ok {
		m = &sync.Mutex{}
		if k.locks == nil {
			k.locks = make(map[string]*sync.Mutex)
		}
		k.locks[key] = m
	}
	k.mu.Unlock()

	m.Lock()
	return m.Unlock
}
