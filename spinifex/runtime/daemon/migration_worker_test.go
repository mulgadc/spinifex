//test:in-package — the worker host and the startup cleanup are unexported.
package daemon

import (
	"context"
	"sync"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/stretchr/testify/assert"
)

// stopLog is a worker host that lists left-over units and records each stop.
type stopLog struct {
	migrationworker.SystemHost

	mu      sync.Mutex
	ids     []string
	listed  int
	stopped []string
}

var _ migrationworker.Host = (*stopLog)(nil)

func (h *stopLog) Running(context.Context) ([]string, error) {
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

// A daemon with migration on stops the worker units its predecessor left.
func TestTheDaemonStopsLeftOverMigrationWorkers(t *testing.T) {
	for name, enabled := range map[string]bool{"migration on": true, "migration off": false} {
		t.Run(name, func(t *testing.T) {
			h := &stopLog{ids: []string{"0123456789abcdef"}}
			d := &Daemon{config: &config.Config{}, ctx: t.Context(), migrationWorkerHost: h}
			d.config.Migration.Enabled = enabled

			d.startMigrationWorkerCleanup()
			d.shutdownWg.Wait()

			h.mu.Lock()
			defer h.mu.Unlock()
			if enabled {
				assert.Equal(t, []string{"0123456789abcdef"}, h.stopped)
				return
			}
			assert.Zero(t, h.listed, "a node without migration runs no workers")
		})
	}
}
