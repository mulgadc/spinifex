package natgw

import (
	"testing"

	"github.com/nats-io/nats.go/jetstream"
)

// WrapAddressBucketForTest replaces the handle that serves the service's direct
// gets of the address bucket, so a test in another package can make them lag.
// The leader reads do not go through this handle.
func (s *NatGatewayServiceImpl) WrapAddressBucketForTest(tb testing.TB, wrap func(jetstream.KeyValue) jetstream.KeyValue) {
	tb.Helper()
	s.eipKV = wrap(s.eipKV)
}
