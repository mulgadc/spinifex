//test:in-package — the worker host and the startup cleanup are unexported.
package daemon

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/stretchr/testify/assert"
)

// stopLog is a worker host that lists left-over units and records each stop.
// A non-nil gate holds each list until the test sends the list's error.
type stopLog struct {
	migrationworker.SystemHost

	gate    chan error
	listing chan struct{}

	mu      sync.Mutex
	ids     []string
	listed  int
	stopped []string
}

var _ migrationworker.Host = (*stopLog)(nil)

func (h *stopLog) Running(context.Context) ([]string, error) {
	if h.gate != nil {
		h.listing <- struct{}{}
		if err := <-h.gate; err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listed++
	return h.ids, nil
}

func (h *stopLog) Stop(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = append(h.stopped, id)
	return nil
}

func (h *stopLog) stops() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.stopped...)
}

// The executor, which launches the workers of queued applies, starts only
// after the cleanup stopped every unit its predecessor left. A failed
// cleanup is tried again and holds the executor.
func TestMigrationWorkersStartOnlyAfterTheLeftOverUnitsStop(t *testing.T) {
	h := &stopLog{ids: []string{"0123456789abcdef"}, gate: make(chan error), listing: make(chan struct{})}
	d := &Daemon{config: &config.Config{}, ctx: t.Context(), migrationWorkerHost: h}
	d.config.Migration.Enabled = true

	built := make(chan []string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.runMigrationCopy(func(context.Context) (*run.Executor, error) {
			built <- h.stops()
			return nil, errMigrationCopyUnavailable
		}, time.Millisecond)
	}()

	for _, err := range []error{errors.New("systemd did not answer"), nil} {
		<-h.listing
		select {
		case <-built:
			t.Fatal("the executor was built before the cleanup ended")
		default:
		}
		h.gate <- err
	}
	<-done
	assert.Equal(t, []string{"0123456789abcdef"}, <-built, "the left-over unit stopped before the executor was built")
}

// A node without migration starts no executor and lists no worker units.
func TestANodeWithoutMigrationListsNoWorkers(t *testing.T) {
	h := &stopLog{ids: []string{"0123456789abcdef"}}
	d := &Daemon{config: &config.Config{}, ctx: t.Context(), migrationWorkerHost: h}

	assert.False(t, d.startMigrationCopy())
	assert.Zero(t, h.listed, "a node without migration runs no workers")
	assert.Empty(t, h.stops())
}
