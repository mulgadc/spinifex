package run

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

func TestExecRunnerStopsOpenTofuWithSIGTERMAndWaitsForTheState(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "tofu")
	body := "#!/bin/sh\ntrap 'sleep 0.3; echo saved > state.out; exit 0' TERM\necho ready\nwhile true; do sleep 0.05; done\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	var once sync.Once
	go func() {
		<-ready
		cancel()
	}()

	err := (&ExecRunner{Path: script, StopWait: 10 * time.Second}).Run(ctx, dir, os.Environ(), func(l string) {
		if strings.Contains(l, "ready") {
			once.Do(func() { close(ready) })
		}
	}, "apply")

	require.ErrorIs(t, err, context.Canceled, "an interrupted run is reported as cancelled")
	got, rerr := os.ReadFile(filepath.Join(dir, "state.out"))
	require.NoError(t, rerr, "the run waited for OpenTofu to write its state")
	assert.Equal(t, "saved\n", string(got))
}

func TestExecRunnerKillsARunThatIgnoresSIGTERMAfterTheStopWait(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "tofu")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntrap '' TERM\necho ready\nwhile true; do sleep 0.05; done\n"), 0o700))
	ctx, cancel := context.WithCancel(t.Context())
	var once sync.Once

	start := time.Now()
	err := (&ExecRunner{Path: script, StopWait: 300 * time.Millisecond}).Run(ctx, dir, os.Environ(), func(string) { once.Do(cancel) }, "apply")

	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestOnEventTracksResourcesThatOpenTofuStartedToMake(t *testing.T) {
	s := &Service{}
	m := &Migration{}
	kinds, actions := map[string]generate.Planned{}, map[string]string{}
	start := func(addr string) string {
		return `{"type":"apply_start","hook":{"resource":{"addr":"` + addr + `","resource_type":"aws_vpc","resource_name":"x"},"action":"create"}}`
	}
	feed(s, m, start("aws_vpc.a"), kinds, actions)
	feed(s, m, start("aws_vpc.b"), kinds, actions)
	feed(s, m, start("aws_vpc.c"), kinds, actions)
	assert.Equal(t, []string{"aws_vpc.a", "aws_vpc.b", "aws_vpc.c"}, m.Started)

	feed(s, m, `{"type":"apply_complete","hook":{"resource":{"addr":"aws_vpc.a","resource_type":"aws_vpc","resource_name":"x"},"action":"create","id_value":"vpc-1"}}`, kinds, actions)
	feed(s, m, `{"type":"apply_errored","hook":{"resource":{"addr":"aws_vpc.b","resource_type":"aws_vpc","resource_name":"x"},"action":"create"}}`, kinds, actions)

	assert.Equal(t, []string{"aws_vpc.c"}, m.Started, "only the resource with no result stays")
}

func TestExecRunnerStopIsBoundedWhenADescendantHoldsTheOutput(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "tofu")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n(sleep 30) &\necho ready\nexec sleep 30\n"), 0o700))
	ctx, cancel := context.WithCancel(t.Context())
	var once sync.Once

	start := time.Now()
	err := (&ExecRunner{Path: script, StopWait: 500 * time.Millisecond}).Run(ctx, dir, os.Environ(), func(string) { once.Do(cancel) }, "apply")

	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "a descendant that holds stdout does not stall the stop")
}

// A provider that outlives OpenTofu fails the run, and the run returns only
// after that provider has gone.
func TestExecRunnerJoinsAChildThatOutlivesOpenTofu(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "tofu")
	body := "#!/bin/sh\nsh -c 'trap \"\" TERM; while true; do sleep 0.05; done' >/dev/null 2>&1 &\necho $! > child.pid\nexit 0\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))

	err := (&ExecRunner{Path: script, StopWait: 300 * time.Millisecond}).Run(t.Context(), dir, os.Environ(), func(string) {}, "apply")

	require.Error(t, err, "a run whose provider outlived it is not a success")
	assert.Contains(t, err.Error(), "outlived")
	raw, rerr := os.ReadFile(filepath.Join(dir, "child.pid"))
	require.NoError(t, rerr)
	pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, perr)
	stat, serr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if serr == nil {
		// Only its reaper can still hold it, and only as a zombie.
		fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		assert.Equal(t, "Z", fields[0], "the child is not running when the run returns")
	}
	require.Eventually(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }, 5*time.Second, 20*time.Millisecond)
}
