package awsgw

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationcleanup"
)

const migrationTestAccount = "123456789012"

var migrationTestRoster = capability.Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1", "node-2"}}

// migrationCluster is an enabled gateway behind signed dispatch, probing a
// roster of one gateway and two daemons on its bus.
type migrationCluster struct {
	nc   *nats.Conn
	js   jetstream.JetStream
	deps migrationawsapi.Deps
	app  http.Handler
	jobs *countingJobs
}

func newMigrationCluster(t *testing.T) *migrationCluster {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	deps, regs := migrationSetup(t.Context(), js, key, true, migrationEnv{NATS: nc, NodeID: "node-1", Roster: migrationTestRoster})
	require.NotNil(t, deps.Connections)
	return &migrationCluster{nc: nc, js: js, deps: deps, app: defaultGateway(t, regs...)}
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
	return c.call(t, "CreateConnection", `{"Name":"aws-account"}`)
}

// call sends one signed migration action through the composed gateway.
func (c *migrationCluster) call(t *testing.T, action, payload string) (int, string) {
	t.Helper()
	body := []byte(payload)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Host = "localhost:9999"
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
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
	t.Parallel()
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
	t.Parallel()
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
			t.Parallel()
			c := newMigrationCluster(t)
			setup(t, c)
			c.assertRefusedAtGate(t, 0)
		})
	}
}

// Readiness is asked per request: a daemon that stops after the gateway was
// ready closes the gate, and the daemon back again opens it.
func TestMigrationSignedDispatchFollowsADaemonThatStopsAndRestarts(t *testing.T) {
	t.Parallel()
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

// A gateway whose cleanup has not started composes no participant, so the
// real gate stays closed even with every daemon ready and both migration
// services installed.
func TestMigrationLiveGatewayResponderKeepsTheGateClosed(t *testing.T) {
	t.Parallel()
	c := newMigrationCluster(t)
	c.installJobs(t)
	sub, err := capability.Serve(c.nc, migrationv1.RoleGateway, "node-1",
		migrationGatewayWiring(true, c.deps, noCleanup).For(migrationv1.RoleGateway))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-2")
	c.assertRefusedAtGate(t, 0)
	assert.Zero(t, c.jobs.starts())
}

// An enabled gateway proves owner wiring only with both the connection and
// the job service, and the admission seal only when both admit each write. A
// disabled one owns no migration state and writes none.
func TestMigrationGatewayOwnerWiringNeedsBothServices(t *testing.T) {
	t.Parallel()
	gw := []string{migrationv1.MissingAdmissionSeal, migrationv1.MissingParticipantComposition}
	owner := append(slices.Clone(gw), migrationv1.MissingOwnerWiring)
	sealed := []string{migrationv1.MissingParticipantComposition}
	conns := newMigrationCluster(t).deps.Connections
	gate := conns.(*connect.Service).Admissions
	require.NotNil(t, gate, "an enabled gateway on the bus installs the admission gate")
	unsealed := &connect.Service{Store: conns.(*connect.Service).Store}
	for name, tc := range map[string]struct {
		enabled bool
		deps    migrationawsapi.Deps
		want    []string
	}{
		"disabled":                         {false, migrationawsapi.Deps{}, sealed},
		"enabled without services":         {true, migrationawsapi.Deps{}, owner},
		"enabled with connections only":    {true, migrationawsapi.Deps{Connections: conns}, owner},
		"enabled with jobs only":           {true, migrationawsapi.Deps{Jobs: &countingJobs{}}, owner},
		"enabled with unadmitted jobs":     {true, migrationawsapi.Deps{Connections: conns, Jobs: &countingJobs{}}, gw},
		"enabled jobs without gate":        {true, migrationawsapi.Deps{Connections: conns, Jobs: &run.Service{}}, gw},
		"enabled connections without gate": {true, migrationawsapi.Deps{Connections: unsealed, Jobs: &run.Service{Admissions: gate}}, gw},
		"enabled with both admitting":      {true, migrationawsapi.Deps{Connections: conns, Jobs: &run.Service{Admissions: gate}}, sealed},
	} {
		assert.Equal(t, tc.want, migrationGatewayWiring(tc.enabled, tc.deps, noCleanup).Missing(migrationv1.RoleGateway), name)
	}
}

func noCleanup() *migrationcleanup.Cleanup { return nil }

// countingJobs is a job service that counts each admitted start.
type countingJobs struct {
	migrationawsapi.Jobs

	mu          sync.Mutex
	assessments int
	migrations  int
}

func (j *countingJobs) StartAssessment(context.Context, run.Principal, string, string, string) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.assessments++
	return "asmt-1", nil
}

