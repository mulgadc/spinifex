package projection

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	ec2tgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/tgw"
)

// vpcd creates both buckets at start, so a missing one is lost state. Read as
// empty, it would let network remove every live router and link.
func TestLoadTransitGateways_NoBucketIsAnError(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	gws, atts, err := LoadTransitGateways(context.Background(), js)
	if err == nil {
		t.Fatalf("LoadTransitGateways = %+v, %+v, nil; want an error for the missing buckets", gws, atts)
	}
}

// Records map their state to the flags network acts on, a link prefix to the
// two router addresses, and index keys are not records.
func TestLoadTransitGateways_MapsRecords(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	created := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	testutil.SeedKV(t, js, TransitGatewayBucket, map[string][]byte{
		"111.tgw-1":      mustJSON(t, ec2tgw.TransitGatewayRecord{ID: "tgw-1", AccountID: "111", State: ec2tgw.StatePending, Generation: 2}),
		"111.tgw-2":      mustJSON(t, ec2tgw.TransitGatewayRecord{ID: "tgw-2", AccountID: "111", State: ec2tgw.StateDeleting}),
		"acct.111.tgw-1": mustJSON(t, map[string]string{"account_id": "111"}),
	})
	testutil.SeedKV(t, js, TransitGatewayAttachmentBucket, map[string][]byte{
		"111.tgw-attach-1": mustJSON(t, ec2tgw.AttachmentRecord{
			ID: "tgw-attach-1", AccountID: "111", TransitGatewayID: "tgw-1", VpcID: "vpc-a",
			SubnetIDs: []string{"subnet-a"}, State: ec2tgw.StatePending, Generation: 3,
			LinkPrefix: "169.254.64.4/30", CreatedAt: created,
		}),
		"111.tgw-attach-2":       mustJSON(t, ec2tgw.AttachmentRecord{ID: "tgw-attach-2", AccountID: "111", State: ec2tgw.StateFailed}),
		"vpc.vpc-a.tgw-attach-1": mustJSON(t, map[string]string{"account_id": "111"}),
	})
	gws, atts, err := LoadTransitGateways(context.Background(), js)
	if err != nil {
		t.Fatalf("LoadTransitGateways: %v", err)
	}
	byGW := map[string]TransitGateway{}
	for _, gw := range gws {
		byGW[gw.ID] = gw
	}
	if len(byGW) != 2 || !byGW["tgw-1"].Pending || byGW["tgw-1"].Generation != 2 || !byGW["tgw-2"].CleanupPending {
		t.Fatalf("gateways = %+v", gws)
	}
	byAtt := map[string]TransitGatewayAttachment{}
	for _, a := range atts {
		byAtt[a.ID] = a
	}
	a := byAtt["tgw-attach-1"]
	if len(byAtt) != 2 || !a.Pending || a.Generation != 3 || !a.CreatedAt.Equal(created) || a.SubnetIDs[0] != "subnet-a" {
		t.Fatalf("attachments = %+v", atts)
	}
	if a.VPCAddr != netip.MustParseAddr("169.254.64.5") || a.TGWAddr != netip.MustParseAddr("169.254.64.6") {
		t.Errorf("link addresses = %s, %s; want .5 and .6", a.VPCAddr, a.TGWAddr)
	}
	if !byAtt["tgw-attach-2"].CleanupPending || byAtt["tgw-attach-2"].VPCAddr.IsValid() {
		t.Errorf("failed attachment = %+v, want cleanup pending and no link", byAtt["tgw-attach-2"])
	}
}

// A gateway or attachment record that names another resource than its key has
// lost its identity; read as it is, the key's resource would look gone.
func TestLoadTransitGateways_ARecordNamingAnotherResourceIsAnError(t *testing.T) {
	cases := map[string]struct{ gw, att []byte }{
		"gateway id": {
			gw:  mustJSON(t, ec2tgw.TransitGatewayRecord{ID: "tgw-9", AccountID: "111", State: ec2tgw.StateAvailable}),
			att: mustJSON(t, ec2tgw.AttachmentRecord{ID: "tgw-attach-1", AccountID: "111", TransitGatewayID: "tgw-1", VpcID: "vpc-a"}),
		},
		"attachment account": {
			gw:  mustJSON(t, ec2tgw.TransitGatewayRecord{ID: "tgw-1", AccountID: "111", State: ec2tgw.StateAvailable}),
			att: mustJSON(t, ec2tgw.AttachmentRecord{ID: "tgw-attach-1", AccountID: "222", TransitGatewayID: "tgw-1", VpcID: "vpc-a"}),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, js := testutil.StartTestJetStream(t)
			testutil.SeedKV(t, js, TransitGatewayBucket, map[string][]byte{"111.tgw-1": tc.gw})
			testutil.SeedKV(t, js, TransitGatewayAttachmentBucket, map[string][]byte{"111.tgw-attach-1": tc.att})
			if _, _, err := LoadTransitGateways(context.Background(), js); err == nil {
				t.Fatalf("LoadTransitGateways read a record naming another resource than its key")
			}
		})
	}
}
