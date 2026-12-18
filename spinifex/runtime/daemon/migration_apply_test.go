//test:in-package — the apply worker adapter is unexported.
package daemon

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The adapter gives each run its own worker job with the run's hooks, the
// CA and the endpoints, so every command of the run uses the claim checks.
func TestTheApplyWorkerAdapterBindsTheRunAndItsHooks(t *testing.T) {
	l := &migrationworker.Launcher{}
	w := migrationApplyWorkers{launcher: l, caPEM: []byte("ca"), endpoints: []string{"gw:443"}}
	errLive, errRevoke := errors.New("live"), errors.New("revoke")
	hooks := run.WorkerHooks{
		Issue:  func(context.Context) (aws.Credentials, error) { return aws.Credentials{AccessKeyID: "AKID"}, nil },
		Live:   func(context.Context) error { return errLive },
		Revoke: func(context.Context, []string) error { return errRevoke },
	}
	job, ok := w.Open("0123456789abcdef", hooks).(*migrationworker.JobWorker)
	require.True(t, ok)
	assert.Same(t, l, job.Launcher)
	assert.Equal(t, "0123456789abcdef", job.RunID)
	assert.Equal(t, []byte("ca"), job.CAPEM)
	assert.Equal(t, []string{"gw:443"}, job.Endpoints)
	c, err := job.Issue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "AKID", c.AccessKeyID)
	require.ErrorIs(t, job.Live(t.Context()), errLive)
	require.ErrorIs(t, job.Revoke(t.Context(), nil), errRevoke)
}

// The daemon apply is wired only when both migration settings are on: the
// executor then gets the workers, the shared work root, the seal and the
// signed identity reads, and the cleanup asks every daemon.
func TestTheDaemonApplyIsWiredOnlyWhenSwitchedOn(t *testing.T) {
	master := bytes.Repeat([]byte{9}, masterkey.MasterKeySize)
	cfg := run.Config{Endpoints: generate.Endpoints{EC2: "https://10.0.0.5:9999", S3: "https://10.0.0.5:8443"}}
	for _, tc := range []struct {
		name            string
		enabled, daemon bool
		on              bool
	}{
		{name: "both off"},
		{name: "enabled only", enabled: true},
		{name: "daemon apply only", daemon: true},
		{name: "both on", enabled: true, daemon: true, on: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			d := &Daemon{config: &config.Config{BaseDir: base,
				Migration: config.MigrationConfig{Enabled: tc.enabled, DaemonApply: tc.daemon}}, migrationWorkerHost: &stopLog{}}
			ex := &run.Executor{}
			require.NoError(t, d.wireDaemonApply(ex, master, []byte("ca"), cfg))
			assert.Equal(t, tc.on, d.daemonApplyOn())
			d.clusterConfig = &config.ClusterConfig{}
			cleanup := d.migrationCleanupConfig(nil)
			assert.Equal(t, tc.on, cleanup.DaemonApply, "the cleanup asks every daemon only when on")
			assert.Same(t, d.migrationApplyDirs(), cleanup.DaemonWorkDirs)
			if !tc.on {
				assert.Equal(t, &run.Executor{}, ex, "the executor only copies")
				return
			}
			w, ok := ex.Workers.(migrationApplyWorkers)
			require.True(t, ok)
			assert.Equal(t, []string{"10.0.0.5:9999", "10.0.0.5:8443"}, w.endpoints)
			assert.Equal(t, []byte("ca"), w.caPEM)
			assert.Same(t, d.migrationApplyDirs(), ex.WorkDirs, "the executor and the cleanup share one work root")
			assert.Equal(t, filepath.Join(base, "migration-apply"), ex.WorkDirs.Root)
			assert.Equal(t, run.SignedIdentities{Config: cfg}, ex.Identities)
			want, err := run.SealFromMasterKey(master)
			require.NoError(t, err)
			sealed := ex.Seal.Seal(nil, make([]byte, ex.Seal.NonceSize()), []byte("state"), nil)
			plain, err := want.Open(nil, make([]byte, want.NonceSize()), sealed, nil)
			require.NoError(t, err)
			assert.Equal(t, []byte("state"), plain)
		})
	}
}

// A node endpoint with no host and port wires no apply.
func TestTheDaemonApplyNeedsTheRelayEndpoints(t *testing.T) {
	d := &Daemon{config: &config.Config{Migration: config.MigrationConfig{Enabled: true, DaemonApply: true}}}
	ex := &run.Executor{}
	err := d.wireDaemonApply(ex, bytes.Repeat([]byte{9}, masterkey.MasterKeySize), nil,
		run.Config{Endpoints: generate.Endpoints{EC2: "https://10.0.0.5:9999"}})
	require.ErrorIs(t, err, errMigrationCopyUnavailable)
	assert.Nil(t, ex.Workers)
}
