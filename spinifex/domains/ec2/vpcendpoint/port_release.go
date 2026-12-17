package vpcendpoint

import (
	"context"
	"errors"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// MarkPortReleased records that the child port of accountID's deleting gateway
// load balancer endpoint id is gone. Any other record is left as it is.
func MarkPortReleased(ctx context.Context, kv jetstream.KeyValue, accountID, id string) error {
	key := kvstore.AccountKey(accountID, id)
	for {
		rec, rev, err := getJSON[EndpointRecord](ctx, kv, key)
		if err != nil || rec == nil || !rec.isGWLB() || rec.State != StateDeleting || rec.PortReleased {
			return err
		}
		rec.PortReleased = true
		if _, err := writeJSON(ctx, kv, key, rec, rev); !errors.Is(err, errConflict) {
			return err
		}
	}
}
