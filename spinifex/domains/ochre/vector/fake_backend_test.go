// Provides an unexported fakeBackend used only by in-package ochrevector
// orchestration tests.
//
//test:in-package
package vector

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// fakeBackend is an in-memory VectorBackend for orchestration tests: no
// Postgres, just enough bookkeeping to assert what Service asked for and to
// inject failures on demand.
type fakeBackend struct {
	mu       sync.Mutex
	accounts map[string]bool
	indexes  map[string]IndexSpec // key: accountID+"/"+indexID

	docs                 map[string]map[string][]VectorRow // key: accountID+"/"+indexID -> sourceKey -> rows
	replaceDocumentCalls map[string]int                    // key: accountID+"/"+indexID+"/"+sourceKey -> call count
	replaceDataSources   map[string][]string               // same key -> data source id of each call

	failEnsureAccount      error
	failCreateIndex        error
	failReplaceDocument    error
	failReplaceDocumentFor map[string]error // key: accountID+"/"+indexID+"/"+sourceKey -> error, for per-key failure injection

	failRemove  error // returned by RemoveDataSource until cleared
	removeCalls int   // RemoveDataSource calls
	removeGate  chan struct{}

	failQuery       error
	queryResults    []QueryResult // canned results Query returns, truncated to the clamped k
	lastQueryK      int           // the clamped k from the most recent Query call
	lastQueryFilter *Filter       // the filter from the most recent Query call, for assertions
}

var _ VectorBackend = (*fakeBackend)(nil)

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		accounts:             map[string]bool{},
		indexes:              map[string]IndexSpec{},
		docs:                 map[string]map[string][]VectorRow{},
		replaceDocumentCalls: map[string]int{},
		replaceDataSources:   map[string][]string{},
	}
}

func (f *fakeBackend) Init(_ context.Context) error { return nil }

func (f *fakeBackend) EnsureAccount(_ context.Context, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failEnsureAccount != nil {
		return f.failEnsureAccount
	}
	f.accounts[accountID] = true
	return nil
}

func (f *fakeBackend) CreateIndex(_ context.Context, accountID string, spec IndexSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCreateIndex != nil {
		return f.failCreateIndex
	}
	f.indexes[accountID+"/"+spec.ID] = spec
	return nil
}

// IndexExists mirrors pgxBackend.IndexExists against the same indexes map
// CreateIndex/DropIndex mutate, so it reflects exactly what a real backend
// would report without a database.
func (f *fakeBackend) IndexExists(_ context.Context, accountID, indexID string) (bool, error) {
	return f.hasIndex(accountID, indexID), nil
}

func (f *fakeBackend) DropIndex(_ context.Context, accountID, indexID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.indexes, accountID+"/"+indexID)
	return nil
}

func (f *fakeBackend) hasIndex(accountID, indexID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.indexes[accountID+"/"+indexID]
	return ok
}

func (f *fakeBackend) hasAccount(accountID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts[accountID]
}

// ReplaceDocument records rows under accountID+"/"+indexID+"/"+sourceKey,
// overwriting whatever was there before -- mirroring pgxBackend's
// delete-then-reinsert semantics without a real transaction, since a Go map
// assignment is already all-or-nothing from the caller's perspective.
func (f *fakeBackend) ReplaceDocument(_ context.Context, accountID, indexID, dataSourceID, sourceKey string, rows []VectorRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	docKey := accountID + "/" + indexID
	callKey := docKey + "/" + sourceKey
	f.replaceDocumentCalls[callKey]++
	if dataSourceID != "" {
		f.replaceDataSources[callKey] = append(f.replaceDataSources[callKey], dataSourceID)
		sourceKey = dataSourceID + "|" + sourceKey
	}

	if f.failReplaceDocument != nil {
		return f.failReplaceDocument
	}
	if err, ok := f.failReplaceDocumentFor[callKey]; ok {
		return err
	}

	if f.docs[docKey] == nil {
		f.docs[docKey] = map[string][]VectorRow{}
	}
	f.docs[docKey][sourceKey] = append([]VectorRow(nil), rows...)
	return nil
}

// RemoveDataSource drops up to batch rows of dataSourceID, never another
// source's.
func (f *fakeBackend) RemoveDataSource(_ context.Context, accountID, indexID, dataSourceID string, batch int) (int, bool, error) {
	f.mu.Lock()
	gate := f.removeGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls++
	if f.failRemove != nil {
		return 0, false, f.failRemove
	}

	removed := 0
	docs := f.docs[accountID+"/"+indexID]
	for key, rows := range docs {
		if !strings.HasPrefix(key, dataSourceID+"|") {
			continue
		}
		for len(rows) > 0 && removed < batch {
			rows = rows[1:]
			removed++
		}
		if len(rows) == 0 {
			delete(docs, key)
		} else {
			docs[key] = rows
		}
	}
	more := false
	for key := range docs {
		if strings.HasPrefix(key, dataSourceID+"|") {
			more = true
		}
	}
	return removed, more, nil
}

// dataSourceRows returns the rows stored for dataSourceID and sourceKey.
func (f *fakeBackend) dataSourceRows(accountID, indexID, dataSourceID, sourceKey string) []VectorRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.docs[accountID+"/"+indexID][dataSourceID+"|"+sourceKey]
}

// documentRows returns the current row set stored for sourceKey, or nil if
// ReplaceDocument was never called for it.
func (f *fakeBackend) documentRows(accountID, indexID, sourceKey string) []VectorRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.docs[accountID+"/"+indexID][sourceKey]
}

// replaceDocumentCallCount reports how many times ReplaceDocument was called
// for sourceKey, so a re-run test can assert "called again" without the row
// set having doubled.
func (f *fakeBackend) replaceDocumentCallCount(accountID, indexID, sourceKey string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replaceDocumentCalls[accountID+"/"+indexID+"/"+sourceKey]
}

// Query returns f.queryResults truncated to k's clamped value, recording k
// and filter for assertions -- it does not evaluate filter against
// queryResults, since exercising the real filter SQL semantics is the
// pgvector-backed integration test's job, not this in-memory double's.
func (f *fakeBackend) Query(_ context.Context, _, _ string, _ []float32, k int, filter *Filter) ([]QueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lastQueryK = clampQueryK(k)
	f.lastQueryFilter = filter
	if f.failQuery != nil {
		return nil, f.failQuery
	}

	results := f.queryResults
	if len(results) > f.lastQueryK {
		results = results[:f.lastQueryK]
	}
	return append([]QueryResult(nil), results...), nil
}

// errFakeBackend is a stand-in backend failure for rollback/error-path tests.
var errFakeBackend = errors.New("fake backend failure")
