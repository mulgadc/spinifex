package awsgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationcleanup"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// migrationHTTPTimeout bounds one outbound call to AWS.
const migrationHTTPTimeout = 15 * time.Second

// migrationJobHTTPTimeout bounds one call of a copy, which can move a block
// or an object part.
const migrationJobHTTPTimeout = 5 * time.Minute

// migrationEnv is where the jobs reach this cluster. Empty fields disable
// the jobs; the connection actions still work.
type migrationEnv struct {
	NATS       *nats.Conn
	STS        run.LocalSessions
	NodeID     string
	Region     string
	GatewayURL string
	S3URL      string
	CAPath     string
	WorkDir    string
	// ConnectTemplateURL is the hosted connection template; empty means no
	// quick-create link.
	ConnectTemplateURL string
	// Objects and Bucket are the platform object store and bucket.
	Objects run.Objects
	Bucket  string
	// Roster is every configured gateway and daemon. Each must prove the
	// migration capability before this gateway admits a request.
	Roster capability.Roster
	// RecordReady checks the account-lifecycle record that new migration
	// work needs. Nil checks the checked-in record.
	RecordReady func() error
	// Roles and Trust check a role that a start passes. Nil refuses each one.
	Roles passrole.Resolver
	Trust func(accountID, roleARN string) (string, error)
	// DaemonApply admits the starts and retries of jobs that pass a role,
	// and a start must pass one. The cleanup then asks every daemon.
	DaemonApply bool
}

func (env migrationEnv) recordReady() error {
	if env.RecordReady != nil {
		return env.RecordReady()
	}
	return accountlifecycle.RecordComplete()
}

// migrationSetup serves the migration API only on a node that enables it. A
// disabled node registers no spinifex-migration service and opens no CA.
func migrationSetup(ctx context.Context, js jetstream.JetStream, masterKey []byte, enabled bool, env migrationEnv) (migrationawsapi.Deps, []dispatch.Registration) {
	if !enabled {
		return migrationawsapi.Deps{}, nil
	}
	deps := migrationRegistration(ctx, js, masterKey, env)
	deps.Roles, deps.Trust = env.Roles, env.Trust
	deps.Ready = migrationReady(env.recordReady, capability.NewProbe(env.NATS, env.Roster).Gate)
	return deps, []dispatch.Registration{migrationawsapi.NewRegistration(deps)}
}

// newWorkActions start new migration work. Only they wait for a complete
// account-lifecycle record, so a customer can still read and delete.
var newWorkActions = map[string]bool{"CreateConnection": true, "StartAssessment": true, "StartMigration": true, "RetryMigration": true}

// localActions need no cluster probe: the handler's admission still checks
// the account's seal, so a customer can disconnect while a process is down.
var localActions = map[string]bool{"DeleteConnection": true}

// migrationReady admits a request only while every configured process is
// ready, and new work only while the account-lifecycle record is complete.
func migrationReady(record func() error, probe func(context.Context) error) func(context.Context, string) error {
	return func(ctx context.Context, action string) error {
		if localActions[action] {
			return nil
		}
		if newWorkActions[action] {
			if err := record(); err != nil {
				slog.WarnContext(ctx, "AWS migration refused: account teardown composition incomplete", "action", action, "err", err)
				return capability.Refusal()
			}
		}
		return probe(ctx)
	}
}

// migrationGatewayWiring is what this gateway has installed for migration.
// Every gateway composes the participant; an enabled one also needs both
// services.
func migrationGatewayWiring(enabled bool, deps migrationawsapi.Deps, cleanup func() *migrationcleanup.Cleanup) capability.Wiring {
	return migrationcleanup.Wiring(cleanup, enabled, func() bool { return admissionsInstalled(deps) },
		func() bool { return deps.Connections != nil && deps.Jobs != nil })
}

// migrationCleanupRetry is how long the gateway waits before it starts the
// migration cleanup again after a failed start.
const migrationCleanupRetry = 10 * time.Second

