package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	admissionquota "github.com/mulgadc/spinifex/spinifex/domains/admission/quota"
	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go/jetstream"
	toml "github.com/pelletier/go-toml/v2"
)

const (
	// migrationCopyAWSTimeout bounds one outbound call to AWS.
	migrationCopyAWSTimeout = 15 * time.Second
	// migrationCopyCallTimeout bounds one call of a copy, which can move a block or an object.
	migrationCopyCallTimeout = 5 * time.Minute
	// migrationCopyStartBackoff is how long the start-up waits before it builds the executor again.
	migrationCopyStartBackoff = 10 * time.Second
	migrationExportTimeout    = 30 * time.Second
	// migrationCopyExitRecord bounds the write of the copy executor's exit.
	migrationCopyExitRecord = 10 * time.Second
	// migrationCopyExitWait bounds how long shutdown waits for the copy executor
	// to close its last export, record the close, revoke the role sessions and
	// record its exit. The daemon unit's TimeoutStopSec must be longer.
	migrationCopyExitWait = migrationExportTimeout + run.CloseRecordTimeout + run.RoleRevokeTimeout + migrationCopyExitRecord + 5*time.Second
)

// startMigrationCopy runs the migration copy executor in the background when
// the node enables migration, and reports whether it started. A node that
// cannot build the executor still runs: it tries again until it stops.
func (d *Daemon) startMigrationCopy() bool {
	if d.config == nil || !d.config.Migration.Enabled {
		return false
	}
	d.goMigrationCopy(d.buildMigrationExecutor, migrationCopyStartBackoff)
	return true
}

// goMigrationCopy runs the copy in the background and marks when it ends.
func (d *Daemon) goMigrationCopy(build func(context.Context) (*run.Executor, error), backoff time.Duration) {
	done := make(chan struct{})
	d.migrationCopyDone.Store(&done)
	go func() {
		defer close(done)
		d.runMigrationCopy(build, backoff)
	}()
}

// closeNATS closes the NATS connection after the copy executor recorded its
// exit, so a graceful stop leaves no presence that holds account deletions.
func (d *Daemon) closeNATS() {
	if done := d.migrationCopyDone.Load(); done != nil {
		select {
		case <-*done:
		case <-time.After(migrationCopyExitWait):
			slog.Warn("migration copy did not record its exit before shutdown")
		}
	}
	// natsConn is nil when NATS was unreachable at startup (DDIL Scenario B).
	if d.natsConn != nil {
		d.natsConn.Close()
	}
}

