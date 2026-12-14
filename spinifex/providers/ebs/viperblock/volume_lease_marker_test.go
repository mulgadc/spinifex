package viperblock

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerHdrs is a KV delete marker's headers, base64 as STREAM.MSG.GET sends them.
const markerHdrs = "TkFUUy8xLjANCktWLU9wZXJhdGlvbjogREVMDQoNCg=="

const wrongLastSeq = `{"error":{"code":400,"err_code":10071,"description":"wrong last sequence"}}`

// scriptedLeaseStore answers lease writes and reads in order, from a script.
// Each write records the expected last sequence it carried.
type scriptedLeaseStore struct {
	mu       sync.Mutex
	writes   []string
	reads    []string
	expected []string
}

func (s *scriptedLeaseStore) serve(t *testing.T, nc *nats.Conn, key string) {
	t.Helper()
	next := func(script *[]string) []byte {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(*script) == 0 {
			t.Errorf("an unscripted request for %s", key)
			return []byte(wrongLastSeq)
		}
		reply := (*script)[0]
		*script = (*script)[1:]
		return []byte(reply)
	}
	write, err := nc.Subscribe("$KV."+volumeLeaseBucket+"."+key, func(m *nats.Msg) {
		s.mu.Lock()
		s.expected = append(s.expected, m.Header.Get(jetstream.ExpectedLastSubjSeqHeader))
		s.mu.Unlock()
		_ = m.Respond(next(&s.writes))
	})
	require.NoError(t, err)
	read, err := nc.Subscribe(leaseMsgGetSubject, func(m *nats.Msg) { _ = m.Respond(next(&s.reads)) })
	require.NoError(t, err)
	t.Cleanup(func() { _ = write.Unsubscribe(); _ = read.Unsubscribe() })
	require.NoError(t, nc.Flush())
}

// releaseOnlyKV accepts the release of a lease that a publish took and then
// gave up when the volume did not open.
type releaseOnlyKV struct{ jetstream.KeyValue }

func (releaseOnlyKV) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error { return nil }

// TestVolumeLease_CreateClaimsAKeyWhoseMarkerExpiresDuringTheClaim: the
// bucket TTL removes a released lease's delete marker while a claim is in
// flight. The key is then free, so the claim succeeds and is not a conflict.
func TestVolumeLease_CreateClaimsAKeyWhoseMarkerExpiresDuringTheClaim(t *testing.T) {
	t.Parallel()

	for name, store := range map[string]*scriptedLeaseStore{
		// The marker refuses the first write and is gone before the read.
		"before the read": {
			writes: []string{wrongLastSeq, `{"stream":"KV_` + volumeLeaseBucket + `","seq":9}`},
			reads:  []string{`{"error":{"code":404,"err_code":10037,"description":"no message found"}}`},
		},
		// The read finds the marker, and it is gone before the write on it.
		"after the read": {
			writes: []string{wrongLastSeq, wrongLastSeq, `{"stream":"KV_` + volumeLeaseBucket + `","seq":9}`},
			reads:  []string{`{"message":{"seq":5,"hdrs":"` + markerHdrs + `","time":"2026-12-08T14:57:02Z"}}`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, nc := testutil.StartTestNATS(t)
			store.serve(t, nc, "vol-agedmarker")

			rev, err := (&leaderReadKV{nc: nc}).Create(t.Context(), "vol-agedmarker", []byte("one"))
			require.NoError(t, err, "a free key was reported as held")
			assert.Equal(t, uint64(9), rev)
			store.mu.Lock()
			defer store.mu.Unlock()
			assert.Equal(t, "0", store.expected[len(store.expected)-1], "the claim must be a create, not a write over a record")
		})
	}
}

