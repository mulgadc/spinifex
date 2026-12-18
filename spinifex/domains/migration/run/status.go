package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
)

// MigrationStatus is the part of a migration record that a poll reads. Its
// size does not grow with the workload.
type MigrationStatus struct {
	MigrationID   string      `json:"migrationId"`
	AccountID     string      `json:"accountId"`
	AssessmentID  string      `json:"assessmentId"`
	ConnectionID  string      `json:"connectionId"`
	Status        string      `json:"status"`
	Phase         string      `json:"phase"`
	Progress      int         `json:"progress"`
	StatusMessage string      `json:"statusMessage"`
	CreatedAt     int64       `json:"createdAt"`
	FinishedAt    int64       `json:"finishedAt,omitempty"`
	Plan          *PlanCounts `json:"plan,omitempty"`
	Planned       int         `json:"planned"`
	Endpoint      string      `json:"endpoint,omitempty"`
	CopyState     string      `json:"copyState,omitempty"`
	ApplyNode     string      `json:"applyNode,omitempty"`

	VolumeCount      int            `json:"volumeCount"`
	BucketCount      int            `json:"bucketCount"`
	AppliedCount     int            `json:"appliedCount"`
	DifferenceCount  int            `json:"differenceCount"`
	AppliedKinds     map[string]int `json:"appliedKinds,omitempty"`
	VolumesSucceeded int            `json:"volumesSucceeded"`
	VolumesFailed    int            `json:"volumesFailed"`
	BucketsSucceeded int            `json:"bucketsSucceeded"`
	BucketsFailed    int            `json:"bucketsFailed"`

	// Revision is the revision of the migration record that this status shows.
	Revision uint64 `json:"revision"`
	// ResultsRevision and ResultsPages name the newest results snapshot.
	ResultsRevision uint64 `json:"resultsRevision,omitempty"`
	ResultsPages    int    `json:"resultsPages,omitempty"`
	// PrevRevision and PrevPages name the snapshot before it, which a read in progress can still use.
	PrevRevision uint64 `json:"prevRevision,omitempty"`
	PrevPages    int    `json:"prevPages,omitempty"`
}

func migrationStatusKey(accountID, id string) string { return "msum." + accountID + "." + id }

// statusOfMigration computes the status of record m at revision rev.
func statusOfMigration(m *Migration, rev uint64) MigrationStatus {
	st := MigrationStatus{MigrationID: m.MigrationID, AccountID: m.AccountID, AssessmentID: m.AssessmentID,
		ConnectionID: m.ConnectionID, Status: m.Status, Phase: m.Phase, Progress: m.Progress,
		StatusMessage: cutText(m.StatusMessage), CreatedAt: m.CreatedAt, FinishedAt: m.FinishedAt, Planned: m.Planned,
		Endpoint: cutText(m.Endpoint), CopyState: m.CopyState, ApplyNode: m.ApplyNode,
		VolumeCount: len(m.Volumes), BucketCount: len(m.Buckets), AppliedCount: len(m.Applied),
		DifferenceCount: len(m.Differences), Revision: rev}
	if m.Plan != nil {
		p := *m.Plan
		st.Plan = &p
	}
	for _, v := range m.Volumes {
		switch v.Status {
		case StatusSucceeded:
			st.VolumesSucceeded++
		case StatusFailed:
			st.VolumesFailed++
		}
	}
	for _, b := range m.Buckets {
		switch b.Status {
		case StatusSucceeded:
			st.BucketsSucceeded++
		case StatusFailed:
			st.BucketsFailed++
		}
	}
	for _, a := range m.Applied {
		if st.AppliedKinds == nil {
			st.AppliedKinds = map[string]int{}
		}
		st.AppliedKinds[a.Kind]++
	}
	return st
}

// changeStatus applies fn to the status record by compare-and-swap. fn
// returns false to leave the record as it is. It returns the stored status.
func (s *Store) changeStatus(ctx context.Context, accountID, id string, fn func(cur *MigrationStatus, exists bool) bool) (*MigrationStatus, error) {
	key := migrationStatusKey(accountID, id)
	for range casAttempts {
		var cur MigrationStatus
		rev, err := s.getRev(ctx, key, &cur)
		if err != nil {
			return nil, err
		}
		if !fn(&cur, rev != 0) {
			return &cur, nil
		}
		if err := s.putRev(ctx, key, &cur, rev); err != nil {
			if isRevisionConflict(err) {
				continue
			}
			return nil, fmt.Errorf("write %s: %w", key, err)
		}
		return &cur, nil
	}
	return nil, fmt.Errorf("write %s: %w", key, ErrConflict)
}

// syncStatus writes the status of record m at revision rev, unless the
// stored status shows that revision or a newer one. It returns the stored status.
func (s *Store) syncStatus(ctx context.Context, m *Migration, rev uint64) (*MigrationStatus, error) {
	next := statusOfMigration(m, rev)
	return s.changeStatus(ctx, m.AccountID, m.MigrationID, func(cur *MigrationStatus, exists bool) bool {
		if exists && cur.Revision >= rev {
			return false
		}
		next.ResultsRevision, next.ResultsPages = cur.ResultsRevision, cur.ResultsPages
		next.PrevRevision, next.PrevPages = cur.PrevRevision, cur.PrevPages
		*cur = next
		return true
	})
}