// runMigrationCopy stops the left-over worker units, builds the executor until
// it succeeds, the daemon stops, or an input is missing that a retry does not
// supply, and then runs it.
func (d *Daemon) runMigrationCopy(build func(context.Context) (*run.Executor, error), backoff time.Duration) {
	if !d.cleanMigrationWorkers(backoff) {
		return
	}
	var ex *run.Executor
	for {
		var err error
		if ex, err = build(d.ctx); err == nil {
			break
		}
		if errors.Is(err, errMigrationCopyUnavailable) {
			slog.WarnContext(d.ctx, "migration copy executor not started", "err", err)
			return
		}
		slog.WarnContext(d.ctx, "migration copy executor not started; trying again", "err", err)
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
	followCopySeals(d.ctx, ex)
	d.migrationCopyAdmits.Store(ex.Admissions != nil)
	defer d.migrationCopyAdmits.Store(false)
	d.migrationCopyRunning.Store(true)
	defer d.migrationCopyRunning.Store(false)
	ex.Run(d.ctx)
	exitCopy(ex)
}

// followCopySeals writes this daemon's migration presence and drops the
// cached AWS sessions of each sealed account. A copy stops at its record's
// delete request.
func followCopySeals(ctx context.Context, ex *run.Executor) {
	gate, ok := ex.Admissions.(*accounttermination.Gate)
	if !ok {
		return
	}
	cache := copyCache(ex)
	gate.Follow(ctx, func(accountID string) {
		if cache != nil {
			cache.Seal(accountID)
		}
	})
}

// exitCopy records that the executor ended its migration work after its
// last copy returned. A held admission keeps the drain blocked.
func exitCopy(ex *run.Executor) {
	gate, ok := ex.Admissions.(*accounttermination.Gate)
	if !ok {
		return
	}
	cache := copyCache(ex)
	ctx, cancel := context.WithTimeout(context.Background(), migrationCopyExitRecord)
	defer cancel()
	if err := gate.Exit(ctx, func() {
		if cache != nil {
			cache.Close()
		}
	}); err != nil {
		slog.Warn("migration copy exit not recorded", "err", err)
	}
}

func copyCache(ex *run.Executor) *issuer.Cache {
	clients, _ := ex.Clients.(run.Clients)
	cache, _ := clients.Sessions.(*issuer.Cache)
	return cache
}

// errMigrationCopyUnavailable marks a missing input that a retry does not supply.
var errMigrationCopyUnavailable = errors.New("migration copy is unavailable on this node")

// migrationExports publishes target volumes on this node through the EBS provider.
type migrationExports struct {
	provider ebsprovider.EBSProvider
	nodeID   string
}

var _ run.Exports = (*migrationExports)(nil)

func (e *migrationExports) Publish(ctx context.Context, accountID, volumeID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationExportTimeout)
	defer cancel()
	pub, err := e.provider.PublishVolume(ebsprovider.WithAccountID(ctx, accountID), ebsprovider.PublishVolumeRequest{
		Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: e.nodeID})
	if err != nil {
		return "", err
	}
	if pub == nil {
		return "", fmt.Errorf("publish volume %s: the provider returned no export", volumeID)
	}
	if pub.Export.Kind != ebsprovider.ExportKindNBD || pub.Export.NBD == nil {
		return "", fmt.Errorf("%w: volume %s is not served over NBD", run.ErrPublishUnusable, volumeID)
	}
	return pub.Export.NBD.NBDURI, nil
}

// Unpublish succeeds only when the node says that it tore an export down.
// A node with no export of the volume gives no proof of a close.
func (e *migrationExports) Unpublish(ctx context.Context, accountID, volumeID, nodeID string) error {
	ctx, cancel := context.WithTimeout(ctx, migrationExportTimeout)
	defer cancel()
	out, err := e.provider.UnpublishVolume(ebsprovider.WithAccountID(ctx, accountID), ebsprovider.UnpublishVolumeRequest{
		Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: nodeID})
	if err != nil {
		return err
	}
	if out == nil || !out.TornDown {
		return fmt.Errorf("node %s reported no export of volume %s to close", nodeID, volumeID)
	}
	return nil
}

// migrationQuota applies the CreateVolume quota of the EC2 action.
type migrationQuota struct {
	svc *admissionquota.Service
	d   *Daemon
}

var _ run.VolumeQuota = migrationQuota{}

func (q migrationQuota) EnforceVolumeCreate(ctx context.Context, accountID string, requestedGiB int) error {
	return q.svc.EnforceVolumeCreate(ctx, q.d.natsConn, accountID, requestedGiB)
}

// migrationRoleSessions issues and revokes the passed-role sessions of
// migration jobs through the STS issuer in this process.
type migrationRoleSessions struct{ sts *stsdomain.STSServiceImpl }

var (
	_ run.RoleSessions    = migrationRoleSessions{}
	_ run.RoleSessionKeys = migrationRoleSessions{}
)

// IssueRoleSession returns run.ErrRoleRefused when the role, its trust or the
// account refuses. An error of check comes back unchanged.
func (r migrationRoleSessions) IssueRoleSession(ctx context.Context, accountID string, role run.RoleBinding, jobID string, epoch int64, check func(context.Context) error) (*v1sts.Credentials, error) {
	c, err := r.sts.AssumeRoleForMigration(ctx, stsdomain.MigrationSessionRequest{
		AccountID: accountID, RoleARN: role.RoleARN, RoleID: role.RoleID, SessionName: role.SessionName,
		JobID: jobID, ClaimEpoch: epoch,
	}, check)
	if err != nil {
		if code, ok := awserrors.ResolveErrorCode(err); ok && migrationRoleRefusals[code] {
			return nil, fmt.Errorf("%w: %s", run.ErrRoleRefused, code)
		}
		return nil, err
	}
	return c, nil
}

