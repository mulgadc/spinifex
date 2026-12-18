package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

const cleanPlan = `{"type":"change_summary","changes":{"add":0,"remove":0,"operation":"plan"}}`

// fnTofu runs fn for each OpenTofu command and records the command names.
type fnTofu struct {
	mu   sync.Mutex
	runs []string
	fn   func(ctx context.Context, dir string, handle func(string), args []string) error
}

func (r *fnTofu) Run(ctx context.Context, dir string, _ []string, handle func(string), args ...string) error {
	r.mu.Lock()
	name := args[0]
	if name == "state" {
		name = "state list"
	}
	r.runs = append(r.runs, name)
	r.mu.Unlock()
	return r.fn(ctx, dir, handle, args)
}

func (r *fnTofu) ran() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.runs...)
}

// partialApplyFixture is a failed migration whose record lists applied resources.
func partialApplyFixture(t *testing.T, applied []AppliedResource, stateFile bool, tf *fnTofu, muts ...func(*Migration)) (*harness, *Service, string) {
	t.Helper()
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")
	svc.Tofu = tf
	dir := filepath.Join(svc.Config.WorkDir, testAccount, testMigID)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	if stateFile {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte("{}"), 0o600))
	}
	copiedRecord(h, func(m *Migration) {
		m.Status, m.Phase, m.ApplyStarted, m.ApplyNode = StatusFailed, PhaseApply, true, "gw-1"
		m.Volumes = []VolumeCopy{{Status: StatusSucceeded, TargetVolumeID: "vol-1", CopyItem: generate.CopyItem{Address: "aws_ebs_volume.d"}}}
		m.Applied = applied
		for _, mut := range muts {
			mut(m)
		}
	})
	return h, svc, dir
}

func retryEnds(t *testing.T, h *harness, svc *Service) *Migration {
	t.Helper()
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
	return waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status != StatusRunning })
}

func TestADR0003S7_RetryImportsResourcesThatTheStateLost(t *testing.T) {
	t.Parallel()
	tf := &fnTofu{fn: func(_ context.Context, _ string, handle func(string), args []string) error {
		switch args[0] {
		case "state":
			handle("aws_vpc.shop")
		case "plan":
			handle(cleanPlan)
		}
		return nil
	}}
	h, svc, dir := partialApplyFixture(t, []AppliedResource{
		{Address: "aws_vpc.shop", Action: "create", ID: "vpc-1"},
		{Address: "aws_security_group.web", Action: "create", ID: "sg-1"},
		{Address: "aws_instance.web", Action: "create", ID: "i-1"},
		{Address: "aws_ebs_volume.d", Action: "import", ID: "vol-1"},
	}, true, tf)

	m := retryEnds(t, h, svc)

	assert.Equal(t, StatusSucceeded, m.Status, m.StatusMessage)
	assert.Equal(t, []string{"init", "state list", "plan", "apply"}, tf.ran())
	body, err := os.ReadFile(filepath.Join(dir, recoveredImportsFile))
	require.NoError(t, err)
	assert.Contains(t, string(body), "to = aws_security_group.web\n  id = \"sg-1\"")
	assert.Contains(t, string(body), "to = aws_instance.web\n  id = \"i-1\"")
	assert.NotContains(t, string(body), "aws_vpc.shop", "a resource that the state holds is not imported")
	assert.NotContains(t, string(body), "aws_ebs_volume.d", "the project imports its own volumes")
}

func TestADR0003S7_RetryRefusesWhenALostResourceHasNoID(t *testing.T) {
	t.Parallel()
	tf := &fnTofu{fn: func(_ context.Context, _ string, handle func(string), args []string) error {
		if args[0] == "plan" {
			handle(cleanPlan)
		}
		return nil
	}}
	h, svc, _ := partialApplyFixture(t, []AppliedResource{{Address: "aws_vpc.shop", Action: "create"}}, false, tf)

	m := retryEnds(t, h, svc)

	assert.Equal(t, StatusFailed, m.Status)
	assert.Contains(t, m.StatusMessage, "aws_vpc.shop")
	assert.Contains(t, m.StatusMessage, "no resource is changed")
	assert.Equal(t, []string{"init"}, tf.ran(), "nothing is planned over resources that the state does not hold")
}

func TestADR0003S7_RetryRefusesAPlanThatCreatesAnAppliedResourceAgain(t *testing.T) {
	t.Parallel()
	tf := &fnTofu{fn: func(_ context.Context, _ string, handle func(string), args []string) error {
		switch args[0] {
		case "state":
			handle("aws_vpc.shop")
		case "plan":
			handle(`{"type":"planned_change","change":{"resource":{"addr":"aws_vpc.shop"},"action":"create"}}`)
			handle(`{"type":"change_summary","changes":{"add":1,"remove":0,"operation":"plan"}}`)
		}
		return nil
	}}
	h, svc, _ := partialApplyFixture(t, []AppliedResource{{Address: "aws_vpc.shop", Action: "create", ID: "vpc-1"}}, true, tf)

	m := retryEnds(t, h, svc)

	assert.Equal(t, StatusFailed, m.Status)
	assert.Contains(t, m.StatusMessage, "create [aws_vpc.shop] again")
	assert.NotContains(t, tf.ran(), "apply")
}

