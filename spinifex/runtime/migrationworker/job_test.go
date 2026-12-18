package migrationworker_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	mw "github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each command of a job runs in the same worker instance, so its state
// directory carries the providers and the plan from one to the next.
func TestAJobRunsEachCommandInOneWorkerInstance(t *testing.T) {
	root := shortRoot(t)
	h := newFakeHost(t, root)
	iss := &issuer{}
	var seen [][]string
	var projects []string
	h.worker = func(dir string) {
		ctl, err := dialCtl(dir)
		if !assert.NoError(t, err) {
			return
		}
		req, err := ctl.hello(testRunID)
		assert.NoError(t, err)
		seen = append(seen, req.Args)
		b, err := os.ReadFile(filepath.Join(dir, mw.ProjectDir, "main.tf"))
		assert.NoError(t, err)
		projects = append(projects, string(b))
		assert.NoError(t, ctl.send(mw.Event{Line: req.Args[0] + " done"}))
		assert.NoError(t, ctl.exit(0, ""))
	}
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "main.tf"), []byte("terraform {}"), 0o600))
	runner := &run.WorkerRunner{Region: "ap-southeast-2", Worker: &mw.JobWorker{
		Launcher: newLauncher(root, h, iss), RunID: testRunID, CAPEM: []byte("ca"), Endpoints: []string{"10.0.0.5:9999"},
		Issue: iss.Issue, Live: iss.Live, Revoke: iss.Revoke}}
	var lines []string
	line := func(l string) { lines = append(lines, l) }

	require.NoError(t, runner.Run(t.Context(), project, nil, line, "init", "-input=false", "-no-color", "-json"))
	h.done()
	require.NoError(t, runner.Run(t.Context(), project, nil, line, testArgs...))
	h.done()

	assert.Equal(t, [][]string{{"init", "-input=false", "-no-color", "-json"}, testArgs}, seen)
	assert.Equal(t, []string{"terraform {}", "terraform {}"}, projects)
	assert.Equal(t, []string{"init done", "plan done"}, lines)
	assert.Equal(t, []string{"start " + testRunID, "stop " + testRunID, "populated false",
		"start " + testRunID, "stop " + testRunID, "populated false"}, h.log())
}