// RevokeRoleSessions returns a failure with only the operation and the
// count of failed records: the STS errors name session access keys.
func (r migrationRoleSessions) RevokeRoleSessions(ctx context.Context, accountID, jobID string, epoch int64) error {
	_, err := r.sts.RevokeMigrationSessions(ctx, accountID, jobID, epoch)
	if err == nil {
		return nil
	}
	failed := 1
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		failed = len(joined.Unwrap())
	}
	return fmt.Errorf("%w: revoke the role sessions of claim epoch %d: %d failure(s)", stsdomain.ErrMigrationRevokeFailed, epoch, failed)
}

// RevokeRoleSessionKeys deletes exactly the sessions of the given keys and
// reads no other session record.
func (r migrationRoleSessions) RevokeRoleSessionKeys(ctx context.Context, accessKeyIDs []string) error {
	return r.sts.RevokeMigrationSessionKeys(ctx, accessKeyIDs)
}

// migrationRoleRefusals are the issuer answers that another try repeats.
var migrationRoleRefusals = map[string]bool{
	awserrors.ErrorAccessDenied: true, awserrors.ErrorValidationError: true, awserrors.ErrorMissingParameter: true,
}

// migrationVolumes narrows the volume service to what the copy calls.
type migrationVolumes struct{ run.VolumeService }

