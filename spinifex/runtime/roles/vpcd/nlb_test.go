package vpcd

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingOVN counts the writes that reach the Northbound client and can hold
// back the read-back, as a client cache that lags would.
type countingOVN struct {
	nlbOVN

	mu      sync.Mutex
	applied map[string]int
	lag     int
}

func (c *countingOVN) ApplyNLBIntents(ctx context.Context, vpcID string, in []networkv1.NLBIntent) (ovn.NLBApplyResult, error) {
	c.mu.Lock()
	c.applied[vpcID]++
	c.mu.Unlock()
	return c.nlbOVN.ApplyNLBIntents(ctx, vpcID, in)
}

func (c *countingOVN) ReadNLBApplied(ctx context.Context, vpcID string, in []networkv1.NLBIntent) (map[string]uint64, error) {
	c.mu.Lock()
	if c.lag > 0 {
		c.lag--
		c.mu.Unlock()
		return map[string]uint64{}, nil
	}
	c.mu.Unlock()
	return c.nlbOVN.ReadNLBApplied(ctx, vpcID, in)
}

func (c *countingOVN) count(vpcID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applied[vpcID]
}

type nlbEnv struct {
	cli    *ovn.LiveClient
	count  *countingOVN
	js     jetstream.JetStream
	runner *nlbRunner
	lease  error
}

func newNLBEnv(t *testing.T) *nlbEnv {
	t.Helper()
	nb := ovntest.StartNB(t)
	cli := ovn.NewLiveClient(nb.Endpoint)
	require.NoError(t, cli.Connect(t.Context()))
	t.Cleanup(cli.Close)
	for _, sw := range []struct{ name, vpc string }{{"subnet-a", "vpc-a"}, {"subnet-b", "vpc-b"}} {
		_, _, err := cli.EnsureLogicalSwitch(t.Context(), &nbdb.LogicalSwitch{
			Name:        sw.name,
			ExternalIDs: map[string]string{ovn.ExternalIDVPCID: sw.vpc, ovn.ExternalIDSubnetID: sw.name},
		})
		require.NoError(t, err)
		require.NoError(t, cli.CreateLogicalSwitchPort(t.Context(), sw.name, &nbdb.LogicalSwitchPort{
			Name: "rtr-port-" + sw.name, Type: "router", Addresses: []string{"router"},
			Options:     map[string]string{"router-port": "rtr-" + sw.name},
			ExternalIDs: map[string]string{ovn.ExternalIDSubnetID: sw.name},
		}))
	}
	_, _, js := testutil.StartTestJetStream(t)
	e := &nlbEnv{cli: cli, count: &countingOVN{nlbOVN: cli, applied: map[string]int{}}, js: js}
	e.runner = &nlbRunner{
		ovn: e.count, js: js, confirm: func(context.Context) error { return e.lease },
		wake:      make(chan struct{}, 1),
		listKeys:  func(ctx context.Context, kv jetstream.KeyValue) ([]string, error) { return kv.Keys(ctx) },
		leaderGet: kvstore.LeaderGetOf(js, networkv1.NLBIntentBucket),
	}
	return e
}

func (e *nlbEnv) createIntentBucket(t *testing.T) jetstream.KeyValue {
	t.Helper()
	kv, err := kvstore.GetOrCreateBucket(t.Context(), e.js, networkv1.NLBIntentBucket, 10)
	require.NoError(t, err)
	return kv
}

func nlbIntentFor(id, vpc, subnet, vip string, gen uint64) networkv1.NLBIntent {
	return networkv1.NLBIntent{
		FormatVersion: networkv1.NLBIntentFormatVersion, AccountID: "111122223333", VpcID: vpc,
		LoadBalancerID: id, Generation: gen,
		Mappings: []networkv1.NLBMapping{{
			SubnetID: subnet, PrivateVIP: vip,
			Listeners: []networkv1.NLBListener{{
				Protocol: "tcp", Port: 80, TargetGroupID: "tg-1",
				Backends: []networkv1.NLBBackend{{IP: "10.0.0.5", Port: 80}},
			}},
		}},
	}
}

func putIntent(t *testing.T, kv jetstream.KeyValue, in networkv1.NLBIntent) {
	t.Helper()
	data, err := json.Marshal(in)
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), in.LoadBalancerID, data)
	require.NoError(t, err)
}

