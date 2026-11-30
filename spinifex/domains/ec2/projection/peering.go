// Package projection is EC2's authorised view for other domains. Network's
// reconciler reads VPC peering connections through it, never the store.
package projection

import (
	"context"
	"fmt"
	"net/netip"

	ec2vpcpeering "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcpeering"
	"github.com/nats-io/nats.go/jetstream"
)

// PeeringBucket is the KV bucket whose changes alter peering intent.
const PeeringBucket = ec2vpcpeering.KVBucketPeeringConnections

// PeeringConnection is one live connection as network realises it. A range or
// link address that does not parse is left zero.
type PeeringConnection struct {
	ID             string
	RequesterVPC   string
	AccepterVPC    string
	RequesterCIDR  netip.Prefix
	AccepterCIDR   netip.Prefix
	RequesterAddr  netip.Addr
	AccepterAddr   netip.Addr
	Generation     int64
	Linked         bool // provisioning or active: the link should exist
	Active         bool
	CleanupPending bool // deleted, and its link not yet confirmed gone
	// Status is the record's AWS state, so a caller can refuse one that has none.
	Status string
	// LinkPrefix is the stored link /30, so a caller can tell one that did not
	// parse from one not assigned yet.
	LinkPrefix string
}

// LoadPeering reads every live connection. Any read failure, a missing bucket
// included, is an error, never a partial list.
func LoadPeering(ctx context.Context, js jetstream.JetStream) ([]PeeringConnection, error) {
	// vpcd creates the bucket at start, so a missing one is lost state, not
	// an empty list: read as empty, network would remove every live link.
	kv, err := js.KeyValue(ctx, PeeringBucket)
	if err != nil {
		return nil, fmt.Errorf("open peering bucket: %w", err)
	}
	recs, err := ec2vpcpeering.ListRecords(ctx, kv)
	if err != nil {
		return nil, err
	}
	out := make([]PeeringConnection, 0, len(recs))
	for i := range recs {
		out = append(out, connection(&recs[i]))
	}
	return out, nil
}

// peeringStatuses are the states the peering store writes.
var peeringStatuses = map[string]bool{
	ec2vpcpeering.StateInitiatingRequest: true, ec2vpcpeering.StatePendingAcceptance: true,
	ec2vpcpeering.StateProvisioning: true, ec2vpcpeering.StateActive: true,
	ec2vpcpeering.StateFailed: true, ec2vpcpeering.StateRejected: true,
	ec2vpcpeering.StateExpired: true, ec2vpcpeering.StateDeleted: true,
	ec2vpcpeering.StateDeleting: true,
}

// KnownPeeringStatus reports whether status is one the peering store writes.
func KnownPeeringStatus(status string) bool { return peeringStatuses[status] }

func connection(rec *ec2vpcpeering.PeeringRecord) PeeringConnection {
	c := PeeringConnection{
		ID: rec.ID, RequesterVPC: rec.RequesterVpcID, AccepterVPC: rec.AccepterVpcID,
		Generation:     rec.Generation,
		Linked:         rec.Status == ec2vpcpeering.StateProvisioning || rec.Status == ec2vpcpeering.StateActive,
		Active:         rec.Status == ec2vpcpeering.StateActive,
		CleanupPending: rec.CleanupPending,
		Status:         rec.Status,
		LinkPrefix:     rec.LinkPrefix,
	}
	c.RequesterCIDR, _ = netip.ParsePrefix(rec.RequesterCIDR)
	c.AccepterCIDR, _ = netip.ParsePrefix(rec.AccepterCIDR)
	if rec.LinkPrefix != "" {
		c.RequesterAddr, c.AccepterAddr, _ = ec2vpcpeering.LinkAddresses(rec.LinkPrefix)
	}
	return c
}
