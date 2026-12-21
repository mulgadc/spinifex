package ebsdump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock/dirty"
)

// LeaseBucket is the JetStream KV bucket of the Viperblock volume leases.
// The provider owns it; a dump only reads it.
const LeaseBucket = "VIPERBLOCK_VOLUME_LEASES"

// KVMarkers reads lease entries and dirty markers from JetStream KV. A nil
// bucket means that the cluster has none, so it holds no entry.
type KVMarkers struct {
	leases jetstream.KeyValue
	dirty  jetstream.KeyValue
}

var _ OpenMarkers = (*KVMarkers)(nil)

// NewKVMarkers binds the lease and dirty buckets. It never creates one.
func NewKVMarkers(ctx context.Context, nc *nats.Conn) (*KVMarkers, error) {
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	leases, err := bindKV(ctx, js, LeaseBucket)
	if err != nil {
		return nil, err
	}
	dirtyKV, err := bindKV(ctx, js, dirty.DirtyBucket)
	if err != nil {
		return nil, err
	}
	return &KVMarkers{leases: leases, dirty: dirtyKV}, nil
}

func bindKV(ctx context.Context, js jetstream.JetStream, bucket string) (jetstream.KeyValue, error) {
	kv, err := js.KeyValue(ctx, bucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bind %s: %w", bucket, err)
	}
	return kv, nil
}

// Leased reports whether a lease entry exists for volumeID.
func (m *KVMarkers) Leased(ctx context.Context, volumeID string) (bool, error) {
	return keyPresent(ctx, m.leases, volumeID)
}

// Dirty reports whether a dirty marker exists for volumeID.
func (m *KVMarkers) Dirty(ctx context.Context, volumeID string) (bool, error) {
	return keyPresent(ctx, m.dirty, volumeID)
}

func keyPresent(ctx context.Context, kv jetstream.KeyValue, key string) (bool, error) {
	if kv == nil {
		return false, nil
	}
	if !dirty.VolumeKeyPattern.MatchString(key) {
		return false, fmt.Errorf("volume ID %q cannot be a KV key", key)
	}
	_, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// KVAccounts reads account records from the existing IAM accounts bucket. It
// never writes, so it creates no bucket and runs no migration.
type KVAccounts struct {
	kv jetstream.KeyValue
}

var _ AccountReader = (*KVAccounts)(nil)

// NewKVAccounts binds the IAM accounts bucket, and fails when it is absent.
func NewKVAccounts(ctx context.Context, js jetstream.JetStream) (*KVAccounts, error) {
	kv, err := js.KeyValue(ctx, iamdomain.KVBucketAccounts)
	if err != nil {
		return nil, fmt.Errorf("open the IAM accounts bucket %s: %w", iamdomain.KVBucketAccounts, err)
	}
	return &KVAccounts{kv: kv}, nil
}

// GetAccount reads the record of accountID.
func (a *KVAccounts) GetAccount(accountID string) (*iamdomain.Account, error) {
	entry, err := a.kv.Get(context.Background(), accountID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, fmt.Errorf("%s has no record of account %s", iamdomain.KVBucketAccounts, accountID)
	}
	if err != nil {
		return nil, fmt.Errorf("read account %s: %w", accountID, err)
	}
	var account iamdomain.Account
	if err := json.Unmarshal(entry.Value(), &account); err != nil {
		return nil, fmt.Errorf("the record of account %s cannot be read: %w", accountID, err)
	}
	return &account, nil
}

// BackendFunc returns the Viperblock backend type and config for an object
// prefix, a volume ID or a snapshot ID.
type BackendFunc func(prefix string) (string, any)

// ViperblockChain reads volume state and snapshot maps with Viperblock's
// read-only state reader. MasterKey is nil on a cluster with no encryption.
type ViperblockChain struct {
	Backend   BackendFunc
	MasterKey *masterkey.Key
}

var _ ChainReader = (*ViperblockChain)(nil)

func (c *ViperblockChain) reader(ctx context.Context, prefix string) (*viperblock.VB, error) {
	btype, cfg := c.Backend(prefix)
	vb, err := viperblock.NewStateReader(&viperblock.VB{
		VolumeName:        prefix,
		VolumeSize:        1,
		MasterKey:         c.MasterKey,
		EncryptionEnabled: c.MasterKey != nil,
	}, btype, cfg)
	if err != nil {
		return nil, fmt.Errorf("new state reader: %w", err)
	}
	if err := vb.InitBackendForRead(ctx); err != nil {
		return nil, fmt.Errorf("backend init: %w", err)
	}
	return vb, nil
}

// VolumeSnapshot returns the SnapshotID in the volume's state.
func (c *ViperblockChain) VolumeSnapshot(ctx context.Context, volumeID string) (string, error) {
	vb, err := c.reader(ctx, volumeID)
	if err != nil {
		return "", err
	}
	state, err := vb.ReadStateCtx(ctx)
	if err != nil {
		return "", err
	}
	return state.SnapshotID, nil
}

// SnapshotSources returns the source volume of the snapshot and of each of
// its inherited layers.
func (c *ViperblockChain) SnapshotSources(ctx context.Context, snapshotID string) ([]string, error) {
	vb, err := c.reader(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	_, ident, err := vb.LoadSnapshotBlockMap(snapshotID)
	if err != nil {
		return nil, err
	}
	sources := []string{ident.SourceVolumeName}
	for _, layer := range ident.InheritedLayers {
		sources = append(sources, layer.SourceVolumeName)
	}
	return sources, nil
}

// NewestHead returns the key and bytes of the volume's newest map head, as
// the open finds it.
func (c *ViperblockChain) NewestHead(ctx context.Context, volumeID string) (string, []byte, error) {
	vb, err := c.reader(ctx, volumeID)
	if err != nil {
		return "", nil, err
	}
	key, head, err := vb.ReadNewestMapHead(ctx)
	if errors.Is(err, viperblock.ErrMapHeadMissing) {
		return "", nil, fmt.Errorf("%s: %w", volumeID, ErrNoMapHead)
	}
	return key, head, err
}

// MapObjects returns the keys of the base and deltas that head names.
func (c *ViperblockChain) MapObjects(volumeID, headKey string, head []byte) ([]string, error) {
	return viperblock.MapHeadObjects(volumeID, headKey, head)
}

// MapChunks returns the chunk keys of the map that head and objects give.
func (c *ViperblockChain) MapChunks(volumeID, headKey string, head []byte, objects [][]byte) ([]string, error) {
	return viperblock.MapChunks(volumeID, headKey, head, objects)
}
