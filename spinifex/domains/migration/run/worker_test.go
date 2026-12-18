package run_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workerLog records the jobs a WorkerRunner hands to its worker.
type workerLog struct {
	jobs []run.WorkerJob
	plan string
	err  error
}

func (w *workerLog) RunWorker(_ context.Context, job run.WorkerJob) (run.WorkerResult, error) {
	w.jobs = append(w.jobs, job)
	job.Line("from the worker")
	res := run.WorkerResult{}
	if job.Args[0] == "plan" {
		res.PlanDigest = w.plan
	}
	return res, w.err
}

var _ run.Worker = (*workerLog)(nil)

var planArgs = []string{"plan", "-input=false", "-no-color", "-json", "-out=tfplan"}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
}

// The worker gets the project files without the provider cache, and the command.
func TestWorkerRunnerSendsTheProjectAndTheCommand(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.tf"), "terraform {}")
	writeFile(t, filepath.Join(dir, "modules", "net", "vpc.tf"), "# vpc")
	writeFile(t, filepath.Join(dir, ".terraform", "providers", "aws"), "binary")
	w := &workerLog{}
	var lines []string

	err := (&run.WorkerRunner{Worker: w, Region: "ap-southeast-2"}).Run(t.Context(), dir,
		[]string{"PATH=/usr/bin", "AWS_REGION=ap-southeast-2"}, func(l string) { lines = append(lines, l) }, planArgs...)

	require.NoError(t, err)
	require.Len(t, w.jobs, 1)
	assert.Equal(t, planArgs, w.jobs[0].Args)
	assert.Equal(t, "ap-southeast-2", w.jobs[0].Region)
	assert.Equal(t, map[string][]byte{"main.tf": []byte("terraform {}"), "modules/net/vpc.tf": []byte("# vpc")}, w.jobs[0].Files)
	assert.Equal(t, []string{"from the worker"}, lines)
}

// The checkpoint state goes only with init. A plan and an apply get none.
func TestWorkerRunnerSendsTheStateOnlyWithInit(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.tf"), "terraform {}")
	w := &workerLog{plan: strings.Repeat("a", 64)}
	r := &run.WorkerRunner{Worker: w, State: []byte("state")}
	for _, args := range [][]string{{"init", "-input=false", "-no-color", "-json"}, planArgs,
		{"apply", "-input=false", "-no-color", "-json", "tfplan"}} {
		require.NoError(t, r.Run(t.Context(), dir, nil, func(string) {}, args...))
	}
	require.Len(t, w.jobs, 3)
	assert.Equal(t, []byte("state"), w.jobs[0].State)
	assert.Nil(t, w.jobs[1].State)
	assert.Nil(t, w.jobs[2].State)
}

// The worker runs only the fixed commands and never gets a credential
// through the environment.
func TestWorkerRunnerRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		env  []string
		args []string
		prep func(dir string)
	}{
		"a destroy":                {args: []string{"destroy", "-auto-approve"}},
		"a state list":             {args: []string{"state", "list", "-no-color"}},
		"a plan with another file": {args: []string{"plan", "-input=false", "-no-color", "-json", "-out=/tmp/p"}},
		"an access key":            {env: []string{"AWS_ACCESS_KEY_ID=AKIAEXAMPLE"}},
		"a secret key":             {env: []string{"AWS_SECRET_ACCESS_KEY=hunter2"}},
		"a session token":          {env: []string{"AWS_SESSION_TOKEN=tok"}},
		"a link in the project": {prep: func(dir string) {
			secret := filepath.Join(filepath.Dir(dir), "secret")
			_ = os.WriteFile(secret, []byte("secret"), 0o600)
			_ = os.Symlink(secret, filepath.Join(dir, "key.tf"))
		}},
		"a link inside the project": {prep: func(dir string) {
			_ = os.Symlink("main.tf", filepath.Join(dir, "copy.tf"))
		}},
		"a state in the project": {prep: func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte("{}"), 0o600)
		}},
		"a state in a module": {prep: func(dir string) {
			writeFile(t, filepath.Join(dir, "m", "terraform.tfstate"), "{}")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "project")
			writeFile(t, filepath.Join(dir, "main.tf"), "terraform {}")
			if tc.prep != nil {
				tc.prep(dir)
			}
			args := tc.args
			if args == nil {
				args = planArgs
			}
			w := &workerLog{}

			err := (&run.WorkerRunner{Worker: w}).Run(t.Context(), dir, tc.env, func(string) {}, args...)

			require.Error(t, err)
			assert.Empty(t, w.jobs)
			for _, e := range tc.env {
				_, v, _ := cutEq(e)
				assert.NotContains(t, err.Error(), v, "an error never shows the credential")
			}
		})
	}
}

func cutEq(s string) (string, string, bool) {
	for i := range len(s) {
		if s[i] == '=' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}

func TestWorkerEndpoints(t *testing.T) {
	got, err := run.WorkerEndpoints(generate.Endpoints{EC2: "https://10.0.0.5:9999", ELBv2: "https://10.0.0.5:9999",
		IAM: "https://10.0.0.5:9999", STS: "https://10.0.0.5:9999", S3: "https://s3.local"})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:9999", "s3.local:443"}, got)

	for name, e := range map[string]generate.Endpoints{
		"none":       {},
		"plain http": {EC2: "http://10.0.0.5:9999"},
		"no host":    {EC2: "https://:9999"},
	} {
		_, err := run.WorkerEndpoints(e)
		assert.Error(t, err, name)
	}
}

// An apply gets the plan digest of the last successful plan, and a failed
// plan clears it, so a later apply cannot run an older plan.
func TestWorkerRunnerHandsTheApplyTheLastPlanDigest(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.tf"), "terraform {}")
	applyArgs := []string{"apply", "-input=false", "-no-color", "-json", "tfplan"}
	w := &workerLog{plan: "digest-1"}
	r := &run.WorkerRunner{Worker: w}
	none, _ := r.Last()
	assert.Nil(t, none)

	require.NoError(t, r.Run(t.Context(), dir, nil, func(string) {}, planArgs...))
	assert.Equal(t, "digest-1", r.PlanDigest())
	require.NoError(t, r.Run(t.Context(), dir, nil, func(string) {}, applyArgs...))
	assert.Empty(t, w.jobs[0].PlanDigest, "a plan gets no digest")
	assert.Equal(t, "digest-1", w.jobs[1].PlanDigest)

	w.err, w.plan = assert.AnError, "digest-2"
	require.Error(t, r.Run(t.Context(), dir, nil, func(string) {}, planArgs...))
	assert.Empty(t, r.PlanDigest())
	w.err = nil
	require.NoError(t, r.Run(t.Context(), dir, nil, func(string) {}, applyArgs...))
	assert.Empty(t, w.jobs[3].PlanDigest)
	last, files := r.Last()
	require.NotNil(t, last)
	assert.Equal(t, map[string][]byte{"main.tf": []byte("terraform {}")}, files)
}