func (j *countingJobs) StartMigrationWithRole(context.Context, run.Principal, string, string, string, run.RoleDelegate) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.migrations++
	return "mig-1", nil
}

func (j *countingJobs) starts() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.assessments + j.migrations
}

// installJobs gives the gateway a job service, keeping the readiness check
// migrationSetup installed.
func (c *migrationCluster) installJobs(t *testing.T) {
	t.Helper()
	c.jobs = &countingJobs{}
	c.deps.Jobs = c.jobs
	c.app = defaultGateway(t, migrationawsapi.NewRegistration(c.deps))
}

var migrationJobStarts = map[string]string{
	"StartAssessment": `{"ConnectionId":"conn-1"}`,
	"StartMigration":  `{"AssessmentId":"asmt-1","ServiceRoleArn":"arn:aws:iam::` + migrationTestAccount + `:role/migrate"}`,
}

// With jobs installed and every process ready, each job start is admitted.
func TestMigrationSignedDispatchAdmitsJobStartsWhenEveryProcessIsReady(t *testing.T) {
	t.Parallel()
	c := newMigrationCluster(t)
	c.installJobs(t)
	c.serve(t, migrationv1.RoleGateway, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-2")
	for action, body := range migrationJobStarts {
		code, out := c.call(t, action, body)
		require.Equal(t, http.StatusOK, code, action+": "+out)
	}
	assert.Equal(t, 1, c.jobs.assessments)
	assert.Equal(t, 1, c.jobs.migrations)
}

// With jobs installed, so no missing job service can refuse first, one
// process that is not ready refuses each job start at the readiness gate.
func TestMigrationSignedDispatchRefusesJobStartsAtTheGate(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, c *migrationCluster){
		"gateway lacks the seal": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1", migrationv1.MissingAdmissionSeal)
			c.serve(t, migrationv1.RoleDaemon, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-2")
		},
		"daemon does not answer": func(t *testing.T, c *migrationCluster) {
			c.serve(t, migrationv1.RoleGateway, "node-1")
			c.serve(t, migrationv1.RoleDaemon, "node-1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newMigrationCluster(t)
			c.installJobs(t)
			setup(t, c)
			for action, body := range migrationJobStarts {
				code, out := c.call(t, action, body)
				assert.Equal(t, http.StatusServiceUnavailable, code, action+": "+out)
				assert.Contains(t, out, capability.ErrNotReady.Error(), action)
			}
			assert.Zero(t, c.jobs.starts(), "a refused job start reached the job service")
		})
	}
}

// The checked-in account-lifecycle record has gaps, and new migration work
// is still admitted when every process is ready.
func TestMigrationSignedDispatchAdmitsWorkWhileTheRecordIsIncomplete(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, accountlifecycle.RecordComplete(), accountlifecycle.ErrRecordIncomplete)
	c := newMigrationCluster(t)
	c.installJobs(t)
	c.serve(t, migrationv1.RoleGateway, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-2")
	code, out := c.createConnection(t)
	require.Equal(t, http.StatusOK, code, out)
	for action, body := range migrationJobStarts {
		code, out := c.call(t, action, body)
		require.Equal(t, http.StatusOK, code, action+": "+out)
	}
	assert.Equal(t, 1, c.jobs.migrations)
}