// TestVolumeLease_CreateReportsAFailedReadAsAFailureNotAConflict: a claim
// whose conflict read fails does not know who holds the key, so it reports
// the read failure and not a held lease.
func TestVolumeLease_CreateReportsAFailedReadAsAFailureNotAConflict(t *testing.T) {
	t.Parallel()

	_, nc := testutil.StartTestNATS(t)
	store := &scriptedLeaseStore{
		writes: []string{wrongLastSeq},
		reads:  []string{`{"error":{"code":503,"err_code":10008,"description":"JetStream system temporarily unavailable"}}`},
	}
	store.serve(t, nc, "vol-failedread")

	_, err := (&leaderReadKV{nc: nc}).Create(t.Context(), "vol-failedread", []byte("one"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, jetstream.ErrKeyExists, "an unanswered read is not evidence of a holder")
	assert.True(t, leaseStoreUnavailable(err), "a leaderless store is worth a retry, got %v", err)
}

// TestVolumeLease_CreateThatNeverReadsAHolderIsRetryable: peers that take and
// release the key on every pass leave the claim with no holder to report, so
// it is a retryable failure and not a conflict.
func TestVolumeLease_CreateThatNeverReadsAHolderIsRetryable(t *testing.T) {
	t.Parallel()

	_, nc := testutil.StartTestNATS(t)
	marker := func(seq int) string {
		return fmt.Sprintf(`{"message":{"seq":%d,"hdrs":"%s","time":"2026-12-08T14:57:02Z"}}`, seq, markerHdrs)
	}
	store := &scriptedLeaseStore{
		writes: []string{wrongLastSeq, wrongLastSeq, wrongLastSeq, wrongLastSeq},
		reads:  []string{marker(5), marker(7)},
	}
	store.serve(t, nc, "vol-churn")

	_, err := (&leaderReadKV{nc: nc}).Create(t.Context(), "vol-churn", []byte("one"))
	require.ErrorIs(t, err, ErrLeaseStoreUnavailable)
	assert.NotErrorIs(t, err, jetstream.ErrKeyExists, "no live record was read")
	store.mu.Lock()
	defer store.mu.Unlock()
	assert.Equal(t, []string{"0", "5", "0", "7"}, store.expected, "each write is conditional on the revision read, or on 0")
}

// TestPublishVolume_AFreeVolumeWhoseMarkerExpiresIsNotHeldElsewhere: a publish
// whose lease claim races the expiry of the volume's delete marker must not be
// refused as held by another node, which the daemon reports as IncorrectState.
func TestPublishVolume_AFreeVolumeWhoseMarkerExpiresIsNotHeldElsewhere(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)

	// The lease store is on a server of its own with no JetStream, so only
	// the answers below reach the claim: the marker refuses the first write
	// and is gone before the read, and every later write is stored.
	_, leaseNC := testutil.StartTestNATS(t)
	var writes atomic.Int64
	wsub, err := leaseNC.Subscribe("$KV."+volumeLeaseBucket+".>", func(m *nats.Msg) {
		n := writes.Add(1)
		if n == 1 {
			_ = m.Respond([]byte(wrongLastSeq))
			return
		}
		_ = m.Respond(fmt.Appendf(nil, `{"stream":"KV_%s","seq":%d}`, volumeLeaseBucket, 8+n))
	})
	require.NoError(t, err)
	rsub, err := leaseNC.Subscribe(leaseMsgGetSubject, func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"error":{"code":404,"err_code":10037,"description":"no message found"}}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wsub.Unsubscribe(); _ = rsub.Unsubscribe() })
	require.NoError(t, leaseNC.Flush())
	cfg.leases = &volumeLeases{kv: &leaderReadKV{KeyValue: releaseOnlyKV{}, nc: leaseNC}, owner: cfg.leaseOwner(), held: make(map[string]*volumeLease)}
	// The engine open runs only after the claim succeeds, so its answer in the
	// reply shows that the claim got the lease.
	cfg.constructVB = func(context.Context, string) (*viperblock.VB, int, error) {
		return nil, 0, viperblock.ErrStateNotFound
	}

	nc := startProviderSubjects(t, cfg, natsURL)
	subject, err := ebsprovider.PublishSubject(cfg.NodeName)
	require.NoError(t, err)
	msg := requestProvider(t, nc, subject, marshalRequest(t, map[string]any{
		"schema_version": ebsprovider.HeldElsewhereSchemaVersion,
		"volume_id":      "vol-agedmarkerpublish",
		"node_id":        cfg.NodeName,
	}))

	var resp ebsprovider.PublishVolumeResponse
	require.NoError(t, json.Unmarshal(msg.Data, &resp))
	require.NotNil(t, resp.Error, "the stub engine open always fails")
	assert.Equal(t, ebsprovider.ErrorCodeNotFound, resp.Error.Code,
		"the claim did not get the lease of a volume no node holds: %s", resp.Error.Message)
}

