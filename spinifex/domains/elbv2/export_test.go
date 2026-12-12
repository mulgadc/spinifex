package elbv2

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// RunOVNFixtureIntentHeldReader runs the held-reader fixture round trip with
// the named instance reader that newReader builds on the fixture's JetStream.
func RunOVNFixtureIntentHeldReader(t *testing.T, newReader func(jetstream.JetStream) projection.NamedInstanceLookup) {
	runOVNFixtureIntentHeldReader(t, newReader)
}

// StartBackendBehindReplica serves the ELBv2 subjects from a real service, as a
// daemon does. lag makes one direct get of key answer as a replica that has not
// applied the key's create.
func StartBackendBehindReplica(t *testing.T) (nc *nats.Conn, lag func(key string)) {
	_, backend := setupNATSELBv2Test(t)
	return backend.nc, behindReplica(backend).lag
}