// buildMigrationExecutor builds the executor from the node's services. It
// loads the migration CA with the cluster master key and never creates it.
func (d *Daemon) buildMigrationExecutor(ctx context.Context) (*run.Executor, error) {
	if d.natsConn == nil || d.volumeService == nil || d.ebsProvider == nil || d.config == nil {
		return nil, fmt.Errorf("%w: cluster services are not ready", errMigrationCopyUnavailable)
	}
	masterKey, err := masterkey.ReadShared(filepath.Join(filepath.Dir(d.configPath), "master.key"))
	if err != nil {
		return nil, fmt.Errorf("%w: master key: %w", errMigrationCopyUnavailable, err)
	}
	if len(masterKey) == 0 {
		return nil, fmt.Errorf("%w: master key is empty", errMigrationCopyUnavailable)
	}
	gatewayURL := generate.NodeEndpoint(d.config.AWSGW.Host, d.config.AdvertiseIP)
	s3URL := generate.NodeEndpoint(d.config.Predastore.Host, d.config.AdvertiseIP)
	if gatewayURL == "" || s3URL == "" {
		return nil, fmt.Errorf("%w: gateway or S3 endpoint unknown", errMigrationCopyUnavailable)
	}
	if d.config.Predastore.Bucket == "" {
		return nil, fmt.Errorf("%w: the platform bucket is not configured", errMigrationCopyUnavailable)
	}
	caPEM, err := os.ReadFile(d.config.NATS.CACert)
	if err != nil {
		return nil, fmt.Errorf("%w: read cluster CA: %w", errMigrationCopyUnavailable, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%w: cluster CA %s holds no certificate", errMigrationCopyUnavailable, d.config.NATS.CACert)
	}
	js, err := jetstream.New(d.natsConn)
	if err != nil {
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	kv, err := connect.OpenBucket(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("open migration bucket: %w", err)
	}
	ca, err := connect.LoadCA(ctx, kv, masterKey)
	if err != nil {
		return nil, fmt.Errorf("load migration CA: %w", err)
	}
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	if err != nil {
		return nil, fmt.Errorf("migration issuer: %w", err)
	}
	awsHTTP := &http.Client{Timeout: migrationCopyAWSTimeout}
	gate := &accounttermination.Gate{NC: d.natsConn, JS: js, KV: kv, Bucket: connect.Bucket,
		Node: d.node, Instance: accounttermination.NewInstance(), Role: migrationv1.RoleDaemon}
	conns := &connect.Service{Store: &connect.KVStore{KV: kv}, CA: ca, Issuer: iss,
		Sessions: &issuer.Client{HTTP: awsHTTP}, Identity: &connect.STSReader{HTTP: awsHTTP}, Seals: gate}
	cache := issuer.NewCache(iss, conns.Sessions, conns, nil)

	iamSvc, err := iamdomain.NewIAMServiceWithRetry(ctx, d.natsConn, masterKey)
	if err != nil {
		return nil, fmt.Errorf("IAM service: %w", err)
	}
	sts, err := stsdomain.NewSTSServiceImpl(ctx, d.natsConn, iamSvc, masterKey, ekscluster.NewOIDCJWKSReader(js))
	if err != nil {
		return nil, fmt.Errorf("STS service: %w", err)
	}
	quota, err := d.migrationQuotaService(ctx, js)
	if err != nil {
		return nil, err
	}

	cfg := run.Config{
		Region: d.config.Region,
		Endpoints: generate.Endpoints{EC2: gatewayURL, ELBv2: gatewayURL, IAM: gatewayURL,
			STS: gatewayURL, S3: s3URL},
		GuestS3Endpoint: s3URL,
		CAPath:          d.config.NATS.CACert,
		CAPEM:           caPEM,
		HTTP: &http.Client{Timeout: migrationCopyCallTimeout, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves}, MaxIdleConnsPerHost: 32}},
		AWSHTTP: &http.Client{Timeout: migrationCopyCallTimeout, Transport: &http.Transport{MaxIdleConnsPerHost: 32}},
	}
	ex := &run.Executor{
		Store: &run.Store{KV: kv, Bucket: d.config.Predastore.Bucket, Objects: objectstore.NewS3ObjectStoreFromConfig(
			netaddr.DialTarget(d.config.Predastore.Host), d.config.Predastore.Region, d.config.Predastore.AccessKey, d.config.Predastore.SecretKey)},
		Connections: conns,
		Clients:     run.Clients{Config: cfg, Sessions: cache},
		Volumes:     migrationVolumes{d.volumeService},
		Exports:     &migrationExports{provider: d.ebsProvider, nodeID: d.node},
		Quota:       migrationQuota{svc: quota, d: d},
		Dial:        run.DialNBD,
		Generate: func(a *run.Assessment, accountID, id string) (*generate.Project, error) {
			return run.GenerateProject(cfg, a, accountID, id)
		},
		Admissions: gate,
		Roles:      migrationRoleSessions{sts: sts},
		NodeID:     d.node,
		Region:     d.config.Region,
		Zone:       d.config.AZ,
	}
	if err := d.wireDaemonApply(ex, masterKey, caPEM, cfg); err != nil {
		return nil, err
	}
	return ex, nil
}

// migrationQuotaService builds the quota check with the limits of awsgw.toml.
// A missing file or an unset [quota] section gives the disabled check.
func (d *Daemon) migrationQuotaService(ctx context.Context, js jetstream.JetStream) (*admissionquota.Service, error) {
	var cfg struct {
		Quota admissionquota.Limits `toml:"quota"`
	}
	path := filepath.Join(d.config.BaseDir, "config", "awsgw", "awsgw.toml")
	if data, err := os.ReadFile(path); err == nil {
		if err := toml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	var usage, overrides jetstream.KeyValue
	if cfg.Quota.Enabled {
		var err error
		if usage, err = kvstore.GetOrCreateBucket(ctx, js, admissionquota.KVBucketAccountUsage, 1); err != nil {
			return nil, fmt.Errorf("open account usage bucket: %w", err)
		}
		if overrides, err = kvstore.GetOrCreateBucket(ctx, js, admissionquota.KVBucketAccountQuota, 1); err != nil {
			return nil, fmt.Errorf("open account quota bucket: %w", err)
		}
	}
	svc := admissionquota.New(cfg.Quota, usage)
	svc.SetOverrides(overrides)
	return svc, nil
}

var (
	_ run.VolumeService = migrationVolumes{}
)
