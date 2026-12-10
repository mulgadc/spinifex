package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

const planLines = `{"@level":"info","@message":"aws_vpc.shop: Plan to create","type":"planned_change","change":{"resource":{"addr":"aws_vpc.shop","resource_type":"aws_vpc","resource_name":"shop"},"action":"create"}}
{"@level":"info","@message":"aws_ebs_volume.data: Plan to import","type":"planned_change","change":{"resource":{"addr":"aws_ebs_volume.data","resource_type":"aws_ebs_volume","resource_name":"data"},"action":"noop","importing":{"id":"vol-1"}}}
{"@level":"info","@message":"Plan: 1 to import, 1 to add, 0 to change, 0 to destroy.","type":"change_summary","changes":{"add":1,"change":0,"import":1,"remove":0,"operation":"plan"}}`

const applyLines = `{"@level":"info","@message":"aws_vpc.shop: Creation complete","type":"apply_complete","hook":{"resource":{"addr":"aws_vpc.shop","resource_type":"aws_vpc","resource_name":"shop"},"action":"create"}}
not json at all
{"@level":"error","@message":"Error: boom","type":"diagnostic","diagnostic":{"severity":"error","summary":"boom","detail":"it broke"}}
{"@level":"info","@message":"aws_ebs_volume.data: Import complete","type":"apply_complete","hook":{"resource":{"addr":"aws_ebs_volume.data","resource_type":"aws_ebs_volume","resource_name":"data"},"action":"import"}}`

func feed(s *Service, m *Migration, lines string, kinds map[string]generate.Planned, actions map[string]string) {
	for l := range strings.SplitSeq(lines, "\n") {
		if e, ok := parseEvent(l); ok {
			s.onEvent(m, e, kinds, actions)
		}
	}
}

func TestOnEventTracksPlanAndApply(t *testing.T) {
	s := &Service{}
	m := &Migration{}
	kinds := map[string]generate.Planned{"aws_vpc.shop": {Address: "aws_vpc.shop", Kind: "vpc", Name: "shop-vpc"}}
	actions := map[string]string{}

	feed(s, m, planLines, kinds, actions)
	require.NotNil(t, m.Plan)
	assert.Equal(t, PlanCounts{Add: 1, Import: 1}, *m.Plan)
	assert.Equal(t, 2, m.Planned)
	assert.Equal(t, "import", actions["aws_ebs_volume.data"])

	feed(s, m, applyLines, kinds, actions)
	require.Len(t, m.Applied, 2)
	assert.Equal(t, AppliedResource{Address: "aws_vpc.shop", Kind: "vpc", Name: "shop-vpc", Action: "create", State: "created"}, m.Applied[0])
	assert.Equal(t, AppliedResource{Address: "aws_ebs_volume.data", Kind: "aws_ebs_volume", Name: "data", Action: "import", State: "adopted"}, m.Applied[1])
	assert.Equal(t, 100, m.Progress)
	assert.Contains(t, m.Log, "error: boom: it broke")
}

func TestCopyProgressWeighsEachItem(t *testing.T) {
	m := &Migration{
		Volumes: []VolumeCopy{{Status: StatusSucceeded}, {Status: StatusRunning, BlocksTotal: 100, BlocksChecked: 50}},
		Buckets: []BucketCopy{{Status: StatusRunning, ObjectsTotal: 10, ObjectsCopied: 0}},
	}
	m.setCopyProgress()
	// (1 + 0.95*0.5 + 0) / 3 of the 60 copy points.
	assert.Equal(t, 29, m.Progress)
}

func TestLogKeepsTheLastLines(t *testing.T) {
	m := &Migration{}
	for i := range maxLog + 5 {
		m.logLine(strings.Repeat("x", i))
	}
	assert.Len(t, m.Log, maxLog)
	assert.Len(t, m.Log[0], 5)
}

