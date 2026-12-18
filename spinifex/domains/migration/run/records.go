// Package run executes the migration jobs: an assessment reads the AWS
// workload, and a migration copies its data into Spinifex and then applies
// the generated OpenTofu project as the account that started it.
package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/nats-io/nats.go/jetstream"
)

// Job states.
const (
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

// Assessment stages.
const (
	StageDiscovery = "discovery"
	StageCheck     = "check"
	StageComplete  = "complete"
)

// Migration phases.
const (
	PhaseCopy     = "copy"
	PhasePlan     = "plan"
	PhaseApply    = "apply"
	PhaseComplete = "complete"
)

// Assessment is one discovery and verdict of a connection's workload.
type Assessment struct {
	AssessmentID    string            `json:"assessmentId"`
	AccountID       string            `json:"accountId"`
	ConnectionID    string            `json:"connectionId"`
	Region          string            `json:"region"`
	Selector        string            `json:"selector,omitempty"`
	Status          string            `json:"status"`
	Stage           string            `json:"stage"`
	StatusMessage   string            `json:"statusMessage"`
	CreatedAt       int64             `json:"createdAt"`
	DiscoveredCount map[string]int    `json:"discoveredCounts"`
	Summary         *discover.Summary `json:"summary,omitempty"`
	Map             *discover.Map     `json:"map,omitempty"`
	// MapPages is the number of page objects that hold the map. The KV record holds no map.
	MapPages int `json:"mapPages,omitempty"`
	// Sizes are measured when the assessment completes with a verdict that is not blocked.
	Sizes *JobSizes `json:"sizes,omitempty"`
}

// maxBlockers bounds the blockers that a status record names. The results
// of the assessment name every resource.
const maxBlockers = 20

// Blocker is a resource that stops the migration, and the setting that does.
type Blocker struct {
	AwsID   string `json:"awsId"`
	Setting string `json:"setting"`
}

// AssessmentStatus is an assessment without its resource map. Its size does
// not grow with the workload, so polling reads it instead of the assessment.
type AssessmentStatus struct {
	Assessment

	ResourcesChecked int       `json:"resourcesChecked"`
	Blockers         []Blocker `json:"blockers,omitempty"`
}

func statusOf(a *Assessment) AssessmentStatus {
	st := AssessmentStatus{Assessment: *a}
	st.Map = nil
	if a.Map == nil {
		return st
	}
	st.ResourcesChecked = len(a.Map.Resources)
	if a.Summary == nil {
		return st
	}
	for _, r := range a.Map.Resources {
		if len(st.Blockers) == maxBlockers {
			break
		}
		if r.Status == discover.StatusNotSupported {
			b := Blocker{AwsID: r.AwsID}
			if len(r.Differences) > 0 {
				b.Setting = r.Differences[0]
			}
			st.Blockers = append(st.Blockers, b)
		}
	}
	return st
}

// VolumeCopy is the progress of one EBS volume.
type VolumeCopy struct {
	generate.CopyItem

	SourceSnapshotID string  `json:"sourceSnapshotId,omitempty"`
	Name             string  `json:"name"`
	Status           string  `json:"status"`
	BlocksTotal      int64   `json:"blocksTotal"`
	BlocksChecked    int64   `json:"blocksChecked"`
	BlocksZero       int64   `json:"blocksZero"`
	BlocksMismatched int64   `json:"blocksMismatched"`
	BytesDone        int64   `json:"bytesDone"`
	MiBps            float64 `json:"miBps"`
	TargetVolumeID   string  `json:"targetVolumeId,omitempty"`
	ImageID          string  `json:"imageId,omitempty"`
	ImageName        string  `json:"imageName,omitempty"`
	Error            string  `json:"error,omitempty"`
	// Step is where the executor is in this volume's copy.
	Step string `json:"step,omitempty"`
	// ExportNode is the node that published the target volume.
	ExportNode     string `json:"exportNode,omitempty"`
	RootSnapshotID string `json:"rootSnapshotId,omitempty"`
	// Reason says why a volume is retained.
	Reason string `json:"reason,omitempty"`
	// ExportOpen is true from before the publish until a node confirms that it closed the export.
	ExportOpen bool `json:"exportOpen,omitempty"`
	// PublishDone is true when the node answered the publish of the open
	// export, so no publish request of it is still pending. It is reset in
	// the write that sets ExportOpen, before each publish.
	PublishDone bool `json:"publishDone,omitempty"`
}

// BucketCopy is the progress of one bucket.
type BucketCopy struct {
	Address       string `json:"address"`
	SourceBucket  string `json:"sourceBucket"`
	TargetBucket  string `json:"targetBucket"`
	Status        string `json:"status"`
	ObjectsTotal  int64  `json:"objectsTotal"`
	ObjectsCopied int64  `json:"objectsCopied"`
	BytesCopied   int64  `json:"bytesCopied"`
	TagsNotCopied int64  `json:"tagsNotCopied"`
	Error         string `json:"error,omitempty"`
	// Created is true after CreateBucket returned success.
	Created bool `json:"created,omitempty"`
}

// PlanCounts is the change summary of the plan.
type PlanCounts struct {
	Add     int `json:"add"`
	Import  int `json:"import"`
	Change  int `json:"change"`
	Destroy int `json:"destroy"`
}

// AppliedResource is one resource of the plan that the apply has made.
type AppliedResource struct {
	Address string `json:"address"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Action  string `json:"action"`
	State   string `json:"state"`
	// ID is the resource ID that OpenTofu reported. A retry uses it to import a resource that the state lost.
	ID string `json:"id,omitempty"`
}

// Migration is one copy and apply.
type Migration struct {
	MigrationID   string            `json:"migrationId"`
	AccountID     string            `json:"accountId"`
	AssessmentID  string            `json:"assessmentId"`
	ConnectionID  string            `json:"connectionId"`
	Status        string            `json:"status"`
	Phase         string            `json:"phase"`
	Progress      int               `json:"progress"`
	StatusMessage string            `json:"statusMessage"`
	CreatedAt     int64             `json:"createdAt"`
	FinishedAt    int64             `json:"finishedAt,omitempty"`
	Volumes       []VolumeCopy      `json:"volumes"`
	Buckets       []BucketCopy      `json:"buckets"`
	Plan          *PlanCounts       `json:"plan,omitempty"`
	Planned       int               `json:"planned"`
	Applied       []AppliedResource `json:"applied"`
	Started       []string          `json:"started,omitempty"`
	Endpoint      string            `json:"endpoint,omitempty"`
	Differences   []string          `json:"differences,omitempty"`
	Log           []string          `json:"log,omitempty"`

	// The fields below record the copy obligation. A record without CopyState
	// is from the earlier prototype, and no executor takes it.
	CopyState       string                `json:"copyState,omitempty"`
	ClaimNode       string                `json:"claimNode,omitempty"`
	ClaimEpoch      int64                 `json:"claimEpoch,omitempty"`
	LeaseExpiresAt  int64                 `json:"leaseExpiresAt,omitempty"`
	Principal       *Principal            `json:"principal,omitempty"`
	ApplyNode       string                `json:"applyNode,omitempty"`
	ApplyToken      string                `json:"applyToken,omitempty"`
	ApplyStarted    bool                  `json:"applyStarted,omitempty"`
	DeleteRequested bool                  `json:"deleteRequested,omitempty"`
	PlanStored      bool                  `json:"planStored,omitempty"`
	CopyResults     *generate.CopyResults `json:"copyResults,omitempty"`
	Role            *RoleBinding          `json:"role,omitempty"`
	// ApplyState and ApplyGen record the daemon apply of a job with a role.
	ApplyState string `json:"applyState,omitempty"`
	ApplyGen   int64  `json:"applyGen,omitempty"`
	// Intent and Checkpoint name the private apply objects. The apply claim
	// writes them in the same compare-and-swap as the effect ledger.
	Intent     *IntentPointer     `json:"intent,omitempty"`
	Checkpoint *CheckpointPointer `json:"checkpoint,omitempty"`
}

// maxLog bounds the tofu lines a record keeps.
const maxLog = 60

func (m *Migration) logLine(s string) {
	m.Log = append(m.Log, s)
	if len(m.Log) > maxLog {
		m.Log = m.Log[len(m.Log)-maxLog:]
	}
}

// setCopyProgress sets Progress from the share of each copy that is done.
func (m *Migration) setCopyProgress() {
	var parts []float64
	for _, v := range m.Volumes {
		f := 0.0
		if v.Status == StatusSucceeded {
			f = 1
		} else if v.BlocksTotal > 0 {
			f = 0.95 * float64(v.BlocksChecked) / float64(v.BlocksTotal)
		}
		parts = append(parts, f)
	}
	for _, b := range m.Buckets {
		f := 0.0
		if b.Status == StatusSucceeded {
			f = 1
		} else if b.ObjectsTotal > 0 {
			f = float64(b.ObjectsCopied) / float64(b.ObjectsTotal)
		}
		parts = append(parts, f)
	}
	if len(parts) == 0 {
		return
	}
	sum := 0.0
	for _, f := range parts {
		sum += f
	}
	m.Progress = int(60 * sum / float64(len(parts)))
}

// clone returns a copy that shares no slice or pointer with m.
func (m *Migration) clone() *Migration {
	c := *m
	c.Volumes = slices.Clone(m.Volumes)
	c.Buckets = slices.Clone(m.Buckets)
	c.Applied = slices.Clone(m.Applied)
	c.Started = slices.Clone(m.Started)
	c.Log = slices.Clone(m.Log)
	c.Differences = slices.Clone(m.Differences)
	if m.Plan != nil {
		p := *m.Plan
		c.Plan = &p
	}
	if m.Principal != nil {
		p := *m.Principal
		c.Principal = &p
	}
	if m.Role != nil {
		r := *m.Role
		c.Role = &r
	}
	if m.Intent != nil {
		i := *m.Intent
		c.Intent = &i
	}
	if m.Checkpoint != nil {
		p := *m.Checkpoint
		c.Checkpoint = &p
	}
	if m.CopyResults != nil {
		r := generate.CopyResults{RootAMI: maps.Clone(m.CopyResults.RootAMI), Volumes: maps.Clone(m.CopyResults.Volumes)}
		c.CopyResults = &r
	}
	return &c
}

// ErrNotFound means the account has no such job.
var ErrNotFound = errors.New("job not found")

// ErrExists means a record is there already.
var ErrExists = errors.New("job exists")

// ErrConflict means a record kept changing under a compare-and-swap write.
var ErrConflict = errors.New("job record changed too often")

// casAttempts bounds the retries of one compare-and-swap write.
const casAttempts = 20

// Store keeps the job records in the migration bucket, and the assessment
// maps and generated projects as objects in the platform bucket.
type Store struct {
	KV      jetstream.KeyValue
	Objects Objects
	Bucket  string
}

func admissionKey(accountID, id string) string  { return "admit." + accountID + "." + id }
func assessmentKey(accountID, id string) string { return "assess." + accountID + "." + id }
func statusKey(accountID, id string) string     { return "asum." + accountID + "." + id }
func migrationKey(accountID, id string) string  { return "mig." + accountID + "." + id }
func retryPermitKey(accountID, id string) string {
	return "mretry." + accountID + "." + id
}
func tokenKey(accountID, token string) string {
	h := sha256.Sum256([]byte(token))
	return "jobtoken." + accountID + "." + hex.EncodeToString(h[:16])
}

func (s *Store) put(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", key, err)
	}
	if _, err := s.KV.Put(ctx, key, raw); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	return nil
}

func (s *Store) get(ctx context.Context, key string, v any) error {
	e, err := s.KV.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	if err := json.Unmarshal(e.Value(), v); err != nil {
		return fmt.Errorf("%w %s: %w", errUndecodable, key, err)
	}
	return nil
}

// errUndecodable marks a stored record that is not valid JSON for its type.
var errUndecodable = errors.New("decode")

func list[T any](ctx context.Context, s *Store, prefix string) ([]T, error) {
	return listRecords[T](ctx, s, prefix, false)
}

// listRecords reads the records under prefix. With skip, a record that does
// not decode is logged by key and left out; otherwise it fails the list.
func listRecords[T any](ctx context.Context, s *Store, prefix string, skip bool) ([]T, error) {
	filter := prefix + ".*"
	if prefix == "mig" {
		filter = "mig.>"
	}
	lister, err := s.KV.ListKeysFiltered(ctx, filter)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list %s: %w", prefix, err)
	}
	defer func() { _ = lister.Stop() }()
	var out []T
	for key := range lister.Keys() {
		var v T
		if err := s.get(ctx, key, &v); err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if skip && errors.Is(err, errUndecodable) {
				slog.WarnContext(ctx, "migration record unreadable; skipped", "key", key)
				continue
			}
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Admission is the small part of an assessment that a start request reads.
// It does not grow with the discovered workload.
type Admission struct {
	AssessmentID string `json:"assessmentId"`
	ConnectionID string `json:"connectionId"`
	Status       string `json:"status"`
	Complete     bool   `json:"complete"`
	Blocked      bool   `json:"blocked"`
	RecordBytes  int64  `json:"recordBytes,omitempty"`
	ProjectBytes int64  `json:"projectBytes,omitempty"`
}

// PutAssessment writes the map pages, then the record, its admission record
// and its status record, so a reader never sees a part of a map.
func (s *Store) PutAssessment(ctx context.Context, a *Assessment) error {
	rec := *a
	if a.Map != nil {
		pages, err := s.putMap(ctx, a.AccountID, a.AssessmentID, a.Map)
		if err != nil {
			return err
		}
		rec.Map, rec.MapPages = nil, pages
	}
	if err := s.put(ctx, assessmentKey(a.AccountID, a.AssessmentID), &rec); err != nil {
		return err
	}
	adm := Admission{AssessmentID: a.AssessmentID, ConnectionID: a.ConnectionID, Status: a.Status,
		Complete: a.Map != nil && a.Summary != nil, Blocked: a.Summary != nil && a.Summary.Verdict == discover.VerdictBlocked}
	if a.Sizes != nil {
		adm.RecordBytes, adm.ProjectBytes = a.Sizes.RecordBytes, a.Sizes.ProjectBytes
	}
	st := statusOf(a)
	st.MapPages = rec.MapPages
	var err error
	for range 3 {
		if err = s.put(ctx, admissionKey(a.AccountID, a.AssessmentID), adm); err == nil {
			if err = s.put(ctx, statusKey(a.AccountID, a.AssessmentID), st); err == nil {
				return nil
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("the assessment %s is stored, but its admission or status record is not: %w", a.AssessmentID, err)
}

// GetAdmission reads the admission record of an assessment. An assessment
// stored before admission records existed has none, and ErrNotFound says so.
func (s *Store) GetAdmission(ctx context.Context, accountID, id string) (*Admission, error) {
	var adm Admission
	if err := s.get(ctx, admissionKey(accountID, id), &adm); err != nil {
		return nil, err
	}
	return &adm, nil
}

// indexChunk is the number of job IDs one index record holds. An account's
// jobs are listed newest first from chunks, so a page reads few records.
const indexChunk = 100

type indexHead struct {
	Last int `json:"last"`
}

type indexIDs struct {
	IDs []string `json:"ids"`
}

func indexHeadKey(kind, accountID string) string { return "jobidx." + kind + "." + accountID }
func indexChunkKey(kind, accountID string, n int) string {
	return indexHeadKey(kind, accountID) + "." + strconv.Itoa(n)
}

// getRev reads a record and its revision. A missing record has revision 0.
func (s *Store) getRev(ctx context.Context, key string, v any) (uint64, error) {
	e, err := s.KV.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", key, err)
	}
	if err := json.Unmarshal(e.Value(), v); err != nil {
		return 0, fmt.Errorf("decode %s: %w", key, err)
	}
	return e.Revision(), nil
}

// putRev writes a record if it is still at revision rev; 0 means absent.
func (s *Store) putRev(ctx context.Context, key string, v any, rev uint64) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", key, err)
	}
	if rev == 0 {
		_, err = s.KV.Create(ctx, key, raw)
	} else {
		_, err = s.KV.Update(ctx, key, raw, rev)
	}
	return err
}

// addToIndex appends a new job ID to the account's last index chunk, and
// starts a new chunk when that one is full.
func (s *Store) addToIndex(ctx context.Context, kind, accountID, id string) error {
	for range casAttempts {
		var head indexHead
		headRev, err := s.getRev(ctx, indexHeadKey(kind, accountID), &head)
		if err != nil {
			return err
		}
		key := indexChunkKey(kind, accountID, head.Last)
		var chunk indexIDs
		rev, err := s.getRev(ctx, key, &chunk)
		if err != nil {
			return err
		}
		if slices.Contains(chunk.IDs, id) {
			return nil
		}
		if len(chunk.IDs) >= indexChunk {
			key = indexHeadKey(kind, accountID)
			err = s.putRev(ctx, key, indexHead{Last: head.Last + 1}, headRev)
		} else {
			chunk.IDs = append(chunk.IDs, id)
			if err = s.putRev(ctx, key, chunk, rev); err == nil {
				return nil
			}
		}
		if err != nil && !isRevisionConflict(err) {
			return fmt.Errorf("write %s: %w", key, err)
		}
	}
	return fmt.Errorf("index %s: %w", id, ErrConflict)
}

// page reads at most limit records of kind, newest first, through the index.
// The token is "<chunk>.<position>" of the next ID to read, so a page reads
// at most limit records and limit/indexChunk+2 index chunks. A missing
// record counts against limit, so missing records cannot extend a page.
func page[T any](ctx context.Context, s *Store, kind, prefix, accountID, token string, limit int) ([]T, string, error) {
	var head indexHead
	if _, err := s.getRev(ctx, indexHeadKey(kind, accountID), &head); err != nil {
		return nil, "", err
	}
	n, pos := head.Last, -1
	if token != "" {
		if _, err := fmt.Sscanf(token, "%d.%d", &n, &pos); err != nil || n < 0 || pos < -1 || n > head.Last {
			return nil, "", refused("NextToken is not valid")
		}
	}
	var out []T
	tried := 0
	full := func() bool { return tried >= limit }
	for n >= 0 && !full() {
		var chunk indexIDs
		if _, err := s.getRev(ctx, indexChunkKey(kind, accountID, n), &chunk); err != nil {
			return nil, "", err
		}
		if pos < 0 || pos > len(chunk.IDs) {
			pos = len(chunk.IDs)
		}
		for pos > 0 && !full() {
			pos--
			tried++
			var v T
			if err := s.get(ctx, prefix+"."+accountID+"."+chunk.IDs[pos], &v); err != nil {
				if errors.Is(err, ErrNotFound) {
					continue
				}
				return nil, "", err
			}
			out = append(out, v)
		}
		if pos == 0 {
			n, pos = n-1, -1
		}
	}
	if n < 0 {
		return out, "", nil
	}
	return out, fmt.Sprintf("%d.%d", n, pos), nil
}

// PageAssessments reads one page of the account's status records, newest first.
func (s *Store) PageAssessments(ctx context.Context, accountID, token string, limit int) ([]AssessmentStatus, string, error) {
	return page[AssessmentStatus](ctx, s, "assess", "asum", accountID, token, limit)
}

// PageMigrations reads one page of the account's status records, newest first.
func (s *Store) PageMigrations(ctx context.Context, accountID, token string, limit int) ([]MigrationStatus, string, error) {
	return page[MigrationStatus](ctx, s, "mig", "msum", accountID, token, limit)
}

// GetMigrations reads the status records of the named migrations.
func (s *Store) GetMigrations(ctx context.Context, accountID string, ids []string) ([]MigrationStatus, error) {
	out := make([]MigrationStatus, 0, len(ids))
	for _, id := range ids {
		st, err := s.GetMigrationStatus(ctx, accountID, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	return out, nil
}

// CreateAssessment lists a new assessment and writes its first version.
func (s *Store) CreateAssessment(ctx context.Context, a *Assessment) error {
	if err := s.addToIndex(ctx, "assess", a.AccountID, a.AssessmentID); err != nil {
		return err
	}
	return s.PutAssessment(ctx, a)
}

// GetAssessmentStatus reads the status record of an assessment.
func (s *Store) GetAssessmentStatus(ctx context.Context, accountID, id string) (*AssessmentStatus, error) {
	var st AssessmentStatus
	if err := s.get(ctx, statusKey(accountID, id), &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// GetAssessment reads one record and every page of its map. Only the
// background jobs read the whole map.
func (s *Store) GetAssessment(ctx context.Context, accountID, id string) (*Assessment, error) {
	var a Assessment
	if err := s.get(ctx, assessmentKey(accountID, id), &a); err != nil {
		return nil, err
	}
	if a.MapPages > 0 {
		m, err := s.getMap(ctx, accountID, id, a.MapPages)
		if err != nil {
			return nil, err
		}
		a.Map = m
	}
	return &a, nil
}

// ListAssessments reads every record of the account.
func (s *Store) ListAssessments(ctx context.Context, accountID string) ([]Assessment, error) {
	return list[Assessment](ctx, s, "assess."+accountID)
}

// PutMigration writes the record.
func (s *Store) PutMigration(ctx context.Context, m *Migration) error {
	boundText(m)
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode migration: %w", err)
	}
	rev, err := s.KV.Put(ctx, migrationKey(m.AccountID, m.MigrationID), raw)
	if err != nil {
		return fmt.Errorf("write migration: %w", err)
	}
	s.writeStatus(ctx, m, rev)
	return nil
}

// CreateMigration writes the first version of a record. It fails with
// ErrExists when the record is there already.
func (s *Store) CreateMigration(ctx context.Context, m *Migration) error {
	boundText(m)
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode migration: %w", err)
	}
	if err := s.addToIndex(ctx, "mig", m.AccountID, m.MigrationID); err != nil {
		return err
	}
	rev, err := s.KV.Create(ctx, migrationKey(m.AccountID, m.MigrationID), raw)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return ErrExists
		}
		return fmt.Errorf("create migration: %w", err)
	}
	s.writeStatus(ctx, m, rev)
	return nil
}

// UpdateMigration changes a record by compare-and-swap on its revision. fn
// sees the newest record. If fn returns an error, nothing is written and the
// error comes back. A lost race reads the record again and calls fn again.
func (s *Store) UpdateMigration(ctx context.Context, accountID, id string, fn func(*Migration) error) (*Migration, error) {
	m, _, err := s.updateMigration(ctx, accountID, id, fn, true)
	return m, err
}

// updateRevised is UpdateMigration that also returns the revision it wrote.
func (s *Store) updateRevised(ctx context.Context, accountID, id string, fn func(*Migration) error) (*Migration, uint64, error) {
	return s.updateMigration(ctx, accountID, id, fn, true)
}

// updateRecord is UpdateMigration with no status write. A writer that holds
// no admission uses it, so a drain that sees the record sees its last write.
// It refuses a record with a field this build does not know, and keeps it.
func (s *Store) updateRecord(ctx context.Context, accountID, id string, fn func(*Migration) error) (*Migration, error) {
	m, _, err := s.updateMigration(ctx, accountID, id, fn, false)
	return m, err
}

func (s *Store) updateMigration(ctx context.Context, accountID, id string, fn func(*Migration) error, status bool) (*Migration, uint64, error) {
	key := migrationKey(accountID, id)
	for range casAttempts {
		e, err := s.KV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, 0, ErrNotFound
		}
		if err != nil {
			return nil, 0, fmt.Errorf("read %s: %w", key, err)
		}
		var m Migration
		if status {
			err = json.Unmarshal(e.Value(), &m)
		} else if err = strict(e.Value(), &m); err != nil {
			err = fmt.Errorf("%w: %w", ErrRecordShape, err)
		}
		if err != nil {
			return nil, 0, fmt.Errorf("decode %s: %w", key, err)
		}
		if err := fn(&m); err != nil {
			return nil, 0, err
		}
		boundText(&m)
		raw, err := json.Marshal(&m)
		if err != nil {
			return nil, 0, fmt.Errorf("encode %s: %w", key, err)
		}
		rev, err := s.KV.Update(ctx, key, raw, e.Revision())
		if err != nil {
			if isRevisionConflict(err) {
				continue
			}
			return nil, 0, fmt.Errorf("write %s: %w", key, err)
		}
		if status {
			s.writeStatus(ctx, &m, rev)
		}
		return &m, rev, nil
	}
	return nil, 0, fmt.Errorf("write %s: %w", key, ErrConflict)
}

// isRevisionConflict reports a compare-and-swap that lost to another writer.
func isRevisionConflict(err error) bool {
	if errors.Is(err, jetstream.ErrKeyExists) {
		return true
	}
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
}

// ListAllMigrations reads every migration record of every account.
// A record that does not decode is skipped, so it does not stop the cleanup
// of other accounts.
func (s *Store) ListAllMigrations(ctx context.Context) ([]Migration, error) {
	return listRecords[Migration](ctx, s, "mig", true)
}

// RevisedMigration is a migration record and its KV revision.
type RevisedMigration struct {
	Migration

	Revision uint64
}

// ListAllMigrationRevisions reads every migration record and its revision.
func (s *Store) ListAllMigrationRevisions(ctx context.Context) ([]RevisedMigration, error) {
	lister, err := s.KV.ListKeysFiltered(ctx, "mig.>")
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	defer func() { _ = lister.Stop() }()
	var out []RevisedMigration
	for key := range lister.Keys() {
		var m Migration
		rev, err := s.getRev(ctx, key, &m)
		if err != nil {
			return nil, err
		}
		if rev != 0 {
			out = append(out, RevisedMigration{Migration: m, Revision: rev})
		}
	}
	return out, nil
}

// WatchMigrations reports a change to any migration record.
func (s *Store) WatchMigrations(ctx context.Context) (jetstream.KeyWatcher, error) {
	return s.KV.Watch(ctx, "mig.>", jetstream.UpdatesOnly())
}

// WatchRetryPermits reports each change of a retry permit.
func (s *Store) WatchRetryPermits(ctx context.Context) (jetstream.KeyWatcher, error) {
	return s.KV.Watch(ctx, "mretry.>", jetstream.UpdatesOnly())
}

// WatchMigration reports the record of one migration, then each change.
func (s *Store) WatchMigration(ctx context.Context, accountID, id string) (jetstream.KeyWatcher, error) {
	return s.KV.Watch(ctx, migrationKey(accountID, id))
}

// GetMigration reads one record.
func (s *Store) GetMigration(ctx context.Context, accountID, id string) (*Migration, error) {
	var m Migration
	if err := s.get(ctx, migrationKey(accountID, id), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListMigrations reads every record of the account.
func (s *Store) ListMigrations(ctx context.Context, accountID string) ([]Migration, error) {
	return list[Migration](ctx, s, "mig."+accountID)
}

// ClaimToken binds a client token to a job ID, or returns the bound ID.
func (s *Store) ClaimToken(ctx context.Context, accountID, token, id string) (string, error) {
	key := tokenKey(accountID, token)
	if _, err := s.KV.Create(ctx, key, []byte(id)); err == nil {
		return id, nil
	} else if !errors.Is(err, jetstream.ErrKeyExists) {
		return "", fmt.Errorf("claim client token: %w", err)
	}
	t, err := s.readToken(ctx, accountID, token)
	return t.ID, err
}

// RoleBinding is the passed role that a migration acts as. It holds no
// credential: each issuance resolves the role again and matches its ID.
type RoleBinding struct {
	RoleARN     string `json:"roleArn"`
	RoleID      string `json:"roleId"`
	SessionName string `json:"sessionName"`
}

// StartBinding is an accepted start. Its client token binds the exact
// assessment and role to the job ID, so its size does not grow with the job.
type StartBinding struct {
	AccountID    string      `json:"accountId"`
	AssessmentID string      `json:"assessmentId"`
	MigrationID  string      `json:"migrationId"`
	Role         RoleBinding `json:"role"`
}

const (
	maxRoleARNBytes = 2048
	maxJobIDBytes   = 64
	// maxStartBindingBytes bounds the encoded value of a start binding.
	maxStartBindingBytes = 4096
)

// roleSessionName names only the job, so the session name of its role stays
// the same over copy, apply and retry.
func roleSessionName(migrationID string) string { return "spinifex-" + migrationID }

func (r *RoleBinding) check(accountID, migrationID string) error {
	name, ok := strings.CutPrefix(r.RoleARN, "arn:aws:iam::"+accountID+":role/")
	if !ok || len(r.RoleARN) > maxRoleARNBytes || !validRoleName(name) || !validRoleID(r.RoleID) ||
		r.SessionName != roleSessionName(migrationID) {
		return fmt.Errorf("%w: role of migration %s", ErrRecordShape, migrationID)
	}
	return nil
}

func (b *StartBinding) check(accountID string) error {
	if b.AccountID != accountID || len(b.AssessmentID) > maxJobIDBytes || len(b.MigrationID) > maxJobIDBytes ||
		!validJobID("asmt", b.AssessmentID) || !validJobID("mig", b.MigrationID) {
		return fmt.Errorf("%w: start binding of account %s", ErrRecordShape, accountID)
	}
	return b.Role.check(accountID, b.MigrationID)
}

// validRoleName accepts an IAM role path and name.
func validRoleName(s string) bool {
	if s == "" || strings.HasSuffix(s, "/") {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("+=,.@_-/", c) {
			return false
		}
	}
	return true
}

// validRoleID accepts the immutable ID that IAM gives a role.
func validRoleID(s string) bool {
	rest, ok := strings.CutPrefix(s, "AROA")
	if !ok || len(rest) != 17 {
		return false
	}
	for _, c := range rest {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// boundToken is what a client token binds: a bare job ID, or an accepted
// start binding and its job ID.
type boundToken struct {
	ID    string
	Start *StartBinding
}

// decodeToken reads a token value. A bare value is a job ID; an object must
// be a valid start binding of the account.
func decodeToken(accountID string, raw []byte) (boundToken, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return boundToken{ID: string(raw)}, nil
	}
	var b StartBinding
	if len(raw) > maxStartBindingBytes || strict(raw, &b) != nil || b.check(accountID) != nil {
		return boundToken{}, fmt.Errorf("%w: client token of account %s", ErrRecordShape, accountID)
	}
	return boundToken{ID: b.MigrationID, Start: &b}, nil
}

// Retry permit states. Only the daemon writes ready, and only a retry request
// writes requested.
const (
	PermitIdle      = "idle"
	PermitReady     = "ready"
	PermitRequested = "requested"
)

// maxRetryPermitBytes bounds the encoded value of a retry permit.
const maxRetryPermitBytes = 4096

// RetryPermit is the fixed-size retry state of a job with a role. A retry
// request reads and writes only it, never the job record.
type RetryPermit struct {
	AccountID   string      `json:"accountId"`
	MigrationID string      `json:"migrationId"`
	Role        RoleBinding `json:"role"`
	// Gen is the apply generation that the permit is for. It never decreases.
	Gen   int64  `json:"gen"`
	State string `json:"state"`
	// FailedEpoch is the claim epoch of the failed apply that made the permit ready.
	FailedEpoch int64 `json:"failedEpoch,omitempty"`
}

func (p *RetryPermit) check(accountID, id string) error {
	bad := fmt.Errorf("%w: retry permit of migration %s", ErrRecordShape, id)
	if p.AccountID != accountID || p.MigrationID != id || len(id) > maxJobIDBytes || !validJobID("mig", id) || p.Gen < 1 {
		return bad
	}
	switch p.State {
	case PermitIdle:
		if p.FailedEpoch != 0 {
			return bad
		}
	case PermitReady, PermitRequested:
		if p.FailedEpoch <= 0 {
			return bad
		}
	default:
		return bad
	}
	return p.Role.check(accountID, id)
}

// decodePermit reads the permit value of key mretry.<accountID>.<id> strictly.
func decodePermit(accountID, id string, raw []byte) (*RetryPermit, error) {
	var p RetryPermit
	if len(raw) > maxRetryPermitBytes || strict(raw, &p) != nil {
		return nil, fmt.Errorf("%w: retry permit of migration %s", ErrRecordShape, id)
	}
	if err := p.check(accountID, id); err != nil {
		return nil, err
	}
	return &p, nil
}

func encodePermit(p *RetryPermit) ([]byte, error) {
	if err := p.check(p.AccountID, p.MigrationID); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encode retry permit: %w", err)
	}
	if len(raw) > maxRetryPermitBytes {
		return nil, fmt.Errorf("%w: retry permit of %d bytes", ErrRecordShape, len(raw))
	}
	return raw, nil
}

// getPermit reads a retry permit and its revision, or ErrNotFound.
func (s *Store) getPermit(ctx context.Context, accountID, id string) (*RetryPermit, uint64, error) {
	e, err := s.KV.Get(ctx, retryPermitKey(accountID, id))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read retry permit: %w", err)
	}
	p, err := decodePermit(accountID, id, e.Value())
	if err != nil {
		return nil, 0, err
	}
	return p, e.Revision(), nil
}

// createPermit writes the first permit of a job. A permit that is there
// already is left as it is.
func (s *Store) createPermit(ctx context.Context, p *RetryPermit) error {
	raw, err := encodePermit(p)
	if err != nil {
		return err
	}
	if _, err := s.KV.Create(ctx, retryPermitKey(p.AccountID, p.MigrationID), raw); err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("create retry permit: %w", err)
	}
	return nil
}

// updatePermit writes p if the permit is still at revision rev.
func (s *Store) updatePermit(ctx context.Context, p *RetryPermit, rev uint64) error {
	raw, err := encodePermit(p)
	if err != nil {
		return err
	}
	_, err = s.KV.Update(ctx, retryPermitKey(p.AccountID, p.MigrationID), raw, rev)
	return err
}

// readToken reads what a client token binds, or ErrNotFound.
func (s *Store) readToken(ctx context.Context, accountID, token string) (boundToken, error) {
	e, err := s.KV.Get(ctx, tokenKey(accountID, token))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return boundToken{}, ErrNotFound
	}
	if err != nil {
		return boundToken{}, fmt.Errorf("read client token: %w", err)
	}
	return decodeToken(accountID, e.Value())
}

// bindStart stores b under its client token unless the token is bound
// already. It returns what the token binds after the write.
func (s *Store) bindStart(ctx context.Context, token string, b StartBinding) (boundToken, error) {
	if err := b.check(b.AccountID); err != nil {
		return boundToken{}, err
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return boundToken{}, fmt.Errorf("encode start binding: %w", err)
	}
	if len(raw) > maxStartBindingBytes {
		return boundToken{}, fmt.Errorf("%w: start binding of %d bytes", ErrRecordShape, len(raw))
	}
	if _, err := s.KV.Create(ctx, tokenKey(b.AccountID, token), raw); err == nil {
		return boundToken{ID: b.MigrationID, Start: &b}, nil
	} else if !errors.Is(err, jetstream.ErrKeyExists) {
		return boundToken{}, fmt.Errorf("bind client token: %w", err)
	}
	return s.readToken(ctx, b.AccountID, token)
}
