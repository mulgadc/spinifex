package awsgw

import (
	"bytes"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
)

const migrationTestAccount = "123456789012"

var migrationTestRoster = capability.Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1", "node-2"}}

// migrationCluster is an enabled gateway behind signed dispatch, probing a
// roster of one gateway and two daemons on its bus.
type migrationCluster struct {
	nc   *nats.Conn
	deps migrationawsapi.Deps
	app  http.Handler
}

func newMigrationCluster(t *testing.T) *migrationCluster {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	deps, regs := migrationSetup(t.Context(), js, key, true, migrationEnv{NATS: nc, NodeID: "node-1", Roster: migrationTestRoster})
	require.NotNil(t, deps.Connections)
	return &migrationCluster{nc: nc, deps: deps, app: defaultGateway(t, regs...)}
}

// serve answers the probe for one process with the missing categories given.
func (c *migrationCluster) serve(t *testing.T, role, node string, missing ...string) *nats.Subscription {
	t.Helper()
	sub, err := capability.Serve(c.nc, role, node, func() []string { return missing })
	require.NoError(t, err)
	require.NoError(t, c.nc.Flush())
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return sub
}

func (c *migrationCluster) createConnection(t *testing.T) (int, string) {
	t.Helper()
	body := []byte(`{"Name":"aws-account"}`)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Host = "localhost:9999"
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "SpinifexMigration.CreateConnection")
	gwfix.SignRequestAs(t, req, body, gwfix.AccessKey, gwfix.SecretKey, migrationawsapi.ServiceName, time.Now().UTC())
	w := httptest.NewRecorder()
	c.app.ServeHTTP(w, req)
	out, err := io.ReadAll(w.Result().Body)
	require.NoError(t, err)
	return w.Code, string(out)
}

func (c *migrationCluster) connections(t *testing.T) int {
	t.Helper()
	recs, _, err := c.deps.Connections.Page(t.Context(), migrationTestAccount, "", 100)
	require.NoError(t, err)
	return len(recs)
}

// assertRefusedAtGate checks the refusal is the readiness gate's and that
// nothing was written.
func (c *migrationCluster) assertRefusedAtGate(t *testing.T, before int) {
	t.Helper()
	code, body := c.createConnection(t)
	assert.Equal(t, http.StatusServiceUnavailable, code, body)
	assert.Contains(t, body, capability.ErrNotReady.Error())
	assert.Equal(t, before, c.connections(t), "a refused request wrote a connection")
}

// With every configured gateway and daemon ready, a signed CreateConnection
// is admitted and writes its record.
func TestMigrationSignedDispatchAdmitsWorkWhenEveryProcessIsReady(t *testing.T) {
	c := newMigrationCluster(t)
	c.serve(t, migrationv1.RoleGateway, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-2")

	code, body := c.createConnection(t)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, 1, c.connections(t))
}

// One gateway or one daemon that cannot prove the capability refuses the
// request at the gate, with nothing written.
func TestMigrationSignedDispatchRefusesWhenOneProcessIsNotReady(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, c *migrationCluster){
		"gateway lacks the seal": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1", migrationv1.MissingAdmissionSeal)
			c.serve(t, migrationv1.RoleDaemon, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-2")
		},
		"daemon lacks the cleanup loop": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-2", migrationv1.MissingCleanupLoop)
		},
		"daemon does not answer": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-1")
		},
		"gateway does not answer": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleDaemon, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-2")
		},
		"a gateway answers as the daemon": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-1")
			sub, err := c.nc.Subscribe(migrationv1.CapabilitySubject(migrationv1.RoleDaemon, "node-2"), func(msg *nats.Msg) {
				out := nats.NewMsg("")
				out.Data = []byte(`{"node":"node-2","role":"awsgw","contract_version":1}`)
				out.Header.Set("X-Node-ID", "node-2")
				_ = msg.RespondMsg(out)
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sub.Unsubscribe() })
		},
		"a daemon on an older contract": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-1")
			sub, err := c.nc.Subscribe(migrationv1.CapabilitySubject(migrationv1.RoleDaemon, "node-2"), func(msg *nats.Msg) {
				out := nats.NewMsg("")
				out.Data = []byte(`{"node":"node-2","role":"daemon","contract_version":0}`)
				out.Header.Set("X-Node-ID", "node-2")
				_ = msg.RespondMsg(out)
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sub.Unsubscribe() })
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newMigrationCluster(t)
			setup(t, c)
			c.assertRefusedAtGate(t, 0)
		})
	}
}

// Readiness is asked per request: a daemon that stops after the gateway was
// ready closes the gate, and the daemon back again opens it.
func TestMigrationSignedDispatchFollowsADaemonThatStopsAndRestarts(t *testing.T) {
	c := newMigrationCluster(t)
	c.serve(t, migrationv1.RoleGateway, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	daemon2 := c.serve(t, migrationv1.RoleDaemon, "node-2")
	code, body := c.createConnection(t)
	require.Equal(t, http.StatusOK, code, body)

	require.NoError(t, daemon2.Unsubscribe())
	c.assertRefusedAtGate(t, 1)

	c.serve(t, migrationv1.RoleDaemon, "node-2")
	code, body = c.createConnection(t)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, 2, c.connections(t))
}

// The live gateway responder claims only what this build installs: no seal
// and no participant composition yet, so the real gate stays closed even with
// every daemon ready.
func TestMigrationLiveGatewayResponderKeepsTheGateClosed(t *testing.T) {
	c := newMigrationCluster(t)
	sub, err := capability.Serve(c.nc, migrationv1.RoleGateway, "node-1",
		migrationGatewayWiring(true, c.deps).For(migrationv1.RoleGateway))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-2")
	c.assertRefusedAtGate(t, 0)

	gw := []string{migrationv1.MissingAdmissionSeal, migrationv1.MissingParticipantComposition}
	assert.Equal(t, gw, migrationGatewayWiring(true, c.deps).Missing(migrationv1.RoleGateway))
	assert.Equal(t, gw, migrationGatewayWiring(false, migrationawsapi.Deps{}).Missing(migrationv1.RoleGateway),
		"a disabled gateway owns no migration state")
	assert.Equal(t, append(gw, migrationv1.MissingOwnerWiring),
		migrationGatewayWiring(true, migrationawsapi.Deps{}).Missing(migrationv1.RoleGateway),
		"an enabled gateway without its store lacks owner wiring")
}
