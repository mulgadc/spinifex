package run

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover/discovertest"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

// A workload of few resources can still make a record above the limit:
// each generated entry counts, not each assessed resource.
func TestSizesCountEveryGeneratedEntry(t *testing.T) {
	m := &discover.Map{}
	attachments := &generate.Project{}
	for tg := range 60 {
		for i := range 100 {
			attachments.Resources = append(attachments.Resources, generate.Planned{
				Address: fmt.Sprintf("aws_lb_target_group_attachment.tg_%02d_web_%03d", tg, i), Kind: "target_group_attachment"})
		}
	}
	assert.Greater(t, sizesOf(attachments, m).RecordBytes, int64(maxRecordBytes), "100 instances in 60 target groups")

	differences := &generate.Project{}
	for i := range 2000 {
		differences.Differences = append(differences.Differences, fmt.Sprintf("aws_instance.web_%d: %s", i, strings.Repeat("d", 400)))
	}
	assert.Greater(t, sizesOf(differences, m).RecordBytes, int64(maxRecordBytes))

	files := &generate.Project{Files: map[string][]byte{"main.tf": make([]byte, 3<<20), "user-data/web.sh": make([]byte, 2<<20)}}
	assert.Equal(t, int64(5<<20), sizesOf(files, m).ProjectBytes)
}

// The size of a record that a full copy and apply write stays inside the
// size that the assessment computed.
func TestSizesCoverAFinishedRecord(t *testing.T) {
	m := discovertest.Shop()
	sum := discover.Assess(m, discover.Destination{AccountID: testAccount, AvailabilityZones: []string{"ap-southeast-2a"}})
	a := &Assessment{AccountID: testAccount, Map: m, Summary: &sum}
	proj, err := GenerateProject(Config{Region: "ap-southeast-2"}, a, testAccount, sizeMigrationID)
	require.NoError(t, err)
	sizes := sizesOf(proj, m)

	long := strings.Repeat("e", 4096)
	rec := &Migration{MigrationID: sizeMigrationID, StatusMessage: long, Differences: proj.Differences,
		CopyResults: &generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}}
	rec.Volumes, rec.Buckets = copyEntries(proj, m)
	for i := range rec.Volumes {
		v := &rec.Volumes[i]
		v.Status, v.Error, v.TargetVolumeID, v.ImageID, v.ImageName = StatusFailed, long, "vol-0123456789abcdef0", "ami-0123456789abcdef0", long[:128]
		rec.CopyResults.Volumes[v.Address] = v.TargetVolumeID
	}
	for i := range rec.Buckets {
		rec.Buckets[i].Error = long
		for range bucketDifferences {
			rec.Differences = append(rec.Differences, long)
		}
	}
	for _, p := range proj.Resources {
		rec.Applied = append(rec.Applied, AppliedResource{Address: p.Address, Kind: p.Kind, Name: p.Name, Action: "import", State: "available", ID: "i-0123456789abcdef0"})
		rec.Started = append(rec.Started, p.Address)
	}
	for range maxLog {
		rec.logLine(long)
	}
	boundText(rec)
	raw, err := json.Marshal(rec)
	require.NoError(t, err)

	assert.LessOrEqual(t, int64(len(raw)), sizes.RecordBytes)
	assert.Positive(t, sizes.ProjectBytes)
}

func TestBoundTextCutsEachTextOnACharacterBoundary(t *testing.T) {
	m := &Migration{StatusMessage: strings.Repeat("é", 400), Log: []string{strings.Repeat("x", 2000)},
		Differences: []string{strings.Repeat("y", 600)}, Buckets: []BucketCopy{{Error: strings.Repeat("z", 513)}}}
	boundText(m)
	assert.LessOrEqual(t, len(m.StatusMessage), maxText)
	assert.True(t, utf8.ValidString(m.StatusMessage))
	assert.Len(t, m.Log[0], maxText)
	assert.Len(t, m.Differences[0], maxText)
	assert.Len(t, m.Buckets[0].Error, maxText)
}

// A stored log line longer than the limit is stored cut.
func TestStoredLogLineIsCut(t *testing.T) {
	h := newHarness(t)
	h.request()
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.logLine(strings.Repeat("x", 4000))
		return nil
	})
	require.NoError(t, err)
	assert.Len(t, h.record().Log[0], maxText)
}

func TestStartRefusesAnAssessmentAboveTheSizeLimits(t *testing.T) {
	for name, sizes := range map[string]*JobSizes{
		"record":  {RecordBytes: maxRecordBytes + 1, ProjectBytes: 1},
		"project": {RecordBytes: recordFixed, ProjectBytes: maxProjectBytes + 1},
		"none":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			require.NoError(t, h.store.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-1", AccountID: testAccount, ConnectionID: "conn-1",
				Status: StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{Verdict: discover.VerdictReady}, Sizes: sizes}))
			svc, _ := newService(t, h, "gw-1")

			_, err := svc.StartMigration(t.Context(), principal, "asmt-1", "")

			require.ErrorIs(t, err, ErrRefused)
			all, err := h.store.ListAllMigrations(t.Context())
			require.NoError(t, err)
			assert.Empty(t, all, "no migration record is written")
		})
	}
}

// A page of large migration records stops at the read limit, and the
// pages together still name every record.
func TestMigrationPageStopsAtTheReadLimit(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	applied := make([]AppliedResource, 0, 5000)
	for i := range 5000 {
		applied = append(applied, AppliedResource{Address: fmt.Sprintf("aws_instance.web_%06d", i), Kind: "instance", Name: strings.Repeat("n", 64)})
	}
	for i := range 5 {
		require.NoError(t, h.store.CreateMigration(ctx, &Migration{MigrationID: fmt.Sprintf("mig-%d", i), AccountID: testAccount, Applied: applied}))
	}
	one, err := h.store.KV.Get(ctx, migrationKey(testAccount, "mig-0"))
	require.NoError(t, err)
	require.Greater(t, len(one.Value()), 512<<10)

	first, next, err := h.store.PageMigrations(ctx, testAccount, "", 100)
	require.NoError(t, err)
	assert.Less(t, len(first), 5)
	assert.LessOrEqual(t, len(first)*len(one.Value()), maxPageBytes)
	require.NotEmpty(t, next)
	total := len(first)
	for next != "" {
		var more []Migration
		more, next, err = h.store.PageMigrations(ctx, testAccount, next, 100)
		require.NoError(t, err)
		total += len(more)
	}
	assert.Equal(t, 5, total)

	_, err = h.store.GetMigrations(ctx, testAccount, []string{"mig-0", "mig-1", "mig-2", "mig-3"})
	require.ErrorIs(t, err, ErrRefused, "named records above the limit are refused")
	got, err := h.store.GetMigrations(ctx, testAccount, []string{"mig-0"})
	require.NoError(t, err)
	assert.Len(t, got, 1)
}