func (e *nlbEnv) owners(t *testing.T) map[string][]string {
	t.Helper()
	o, err := e.cli.NLBOwnersByVPC(t.Context())
	require.NoError(t, err)
	return o
}

// appliedGeneration reads the applied record of one load balancer.
func (e *nlbEnv) appliedGeneration(t *testing.T, id string) (uint64, bool) {
	t.Helper()
	kv, err := e.js.KeyValue(t.Context(), networkv1.NLBAppliedBucket)
	if err != nil {
		return 0, false
	}
	entry, err := kv.Get(t.Context(), id)
	if err != nil {
		return 0, false
	}
	a, err := networkv1.DecodeNLBApplied(entry.Value())
	require.NoError(t, err)
	return a.Generation, true
}

// passUntilApplied runs passes until the applied record shows gen.
func (e *nlbEnv) passUntilApplied(t *testing.T, id string, gen uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		e.runner.pass(t.Context())
		got, ok := e.appliedGeneration(t, id)
		return ok && got == gen
	}, 5*time.Second, 10*time.Millisecond)
}

// Verifies: ADR-0020:S10
// A new runner writes the rows of every intent in KV and records the generation.
func TestADR0020S10_RestartReassertsRowsFromKVAlone(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 3))
	putIntent(t, kv, nlbIntentFor("nlb-b1", "vpc-b", "subnet-b", "10.1.0.10", 5))
	require.Empty(t, e.owners(t))

	e.passUntilApplied(t, "nlb-a1", 3)
	e.passUntilApplied(t, "nlb-b1", 5)
	assert.Equal(t, map[string][]string{"vpc-a": {"nlb-a1"}, "vpc-b": {"nlb-b1"}}, e.owners(t))
}