func TestApplyRemovesAStaleLockAndRefusesALiveOne(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lock := filepath.Join(dir, lockInfoFile)
	require.NoError(t, os.WriteFile(lock, []byte("{}"), 0o600))
	require.NoError(t, clearStaleLock(dir))
	assert.NoFileExists(t, lock, "no process runs in the directory")

	require.NoError(t, os.WriteFile(lock, []byte("{}"), 0o600))
	cmd := exec.Command("sleep", "30")
	cmd.Dir = dir
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	require.ErrorContains(t, clearStaleLock(dir), "still runs")
	assert.FileExists(t, lock, "a lock that a live process may hold stays")
}

func TestDrainStopsARunningApplyAndSaysSo(t *testing.T) {
	t.Parallel()
	applying := make(chan struct{})
	tf := &fnTofu{fn: func(ctx context.Context, _ string, handle func(string), args []string) error {
		switch args[0] {
		case "plan":
			handle(cleanPlan)
		case "apply":
			close(applying)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	h, svc, _ := partialApplyFixture(t, nil, false, tf)
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
	select {
	case <-applying:
	case <-time.After(10 * time.Second):
		t.Fatal("the apply did not start")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, svc.Drain(ctx))

	m := h.record()
	assert.Equal(t, StatusFailed, m.Status)
	assert.Equal(t, "The gateway stopped during apply. Retry the migration.", m.StatusMessage)
}

func TestExecRunnerStopsOpenTofuWithSIGTERMAndWaitsForTheState(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

func TestADR0003S7_RetryRefusesACreateWhoseOutcomeIsUnknown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		state      []string
		wantFailed bool
	}{
		"state lacks the started resource": {nil, true},
		"state holds the started resource": {[]string{"aws_instance.web"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tf := &fnTofu{fn: func(_ context.Context, _ string, handle func(string), args []string) error {
				switch args[0] {
				case "state":
					for _, a := range tc.state {
						handle(a)
					}
				case "plan":
					handle(cleanPlan)
				}
				return nil
			}}
			h, svc, _ := partialApplyFixture(t, nil, true, tf, func(m *Migration) { m.Started = []string{"aws_instance.web"} })

			m := retryEnds(t, h, svc)

			if tc.wantFailed {
				assert.Equal(t, StatusFailed, m.Status)
				assert.Contains(t, m.StatusMessage, "aws_instance.web")
				assert.Contains(t, m.StatusMessage, "no resource is changed")
				assert.NotContains(t, tf.ran(), "plan")
				return
			}
			assert.Equal(t, StatusSucceeded, m.Status, m.StatusMessage)
		})
	}
}

func TestOnEventTracksResourcesThatOpenTofuStartedToMake(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// endLog sees the record that an apply logs when it keeps its admission.
type endLog struct {
	slog.Handler

	kept chan struct{}
}

// Enabled lets every record through, since the inner handler discards them.
func (endLog) Enabled(context.Context, slog.Level) bool { return true }

func (l endLog) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "admission stays held") {
		close(l.kept)
	}
	return l.Handler.Handle(ctx, r)
}

// An apply whose OpenTofu processes did not all end keeps its admission, so a
// drain does not see the account as free while one may still act.
func TestAnApplyWithARemainingProcessKeepsItsAdmission(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		kept bool
	}{
		"a process remains": {ErrWorkersRemain, true},
		"the run failed":    {errors.New("provider error"), false},
	} {
		t.Run(name, func(t *testing.T) {
			kept := make(chan struct{})
			prev := slog.Default()
			slog.SetDefault(slog.New(endLog{Handler: slog.DiscardHandler, kept: kept}))
			t.Cleanup(func() { slog.SetDefault(prev) })
			tf := &fnTofu{fn: func(_ context.Context, _ string, handle func(string), args []string) error {
				switch args[0] {
				case "plan":
					handle(cleanPlan)
				case "apply":
					return fmt.Errorf("tofu apply: %w", tc.err)
				}
				return nil
			}}
			h, svc, _ := partialApplyFixture(t, nil, true, tf)

			m := retryEnds(t, h, svc)

			assert.Equal(t, StatusFailed, m.Status)
			require.Contains(t, tf.ran(), "apply")
			held := func() int { return len(h.keys(accounttermination.AdmissionFilter(testAccount))) }
			if !tc.kept {
				require.Eventually(t, func() bool { return held() == 0 }, 10*time.Second, 10*time.Millisecond)
				return
			}
			select {
			case <-kept:
			case <-time.After(10 * time.Second):
				t.Fatal("the apply did not end")
			}
			assert.Equal(t, 1, held(), "the admission stays after the apply ends")
		})
	}
}
