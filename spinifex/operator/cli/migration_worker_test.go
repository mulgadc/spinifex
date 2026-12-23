//test:in-package — it resolves the worker commands on the unexported rootCmd.
package cli

import (
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/operator/host/systemd"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The worker unit's ExecStart and the AWS profile's credential_process name
// commands that exist and are hidden from operators.
func TestTheMigrationWorkerCommandsExist(t *testing.T) {
	unit := systemd.Units["spinifex-migration-worker@.service"]
	var exec string
	for l := range strings.Lines(unit) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "ExecStart="); ok {
			exec = v
		}
	}
	require.NotEmpty(t, exec)
	for _, line := range []string{strings.ReplaceAll(exec, "%i", "0123456789abcdef"), worker.CredentialCommand} {
		f := strings.Fields(line)
		require.Equal(t, "/usr/local/bin/spx", f[0])
		cmd, rest, err := rootCmd.Find(f[1:])
		require.NoError(t, err, line)
		require.NotNil(t, cmd.RunE, line)
		assert.NoError(t, cmd.Args(cmd, rest), line)
	}
	assert.True(t, migrationCmd.Hidden)
	assert.True(t, migrationWorkerCmd.Hidden)
}
