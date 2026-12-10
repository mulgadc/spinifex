package incus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stdin is /dev/null: a command that reads it sees end of file at once.
func TestExecRunner_StdinIsClosed(t *testing.T) {
	r := execRunner{binary: "/bin/sh"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, _, err := r.Run(ctx, "-c", "cat; echo done")
	require.NoError(t, err)
	assert.Equal(t, "done\n", string(out))
}

func TestExecRunner_DeadlineKillsTheProcessGroup(t *testing.T) {
	r := execRunner{binary: "/bin/sh"}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	started := time.Now()
	_, _, err := r.Run(ctx, "-c", "sleep 30 & sleep 30; wait")
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded))
	assert.Less(t, time.Since(started), 5*time.Second)
}

func TestExecRunner_SeparatesStreamsAndSetsSocket(t *testing.T) {
	r := execRunner{binary: "/bin/sh", socket: "/run/incus/test.socket"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, errOut, err := r.Run(ctx, "-c", `echo "$INCUS_SOCKET"; echo oops >&2; exit 3`)
	require.Error(t, err)
	assert.Equal(t, "/run/incus/test.socket\n", string(out))
	assert.Equal(t, "oops\n", string(errOut))
}
