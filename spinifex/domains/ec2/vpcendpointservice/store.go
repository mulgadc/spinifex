package vpcendpointservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// errNotFound is what an update reports for an absent record.
var errNotFound = errors.New("vpcendpointservice: not found")

// errExists is what a create reports for a key already written.
var errExists = errors.New("vpcendpointservice: exists")

// Store holds the endpoint service bucket.
type Store struct{ kv jetstream.KeyValue }

// OpenStore opens or creates the bucket.
func OpenStore(ctx context.Context, js jetstream.JetStream) (*Store, error) {
	kv, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketEndpointServices, 5)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", KVBucketEndpointServices, err)
	}
	return &Store{kv: kv}, nil
}

func connectionKey(serviceID, endpointID string) string {
	return keyPrefixConnection + serviceID + "." + endpointID
}

func get[T any](ctx context.Context, kv jetstream.KeyValue, key string) (*T, error) {
	entry, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	var v T
	if err := json.Unmarshal(entry.Value(), &v); err != nil {
		return nil, fmt.Errorf("decode %s: %w", key, err)
	}
	return &v, nil
}

func list[T any](ctx context.Context, kv jetstream.KeyValue, prefix string) ([]*T, error) {
	lister, err := kv.ListKeysFiltered(ctx, prefix+">")
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", prefix, err)
	}
	var out []*T
	for key := range lister.Keys() {
		v, err := get[T](ctx, kv, key)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *Store) update(ctx context.Context, key string, mutate func(*ServiceRecord) (bool, error)) (*ServiceRecord, error) {
	return kvstore.Update(ctx, s.kv, key, kvstore.CASConfig{Attempts: 8, NotFound: errNotFound,
		Exhausted: func(key string, n int) error { return fmt.Errorf("%s contended after %d attempts", key, n) }}, mutate)
}

// CreateService writes a new service record.
func (s *Store) CreateService(ctx context.Context, rec *ServiceRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.kv.Create(ctx, keyPrefixService+rec.ServiceID, data)
	return err
}

// GetService returns the service or nil.
func (s *Store) GetService(ctx context.Context, serviceID string) (*ServiceRecord, error) {
	return get[ServiceRecord](ctx, s.kv, keyPrefixService+serviceID)
}

// UpdateService applies mutate under CAS.
func (s *Store) UpdateService(ctx context.Context, serviceID string, mutate func(*ServiceRecord) (bool, error)) (*ServiceRecord, error) {
	return s.update(ctx, keyPrefixService+serviceID, mutate)
}

// DeleteService removes the service record.
func (s *Store) DeleteService(ctx context.Context, serviceID string) error {
	err := s.kv.Delete(ctx, keyPrefixService+serviceID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	return err
}

// ListServices returns every service record.
func (s *Store) ListServices(ctx context.Context) ([]*ServiceRecord, error) {
	return list[ServiceRecord](ctx, s.kv, keyPrefixService)
}

// PutConnection writes a connection; the endpoint package calls it on create.
func (s *Store) PutConnection(ctx context.Context, c *ConnectionRecord) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.kv.Put(ctx, connectionKey(c.ServiceID, c.EndpointID), data)
	return err
}

// CreateConnection writes c only if its key is absent.
func (s *Store) CreateConnection(ctx context.Context, c *ConnectionRecord) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.kv.Create(ctx, connectionKey(c.ServiceID, c.EndpointID), data)
	if errors.Is(err, jetstream.ErrKeyExists) {
		return errExists
	}
	return err
}

// GetConnection returns the connection or nil.
func (s *Store) GetConnection(ctx context.Context, serviceID, endpointID string) (*ConnectionRecord, error) {
	return get[ConnectionRecord](ctx, s.kv, connectionKey(serviceID, endpointID))
}

// UpdateConnection applies mutate under CAS.
func (s *Store) UpdateConnection(ctx context.Context, serviceID, endpointID string, mutate func(*ConnectionRecord) (bool, error)) (*ConnectionRecord, error) {
	return kvstore.Update(ctx, s.kv, connectionKey(serviceID, endpointID), kvstore.CASConfig{Attempts: 8, NotFound: errNotFound,
		Exhausted: func(key string, n int) error { return fmt.Errorf("%s contended after %d attempts", key, n) }}, mutate)
}

// DeleteConnection removes a connection.
func (s *Store) DeleteConnection(ctx context.Context, serviceID, endpointID string) error {
	err := s.kv.Delete(ctx, connectionKey(serviceID, endpointID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	return err
}

// ListConnections returns the connections of one service, or of all when
// serviceID is empty.
func (s *Store) ListConnections(ctx context.Context, serviceID string) ([]*ConnectionRecord, error) {
	prefix := keyPrefixConnection
	if serviceID != "" {
		prefix += serviceID + "."
	}
	return list[ConnectionRecord](ctx, s.kv, prefix)
}

// CountRecords returns the number of services and connections, for the
// rollback drain. It reads the bucket without creating it.
func CountRecords(ctx context.Context, js jetstream.JetStream) (services, connections int, err error) {
	kv, err := js.KeyValue(ctx, KVBucketEndpointServices)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("open %s: %w", KVBucketEndpointServices, err)
	}
	s := &Store{kv: kv}
	svcs, err := s.ListServices(ctx)
	if err != nil {
		return 0, 0, err
	}
	conns, err := s.ListConnections(ctx, "")
	if err != nil {
		return 0, 0, err
	}
	return len(svcs), len(conns), nil
}
