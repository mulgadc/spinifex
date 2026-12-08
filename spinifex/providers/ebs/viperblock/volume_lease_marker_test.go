package viperblock

import (
	"sync"
	"testing"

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
			_, natsURL := setupEmbeddedNATS(t)
			nc, err := nats.Connect(natsURL)
			require.NoError(t, err)
			t.Cleanup(nc.Close)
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

	_, natsURL := setupEmbeddedNATS(t)
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	store := &scriptedLeaseStore{
		writes: []string{wrongLastSeq},
		reads:  []string{`{"error":{"code":503,"err_code":10008,"description":"JetStream system temporarily unavailable"}}`},
	}
	store.serve(t, nc, "vol-failedread")

	_, err = (&leaderReadKV{nc: nc}).Create(t.Context(), "vol-failedread", []byte("one"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, jetstream.ErrKeyExists, "an unanswered read is not evidence of a holder")
}