// writeStatus follows a record write. A failed status write does not fail
// the record write; the apply watcher writes the status again.
func (s *Store) writeStatus(ctx context.Context, m *Migration, rev uint64) {
	if _, err := s.syncStatus(ctx, m, rev); err != nil {
		slog.WarnContext(ctx, "store migration status", "migrationId", m.MigrationID, "err", err)
	}
}

// GetMigrationStatus reads the status record of a migration.
func (s *Store) GetMigrationStatus(ctx context.Context, accountID, id string) (*MigrationStatus, error) {
	var st MigrationStatus
	if err := s.get(ctx, migrationStatusKey(accountID, id), &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// ResultsPage is one page of a results snapshot. Page 0 also holds the log.
type ResultsPage struct {
	Pages       int               `json:"pages"`
	Revision    uint64            `json:"revision"`
	Volumes     []VolumeCopy      `json:"volumes,omitempty"`
	Buckets     []BucketCopy      `json:"buckets,omitempty"`
	Applied     []AppliedResource `json:"applied,omitempty"`
	Differences []string          `json:"differences,omitempty"`
	Log         []string          `json:"log,omitempty"`
	// Next is the token of the next page; empty on the last page.
	Next string `json:"-"`
}

type rawResultsPage struct {
	Pages       int               `json:"pages"`
	Revision    uint64            `json:"revision"`
	Volumes     []json.RawMessage `json:"volumes,omitempty"`
	Buckets     []json.RawMessage `json:"buckets,omitempty"`
	Applied     []json.RawMessage `json:"applied,omitempty"`
	Differences []json.RawMessage `json:"differences,omitempty"`
	Log         []string          `json:"log,omitempty"`
}

func resultsPageKey(accountID, id string, rev uint64, n int) string {
	return "migration/" + accountID + "/migrations/" + id + "/results/" + strconv.FormatUint(rev, 10) + "/" + strconv.Itoa(n) + ".json"
}

// splitResults encodes the lists of record m as pages of at most maxMapPage bytes.
func splitResults(m *Migration, rev uint64) ([][]byte, error) {
	logRaw, err := json.Marshal(m.Log)
	if err != nil {
		return nil, fmt.Errorf("encode the log: %w", err)
	}
	var pages []*rawResultsPage
	cur := &rawResultsPage{Log: m.Log}
	size := mapPageOverhead + len(logRaw)
	add := func(v any, list func(*rawResultsPage) *[]json.RawMessage) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("encode a result: %w", err)
		}
		if len(raw) > maxMapEntry {
			return fmt.Errorf("a result is %d KiB, above the limit of %d KiB", len(raw)>>10, maxMapEntry>>10)
		}
		if size+len(raw)+1 > maxMapPage {
			pages, cur, size = append(pages, cur), &rawResultsPage{}, mapPageOverhead
		}
		*list(cur) = append(*list(cur), raw)
		size += len(raw) + 1
		return nil
	}
	for _, v := range m.Volumes {
		if err := add(v, func(p *rawResultsPage) *[]json.RawMessage { return &p.Volumes }); err != nil {
			return nil, err
		}
	}
	for _, b := range m.Buckets {
		if err := add(b, func(p *rawResultsPage) *[]json.RawMessage { return &p.Buckets }); err != nil {
			return nil, err
		}
	}
	for _, a := range m.Applied {
		if err := add(a, func(p *rawResultsPage) *[]json.RawMessage { return &p.Applied }); err != nil {
			return nil, err
		}
	}
	for _, d := range m.Differences {
		if err := add(d, func(p *rawResultsPage) *[]json.RawMessage { return &p.Differences }); err != nil {
			return nil, err
		}
	}
	pages = append(pages, cur)
	out := make([][]byte, 0, len(pages))
	for _, p := range pages {
		p.Pages, p.Revision = len(pages), rev
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("encode a results page: %w", err)
		}
		out = append(out, raw)
	}
	return out, nil
}

// PutResults writes the results snapshot of record m at revision rev, then
// names it in the status record, then deletes the snapshot before the previous one.
func (s *Store) PutResults(ctx context.Context, m *Migration, rev uint64) error {
	pages, err := splitResults(m, rev)
	if err != nil {
		return err
	}
	for n, p := range pages {
		if err := s.putObject(ctx, resultsPageKey(m.AccountID, m.MigrationID, rev, n), p); err != nil {
			return err
		}
	}
	var drop uint64
	var dropPages int
	_, err = s.changeStatus(ctx, m.AccountID, m.MigrationID, func(cur *MigrationStatus, exists bool) bool {
		drop, dropPages = 0, 0
		if !exists || cur.ResultsRevision >= rev {
			return false
		}
		drop, dropPages = cur.PrevRevision, cur.PrevPages
		cur.PrevRevision, cur.PrevPages = cur.ResultsRevision, cur.ResultsPages
		cur.ResultsRevision, cur.ResultsPages = rev, len(pages)
		return true
	})
	if err != nil {
		return err
	}
	for n := range dropPages {
		key := resultsPageKey(m.AccountID, m.MigrationID, drop, n)
		if _, err := s.Objects.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)}); err != nil {
			slog.WarnContext(ctx, "delete an old results page", "key", key, "err", err)
		}
	}
	return nil
}

