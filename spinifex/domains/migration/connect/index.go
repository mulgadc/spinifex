package connect

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/nats-io/nats.go/jetstream"
)

// indexChunk is the number of connection IDs that one index chunk holds.
const indexChunk = 100

// indexAttempts bounds the retries of one compare-and-swap index write.
const indexAttempts = 20

// ErrBadToken means a NextToken that does not name a position of the index.
var ErrBadToken = errors.New("NextToken is not valid")

// indexHead names the chunks of an account's index: the base of their keys
// and the number of the last chunk.
type indexHead struct {
	Base string `json:"base"`
	Last int    `json:"last"`
}

type indexIDs struct {
	IDs []string `json:"ids"`
}

func indexHeadKey(accountID string) string { return "connidx." + accountID }
func indexChunkKey(accountID, base string, n int) string {
	return indexHeadKey(accountID) + "." + base + "." + strconv.Itoa(n)
}

// getRev reads a JSON value and its revision. A missing key has revision 0.
func (s *KVStore) getRev(ctx context.Context, key string, v any) (uint64, error) {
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

// putRev writes v if key is still at revision rev; 0 means absent.
func (s *KVStore) putRev(ctx context.Context, key string, v any, rev uint64) error {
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

func isRevisionConflict(err error) bool {
	if errors.Is(err, jetstream.ErrKeyExists) {
		return true
	}
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
}

// indexHeadOf reads the head of the account's index. When the head does not
// exist, it seeds the index once from the records stored before the index.
func (s *KVStore) indexHeadOf(ctx context.Context, accountID string) (indexHead, uint64, error) {
	var head indexHead
	rev, err := s.getRev(ctx, indexHeadKey(accountID), &head)
	if err != nil || rev != 0 {
		return head, rev, err
	}
	return s.seedIndex(ctx, accountID)
}

// seedIndex writes the IDs of the stored records, oldest first, in chunks
// under a new base, then creates the head. Only the seed that creates the
// head is used; another seed deletes its chunks.
func (s *KVStore) seedIndex(ctx context.Context, accountID string) (indexHead, uint64, error) {
	records, err := s.listRecords(ctx, accountID)
	if err != nil {
		return indexHead{}, 0, err
	}
	slices.SortFunc(records, func(a, b Record) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ConnectionID, b.ConnectionID))
	})
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return indexHead{}, 0, fmt.Errorf("seed the connection index: %w", err)
	}
	head := indexHead{Base: hex.EncodeToString(b)}
	var written []string
	for start := 0; start < len(records); start += indexChunk {
		var chunk indexIDs
		for _, r := range records[start:min(start+indexChunk, len(records))] {
			chunk.IDs = append(chunk.IDs, r.ConnectionID)
		}
		head.Last = start / indexChunk
		key := indexChunkKey(accountID, head.Base, head.Last)
		if err := s.putRev(ctx, key, chunk, 0); err != nil {
			return indexHead{}, 0, fmt.Errorf("seed the connection index: %w", err)
		}
		written = append(written, key)
	}
	err = s.putRev(ctx, indexHeadKey(accountID), head, 0)
	if err == nil {
		var cur indexHead
		rev, err := s.getRev(ctx, indexHeadKey(accountID), &cur)
		return cur, rev, err
	}
	for _, key := range written {
		_ = s.KV.Delete(ctx, key)
	}
	if !isRevisionConflict(err) {
		return indexHead{}, 0, fmt.Errorf("seed the connection index: %w", err)
	}
	var cur indexHead
	rev, err := s.getRev(ctx, indexHeadKey(accountID), &cur)
	return cur, rev, err
}

// addToIndex appends a new connection ID to the account's last chunk, and
// starts a new chunk when that one is full.
func (s *KVStore) addToIndex(ctx context.Context, accountID, id string) error {
	for range indexAttempts {
		head, headRev, err := s.indexHeadOf(ctx, accountID)
		if err != nil {
			return err
		}
		key := indexChunkKey(accountID, head.Base, head.Last)
		var chunk indexIDs
		rev, err := s.getRev(ctx, key, &chunk)
		if err != nil {
			return err
		}
		if slices.Contains(chunk.IDs, id) {
			return nil
		}
		if len(chunk.IDs) >= indexChunk {
			key = indexHeadKey(accountID)
			err = s.putRev(ctx, key, indexHead{Base: head.Base, Last: head.Last + 1}, headRev)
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
	return fmt.Errorf("index connection %s: %w", id, ErrConflict)
}

// Page reads at most limit records, newest first, through the index. The
// token is "<chunk>.<position>" of the next ID to read. A missing record
// counts against limit, so a page reads at most limit records.
func (s *KVStore) Page(ctx context.Context, accountID, token string, limit int) ([]Record, string, error) {
	head, _, err := s.indexHeadOf(ctx, accountID)
	if err != nil {
		return nil, "", err
	}
	n, pos := head.Last, -1
	if token != "" {
		if _, err := fmt.Sscanf(token, "%d.%d", &n, &pos); err != nil || n < 0 || pos < -1 || n > head.Last {
			return nil, "", ErrBadToken
		}
	}
	out := []Record{}
	tried := 0
	for n >= 0 && tried < limit {
		var chunk indexIDs
		if _, err := s.getRev(ctx, indexChunkKey(accountID, head.Base, n), &chunk); err != nil {
			return nil, "", err
		}
		if pos < 0 || pos > len(chunk.IDs) {
			pos = len(chunk.IDs)
		}
		for pos > 0 && tried < limit {
			pos--
			tried++
			r, _, err := s.Get(ctx, accountID, chunk.IDs[pos])
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, "", err
			}
			out = append(out, r)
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
