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
	Endpoint      string            `json:"endpoint,omitempty"`
	Differences   []string          `json:"differences,omitempty"`
	Log           []string          `json:"log,omitempty"`
}

// maxLog bounds the tofu lines a record keeps.
const maxLog = 60

func (m *Migration) logLine(s string) {
	m.Log = append(m.Log, s)
	if len(m.Log) > maxLog {
		m.Log = m.Log[len(m.Log)-maxLog:]
	}
}

// ErrNotFound means the account has no such job.
var ErrNotFound = errors.New("job not found")

// Store keeps the job records and generated projects in the migration bucket.
type Store struct {
	KV jetstream.KeyValue
}

func assessmentKey(accountID, id string) string { return "assess." + accountID + "." + id }
func migrationKey(accountID, id string) string  { return "mig." + accountID + "." + id }
func projectKey(accountID, id string) string    { return "proj." + accountID + "." + id }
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
		return fmt.Errorf("decode %s: %w", key, err)
	}
	return nil
}

func list[T any](ctx context.Context, s *Store, prefix string) ([]T, error) {
	lister, err := s.KV.ListKeysFiltered(ctx, prefix+".*")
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
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// PutAssessment writes the record.
func (s *Store) PutAssessment(ctx context.Context, a *Assessment) error {
	return s.put(ctx, assessmentKey(a.AccountID, a.AssessmentID), a)
}

// GetAssessment reads one record.
func (s *Store) GetAssessment(ctx context.Context, accountID, id string) (*Assessment, error) {
	var a Assessment
	if err := s.get(ctx, assessmentKey(accountID, id), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// ListAssessments reads every record of the account.
func (s *Store) ListAssessments(ctx context.Context, accountID string) ([]Assessment, error) {
	return list[Assessment](ctx, s, "assess."+accountID)
}

// PutMigration writes the record.
func (s *Store) PutMigration(ctx context.Context, m *Migration) error {
	return s.put(ctx, migrationKey(m.AccountID, m.MigrationID), m)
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

// PutProject stores the generated files.
func (s *Store) PutProject(ctx context.Context, accountID, migrationID string, files map[string][]byte) error {
	return s.put(ctx, projectKey(accountID, migrationID), files)
}

// GetProject reads the generated files.
func (s *Store) GetProject(ctx context.Context, accountID, migrationID string) (map[string][]byte, error) {
	files := map[string][]byte{}
	if err := s.get(ctx, projectKey(accountID, migrationID), &files); err != nil {
		return nil, err
	}
	return files, nil
}

// ClaimToken binds a client token to a job ID, or returns the bound ID.
func (s *Store) ClaimToken(ctx context.Context, accountID, token, id string) (string, error) {
	key := tokenKey(accountID, token)
	if _, err := s.KV.Create(ctx, key, []byte(id)); err == nil {
		return id, nil
	} else if !errors.Is(err, jetstream.ErrKeyExists) {
		return "", fmt.Errorf("claim client token: %w", err)
	}
	e, err := s.KV.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read client token: %w", err)
	}
	return string(e.Value()), nil
}