// GetResultsPage reads one page of the newest results snapshot, or the page
// that token names. A token names its snapshot, so the pages of one read
// come from one snapshot.
func (s *Store) GetResultsPage(ctx context.Context, accountID, id, token string) (*ResultsPage, error) {
	st, err := s.GetMigrationStatus(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	rev, n, pages := st.ResultsRevision, 0, st.ResultsPages
	if token != "" {
		r, p, ok := strings.Cut(token, ".")
		rv, err1 := strconv.ParseUint(r, 10, 64)
		pn, err2 := strconv.Atoi(p)
		if !ok || err1 != nil || err2 != nil || rv == 0 || pn < 0 {
			return nil, refused("NextToken is not valid")
		}
		switch rv {
		case st.ResultsRevision:
		case st.PrevRevision:
			pages = st.PrevPages
		default:
			return nil, refused("the results changed during the read; read the results again")
		}
		if pn >= pages {
			return nil, refused("NextToken is past the last page of the results")
		}
		rev, n = rv, pn
	}
	if rev == 0 {
		return &ResultsPage{}, nil
	}
	raw, err := s.getObject(ctx, resultsPageKey(accountID, id, rev, n))
	if errors.Is(err, ErrNotFound) {
		return nil, refused("the results changed during the read; read the results again")
	}
	if err != nil {
		return nil, err
	}
	var p ResultsPage
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode results page %d of %s: %w", n, id, err)
	}
	if n+1 < p.Pages {
		p.Next = strconv.FormatUint(rev, 10) + "." + strconv.Itoa(n+1)
	}
	return &p, nil
}

// resultsEvery is the shortest time between two snapshots of one migration
// that is not final.
const resultsEvery = 10 * time.Second

// resultsWriter writes the results snapshots of the migrations that this
// gateway or daemon applies, at most once every interval for each migration.
type resultsWriter struct {
	store    *Store
	admit    func(ctx context.Context, accountID, action string) (accounttermination.Release, error)
	now      func() time.Time
	interval time.Duration
	ctx      context.Context

	mu   sync.Mutex
	jobs map[string]*resultsJob
}

type resultsJob struct {
	m        Migration
	rev      uint64
	dirty    bool
	running  bool
	timer    bool
	last     time.Time
	finalRev uint64
}

func isFinal(status string) bool { return status == StatusSucceeded || status == StatusFailed }

// note records a new revision of m. It writes a snapshot now when the
// migration is final or the interval passed, and else after the interval.
func (w *resultsWriter) note(m *Migration, rev uint64) {
	key := m.AccountID + "/" + m.MigrationID
	w.mu.Lock()
	defer w.mu.Unlock()
	j := w.jobs[key]
	if j == nil {
		j = &resultsJob{}
		w.jobs[key] = j
	}
	if rev <= j.rev {
		return
	}
	j.m, j.rev, j.dirty = *m.clone(), rev, true
	w.kick(key, j)
}

// kick starts a write of job j when one may run now, or arms one timer for later. w.mu is held.
func (w *resultsWriter) kick(key string, j *resultsJob) {
	if j.running || !j.dirty {
		return
	}
	wait := w.interval - w.now().Sub(j.last)
	if !isFinal(j.m.Status) && !j.last.IsZero() && wait > 0 {
		if !j.timer {
			j.timer = true
			time.AfterFunc(wait, func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				j.timer = false
				w.kick(key, j)
				w.settle(key, j)
			})
		}
		return
	}
	m, rev := j.m, j.rev
	j.running, j.dirty, j.last = true, false, w.now()
	go w.write(key, j, &m, rev)
}

func (w *resultsWriter) write(key string, j *resultsJob, m *Migration, rev uint64) {
	var release accounttermination.Release
	err := fmt.Errorf("%w: no admission gate", accounttermination.ErrUnknown)
	if w.admit != nil {
		release, err = w.admit(w.ctx, m.AccountID, "write-results")
	}
	if err == nil {
		err = w.store.PutResults(w.ctx, m, rev)
		release()
	}
	if err != nil {
		slog.WarnContext(w.ctx, "store migration results", "migrationId", m.MigrationID, "err", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	j.running = false
	if err == nil && isFinal(m.Status) {
		j.finalRev = rev
	}
	w.kick(key, j)
	w.settle(key, j)
}

// settle forgets job j once its final snapshot is written and nothing waits. w.mu is held.
func (w *resultsWriter) settle(key string, j *resultsJob) {
	if !j.running && !j.dirty && !j.timer && j.finalRev == j.rev && w.jobs[key] == j {
		delete(w.jobs, key)
	}
}
