package elbv2

import (
	"testing"

	"github.com/nats-io/nats.go"
)

// StartBackendBehindReplica serves the ELBv2 subjects from a real service, as a
// daemon does. lag makes one direct get of key answer as a replica that has not
// applied the key's create.
func StartBackendBehindReplica(t *testing.T) (nc *nats.Conn, lag func(key string)) {
	_, backend := setupNATSELBv2Test(t)
	return backend.nc, behindReplica(backend).lag
}