// Verifies: ADR-0020:S10
// An intent that cannot be read leaves its VPC alone, and other VPCs go on.
func TestADR0020S10_IncompleteVPCIsNeitherWrittenNorPruned(t *testing.T) {
	for name, bad := range map[string]string{
		"undecodable":     `{not json`,
		"unknown version": `{"format_version":2,"load_balancer_id":"nlb-a1","vpc_id":"vpc-a"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newNLBEnv(t)
			kv := e.createIntentBucket(t)
			putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
			e.passUntilApplied(t, "nlb-a1", 1)
			require.Equal(t, 1, e.count.count("vpc-a"))

			_, err := kv.Put(t.Context(), "nlb-a1", []byte(bad))
			require.NoError(t, err)
			putIntent(t, kv, nlbIntentFor("nlb-a2", "vpc-a", "subnet-a", "10.0.0.11", 1))
			putIntent(t, kv, nlbIntentFor("nlb-b1", "vpc-b", "subnet-b", "10.1.0.10", 1))
			e.passUntilApplied(t, "nlb-b1", 1)

			assert.Equal(t, 1, e.count.count("vpc-a"), "the incomplete VPC is not written")
			assert.Equal(t, map[string][]string{"vpc-a": {"nlb-a1"}, "vpc-b": {"nlb-b1"}}, e.owners(t))
			_, ok := e.appliedGeneration(t, "nlb-a2")
			assert.False(t, ok)
		})
	}
}

// Verifies: ADR-0020:S10
// A runner that does not hold the lease writes nothing to OVN or to KV.
func TestADR0020S10_LostLeaseWritesNothing(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
	e.lease = errors.New("lease lost")

	e.runner.pass(t.Context())

	assert.Zero(t, e.count.count("vpc-a"))
	assert.Empty(t, e.owners(t))
	_, ok := e.appliedGeneration(t, "nlb-a1")
	assert.False(t, ok)
}

// Verifies: ADR-0020:S10
// A missing intent bucket is not read as no intents, so nothing is pruned.
func TestADR0020S10_MissingIntentBucketPrunesNothing(t *testing.T) {
	e := newNLBEnv(t)
	_, err := e.cli.ApplyNLBIntents(t.Context(), "vpc-a", []networkv1.NLBIntent{nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1)})
	require.NoError(t, err)

	e.runner.pass(t.Context())

	assert.Zero(t, e.count.count("vpc-a"))
	assert.Equal(t, map[string][]string{"vpc-a": {"nlb-a1"}}, e.owners(t))

	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 2))
	e.passUntilApplied(t, "nlb-a1", 2)
}

// Verifies: ADR-0020:S10
// An update that raises no watch event is written by the next timed pass.
func TestADR0020S10_UpdateWithoutWatchEventIsWrittenByTimedPass(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	ticks := make(chan time.Time)
	e.runner.ticks = ticks
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.runner.run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
	ticks <- time.Time{}

	require.Eventually(t, func() bool {
		got, ok := e.appliedGeneration(t, "nlb-a1")
		if !ok || got != 1 {
			ticks <- time.Time{}
		}
		return ok && got == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// Verifies: ADR-0020:S10
// A watch update wakes a pass without a tick.
func TestADR0020S10_WatchUpdateWakesAPass(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	bucket := kvstore.NewBucket(e.js, kvstore.Config{Name: networkv1.NLBIntentBucket, AttachOnly: true})
	e.runner.openWatch = func(ctx context.Context) (jetstream.KeyWatcher, error) { return bucket.Watch(ctx, ">") }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.runner.run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	require.Eventually(t, func() bool {
		e.runner.mu.Lock()
		defer e.runner.mu.Unlock()
		return e.runner.watch != nil
	}, 5*time.Second, 10*time.Millisecond)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))

	require.Eventually(t, func() bool {
		got, ok := e.appliedGeneration(t, "nlb-a1")
		return ok && got == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// Verifies: ADR-0020:S10
// The generation is recorded only once the rows read back, and only once.
func TestADR0020S10_AppliedGenerationFollowsReadBack(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
	e.count.lag = 1

	e.runner.pass(t.Context())
	_, ok := e.appliedGeneration(t, "nlb-a1")
	assert.False(t, ok, "the read-back did not show the rows yet")

	e.passUntilApplied(t, "nlb-a1", 1)
	applied, err := e.js.KeyValue(t.Context(), networkv1.NLBAppliedBucket)
	require.NoError(t, err)
	first, err := applied.Get(t.Context(), "nlb-a1")
	require.NoError(t, err)

	e.runner.pass(t.Context())
	second, err := applied.Get(t.Context(), "nlb-a1")
	require.NoError(t, err)
	assert.Equal(t, first.Revision(), second.Revision(), "an unchanged generation is not written again")

	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 2))
	e.passUntilApplied(t, "nlb-a1", 2)
}

// Verifies: ADR-0020:S10
// A VPC whose last intent was removed is pruned with an empty list.
func TestADR0020S10_RemovedIntentIsPrunedFromItsVPC(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
	e.passUntilApplied(t, "nlb-a1", 1)

	require.NoError(t, kv.Delete(t.Context(), "nlb-a1"))
	e.runner.pass(t.Context())

	assert.Empty(t, e.owners(t))
}

// Verifies: ADR-0020:S10
// A replica that lacks a key whose rows exist does not make the runner prune them.
func TestADR0020S10_LaggingReplicaMissingKeyDoesNotPrune(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
	e.passUntilApplied(t, "nlb-a1", 1)

	e.runner.listKeys = func(context.Context, jetstream.KeyValue) ([]string, error) { return nil, nil }
	e.runner.pass(t.Context())
	assert.Equal(t, map[string][]string{"vpc-a": {"nlb-a1"}}, e.owners(t), "the leader still has the intent")

	leader := e.runner.leaderGet
	e.runner.leaderGet = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		return nil, errors.New("no leader")
	}
	before := e.count.count("vpc-a")
	e.runner.pass(t.Context())
	assert.Equal(t, before, e.count.count("vpc-a"), "a failed leader read skips the VPC")
	assert.Equal(t, map[string][]string{"vpc-a": {"nlb-a1"}}, e.owners(t))
	e.runner.leaderGet = leader
}

// Verifies: ADR-0020:S10
// A key that the leader no longer has is gone, so its rows are pruned.
func TestADR0020S10_LeaderNotFoundAllowsPrune(t *testing.T) {
	e := newNLBEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 1))
	e.passUntilApplied(t, "nlb-a1", 1)

	require.NoError(t, kv.Delete(t.Context(), "nlb-a1"))
	e.runner.listKeys = func(context.Context, jetstream.KeyValue) ([]string, error) { return []string{"nlb-a1"}, nil }
	e.runner.pass(t.Context())

	assert.Empty(t, e.owners(t))
}
