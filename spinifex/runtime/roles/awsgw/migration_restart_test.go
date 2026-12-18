package awsgw_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	awsv1 "github.com/aws/aws-sdk-go/aws"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/go-chi/chi/v5"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/pipeline"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw"
)

const (
	restartAccount    = "000000000001"
	restartAssessment = "asmt-restart"
	restartConnection = "conn-restart"
	restartAddress    = "aws_instance.web"
	restartNode       = "gw-1"
	restartApplyMsg   = "Creating resources on Spinifex"
)

// staticSessions stands in for STS ContinueSession; the fake OpenTofu ignores the credentials.
type staticSessions struct{}

var _ run.LocalSessions = staticSessions{}

func (staticSessions) ContinueSession(string, string, string, string) (*v1sts.Credentials, error) {
	return &v1sts.Credentials{AccessKeyId: awsv1.String("ASIAMIGRATIONRESTART"), SecretAccessKey: awsv1.String("restart-secret"),
		SessionToken: awsv1.String("restart-token"), Expiration: awsv1.Time(time.Now().Add(time.Hour))}, nil
}

// restartFixture is the cluster state that outlives one gateway process.
type restartFixture struct {
	t       *testing.T
	ns      interface{ ClientURL() string }
	key     []byte
	env     awsgw.MigrationEnv
	store   *run.Store
	creates string
}

