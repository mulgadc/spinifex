package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// GetNodeFactsOutput is the response for GetNodeFacts.
type GetNodeFactsOutput struct {
	Nodes []clusterv1.NodeFacts `json:"nodes"`
}

// nodeFactsTimeout allows for a node rebuilding its facts, which reads every NIC.
const nodeFactsTimeout = 7 * time.Second

// GetNodeFacts gathers every node's hardware and network facts.
func GetNodeFacts(ctx context.Context, nc *nats.Conn, expectedNodes int) (*GetNodeFactsOutput, error) {
	frames, _, err := natsmsg.Gather(ctx, nc, clusterv1.NodeFactsSubject, []byte("{}"),
		natsmsg.GatherOpts{Timeout: nodeFactsTimeout, ExpectedNodes: expectedNodes})
	if err != nil {
		return nil, err
	}
	out := &GetNodeFactsOutput{Nodes: make([]clusterv1.NodeFacts, 0, len(frames))}
	for _, frame := range frames {
		var f clusterv1.NodeFacts
		if json.Unmarshal(frame.Data, &f) == nil && f.Node != "" {
			out.Nodes = append(out.Nodes, f)
		}
	}
	slices.SortFunc(out.Nodes, func(a, b clusterv1.NodeFacts) int {
		switch {
		case a.Node < b.Node:
			return -1
		case a.Node > b.Node:
			return 1
		}
		return 0
	})
	return out, nil
}

// Network test states.
const (
	NetworkTestRunning  = "running"
	NetworkTestComplete = "complete"
	NetworkTestFailed   = "failed"
	NetworkTestPending  = "pending"
)

// Bounds on one network test, so an admin cannot tie the cluster's links up.
const (
	defaultNetworkTestSeconds = 10
	defaultNetworkTestStreams = 4
	maxNetworkTestRuns        = 24
	maxNetworkTestListed      = 20
	networkTestRunSlack       = 20 * time.Second
	networkTestServeTimeout   = 5 * time.Second
)

// NetworkTest is one admin-requested test: every ordered pair of nodes on a
// plane, run one after another so no two share a link.
type NetworkTest struct {
	TestID          string              `json:"testId"`
	Plane           string              `json:"plane"`
	Status          string              `json:"status"`
	DurationSeconds int                 `json:"durationSeconds"`
	Streams         int                 `json:"streams"`
	StartedAt       time.Time           `json:"startedAt"`
	CompletedAt     *time.Time          `json:"completedAt,omitempty"`
	Error           string              `json:"error,omitempty"`
	Runs            []NetworkTestResult `json:"runs"`
}

// NetworkTestResult is one direction between two nodes.
type NetworkTestResult struct {
	clusterv1.NetTestRunResponse

	From   string `json:"from"`
	To     string `json:"to"`
	Status string `json:"status"`
}

// NetworkTestStore holds tests and the one cluster-wide claim on running one.
type NetworkTestStore interface {
	// Claim takes the cluster-wide slot for testID until the given time, and
	// reports ErrNetworkTestBusy while another unexpired claim holds it.
	Claim(ctx context.Context, testID string, until time.Time) error
	Release(ctx context.Context, testID string) error
	Put(ctx context.Context, t *NetworkTest) error
	Get(ctx context.Context, testID string) (*NetworkTest, error)
	// Index adds a recorded test to the newest ones a bounded history reads.
	Index(ctx context.Context, t *NetworkTest) error
	List(ctx context.Context) ([]NetworkTest, error)
	// Recent is List from the bounded history only. It is refused when that
	// history is not selected or not yet seeded, and never lists keys.
	Recent(ctx context.Context) ([]NetworkTest, error)
	// Holder is the test that holds an unexpired claim, or "" when none does.
	Holder(ctx context.Context) (string, error)
}

// ErrNetworkTestBusy is a claim refused because another test is running.
var ErrNetworkTestBusy = errors.New("a network test is already running")

// ErrNetworkTestHistoryLoading is a bounded history read before this gateway
// has seeded the recent-test index.
var ErrNetworkTestHistoryLoading = errors.New("network test history is still loading")

// ErrNetworkTestHistoryOff is a bounded history read on a gateway that has
// not selected the bounded history.
var ErrNetworkTestHistoryOff = errors.New("the bounded network test history is not enabled on this gateway")

