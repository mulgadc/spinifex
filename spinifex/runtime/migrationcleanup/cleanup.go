// Package migrationcleanup composes the migration cleanup that every gateway
// and daemon runs, whatever its migration setting: the account seal, the
// participant routes, a gateway's work-directory routes and a daemon's
// cleanup-only copy executor. It never loads or creates the migration CA.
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
	// earlier path is known. WorkDirOwner, when set, serves it instead, so an
	// apply of this process and a retire share one directory lock.
	WorkDir      string
	WorkDirOwner *run.Service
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

// Start opens the migration bucket, creating it if needed, and serves the
// cleanup of cfg.Role. A daemon runs the cleanup-only executor until ctx ends.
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
	probe := capability.NewProbe(cfg.NC, cfg.Roster)
	c := &Cleanup{KV: kv, Store: &run.Store{KV: kv, Objects: cfg.Objects, Bucket: cfg.Bucket}}
	c.Sealer = &accounttermination.Sealer{KV: kv, JS: cfg.JS, Bucket: connect.Bucket,
		Ready:    func(ctx context.Context) bool { return probe.Check(ctx, "").Ready },
		Accounts: IAMAccounts{Reader: iamdomain.NewAccountStatusReader(cfg.JS)}}
	owner := participant.Retire{AccountRetire: &run.AccountRetire{
		Drain:    &run.AccountDrain{Store: c.Store, Sealer: c.Sealer, Census: &accounttermination.Census{JS: cfg.JS, KV: kv, Bucket: connect.Bucket}},
		WorkDirs: &participant.WorkDirs{NC: cfg.NC, Gateways: cfg.Roster.Gateways},
	}}
	server := &participant.Server{Open: func(context.Context) (participant.Owner, error) { return owner, nil }}
	stop, err := server.Serve(cfg.NC)
	if err != nil {
		return nil, fmt.Errorf("serve the migration participant: %w", err)
	}
	c.stops = append(c.stops, stop)
	if cfg.Role == migrationv1.RoleGateway {
		local := cfg.WorkDirOwner
		if local == nil {
			local = &run.Service{Store: c.Store, NodeID: cfg.Node, Config: run.Config{WorkDir: cfg.WorkDir}}
		}
		local.Seals = c.Sealer
		stop, err := participant.ServeWorkDir(cfg.NC, cfg.Role, cfg.Node, local)
		if err != nil {
			c.Stop()
			return nil, fmt.Errorf("serve the work-directory routes: %w", err)
		}
		c.stops = append(c.stops, stop)
	}
	c.routes.Store(true)
	if cfg.Role == migrationv1.RoleDaemon {
		ex := &run.Executor{Store: c.Store, NodeID: cfg.Node, CleanupOnly: true}
		c.loop.Store(true)
		go func() {
			defer c.loop.Store(false)
			ex.Run(ctx)
		}()
	}
	slog.InfoContext(ctx, "Migration cleanup started", "role", cfg.Role, "node", cfg.Node)
	return c, nil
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
