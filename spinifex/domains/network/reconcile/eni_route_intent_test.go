package reconcile

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// An interface route fans out over the subnets its table governs. An outside
// destination excludes the VPC range and the more specific gateway routes; a
// subnet-CIDR destination excludes nothing. Other targets are not interface routes.
func TestLoadInterfaceRoutes_FanOutAndExclusions(t *testing.T) {
	t.Parallel()
	vpcs := vpcSpecs(map[string]string{"vpc-a": "10.0.0.0/16"})
	subnets := map[string]topology.SubnetSpec{
		"subnet-1": {SubnetID: "subnet-1", VPCID: "vpc-a"},
		"subnet-2": {SubnetID: "subnet-2", VPCID: "vpc-a"},
		"subnet-3": {SubnetID: "subnet-3", VPCID: "vpc-a"},
	}
	tables := []ec2routetable.RouteTableRecord{
		{
			RouteTableId: "rtb-main", VpcId: "vpc-a", IsMain: true,
			Routes: []ec2routetable.RouteRecord{
				{DestinationCidrBlock: "0.0.0.0/0", NetworkInterfaceId: "eni-appl"},
				{DestinationCidrBlock: "10.0.3.0/24", NetworkInterfaceId: "eni-appl"},
				{DestinationCidrBlock: "198.51.100.0/24", GatewayId: "igw-1"},
				{DestinationCidrBlock: "192.0.2.0/24", TransitGatewayId: testTGW},
			},
		},
		{
			RouteTableId: "rtb-3", VpcId: "vpc-a",
			Associations: []ec2routetable.AssociationRecord{{SubnetId: "subnet-3"}},
			Routes:       []ec2routetable.RouteRecord{{DestinationCidrBlock: "0.0.0.0/0", GatewayId: "igw-1"}},
		},
	}
	got := loadInterfaceRoutes(vpcs, subnets, tables)
	if len(got) != 4 {
		t.Fatalf("routes = %+v, want two on each main-table subnet", got)
	}
	for _, r := range got {
		if r.SubnetID == "subnet-3" || r.ENIID != "eni-appl" || r.RouteTableID != "rtb-main" {
			t.Errorf("route %+v, want rtb-main to eni-appl on subnet-1 or subnet-2", r)
		}
	}
	outside, inside := got[0], got[1]
	wantEx := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("198.51.100.0/24")}
	if outside.Dest != netip.MustParsePrefix("0.0.0.0/0") || outside.Inside || !slices.Equal(outside.Exclude, wantEx) {
		t.Errorf("outside route = %+v, want excludes %v", outside, wantEx)
	}
	if inside.Dest != netip.MustParsePrefix("10.0.3.0/24") || !inside.Inside || len(inside.Exclude) != 0 {
		t.Errorf("subnet-CIDR route = %+v, want inside with no excludes", inside)
	}
}

// Route records read from KV become interface routes, and a table that holds
// one is a usable record, so the intent stays complete.
func TestLoadIntentFromKV_InterfaceRoutes(t *testing.T) {
	t.Parallel()
	js := startKV(t)
	testutil.SeedKV(t, js, ec2vpc.KVBucketVPCs, map[string][]byte{
		testAcct + ".vpc-a": mustJSON(t, ec2vpc.VPCRecord{VpcId: "vpc-a", CidrBlock: "10.0.0.0/16", AZ: "us-east-1a"}),
	})
	testutil.SeedKV(t, js, ec2vpc.KVBucketSubnets, map[string][]byte{
		testAcct + ".subnet-a": mustJSON(t, ec2vpc.SubnetRecord{SubnetId: "subnet-a", VpcId: "vpc-a", CidrBlock: "10.0.1.0/24", AvailabilityZone: "us-east-1a"}),
	})
	testutil.SeedKV(t, js, ec2routetable.KVBucketRouteTables, map[string][]byte{
		testAcct + ".rtb-a": mustJSON(t, ec2routetable.RouteTableRecord{
			RouteTableId: "rtb-a", VpcId: "vpc-a", IsMain: true,
			Routes: []ec2routetable.RouteRecord{{DestinationCidrBlock: "0.0.0.0/0", NetworkInterfaceId: "eni-appl"}},
		}),
	})
	intent, err := LoadIntentFromKV(context.Background(), js, "us-east-1a")
	if err != nil || intent.TopologyIncomplete != nil {
		t.Fatalf("LoadIntentFromKV = %v, incomplete %v", err, intent.TopologyIncomplete)
	}
	if len(intent.ENIRoutes) != 1 || intent.ENIRoutes[0].SubnetID != "subnet-a" || intent.ENIRoutes[0].ENIID != "eni-appl" {
		t.Errorf("interface routes = %+v, want one on subnet-a to eni-appl", intent.ENIRoutes)
	}
}

// An internet gateway association is a usable record: its table's subnet-CIDR
// routes load as edge routes, and intent stays complete.
func TestLoadIntentFromKV_EdgeTable(t *testing.T) {
	t.Parallel()
	js := startKV(t)
	testutil.SeedKV(t, js, ec2vpc.KVBucketVPCs, map[string][]byte{
		testAcct + ".vpc-a": mustJSON(t, ec2vpc.VPCRecord{VpcId: "vpc-a", CidrBlock: "10.0.0.0/16", AZ: "us-east-1a"}),
	})
	testutil.SeedKV(t, js, ec2vpc.KVBucketSubnets, map[string][]byte{
		testAcct + ".subnet-a": mustJSON(t, ec2vpc.SubnetRecord{SubnetId: "subnet-a", VpcId: "vpc-a", CidrBlock: "10.0.1.0/24", AvailabilityZone: "us-east-1a"}),
	})
	testutil.SeedKV(t, js, ec2routetable.KVBucketRouteTables, map[string][]byte{
		testAcct + ".rtb-main": mustJSON(t, ec2routetable.RouteTableRecord{RouteTableId: "rtb-main", VpcId: "vpc-a", IsMain: true}),
		testAcct + ".rtb-edge": mustJSON(t, ec2routetable.RouteTableRecord{
			RouteTableId: "rtb-edge", VpcId: "vpc-a",
			Associations: []ec2routetable.AssociationRecord{{AssociationId: "rtbassoc-1", GatewayId: "igw-a"}},
			Routes:       []ec2routetable.RouteRecord{{DestinationCidrBlock: "10.0.1.0/24", VpcEndpointId: "vpce-1"}},
		}),
	})
	intent, err := LoadIntentFromKV(context.Background(), js, "us-east-1a")
	if err != nil || intent.TopologyIncomplete != nil {
		t.Fatalf("LoadIntentFromKV = %v, incomplete %v", err, intent.TopologyIncomplete)
	}
	if len(intent.ENIRoutes) != 1 || !intent.ENIRoutes[0].Edge || intent.ENIRoutes[0].SubnetID != "" || intent.ENIRoutes[0].EndpointID != "vpce-1" {
		t.Errorf("interface routes = %+v, want one edge route to vpce-1", intent.ENIRoutes)
	}
}