// NetworkTestRecent is the TestId that selects the bounded history. A gateway
// that does not know it looks it up as one test, which does not exist.
const NetworkTestRecent = "recent"

const (
	networkTestBucket   = "spinifex-network-tests"
	networkTestTTL      = 7 * 24 * time.Hour
	networkTestClaimKey = "active"
	networkTestPrefix   = "test."
	networkTestIndexKey = "index.recent"
	networkTestSeedWait = 30 * time.Second
)

// networkTestIndex names the newest tests, newest first, so the history read
// gets a bounded number of records. Its key is outside the record prefix.
type networkTestIndex struct {
	Tests []networkTestIndexEntry `json:"tests"`
}

type networkTestIndexEntry struct {
	TestID    string    `json:"testId"`
	StartedAt time.Time `json:"startedAt"`
}

// add merges entries, keeps the newest maxNetworkTestListed and reports
// whether the index changed. It sorts once, so a seed of n tests costs n log n.
func (idx *networkTestIndex) add(entries ...networkTestIndexEntry) bool {
	seen := make(map[string]bool, len(idx.Tests)+len(entries))
	merged := make([]networkTestIndexEntry, 0, len(idx.Tests)+len(entries))
	for _, e := range slices.Concat(idx.Tests, entries) {
		if !seen[e.TestID] {
			seen[e.TestID] = true
			merged = append(merged, e)
		}
	}
	slices.SortFunc(merged, func(a, b networkTestIndexEntry) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(b.TestID, a.TestID)
	})
	if len(merged) > maxNetworkTestListed {
		merged = merged[:maxNetworkTestListed]
	}
	if slices.Equal(merged, idx.Tests) {
		return false
	}
	idx.Tests = merged
	return true
}

type networkTestClaim struct {
	TestID string    `json:"testId"`
	Until  time.Time `json:"until"`
}

// KVNetworkTests is the NetworkTestStore over a JetStream KV bucket, shared
// by every gateway so a test started through one is visible through all.
type KVNetworkTests struct {
	tests  *kvstore.Store[NetworkTest]
	claims *kvstore.Store[networkTestClaim]
	index  *kvstore.Store[networkTestIndex]
	// bounded reads history from the index; seeded is set once this gateway
	// has merged the retained tests into it.
	bounded bool
	seeded  atomic.Bool
}

var _ NetworkTestStore = (*KVNetworkTests)(nil)

// NewKVNetworkTests constructs the store over the cluster's JetStream client.
func NewKVNetworkTests(js jetstream.JetStream) *KVNetworkTests {
	b := kvstore.NewBucket(js, kvstore.Config{
		Name:    networkTestBucket,
		History: 1,
		TTL:     networkTestTTL,
		Missing: "network tests: no JetStream client configured",
	})
	return &KVNetworkTests{tests: kvstore.On[NetworkTest](b), claims: kvstore.On[networkTestClaim](b), index: kvstore.On[networkTestIndex](b)}
}

// Claim is a create-only write; an expired claim, left by a gateway that died
// mid-test, is replaced under its revision so two takers cannot both win.
func (s *KVNetworkTests) Claim(ctx context.Context, testID string, until time.Time) error {
	claim := &networkTestClaim{TestID: testID, Until: until}
	var held *networkTestClaim
	var rev uint64
	// A holder releasing between the create and the read leaves nothing to
	// read, so the create is tried again rather than failing the request.
	for attempt := 0; ; attempt++ {
		_, err := s.claims.Create(ctx, networkTestClaimKey, claim)
		if !errors.Is(err, kvstore.ErrExists) {
			return err
		}
		held, rev, err = s.claims.Get(ctx, networkTestClaimKey)
		if err == nil {
			break
		}
		if !errors.Is(err, kvstore.ErrNotFound) || attempt == 2 {
			return err
		}
	}
	if time.Now().Before(held.Until) {
		return ErrNetworkTestBusy
	}
	if _, err := s.claims.CompareAndSet(ctx, networkTestClaimKey, claim, rev); err != nil {
		if errors.Is(err, kvstore.ErrConflict) {
			return ErrNetworkTestBusy
		}
		return err
	}
	return nil
}