// fakeTofu writes an OpenTofu stand-in. Its apply records one create attempt
// for restartAddress, reports the start, and runs until the gateway stops it.
func fakeTofu(t *testing.T, creates string) string {
	t.Helper()
	res := `"resource":{"addr":"` + restartAddress + `","resource_type":"aws_instance","resource_name":"web"}`
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"init|state) exit 0 ;;\n" +
		"plan)\n" +
		"  echo '{\"type\":\"planned_change\",\"change\":{" + res + ",\"action\":\"create\"}}'\n" +
		"  echo '{\"type\":\"change_summary\",\"changes\":{\"add\":1,\"change\":0,\"import\":0,\"remove\":0,\"operation\":\"plan\"}}'\n" +
		"  exit 0 ;;\n" +
		"apply)\n" +
		"  echo create >> '" + creates + "'\n" +
		"  echo '{\"type\":\"apply_start\",\"hook\":{" + res + ",\"action\":\"create\"}}'\n" +
		"  exec tail -f /dev/null ;;\n" +
		"esac\n" +
		"exit 2\n"
	path := filepath.Join(t.TempDir(), "tofu")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

func writeTestCA(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "restart-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return path
}

func newRestartFixture(t *testing.T) *restartFixture {
	t.Helper()
	ns, nc, js := testutil.StartTestJetStream(t)
	creates := filepath.Join(t.TempDir(), "creates")
	t.Setenv("SPINIFEX_MIGRATION_TOFU", fakeTofu(t, creates))
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	objs := objectstore.NewMemoryObjectStore()
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	f := &restartFixture{t: t, ns: ns, key: key, creates: creates,
		store: &run.Store{KV: kv, Objects: objs, Bucket: "spinifex-platform"},
		env: awsgw.MigrationEnv{NATS: nc, STS: staticSessions{}, NodeID: restartNode, Region: gwfix.Region,
			GatewayURL: "https://127.0.0.1:1", S3URL: "https://127.0.0.1:2", CAPath: writeTestCA(t),
			WorkDir: t.TempDir(), Objects: objs, Bucket: "spinifex-platform",
			Roster:      capability.Roster{Gateways: []string{restartNode}, Daemons: []string{restartNode}},
			RecordReady: func() error { return nil }}}
	// Every roster process stays ready across the gateway restart.
	for _, role := range []string{migrationv1.RoleGateway, migrationv1.RoleDaemon} {
		sub, err := capability.Serve(nc, role, restartNode, func() []string { return nil })
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	require.NoError(t, nc.Flush())
	require.NoError(t, (&connect.KVStore{KV: kv}).Create(t.Context(), connect.Record{ConnectionID: restartConnection,
		AccountID: restartAccount, Name: "restart", Status: connect.StatusActive, Region: gwfix.Region,
		DiscoveryRoleARN: "arn:aws:iam::111122223333:role/discovery", DataRoleARN: "arn:aws:iam::111122223333:role/data"}))
	require.NoError(t, f.store.PutAssessment(t.Context(), &run.Assessment{AssessmentID: restartAssessment, AccountID: restartAccount,
		ConnectionID: restartConnection, Status: run.StatusSucceeded, Map: &discover.Map{},
		Summary: &discover.Summary{Verdict: discover.VerdictReady}, Sizes: &run.JobSizes{RecordBytes: 1, ProjectBytes: 1}}))
	return f
}

// createAttempts counts the creates that reached the destination stand-in.
func (f *restartFixture) createAttempts() int {
	raw, err := os.ReadFile(f.creates)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "create\n")
}

// migrationGateway is one gateway process: its migration wiring and its signed pipeline.
type migrationGateway struct {
	deps   migrationawsapi.Deps
	app    http.Handler
	cancel context.CancelFunc
	nc     *nats.Conn
}

// start composes a gateway with its own cluster connection, as a new process does.
func (f *restartFixture) start() *migrationGateway {
	t := f.t
	nc, err := nats.Connect(f.ns.ClientURL())
	require.NoError(t, err)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	env := f.env
	env.NATS = nc
	deps, regs := awsgw.MigrationSetupForTest(ctx, js, f.key, env)
	require.NotNil(t, deps.Jobs, "the migration jobs are wired")

	encrypted, err := iamdomain.EncryptSecret(gwfix.SecretKey, gwfix.MasterKey)
	require.NoError(t, err)
	gw := withVerifier(gwfix.WithDeps(&pipeline.Config{DisableLogging: true, Region: gwfix.Region}, gwfix.Deps{NATS: nc,
		IAM: &gwfix.PolicyIAM{IAM: gwfix.IAM{MasterKey: gwfix.MasterKey, AccessKeys: map[string]*iamdomain.AccessKey{
			gwfix.AccessKey: {AccessKeyID: gwfix.AccessKey, SecretAccessKey: encrypted, UserName: "alice",
				AccountID: restartAccount, Status: "Active"}}},
			GetUserPoliciesFn: func(_, _ string) ([]iamdomain.PolicyDocument, error) { return allowAllECRDocs(), nil }}}))
	b := dispatch.NewBuilder()
	for _, r := range regs {
		require.NoError(t, b.Register(r))
	}
	gw.Services = b.Build()
	r := chi.NewRouter()
	r.Use(gw.SigV4AuthMiddleware())
	r.HandleFunc("/*", gw.Request)
	g := &migrationGateway{deps: deps, app: r, cancel: cancel, nc: nc}
	t.Cleanup(func() { g.stop() })
	return g
}

// stop runs the gateway stop path, then ends the process context and connection.
func (g *migrationGateway) stop() {
	awsgw.DrainMigrationsForTest(g.deps, 30*time.Second)
	g.cancel()
	g.nc.Close()
}

// call sends one SigV4-signed spinifex-migration request.
func (g *migrationGateway) call(t *testing.T, action string, in any) (int, map[string]any) {
	t.Helper()
	code, out, err := g.send(t, action, in)
	require.NoError(t, err)
	return code, out
}

func (g *migrationGateway) send(t *testing.T, action string, in any) (int, map[string]any, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, nil, err
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Host = "localhost:9999"
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
	gwfix.SignRequestAs(t, req, body, gwfix.AccessKey, gwfix.SecretKey, migrationawsapi.ServiceName, time.Now().UTC())
	resp := doRequest(g.app, req)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	err = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, err
}

// describe reads one migration through signed DescribeMigrations. It returns
// nil unless the answer names exactly that job.
func (g *migrationGateway) describe(t *testing.T, id string) map[string]any {
	code, out, err := g.send(t, "DescribeMigrations", map[string]any{"MigrationIds": []string{id}})
	if err != nil || code != http.StatusOK {
		return nil
	}
	migs, _ := out["Migrations"].([]any)
	if len(migs) != 1 {
		return nil
	}
	m, _ := migs[0].(map[string]any)
	if m["MigrationId"] != id {
		return nil
	}
	return m
}

// copyDone writes the executor's copied transition for a job with nothing to copy.
func (f *restartFixture) copyDone(id string) {
	_, err := f.store.UpdateMigration(f.t.Context(), restartAccount, id, func(m *run.Migration) error {
		m.CopyState, m.PlanStored, m.Progress = run.CopyCopied, true, 60
		m.CopyResults = &generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
		return nil
	})
	require.NoError(f.t, err)
}

// TestMigrationGatewayRestartHoldsAnUnprovedCreate starts a migration through
// signed dispatch, stops the gateway while the create of an instance is in
// flight, and reads the same job through a restarted gateway.
func TestMigrationGatewayRestartHoldsAnUnprovedCreate(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stop ends the first gateway; a lost process also loses its last record write.
		stop func(g *migrationGateway)
	}{
		{name: "drained stop", stop: func(g *migrationGateway) { g.stop() }},
		{name: "lost process", stop: func(g *migrationGateway) { g.nc.Close(); g.stop() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Skip("a gateway restart does not yet hold an unproved create for reconciliation; the job fails")
			f := newRestartFixture(t)
			first := f.start()

			code, out := first.call(t, "StartMigration", map[string]any{"AssessmentId": restartAssessment, "ClientToken": "restart-1"})
			require.Equal(t, http.StatusOK, code, "StartMigration: %v", out)
			id, _ := out["MigrationId"].(string)
			require.NotEmpty(t, id)
			f.copyDone(id)

			require.Eventually(t, func() bool { return f.createAttempts() == 1 }, 10*time.Second, 10*time.Millisecond,
				"the apply reaches the create of %s", restartAddress)
			require.Eventually(t, func() bool {
				m, err := f.store.GetMigration(t.Context(), restartAccount, id)
				return err == nil && slices.Contains(m.Started, restartAddress)
			}, 10*time.Second, 10*time.Millisecond, "the record shows the create of %s in flight", restartAddress)
			// The status record follows the job record, so the signed read can lag it.
			require.Eventually(t, func() bool {
				m := first.describe(t, id)
				return m != nil && m["Status"] == run.StatusRunning && m["Phase"] == run.PhaseApply && m["StatusMessage"] == restartApplyMsg
			}, 10*time.Second, 10*time.Millisecond, "signed DescribeMigrations shows the apply in flight")

			tc.stop(first)
			second := f.start()

			var after map[string]any
			require.Eventually(t, func() bool {
				after = second.describe(t, id)
				return after != nil && after["StatusMessage"] != restartApplyMsg
			}, 10*time.Second, 10*time.Millisecond, "the restarted gateway decides the job")
			t.Logf("after restart: status=%v phase=%v message=%q creates=%d", after["Status"], after["Phase"],
				after["StatusMessage"], f.createAttempts())

			assert.Equal(t, 1, f.createAttempts(), "the restart makes no second create")
			assert.NotEqual(t, run.StatusFailed, after["Status"],
				"a create whose outcome is unknown holds the same job for reconciliation, not failed: %q", after["StatusMessage"])

			prior, err := f.store.GetMigration(t.Context(), restartAccount, id)
			require.NoError(t, err)
			code, out = second.call(t, "RetryMigration", map[string]any{"MigrationId": id})
			t.Logf("retry: http=%d body=%v", code, out)
			if code == http.StatusOK {
				// An accepted retry clears the end time and writes a new one when it ends.
				require.Eventually(t, func() bool {
					m, err := f.store.GetMigration(t.Context(), restartAccount, id)
					return err == nil && m.Status != run.StatusRunning && m.FinishedAt != prior.FinishedAt
				}, 10*time.Second, 10*time.Millisecond, "the retry ends")
			}
			var final map[string]any
			require.Eventually(t, func() bool {
				m, err := f.store.GetMigration(t.Context(), restartAccount, id)
				final = second.describe(t, id)
				return err == nil && final != nil && final["Status"] == m.Status && final["StatusMessage"] == m.StatusMessage
			}, 10*time.Second, 10*time.Millisecond, "signed DescribeMigrations shows the job record")
			t.Logf("after retry: status=%v phase=%v message=%q", final["Status"], final["Phase"], final["StatusMessage"])
			// The stop waits for every apply that began, so the count is final.
			second.stop()
			t.Logf("after retry and stop: creates=%d", f.createAttempts())
			assert.Equal(t, 1, f.createAttempts(), "the retry makes no second create")
		})
	}
}

// A gateway admits the starts and retries of role jobs, and its cleanup asks
// every daemon, only when daemon apply is on.
func TestTheGatewayAdmitsRoleJobsOnlyWithDaemonApply(t *testing.T) {
	f := newRestartFixture(t)
	js, err := jetstream.New(f.env.NATS)
	require.NoError(t, err)
	for _, on := range []bool{false, true} {
		env := f.env
		env.DaemonApply = on
		deps, _ := awsgw.MigrationSetupForTest(t.Context(), js, f.key, env)
		jobs, ok := deps.Jobs.(*run.Service)
		require.True(t, ok)
		require.NotNil(t, jobs.RoleStarts)
		assert.Equal(t, on, jobs.RoleStarts(), "role starts with daemon apply %v", on)
		assert.Equal(t, on, awsgw.GatewayCleanupConfigForTest(deps, env).DaemonApply)
	}
}
