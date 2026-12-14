package iam

import (
	"context"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// RoleReader reads roles from spinifex-iam-roles and never writes.
type RoleReader struct {
	roles *kvstore.Bucket // AttachOnly: never creates the bucket
}

// NewRoleReader attaches to the existing spinifex-iam-roles bucket. It needs
// no master key and runs no migration, so a missing bucket is a read error.
func NewRoleReader(js jetstream.JetStream) *RoleReader {
	return &RoleReader{
		roles: kvstore.NewBucket(js, kvstore.Config{
			Name:       KVBucketRoles,
			Missing:    "role reader: nil jetstream client",
			AttachOnly: true,
		}),
	}
}

// Role returns the stored role, or a NoSuchEntity error when the account has
// no role of that name. Any other error is a failed read or decode.
func (r *RoleReader) Role(ctx context.Context, accountID, roleName string) (*Role, error) {
	kv, err := r.roles.KV(ctx)
	if err != nil {
		return nil, err
	}
	return readRole(ctx, kv, accountID, roleName)
}