// Release expires the claim only if testID still holds it. The key stays, so
// it keeps naming the newest test for List after the slot is free.
func (s *KVNetworkTests) Release(ctx context.Context, testID string) error {
	held, rev, err := s.claims.Get(ctx, networkTestClaimKey)
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if held.TestID != testID {
		return nil
	}
	_, err = s.claims.CompareAndSet(ctx, networkTestClaimKey, &networkTestClaim{TestID: testID}, rev)
	return err
}

func (s *KVNetworkTests) Put(ctx context.Context, t *NetworkTest) error {
	return s.tests.Set(ctx, networkTestPrefix+t.TestID, t)
}

func (s *KVNetworkTests) Get(ctx context.Context, testID string) (*NetworkTest, error) {
	t, _, err := s.tests.Get(ctx, networkTestPrefix+testID)
	return t, err
}

// WithBoundedHistory selects the index for the history read. Every gateway
// that starts tests must then write the index, so it suits a single gateway.
func (s *KVNetworkTests) WithBoundedHistory() *KVNetworkTests {
	s.bounded = true
	return s
}

// Index is a revision-guarded merge, so concurrent starts and the seed keep
// each other's entries. Without the bounded history it writes nothing.
func (s *KVNetworkTests) Index(ctx context.Context, t *NetworkTest) error {
	if !s.bounded {
		return nil
	}
	return s.index.Upsert(ctx, networkTestIndexKey, func(idx *networkTestIndex) (bool, error) {
		return idx.add(networkTestIndexEntry{TestID: t.TestID, StartedAt: t.StartedAt}), nil
	})
}

// SeedIndex merges every retained test into the index. It lists the bucket,
// so it runs at gateway start and never on a request.
func (s *KVNetworkTests) SeedIndex(ctx context.Context) error {
	tests, err := s.tests.List(ctx, networkTestPrefix)
	if err != nil {
		return err
	}
	var seed networkTestIndex
	entries := make([]networkTestIndexEntry, len(tests))
	for i, t := range tests {
		entries[i] = networkTestIndexEntry{TestID: t.TestID, StartedAt: t.StartedAt}
	}
	seed.add(entries...)
	err = s.index.Upsert(ctx, networkTestIndexKey, func(idx *networkTestIndex) (bool, error) {
		return idx.add(seed.Tests...), nil
	})
	if err != nil {
		return err
	}
	s.seeded.Store(true)
	return nil
}

