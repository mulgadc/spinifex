package daemon

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

// hostType names a burstable type of the given size that this host generates:
// the x86 t3 family on amd64, the Graviton t4g family on arm64.
func hostType(size string) string {
	if runtime.GOARCH == "arm64" {
		return "t4g." + size
	}
	return "t3." + size
}

// assertVMPresent asserts that the daemon's VM manager has an entry for id.
func assertVMPresent(t *testing.T, d *Daemon, id string, msgAndArgs ...any) {
	t.Helper()
	_, ok := d.vmMgr.Get(id)
	assert.True(t, ok, msgAndArgs...)
}

// assertVMNotPresent asserts that the daemon's VM manager has no entry for id.
func assertVMNotPresent(t *testing.T, d *Daemon, id string, msgAndArgs ...any) {
	t.Helper()
	_, ok := d.vmMgr.Get(id)
	assert.False(t, ok, msgAndArgs...)
}