// Every action except a connection delete waits for the cluster probe.
func TestMigrationReadyProbesEveryActionButADelete(t *testing.T) {
	t.Parallel()
	probed := 0
	notReady := errors.New("not ready")
	ready := migrationReady(func(context.Context) error { probed++; return notReady })
	for _, action := range []string{"CreateConnection", "StartAssessment", "StartMigration", "RetryMigration", "DescribeMigrations"} {
		require.ErrorIs(t, ready(t.Context(), action), notReady, action)
	}
	assert.Equal(t, 5, probed)
	require.NoError(t, ready(t.Context(), "DeleteConnection"))
	assert.Equal(t, 5, probed, "a connection delete runs without the cluster probe")
}

// With a daemon that does not answer, a customer can still delete a
// connection and still cannot create one. A sealed account cannot delete.
func TestMigrationDeleteConnectionRunsWithAProcessDown(t *testing.T) {
	t.Parallel()
	c := newMigrationCluster(t)
	c.serve(t, migrationv1.RoleGateway, "node-1")
	c.serve(t, migrationv1.RoleDaemon, "node-1")
	svc := c.deps.Connections.(*connect.Service)
	for _, id := range []string{"conn-0123456789ab", "conn-0123456789cd"} {
		require.NoError(t, svc.Store.Create(t.Context(), connect.Record{ConnectionID: id, AccountID: migrationTestAccount,
			Name: "aws-account", Status: connect.StatusPending, CreatedAt: time.Now().UnixMilli()}))
	}

	code, body := c.call(t, "DeleteConnection", `{"ConnectionId":"conn-0123456789ab"}`)
	require.Equal(t, http.StatusOK, code, body)
	rec, _, err := svc.Store.Get(t.Context(), migrationTestAccount, "conn-0123456789ab")
	require.NoError(t, err)
	assert.Equal(t, connect.StatusDeleted, rec.Status)
	c.assertRefusedAtGate(t, c.connections(t))

	kv, err := connect.OpenBucket(t.Context(), c.js)
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), accounttermination.SealKey(migrationTestAccount),
		[]byte(`{"account_id":"`+migrationTestAccount+`","operation_id":"op-1","fence":1}`))
	require.NoError(t, err)
	code, body = c.call(t, "DeleteConnection", `{"ConnectionId":"conn-0123456789cd"}`)
	assert.NotEqual(t, http.StatusOK, code, body)
	rec, _, err = svc.Store.Get(t.Context(), migrationTestAccount, "conn-0123456789cd")
	require.NoError(t, err)
	assert.Equal(t, connect.StatusPending, rec.Status, "the seal refuses the delete")
}

type noSessions struct{}

func (noSessions) ContinueSession(string, string, string, string) (*v1sts.Credentials, error) {
	return nil, io.EOF
}

// An enabled gateway's job service has its seal proof when it is built. The
// cleanup that serves its work directory starts later and does not write it.
func TestMigrationJobsHaveTheirSealProofBeforeTheCleanupStarts(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	env := migrationEnv{NATS: nc, STS: noSessions{}, NodeID: "node-1", GatewayURL: srv.URL, S3URL: srv.URL, CAPath: caPath,
		WorkDir: t.TempDir(), Objects: objectstore.NewMemoryObjectStore(), Bucket: "platform", Roster: migrationTestRoster}

	deps := migrationRegistration(t.Context(), js, key, env)
	jobs, ok := deps.Jobs.(*run.Service)
	require.True(t, ok)
	seals := jobs.Seals
	require.NotNil(t, seals)

	cleanup := startMigrationCleanup(t.Context(), js, deps, env)
	require.Eventually(t, func() bool { return cleanup() != nil }, 10*time.Second, time.Millisecond)
	assert.Same(t, seals, jobs.Seals)
}
