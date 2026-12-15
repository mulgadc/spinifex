package connect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// Bucket holds the migration CA, the connection records and the client
// tokens of CreateConnection.
const Bucket = "spinifex-migration-connect"

const bucketHistory = 5

// Status is the state of a connection.
type Status string

// Connection states.
const (
	StatusPending Status = "pending"
	StatusActive  Status = "active"
	StatusDeleted Status = "deleted"
)

// Record is one stored connection. It holds no credential.
type Record struct {
	ConnectionID       string `json:"connectionId"`
	AccountID          string `json:"accountId"`
	Name               string `json:"name"`
	Status             Status `json:"status"`
	CreatedAt          int64  `json:"createdAt"`
	CertificateSubject string `json:"certificateSubject"`
	AwsAccountID       string `json:"awsAccountId,omitempty"`
	Region             string `json:"region,omitempty"`
	TrustAnchorARN     string `json:"trustAnchorArn,omitempty"`
	ProfileARN         string `json:"profileArn,omitempty"`
	DiscoveryRoleARN   string `json:"discoveryRoleArn,omitempty"`
	DataRoleARN        string `json:"dataRoleArn,omitempty"`
	CallerARN          string `json:"callerArn,omitempty"`
	VerifiedAt         int64  `json:"verifiedAt,omitempty"`
}

// ErrNotFound means the account has no such connection.
var ErrNotFound = errors.New("connection not found")

// ErrConflict means the record changed between read and write.
var ErrConflict = errors.New("connection changed concurrently")

// Store is the connection record store.
type Store interface {
	Create(ctx context.Context, r Record) error
	Get(ctx context.Context, accountID, connectionID string) (Record, uint64, error)
	Update(ctx context.Context, r Record, revision uint64) error
	// Page reads one page of the account's records, newest first.
	Page(ctx context.Context, accountID, token string, limit int) ([]Record, string, error)
	// ClaimToken binds a client token to a connection ID, or returns the
	// connection ID that the token already names.
	ClaimToken(ctx context.Context, accountID, token, connectionID string) (string, error)
}

// KVStore keeps records in a JetStream KV bucket.
type KVStore struct {
	KV jetstream.KeyValue
}

var _ Store = (*KVStore)(nil)

// OpenBucket returns the bucket, creating it on first use.
func OpenBucket(ctx context.Context, js jetstream.KeyValueManager) (jetstream.KeyValue, error) {
	return kvstore.GetOrCreateBucket(ctx, js, Bucket, bucketHistory)
}

func recordKey(accountID, connectionID string) string {
	return "conn." + accountID + "." + connectionID
}

func tokenKey(accountID, token string) string {
	h := sha256.Sum256([]byte(token))
	return "token." + accountID + "." + hex.EncodeToString(h[:16])
}

// Create lists the ID in the index, then stores the new record. It fails if
// the ID exists.
func (s *KVStore) Create(ctx context.Context, r Record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("connection %s: %w", r.ConnectionID, err)
	}
	if err := s.addToIndex(ctx, r.AccountID, r.ConnectionID); err != nil {
		return err
	}
	if _, err := s.KV.Create(ctx, recordKey(r.AccountID, r.ConnectionID), raw); err != nil {
		return fmt.Errorf("create connection %s: %w", r.ConnectionID, err)
	}
	return nil
}

// Get reads a record and its revision.
func (s *KVStore) Get(ctx context.Context, accountID, connectionID string) (Record, uint64, error) {
	entry, err := s.KV.Get(ctx, recordKey(accountID, connectionID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Record{}, 0, ErrNotFound
	}
	if err != nil {
		return Record{}, 0, fmt.Errorf("read connection %s: %w", connectionID, err)
	}
	var r Record
	if err := json.Unmarshal(entry.Value(), &r); err != nil {
		return Record{}, 0, fmt.Errorf("decode connection %s: %w", connectionID, err)
	}
	return r, entry.Revision(), nil
}

// Update writes r only if the stored revision is still revision.
func (s *KVStore) Update(ctx context.Context, r Record, revision uint64) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("connection %s: %w", r.ConnectionID, err)
	}
	if _, err := s.KV.Update(ctx, recordKey(r.AccountID, r.ConnectionID), raw, revision); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return ErrConflict
		}
		return fmt.Errorf("update connection %s: %w", r.ConnectionID, err)
	}
	return nil
}

// listRecords reads every record of an account. Only the seed of the index uses it.
func (s *KVStore) listRecords(ctx context.Context, accountID string) ([]Record, error) {
	lister, err := s.KV.ListKeysFiltered(ctx, "conn."+accountID+".*")
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list connections: %w", err)
	}
	defer func() { _ = lister.Stop() }()
	var out []Record
	for key := range lister.Keys() {
		entry, err := s.KV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read connection: %w", err)
		}
		var r Record
		if err := json.Unmarshal(entry.Value(), &r); err != nil {
			return nil, fmt.Errorf("decode connection: %w", err)
		}
		out = append(out, r)
	}
	return out, nil
}

// ClaimToken stores the token's connection ID unless one is stored already.
func (s *KVStore) ClaimToken(ctx context.Context, accountID, token, connectionID string) (string, error) {
	key := tokenKey(accountID, token)
	if _, err := s.KV.Create(ctx, key, []byte(connectionID)); err == nil {
		return connectionID, nil
	} else if !errors.Is(err, jetstream.ErrKeyExists) {
		return "", fmt.Errorf("claim client token: %w", err)
	}
	entry, err := s.KV.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read client token: %w", err)
	}
	return string(entry.Value()), nil
}