func TestStoreRoundTrip(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	st := &Store{KV: kv}
	ctx := t.Context()

	require.NoError(t, st.PutAssessment(ctx, &Assessment{AssessmentID: "asmt-1", AccountID: "000000000001", Status: StatusRunning}))
	require.NoError(t, st.PutAssessment(ctx, &Assessment{AssessmentID: "asmt-2", AccountID: "444455556666", Status: StatusRunning}))
	got, err := st.ListAssessments(ctx, "000000000001")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "asmt-1", got[0].AssessmentID)
	_, err = st.GetAssessment(ctx, "444455556666", "asmt-1")
	require.ErrorIs(t, err, ErrNotFound)

	for _, id := range []string{"asmt-3", "asmt-4"} {
		require.NoError(t, st.PutAssessment(ctx, &Assessment{AssessmentID: id, AccountID: "000000000001", Status: StatusRunning}))
	}
	page, next, err := st.PageAssessments(ctx, "000000000001", "", 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	assert.Equal(t, "asmt-3", next)
	page, next, err = st.PageAssessments(ctx, "000000000001", next, 2)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "asmt-4", page[0].AssessmentID)
	assert.Empty(t, next)

	require.NoError(t, st.PutProject(ctx, "000000000001", "mig-1", map[string][]byte{"main.tf": []byte("x")}))
	files, err := st.GetProject(ctx, "000000000001", "mig-1")
	require.NoError(t, err)
	assert.Equal(t, []byte("x"), files["main.tf"])

	id, err := st.ClaimToken(ctx, "000000000001", "tok with spaces", "mig-1")
	require.NoError(t, err)
	assert.Equal(t, "mig-1", id)
	id, err = st.ClaimToken(ctx, "000000000001", "tok with spaces", "mig-2")
	require.NoError(t, err)
	assert.Equal(t, "mig-1", id)

	none, err := st.ListMigrations(ctx, "000000000003")
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestExecRunnerStreamsLinesAndReportsFailure(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tofu")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\necho \"out $1\"\necho \"err $FOO\" >&2\n[ \"$1\" = ok ]\n"), 0o700))
	r := &ExecRunner{Path: bin}
	var lines []string
	require.NoError(t, r.Run(t.Context(), dir, []string{"FOO=bar"}, func(s string) { lines = append(lines, s) }, "ok"))
	assert.ElementsMatch(t, []string{"out ok", "err bar"}, lines)

	err := r.Run(t.Context(), dir, []string{"FOO=baz"}, func(string) {}, "plan")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "err baz")
}

func TestExecRunnerFailsOnOutputItCannotRead(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tofu")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nhead -c 5000000 /dev/zero | tr '\\0' x\necho\n"), 0o700))
	r := &ExecRunner{Path: bin}

	err := r.Run(t.Context(), dir, nil, func(string) {}, "plan")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "read output")
}

func TestSanitizeName(t *testing.T) {
	assert.Equal(t, "shop-web-1", sanitizeName("shop web/1"))
	assert.Equal(t, "instance", sanitizeName(""))
}

func TestWriteProjectMakesSubdirectoriesAndStaysInside(t *testing.T) {
	dir := t.TempDir()
	if err := writeProject(dir, map[string][]byte{"main.tf": []byte("a"), "user-data/web.sh": []byte("b")}); err != nil {
		t.Fatalf("writeProject: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "user-data", "web.sh"))
	if err != nil || string(got) != "b" {
		t.Fatalf("user-data/web.sh = %q, %v", got, err)
	}
	if err := writeProject(dir, map[string][]byte{"../escape.tf": []byte("x")}); err == nil {
		t.Fatal("writeProject accepted a name outside the project")
	}
}

func TestCopiedResultsNeedsEveryCopy(t *testing.T) {
	m := &Migration{
		Buckets: []BucketCopy{{Address: "aws_s3_bucket.a", Status: StatusSucceeded}},
		Volumes: []VolumeCopy{
			{CopyItem: generate.CopyItem{Address: "aws_instance.web", Root: true}, Status: StatusSucceeded, ImageID: "ami-1"},
			{CopyItem: generate.CopyItem{Address: "aws_ebs_volume.data"}, Status: StatusSucceeded, TargetVolumeID: "vol-1"},
		},
	}
	r, ok := copiedResults(m)
	require.True(t, ok)
	assert.Equal(t, map[string]string{"aws_instance.web": "ami-1"}, r.RootAMI)
	assert.Equal(t, map[string]string{"aws_ebs_volume.data": "vol-1"}, r.Volumes)

	m.Volumes[1].Status = StatusFailed
	_, ok = copiedResults(m)
	assert.False(t, ok, "a failed volume copy cannot be retried from the apply")

	m.Volumes[1].Status = StatusSucceeded
	m.Volumes[0].ImageID = ""
	_, ok = copiedResults(m)
	assert.False(t, ok, "a root without its AMI cannot be retried from the apply")
}

func TestOnEventKeepsTheRawActionOfAnImportThatReplaces(t *testing.T) {
	s := &Service{}
	actions := map[string]string{}
	feed(s, &Migration{}, `{"type":"planned_change","change":{"resource":{"addr":"aws_ebs_volume.data"},"action":"replace","importing":{"id":"vol-1"}}}
{"type":"planned_change","change":{"resource":{"addr":"aws_instance.web"},"action":"surprise"}}`, nil, actions)

	assert.Equal(t, "replace", actions["aws_ebs_volume.data"])
	assert.Equal(t, []string{"aws_ebs_volume.data", "aws_instance.web"}, destructiveActions(actions), "an import that replaces and an unknown action both fail closed")
	assert.Empty(t, destructiveActions(map[string]string{"a": "noop", "b": "create", "c": "read", "d": "update", "e": "import", "f": "move"}))
}

func TestOnEventRecordsTheIDOfAnAppliedResource(t *testing.T) {
	s := &Service{}
	m := &Migration{}
	feed(s, m, `{"type":"apply_complete","hook":{"resource":{"addr":"aws_vpc.shop","resource_type":"aws_vpc","resource_name":"shop"},"action":"create","id_key":"id","id_value":"vpc-123"}}`,
		map[string]generate.Planned{}, map[string]string{})

	require.Len(t, m.Applied, 1)
	assert.Equal(t, "vpc-123", m.Applied[0].ID)
}
