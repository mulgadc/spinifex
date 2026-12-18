// Package migrationcleanup runs the migration cleanup on every gateway and
// daemon, whatever its migration setting: the seal, the participant and
// work-directory routes, and on a daemon the cleanup-only executor and the
// obligation sweeper. It never loads the CA.
package migrationcleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination/participant"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
)

// Config is where one process reaches the cluster.
type Config struct {
	NC     *nats.Conn
	JS     jetstream.JetStream
	Role   string
	Node   string
	Roster capability.Roster
	// Objects and Bucket are the platform object store and bucket that hold
	// the migration artifacts.
	Objects run.Objects
	Bucket  string
	// WorkDir is a gateway's OpenTofu work path; empty answers failed, as no
	// earlier path is known. WorkDirOwner, when set, serves it instead with its
	// own Seals, so an apply and a retire share one directory lock.
	WorkDir      string
	WorkDirOwner *run.Service
	// DaemonWorkDirs is a daemon's apply work root and worker clean, served
	// on the daemon routes. Nil Seals is the cleanup's seal proof.
	DaemonWorkDirs *run.DaemonWorkDirs
	// DaemonApply asks each daemon of the roster about its apply work
	// directory. While false, a daemon that does not answer holds nothing.
	DaemonApply bool
	// SweepInterval is the time between a daemon's obligation sweeps; zero is
	// run.SweepInterval.
	SweepInterval time.Duration
}

// Cleanup is the started cleanup of one process.
type Cleanup struct {
	KV     jetstream.KeyValue
	Sealer *accounttermination.Sealer
	Store  *run.Store

	routes atomic.Bool
	loop   atomic.Bool
	stops  []func()
}

// NewSealer proves account seals in the migration bucket kv against IAM and
// the roster's capability probe.
func NewSealer(nc *nats.Conn, js jetstream.JetStream, kv jetstream.KeyValue, roster capability.Roster) *accounttermination.Sealer {
	probe := capability.NewProbe(nc, roster)
	return &accounttermination.Sealer{KV: kv, JS: js, Bucket: connect.Bucket,
		Ready:    func(ctx context.Context) bool { return probe.Check(ctx, "").Ready },
		Accounts: IAMAccounts{Reader: iamdomain.NewAccountStatusReader(js)}}
}

// Start opens the migration bucket, creating it if needed, and serves the
// cleanup of cfg.Role. A daemon runs the cleanup-only executor and the
// obligation sweeper until ctx ends.
func Start(ctx context.Context, cfg Config) (*Cleanup, error) {
	if cfg.NC == nil || cfg.JS == nil || !migrationv1.ValidCapabilityRole(cfg.Role) || !migrationv1.ValidCapabilityNode(cfg.Node) {
		return nil, errors.New("migration cleanup is not wired")
	}
	if cfg.Objects == nil || cfg.Bucket == "" {
		return nil, errors.New("migration cleanup: the platform bucket is not configured")
	}
	kv, err := connect.OpenBucket(ctx, cfg.JS)
	if err != nil {
		return nil, fmt.Errorf("open migration bucket: %w", err)
	}
	c := &Cleanup{KV: kv, Store: &run.Store{KV: kv, Objects: cfg.Objects, Bucket: cfg.Bucket},
		Sealer: NewSealer(cfg.NC, cfg.JS, kv, cfg.Roster)}
	retire := &run.AccountRetire{
		Drain:    &run.AccountDrain{Store: c.Store, Sealer: c.Sealer, Census: &accounttermination.Census{JS: cfg.JS, KV: kv, Bucket: connect.Bucket}},
		WorkDirs: workDirOwners(cfg),
	}
	owner := participant.Retire{AccountRetire: retire}
	server := &participant.Server{Open: func(context.Context) (participant.Owner, error) { return owner, nil }}
	stop, err := server.Serve(cfg.NC)
	if err != nil {
		return nil, fmt.Errorf("serve the migration participant: %w", err)
	}
	c.stops = append(c.stops, stop)
	daemonDirs := &run.DaemonWorkDirs{Seals: c.Sealer}
	if d := cfg.DaemonWorkDirs; d != nil {
		daemonDirs.Root, daemonDirs.Clean = d.Root, d.Clean
		if d.Seals != nil {
			daemonDirs.Seals = d.Seals
		}
	}
	var local run.WorkDirOwners = daemonDirs
	if cfg.Role == migrationv1.RoleGateway {
		local = &run.Service{Store: c.Store, NodeID: cfg.Node, Seals: c.Sealer, Config: run.Config{WorkDir: cfg.WorkDir}}
		if cfg.WorkDirOwner != nil {
			local = cfg.WorkDirOwner
		}
	}
	stop, err = participant.ServeWorkDir(cfg.NC, cfg.Role, cfg.Node, local)
	if err != nil {
		c.Stop()
		return nil, fmt.Errorf("serve the work-directory routes: %w", err)
	}
	c.stops = append(c.stops, stop)
	c.routes.Store(true)
	if cfg.Role == migrationv1.RoleDaemon {
		ex := &run.Executor{Store: c.Store, NodeID: cfg.Node, CleanupOnly: true}
		sweep := &run.Sweeper{Retire: retire, Interval: cfg.SweepInterval}
		c.loop.Store(true)
		go func() {
			defer c.loop.Store(false)
			ex.Run(ctx)
		}()
		go sweep.Run(ctx)
	}
	slog.InfoContext(ctx, "Migration cleanup started", "role", cfg.Role, "node", cfg.Node)
	return c, nil
}