// startMigrationCleanup serves this gateway's part of an account deletion,
// whatever its migration setting is, until ctx ends. An enabled gateway's
// job service serves the work directory, so an apply and a retire share its lock.
func startMigrationCleanup(ctx context.Context, js jetstream.JetStream, deps migrationawsapi.Deps, env migrationEnv) func() *migrationcleanup.Cleanup {
	var started atomic.Pointer[migrationcleanup.Cleanup]
	cfg := gatewayCleanupConfig(js, deps, env)
	go func() {
		migrationcleanup.Run(ctx, cfg, migrationCleanupRetry, started.Store)
		started.Store(nil)
	}()
	return started.Load
}

// gatewayCleanupConfig is this gateway's cleanup. It asks every daemon about
// its apply work directory only when daemon apply is on.
func gatewayCleanupConfig(js jetstream.JetStream, deps migrationawsapi.Deps, env migrationEnv) migrationcleanup.Config {
	jobs, _ := deps.Jobs.(*run.Service)
	return migrationcleanup.Config{NC: env.NATS, JS: js, Role: migrationv1.RoleGateway, Node: env.NodeID,
		Roster: env.Roster, Objects: env.Objects, Bucket: env.Bucket, WorkDir: env.WorkDir, WorkDirOwner: jobs,
		DaemonApply: env.DaemonApply}
}

// admissionsInstalled is true when both migration services admit each write
// against the account seal.
func admissionsInstalled(deps migrationawsapi.Deps) bool {
	conns, ok := deps.Connections.(*connect.Service)
	if !ok || conns.Admissions == nil {
		return false
	}
	jobs, ok := deps.Jobs.(*run.Service)
	return ok && jobs.Admissions != nil
}

// migrationRegistration serves the connection actions. A gateway that cannot
// open the migration CA still starts; the actions then answer unavailable.
func migrationRegistration(ctx context.Context, js jetstream.JetStream, masterKey []byte, env migrationEnv) migrationawsapi.Deps {
	svc, kv, err := migrationConnections(ctx, js, masterKey, env)
	if err != nil {
		slog.WarnContext(ctx, "AWS migration connections unavailable", "err", err)
		return migrationawsapi.Deps{}
	}
	deps := migrationawsapi.Deps{Connections: svc, ConnectTemplateURL: env.ConnectTemplateURL}
	jobs, err := migrationJobs(ctx, js, svc, kv, env)
	if err != nil {
		slog.WarnContext(ctx, "AWS migration jobs unavailable", "err", err)
		followSeals(ctx, svc, nil)
		return deps
	}
	deps.Jobs = jobs
	followSeals(ctx, svc, jobs)
	go jobs.RunApplyWatcher(ctx)
	return deps
}

// followSeals writes this gateway's migration presence and, for each sealed
// account, stops its jobs and drops its cached AWS sessions.
func followSeals(ctx context.Context, svc *connect.Service, jobs *run.Service) {
	gate, ok := svc.Admissions.(*accounttermination.Gate)
	if !ok {
		return
	}
	cache := migrationCache(jobs)
	gate.Follow(ctx, func(accountID string) {
		if jobs != nil {
			jobs.StopAccount(accountID)
		}
		if cache != nil {
			cache.Seal(accountID)
		}
	})
}

func migrationCache(jobs *run.Service) *issuer.Cache {
	if jobs == nil {
		return nil
	}
	cache, _ := jobs.AWS.(*issuer.Cache)
	return cache
}

// exitMigrations records that this gateway ended its migration work, once
// every admission is released. A held admission keeps the drain blocked.
func exitMigrations(deps migrationawsapi.Deps) {
	svc, ok := deps.Connections.(*connect.Service)
	if !ok {
		return
	}
	gate, ok := svc.Admissions.(*accounttermination.Gate)
	if !ok {
		return
	}
	jobs, _ := deps.Jobs.(*run.Service)
	cache := migrationCache(jobs)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := gate.Exit(ctx, func() {
		if cache != nil {
			cache.Close()
		}
	}); err != nil {
		slog.Warn("AWS migration exit not recorded", "err", err)
	}
}

