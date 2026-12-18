package run

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

const (
	// maxRecordBytes bounds a migration record, so a page of records stays small.
	maxRecordBytes = 768 << 10
	// maxProjectBytes bounds the generated project, which the generator holds in memory.
	maxProjectBytes = 4 << 20
	// maxText bounds each error text, log line, difference and status message of a record.
	maxText = 512

	// recordFixed is the record fields, the log lines, the status message and
	// the intent and checkpoint pointers.
	recordFixed = 16<<10 + maxLog*(maxText+8) + maxText + pointerAllowance
	// pointerAllowance is what the intent and checkpoint pointers add.
	pointerAllowance = 4 << 10
	// itemAllowance is what the copy adds to one copy entry: status, IDs, error text and results.
	itemAllowance = 2 << 10
	// plannedAllowance is what the apply adds to one planned resource: action, state, ID and start record.
	plannedAllowance = 512
	// bucketDifferences is the object notes and summary lines that the copy of one bucket adds.
	bucketDifferences = 20 + 3
	// sizeMigrationID has the form of a migration ID, so the generated project has its real size.
	sizeMigrationID = "mig-000000000000"
)

// JobSizes are the sizes of the migration record and the project that an assessment gives.
type JobSizes struct {
	RecordBytes  int64 `json:"recordBytes"`
	ProjectBytes int64 `json:"projectBytes"`
}

// assessmentSizes generates the project of a complete assessment and measures it.
func assessmentSizes(cfg Config, a *Assessment) (*JobSizes, error) {
	proj, err := GenerateProject(cfg, a, a.AccountID, sizeMigrationID)
	if err != nil {
		return nil, fmt.Errorf("generate the project: %w", err)
	}
	return sizesOf(proj, a.Map), nil
}

// sizesOf computes the largest record that a migration of proj can write,
// and the size of its files.
func sizesOf(proj *generate.Project, m *discover.Map) *JobSizes {
	s := &JobSizes{RecordBytes: recordFixed}
	vols, buckets := copyEntries(proj, m)
	for _, v := range vols {
		s.RecordBytes += encodedSize(v) + itemAllowance
	}
	for _, b := range buckets {
		s.RecordBytes += encodedSize(b) + itemAllowance + bucketDifferences*(maxText+8)
	}
	for _, p := range proj.Resources {
		applied := AppliedResource{Address: p.Address, Kind: p.Kind, Name: p.Name}
		s.RecordBytes += encodedSize(applied) + int64(len(p.Address)) + 8 + plannedAllowance
	}
	for _, d := range proj.Differences {
		s.RecordBytes += int64(len(cutText(d))) + 8
	}
	for _, f := range proj.Files {
		s.ProjectBytes += int64(len(f))
	}
	return s
}

func encodedSize(v any) int64 {
	raw, _ := json.Marshal(v) //nolint:errchkjson // plain structs of strings and numbers always encode
	return int64(len(raw))
}

// cutText shortens s to at most maxText bytes, on a character boundary.
func cutText(s string) string {
	if len(s) <= maxText {
		return s
	}
	n := maxText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// boundText cuts every free text of the record, so the record stays inside
// the size that its assessment computed.
func boundText(m *Migration) {
	m.StatusMessage = cutText(m.StatusMessage)
	for i := range m.Log {
		m.Log[i] = cutText(m.Log[i])
	}
	for i := range m.Differences {
		m.Differences[i] = cutText(m.Differences[i])
	}
	for i := range m.Volumes {
		m.Volumes[i].Error, m.Volumes[i].Reason = cutText(m.Volumes[i].Error), cutText(m.Volumes[i].Reason)
	}
	for i := range m.Buckets {
		m.Buckets[i].Error = cutText(m.Buckets[i].Error)
	}
}

// copyEntries lists the progress entries of the copy plan of a project.
func copyEntries(proj *generate.Project, m *discover.Map) (vols []VolumeCopy, buckets []BucketCopy) {
	byID := m.ByID()
	for _, it := range proj.CopyPlan {
		if it.SourceBucket != "" {
			buckets = append(buckets, BucketCopy{Address: it.Address, SourceBucket: it.SourceBucket, TargetBucket: it.SourceBucket, Status: "pending"})
			continue
		}
		name := it.SourceVolumeID
		if r := byID[it.SourceVolumeID]; r != nil && r.Name != "" {
			name = r.Name
		}
		vols = append(vols, VolumeCopy{CopyItem: it, Name: name, Status: "pending", Step: StepPending})
	}
	return vols, buckets
}