// workDirOwners asks the daemons of the roster only when daemons run applies.
func workDirOwners(cfg Config) *participant.WorkDirs {
	w := &participant.WorkDirs{NC: cfg.NC, Gateways: cfg.Roster.Gateways}
	if cfg.DaemonApply {
		w.Daemons = cfg.Roster.Daemons
	}
	return w
}

// Routes is true while the participant routes are served.
func (c *Cleanup) Routes() bool { return c != nil && c.routes.Load() }

// Loop is true while the cleanup-only executor runs.
func (c *Cleanup) Loop() bool { return c != nil && c.loop.Load() }

// Stop drains the served routes.
func (c *Cleanup) Stop() {
	if c == nil {
		return
	}
	c.routes.Store(false)
	for _, stop := range c.stops {
		stop()
	}
	c.stops = nil
}

// Run starts the cleanup and tries again every retry until it starts or ctx
// ends. started receives the cleanup; it is stopped when ctx ends.
func Run(ctx context.Context, cfg Config, retry time.Duration, started func(*Cleanup)) {
	for {
		c, err := Start(ctx, cfg)
		if err == nil {
			started(c)
			<-ctx.Done()
			c.Stop()
			return
		}
		slog.WarnContext(ctx, "Migration cleanup not started; trying again", "role", cfg.Role, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// Wiring is what a process has installed for migration. The cleanup counts
// whatever enabled says; admits and owner report the enabled path only.
func Wiring(cleanup func() *Cleanup, enabled bool, admits, owner func() bool) capability.Wiring {
	return capability.Wiring{
		AdmissionSeal:          func() bool { return !enabled || (admits != nil && admits()) },
		ParticipantComposition: func() bool { return cleanup().Routes() },
		ParticipantRoutes:      func() bool { return cleanup().Routes() },
		CleanupLoop:            func() bool { return cleanup().Loop() },
		Owner:                  func() bool { return !enabled || (owner != nil && owner()) },
	}
}

// IAMAccounts reads the account owner from IAM at the stream leader.
type IAMAccounts struct {
	Reader *iamdomain.AccountStatusReader
}

var _ accounttermination.AccountReader = IAMAccounts{}

// AccountTermination returns the IAM status and the owning operation, if any.
func (a IAMAccounts) AccountTermination(ctx context.Context, accountID string) (string, string, uint64, error) {
	status, op, err := a.Reader.AccountTermination(ctx, accountID)
	if err != nil || op == nil {
		return status, "", 0, err
	}
	return status, op.OperationID, op.Fence, nil
}