func migrationConnections(ctx context.Context, js jetstream.JetStream, masterKey []byte, env migrationEnv) (*connect.Service, jetstream.KeyValue, error) {
	kv, err := connect.OpenBucket(ctx, js)
	if err != nil {
		return nil, nil, fmt.Errorf("open migration bucket: %w", err)
	}
	ca, err := connect.LoadOrCreateCA(ctx, kv, masterKey, time.Now())
	if err != nil {
		return nil, nil, err
	}
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	if err != nil {
		return nil, nil, err
	}
	httpc := &http.Client{Timeout: migrationHTTPTimeout}
	svc := &connect.Service{
		Store:    &connect.KVStore{KV: kv},
		CA:       ca,
		Issuer:   iss,
		Sessions: &issuer.Client{HTTP: httpc},
		Identity: &connect.STSReader{HTTP: httpc},
	}
	if env.NATS != nil && env.NodeID != "" {
		gate := &accounttermination.Gate{NC: env.NATS, JS: js, KV: kv, Bucket: connect.Bucket,
			Node: env.NodeID, Instance: accounttermination.NewInstance(), Role: migrationv1.RoleGateway,
			CreateReady: func(context.Context) error { return env.recordReady() }}
		svc.Admissions, svc.Seals = gate, gate
	}
	return svc, kv, nil
}

func migrationJobs(ctx context.Context, js jetstream.JetStream, svc *connect.Service, kv jetstream.KeyValue, env migrationEnv) (*run.Service, error) {
	if env.NATS == nil || env.STS == nil || env.GatewayURL == "" || env.S3URL == "" || env.WorkDir == "" {
		return nil, fmt.Errorf("gateway or S3 endpoint unknown")
	}
	if env.Objects == nil || env.Bucket == "" {
		return nil, fmt.Errorf("the platform bucket is not configured")
	}
	caPEM, err := os.ReadFile(env.CAPath)
	if err != nil {
		return nil, fmt.Errorf("read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("cluster CA %s holds no certificate", env.CAPath)
	}
	local := &http.Client{Timeout: migrationJobHTTPTimeout, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves}, MaxIdleConnsPerHost: 32}}
	remote := &http.Client{Timeout: migrationJobHTTPTimeout, Transport: &http.Transport{MaxIdleConnsPerHost: 32}}
	cache := issuer.NewCache(svc.Issuer, svc.Sessions, svc, nil)
	return &run.Service{
		Store:       &run.Store{KV: kv, Objects: env.Objects, Bucket: env.Bucket},
		Admissions:  svc.Admissions,
		Seals:       migrationcleanup.NewSealer(env.NATS, js, kv, env.Roster),
		Connections: svc,
		AWS:         cache,
		Local:       env.STS,
		NodeID:      env.NodeID,
		Tofu:        &run.ExecRunner{},
		Background:  ctx,
		RoleStarts:  func() bool { return env.DaemonApply },
		Config: run.Config{
			Region: env.Region,
			Endpoints: generate.Endpoints{EC2: env.GatewayURL, ELBv2: env.GatewayURL, IAM: env.GatewayURL,
				STS: env.GatewayURL, S3: env.S3URL},
			GuestS3Endpoint: env.S3URL,
			CAPath:          env.CAPath,
			CAPEM:           caPEM,
			WorkDir:         env.WorkDir,
			HTTP:            local,
			AWSHTTP:         remote,
		},
	}, nil
}

// migrationWorkDir is where the generated projects are applied.
func migrationWorkDir(baseDir string) string {
	if d := os.Getenv("SPINIFEX_BASE_DIR"); d != "" {
		return filepath.Join(d, "migration")
	}
	if baseDir != "" {
		return filepath.Join(baseDir, "migration")
	}
	return ""
}

// migrationDrainTimeout is how long a stopping gateway waits for the applies to stop OpenTofu.
// It is shorter than TimeoutStopSec of the unit.
const migrationDrainTimeout = 110 * time.Second

// drainMigrations stops the applies and waits for OpenTofu to write its state.
func drainMigrations(deps migrationawsapi.Deps, limit time.Duration) {
	d, ok := deps.Jobs.(interface{ Drain(context.Context) error })
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if err := d.Drain(ctx); err != nil {
		slog.Warn("AWS migration applies did not stop in time", "err", err)
	}
}