// TestSnapshotVolume_ALeaderlessLeaseReadIsRetryable: a snapshot of a volume
// this node has not mounted claims the lease too, so a claim that reads no
// holder is a retryable snapshot failure, not an internal one.
func TestSnapshotVolume_ALeaderlessLeaseReadIsRetryable(t *testing.T) {
	t.Parallel()

	_, nc := testutil.StartTestNATS(t)
	store := &scriptedLeaseStore{
		writes: []string{wrongLastSeq},
		reads:  []string{`{"error":{"code":503,"err_code":10008,"description":"JetStream system temporarily unavailable"}}`},
	}
	store.serve(t, nc, "vol-snapleaderless")
	cfg := &Config{NodeName: "node-a", BaseDir: t.TempDir()}
	cfg.leases = &volumeLeases{kv: &leaderReadKV{nc: nc}, owner: cfg.leaseOwner(), held: make(map[string]*volumeLease)}

	_, err := snapshotVolumeEngine(t.Context(), cfg, "vol-snapleaderless", "snap-leaderless00001")

	require.Error(t, err)
	assert.Equal(t, ebsprovider.ErrorCodeUnavailable, snapshotErrorCode(err), "got %v", err)
}

// TestPublishVolume_ALeaderlessLeaseReadIsRetryable: a claim whose conflict
// read finds no stream leader learns nothing about a holder, so the publish
// reply is the retryable unavailable code, not a held volume or an internal fault.
func TestPublishVolume_ALeaderlessLeaseReadIsRetryable(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)

	_, leaseNC := testutil.StartTestNATS(t)
	wsub, err := leaseNC.Subscribe("$KV."+volumeLeaseBucket+".>", func(m *nats.Msg) { _ = m.Respond([]byte(wrongLastSeq)) })
	require.NoError(t, err)
	rsub, err := leaseNC.Subscribe(leaseMsgGetSubject, func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"error":{"code":503,"err_code":10008,"description":"JetStream system temporarily unavailable"}}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wsub.Unsubscribe(); _ = rsub.Unsubscribe() })
	require.NoError(t, leaseNC.Flush())
	cfg.leases = &volumeLeases{kv: &leaderReadKV{nc: leaseNC}, owner: cfg.leaseOwner(), held: make(map[string]*volumeLease)}

	nc := startProviderSubjects(t, cfg, natsURL)
	subject, err := ebsprovider.PublishSubject(cfg.NodeName)
	require.NoError(t, err)
	msg := requestProvider(t, nc, subject, marshalRequest(t, map[string]any{
		"schema_version": ebsprovider.HeldElsewhereSchemaVersion,
		"volume_id":      "vol-leaderlessread",
		"node_id":        cfg.NodeName,
	}))

	var resp ebsprovider.PublishVolumeResponse
	require.NoError(t, json.Unmarshal(msg.Data, &resp))
	require.NotNil(t, resp.Error, "a claim with no answer cannot publish")
	assert.Equal(t, ebsprovider.ErrorCodeUnavailable, resp.Error.Code, "got: %s", resp.Error.Message)
}