// StartIndexSeed seeds the index in the background, retrying until it lands
// or ctx ends. History reads report that they are loading meanwhile.
func (s *KVNetworkTests) StartIndexSeed(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			err := s.SeedIndex(ctx)
			if err == nil {
				return
			}
			slog.WarnContext(ctx, "network tests: seed the recent-test index", "err", err)
			timer := time.NewTimer(jittered(networkTestSeedWait))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// List also reads the newest test by the key its claim names. A listing can
// miss a key while it is rewritten, and only the newest test still is, unless
// its runner overran the claim. The bounded history only refreshes an indexed
// test, so a test that was never indexed displaces none.
func (s *KVNetworkTests) List(ctx context.Context) ([]NetworkTest, error) {
	var tests []NetworkTest
	var err error
	if s.bounded {
		tests, err = s.recent(ctx)
	} else {
		tests, err = s.tests.List(ctx, networkTestPrefix)
	}
	if err != nil {
		return nil, err
	}
	newest, err := s.newest(ctx)
	if err != nil {
		slog.WarnContext(ctx, "network tests: read the newest test", "err", err)
		return tests, nil
	}
	if newest == nil {
		return tests, nil
	}
	if i := slices.IndexFunc(tests, func(t NetworkTest) bool { return t.TestID == newest.TestID }); i >= 0 {
		tests[i] = *newest
		return tests, nil
	}
	if s.bounded {
		return tests, nil
	}
	return append(tests, *newest), nil
}

func (s *KVNetworkTests) Recent(ctx context.Context) ([]NetworkTest, error) {
	if !s.bounded {
		return nil, ErrNetworkTestHistoryOff
	}
	return s.List(ctx)
}

// recent reads the indexed tests, never a listing. Once seeded, a missing
// index is an empty history.
func (s *KVNetworkTests) recent(ctx context.Context) ([]NetworkTest, error) {
	if !s.seeded.Load() {
		return nil, ErrNetworkTestHistoryLoading
	}
	idx, _, err := s.index.Get(ctx, networkTestIndexKey)
	if errors.Is(err, kvstore.ErrNotFound) {
		idx = &networkTestIndex{}
	} else if err != nil {
		return nil, err
	}
	tests := make([]NetworkTest, 0, len(idx.Tests))
	for _, e := range idx.Tests {
		t, err := s.Get(ctx, e.TestID)
		if errors.Is(err, kvstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		tests = append(tests, *t)
	}
	return tests, nil
}

func (s *KVNetworkTests) Holder(ctx context.Context) (string, error) {
	claim, _, err := s.claims.Get(ctx, networkTestClaimKey)
	if errors.Is(err, kvstore.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !time.Now().Before(claim.Until) {
		return "", nil
	}
	return claim.TestID, nil
}

// newest is the test the claim names, or nil when there is no claim or its
// test has no record.
func (s *KVNetworkTests) newest(ctx context.Context) (*NetworkTest, error) {
	claim, _, err := s.claims.Get(ctx, networkTestClaimKey)
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := s.Get(ctx, claim.TestID)
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil, nil
	}
	return t, err
}

// StartNetworkTest validates the request, claims the cluster-wide slot,
// records the test and returns at once; the runs converge in the background.
func (d Deps) StartNetworkTest(ctx context.Context, args map[string]string) (*NetworkTest, error) {
	if d.NetworkTests == nil || d.NATS == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	plane := args["Plane"]
	if plane != clusterv1.PlaneWAN && plane != clusterv1.PlaneLAN && plane != clusterv1.PlaneVPC {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "Plane must be wan, lan or vpc")
	}
	duration, err := intArg(args, "DurationSeconds", defaultNetworkTestSeconds, minNetTestSeconds, maxNetTestSeconds)
	if err != nil {
		return nil, err
	}
	streams, err := intArg(args, "Streams", defaultNetworkTestStreams, 1, maxNetTestStreams)
	if err != nil {
		return nil, err
	}
	runs, err := networkTestPairs(d.NodeIDs, args["Source"], args["Target"])
	if err != nil {
		return nil, err
	}

	test := &NetworkTest{
		TestID: newNetworkTestID(), Plane: plane, Status: NetworkTestRunning,
		DurationSeconds: duration, Streams: streams, StartedAt: time.Now().UTC(), Runs: runs,
	}
	perRun := time.Duration(duration)*time.Second + networkTestRunSlack + networkTestServeTimeout
	until := time.Now().Add(time.Duration(len(runs))*perRun + time.Minute)
	switch err := d.NetworkTests.Claim(ctx, test.TestID, until); {
	case errors.Is(err, ErrNetworkTestBusy):
		return nil, awserrors.Errorf(awserrors.ErrorIncorrectState, "%s", err.Error())
	case err != nil:
		slog.ErrorContext(ctx, "StartNetworkTest: claim", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := d.NetworkTests.Put(ctx, test); err != nil {
		_ = d.NetworkTests.Release(ctx, test.TestID)
		slog.ErrorContext(ctx, "StartNetworkTest: record", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// Indexed after the record lands, so a failed record write displaces no
	// listed test. A test that is not indexed never runs; with its claim
	// released, a read reports its record as interrupted.
	if err := d.NetworkTests.Index(ctx, test); err != nil {
		_ = d.NetworkTests.Release(ctx, test.TestID)
		slog.ErrorContext(ctx, "StartNetworkTest: index", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	slog.InfoContext(ctx, "network test started", "test_id", test.TestID, "plane", plane, "runs", len(runs))

	started := *test
	started.Runs = slices.Clone(test.Runs)
	go d.runNetworkTest(context.WithoutCancel(ctx), test, perRun)
	return &started, nil
}

// These mirror the daemon's limits, which refuse anything outside them.
const (
	minNetTestSeconds = 5
	maxNetTestSeconds = 30
	maxNetTestStreams = 16
)

func intArg(args map[string]string, name string, def, lo, hi int) (int, error) {
	raw := args[name]
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < lo || v > hi {
		return 0, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "%s must be between %d and %d", name, lo, hi)
	}
	return v, nil
}

// networkTestPairs is both directions between source and target, or with no
// target every ordered pair of nodes, the source's first.
func networkTestPairs(nodes []string, source, target string) ([]NetworkTestResult, error) {
	known := func(n string) bool { return slices.Contains(nodes, n) }
	if source != "" && !known(source) {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "unknown Source node")
	}
	if target != "" && !known(target) {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "unknown Target node")
	}
	var runs []NetworkTestResult
	add := func(from, to string) {
		runs = append(runs, NetworkTestResult{From: from, To: to, Status: NetworkTestPending})
	}
	switch {
	case source != "" && target != "":
		if source == target {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterCombination, "Source and Target must differ")
		}
		add(source, target)
		add(target, source)
	case target != "":
		return nil, awserrors.Errorf(awserrors.ErrorMissingParameter, "Target needs a Source")
	default:
		order := slices.Clone(nodes)
		slices.Sort(order)
		if source != "" {
			order = append([]string{source}, slices.DeleteFunc(order, func(n string) bool { return n == source })...)
		}
		for _, from := range order {
			for _, to := range order {
				if from != to {
					add(from, to)
				}
			}
		}
	}
	if len(runs) == 0 {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "a network test needs at least two nodes")
	}
	if len(runs) > maxNetworkTestRuns {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "too many nodes for a full mesh; name a Source and Target")
	}
	return runs, nil
}

func newNetworkTestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "nt-" + hex.EncodeToString(b)
}

