//test:in-package — the apply worker adapter is unexported.
package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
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
