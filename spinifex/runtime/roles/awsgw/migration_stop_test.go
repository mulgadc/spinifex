package awsgw

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

// blockingServer serves until Close, as http.Server does.
type blockingServer struct{ closed chan struct{} }

func (s *blockingServer) ListenAndServeTLS(string, string) error {
	<-s.closed
	return http.ErrServerClosed
}

func (s *blockingServer) Close() error {
	close(s.closed)
	return nil
}

// The gateway closes its NATS connection when serving returns, so serving
// must return only after the migration exit is recorded on that connection.
func TestTheGatewayRecordsItsMigrationExitBeforeItStops(t *testing.T) {
	t.Parallel()
	srv, _, js := testutil.StartTestJetStream(t)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	gwJS, err := jetstream.New(nc)
	require.NoError(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	deps, _ := migrationSetup(t.Context(), gwJS, key, true, migrationEnv{NATS: nc, NodeID: "node-1", Roster: migrationTestRoster,
		RecordReady: completeRecord})
	gate := deps.Connections.(*connect.Service).Admissions.(*accounttermination.Gate)

	stop := make(chan os.Signal, 1)
	stop <- syscall.SIGTERM
	require.NoError(t, serveUntilStopped(&blockingServer{closed: make(chan struct{})}, stop, deps, gatewayExitWait))
	nc.Close()

	kv, err := js.KeyValue(t.Context(), gate.KV.Bucket())
	require.NoError(t, err)
	e, err := kv.Get(t.Context(), accounttermination.PresenceKey("node-1", gate.Instance))
	require.NoError(t, err)
	var p accounttermination.Presence
	require.NoError(t, json.Unmarshal(e.Value(), &p))
	require.True(t, p.Exited, "the gateway stopped before its migration exit was recorded")
}

// A stop while a request holds an admission waits for its release, then
// records the exit, so the presence never reads exited with work in flight.
func TestTheGatewayStopWaitsForAHeldAdmission(t *testing.T) {
	t.Parallel()
	srv, _, js := testutil.StartTestJetStream(t)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	defer nc.Close()
	gwJS, err := jetstream.New(nc)
	require.NoError(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	deps, _ := migrationSetup(t.Context(), gwJS, key, true, migrationEnv{NATS: nc, NodeID: "node-1", Roster: migrationTestRoster,
		RecordReady: completeRecord})
	gate := deps.Connections.(*connect.Service).Admissions.(*accounttermination.Gate)
	release, err := gate.Admit(t.Context(), "000000000001", "verify-connection")
	require.NoError(t, err)

	stop := make(chan os.Signal, 1)
	stop <- syscall.SIGTERM
	done := make(chan error, 1)
	go func() {
		done <- serveUntilStopped(&blockingServer{closed: make(chan struct{})}, stop, deps, gatewayExitWait)
	}()
	require.Eventually(t, func() bool {
		r, err := gate.Admit(t.Context(), "000000000001", "verify-connection")
		if err == nil {
			r()
		}
		return errors.Is(err, accounttermination.ErrUnknown)
	}, 5*time.Second, 5*time.Millisecond, "the stop closes the gate to new admissions")

	kv, err := js.KeyValue(t.Context(), gate.KV.Bucket())
	require.NoError(t, err)
	exited := func() bool {
		e, err := kv.Get(t.Context(), accounttermination.PresenceKey("node-1", gate.Instance))
		require.NoError(t, err)
		var p accounttermination.Presence
		require.NoError(t, json.Unmarshal(e.Value(), &p))
		return p.Exited
	}
	select {
	case err := <-done:
		t.Fatalf("the gateway stopped while an admission was held: %v", err)
	default:
	}
	require.False(t, exited(), "the exit is not recorded while an admission is held")

	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(gatewayExitWait):
		t.Fatal("the gateway did not stop after the release")
	}
	require.True(t, exited(), "the exit is recorded after the release")
}