// runNetworkTest drives each run in turn and writes the record after each,
// so a poller sees results as they land.
func (d Deps) runNetworkTest(parent context.Context, test *NetworkTest, perRun time.Duration) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(len(test.Runs))*perRun+time.Minute)
	defer cancel()
	defer func() {
		if err := d.NetworkTests.Release(parent, test.TestID); err != nil {
			slog.Warn("network test: release claim", "test_id", test.TestID, "err", err)
		}
	}()

	failed := 0
	for i := range test.Runs {
		run := &test.Runs[i]
		run.Status = NetworkTestRunning
		d.saveNetworkTest(ctx, test)
		res, err := d.runNetworkTestPair(ctx, test, run.From, run.To, perRun)
		run.NetTestRunResponse = res
		if err != nil {
			run.Status, run.Error = NetworkTestFailed, err.Error()
			failed++
		} else {
			run.Status = NetworkTestComplete
		}
	}
	now := time.Now().UTC()
	test.CompletedAt = &now
	test.Status = NetworkTestComplete
	if failed == len(test.Runs) {
		test.Status, test.Error = NetworkTestFailed, "every run failed"
	}
	// The run deadline may have passed, and the final status must still land.
	d.saveNetworkTest(parent, test)
	slog.Info("network test finished", "test_id", test.TestID, "status", test.Status, "failed_runs", failed)
}

func (d Deps) saveNetworkTest(ctx context.Context, test *NetworkTest) {
	if err := d.NetworkTests.Put(ctx, test); err != nil {
		slog.Warn("network test: write record", "test_id", test.TestID, "err", err)
	}
}

func (d Deps) runNetworkTestPair(ctx context.Context, test *NetworkTest, from, to string, perRun time.Duration) (clusterv1.NetTestRunResponse, error) {
	var res clusterv1.NetTestRunResponse
	serveReq, err := json.Marshal(clusterv1.NetTestServeRequest{Plane: test.Plane, DurationSeconds: test.DurationSeconds})
	if err != nil {
		return res, fmt.Errorf("encode serve request: %w", err)
	}
	serveTimeout := networkTestServeTimeout
	if d.networkTestServeTimeout > 0 {
		serveTimeout = d.networkTestServeTimeout
	}
	sctx, scancel := context.WithTimeout(ctx, serveTimeout)
	defer scancel()
	msg, err := d.NATS.RequestWithContext(sctx, clusterv1.NetTestServeSubject(to), serveReq)
	if err != nil {
		return res, fmt.Errorf("%s did not start its server: %w", to, err)
	}
	var served clusterv1.NetTestServeResponse
	if err := json.Unmarshal(msg.Data, &served); err != nil {
		return res, fmt.Errorf("%s: malformed serve reply", to)
	}
	if served.Error != "" {
		return res, fmt.Errorf("%s: %s", to, served.Error)
	}

	runReq, err := json.Marshal(clusterv1.NetTestRunRequest{
		Plane: test.Plane, Target: to, Address: served.Address, Port: served.Port,
		DurationSeconds: test.DurationSeconds, Streams: test.Streams,
	})
	if err != nil {
		return res, fmt.Errorf("encode run request: %w", err)
	}
	rctx, cancel := context.WithTimeout(ctx, perRun)
	defer cancel()
	msg, err = d.NATS.RequestWithContext(rctx, clusterv1.NetTestRunSubject(from), runReq)
	if err != nil {
		return res, fmt.Errorf("%s did not report a result: %w", from, err)
	}
	if err := json.Unmarshal(msg.Data, &res); err != nil {
		return res, fmt.Errorf("%s: malformed result", from)
	}
	if res.Error != "" {
		return res, errors.New(res.Error)
	}
	return res, nil
}

// DescribeNetworkTestsOutput is the response for DescribeNetworkTests.
type DescribeNetworkTestsOutput struct {
	Tests []NetworkTest `json:"tests"`
}

// DescribeNetworkTests returns one test by ID, or the most recent ones. With
// the bounded history, the TestId NetworkTestRecent reads them from it only;
// without it, that TestId is one test ID, as on any other gateway.
func (d Deps) DescribeNetworkTests(ctx context.Context, args map[string]string) (*DescribeNetworkTestsOutput, error) {
	if d.NetworkTests == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	id := args["TestId"]
	var tests []NetworkTest
	var err error
	if id == NetworkTestRecent {
		tests, err = d.NetworkTests.Recent(ctx)
	}
	if id != "" && (id != NetworkTestRecent || errors.Is(err, ErrNetworkTestHistoryOff)) {
		t, err := d.NetworkTests.Get(ctx, id)
		if errors.Is(err, kvstore.ErrNotFound) {
			return nil, awserrors.Errorf(awserrors.ErrorResourceNotFound, "no network test %s", id)
		}
		if err != nil {
			return nil, err
		}
		tests := []NetworkTest{*t}
		if err := d.markInterrupted(ctx, tests); err != nil {
			return nil, err
		}
		return &DescribeNetworkTestsOutput{Tests: tests}, nil
	}
	if id == "" {
		tests, err = d.NetworkTests.List(ctx)
	}
	if errors.Is(err, ErrNetworkTestHistoryLoading) {
		return nil, awserrors.Errorf(awserrors.ErrorServiceUnavailable, "%s", err.Error())
	}
	if err != nil {
		return nil, err
	}
	if err := d.markInterrupted(ctx, tests); err != nil {
		return nil, err
	}
	slices.SortFunc(tests, func(a, b NetworkTest) int { return b.StartedAt.Compare(a.StartedAt) })
	if len(tests) > maxNetworkTestListed {
		tests = tests[:maxNetworkTestListed]
	}
	if tests == nil {
		tests = []NetworkTest{}
	}
	return &DescribeNetworkTestsOutput{Tests: tests}, nil
}

// markInterrupted reports a running test that no longer holds the claim as
// failed: its runner died with its gateway and will never write the outcome.
func (d Deps) markInterrupted(ctx context.Context, tests []NetworkTest) error {
	holder, err := d.NetworkTests.Holder(ctx)
	if err != nil {
		return err
	}
	for i := range tests {
		t := &tests[i]
		if t.Status != NetworkTestRunning || t.TestID == holder {
			continue
		}
		// The runner saves its outcome before it releases, so read it again.
		fresh, err := d.NetworkTests.Get(ctx, t.TestID)
		if err != nil {
			return err
		}
		if fresh.Status != NetworkTestRunning {
			*t = *fresh
			continue
		}
		t.Status, t.Error = NetworkTestFailed, "interrupted"
		for j := range t.Runs {
			if t.Runs[j].Status == NetworkTestRunning {
				t.Runs[j].Status, t.Runs[j].Error = NetworkTestFailed, "interrupted"
			}
		}
	}
	return nil
}
