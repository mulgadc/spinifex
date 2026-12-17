package topology

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
)

func newLiveManagerForTest(t *testing.T) (Manager, *mock.Client) {
	t.Helper()
	m := mock.New()
	_ = m.Connect(context.Background())
	return NewLiveManager(m), m
}

// seedSG creates the SG's port group and returns the ID as a PortSpec.SGIDs
// value. Every ENI carries at least one SG, and EnsurePort now refuses a port
// that would land in no port group.
func seedSG(ctx context.Context, t *testing.T, mgr Manager, sgID string) []string {
	t.Helper()
	if err := mgr.EnsureSGPortGroup(ctx, sgID); err != nil {
		t.Fatalf("EnsureSGPortGroup(%s): %v", sgID, err)
	}
	return []string{sgID}
}

func TestLiveManager_EnsureVPC(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	spec := VPCSpec{
		VPCID: "vpc-mgr1",
		CIDR:  netip.MustParsePrefix("10.0.0.0/16"),
		VNI:   42,
	}
	if err := mgr.EnsureVPC(ctx, spec); err != nil {
		t.Fatalf("EnsureVPC: %v", err)
	}
	got, err := mockClient.GetLogicalRouter(ctx, VPCRouter(spec.VPCID))
	if err != nil {
		t.Fatalf("router not present: %v", err)
	}
	if got.ExternalIDs["spinifex:vpc_id"] != spec.VPCID {
		t.Errorf("vpc_id mismatch: %q", got.ExternalIDs["spinifex:vpc_id"])
	}
	if got.ExternalIDs["spinifex:cidr"] != "10.0.0.0/16" {
		t.Errorf("cidr mismatch: %q", got.ExternalIDs["spinifex:cidr"])
	}

	// Second call is a no-op (idempotent).
	if err := mgr.EnsureVPC(ctx, spec); err != nil {
		t.Fatalf("EnsureVPC second call: %v", err)
	}
}

func TestLiveManager_EnsureSubnet(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-sub", CIDR: netip.MustParsePrefix("10.1.0.0/16")}
	if err := mgr.EnsureVPC(ctx, vpc); err != nil {
		t.Fatalf("EnsureVPC: %v", err)
	}
	sub := SubnetSpec{
		SubnetID: "subnet-A",
		VPCID:    vpc.VPCID,
		CIDR:     netip.MustParsePrefix("10.1.1.0/24"),
	}
	if err := mgr.EnsureSubnet(ctx, sub); err != nil {
		t.Fatalf("EnsureSubnet: %v", err)
	}
	if _, err := mockClient.GetLogicalSwitch(ctx, SubnetSwitch(sub.SubnetID)); err != nil {
		t.Errorf("subnet switch missing: %v", err)
	}
	if _, err := mockClient.GetLogicalRouterPort(ctx, SubnetRouterPort(sub.SubnetID)); err != nil {
		t.Errorf("subnet router port missing: %v", err)
	}
	if _, err := mockClient.GetLogicalSwitchPort(ctx, SubnetSwitchRouterPort(sub.SubnetID)); err != nil {
		t.Errorf("subnet switch-side router port missing: %v", err)
	}

	if err := mgr.EnsureSubnet(ctx, sub); err != nil {
		t.Fatalf("EnsureSubnet second call: %v", err)
	}
}

func TestLiveManager_EnsurePort(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()

	vpc := VPCSpec{VPCID: "vpc-port", CIDR: netip.MustParsePrefix("10.2.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-P", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.2.1.0/24")}
	if err := mgr.EnsureVPC(ctx, vpc); err != nil {
		t.Fatalf("EnsureVPC: %v", err)
	}
	if err := mgr.EnsureSubnet(ctx, sub); err != nil {
		t.Fatalf("EnsureSubnet: %v", err)
	}

	mac, _ := net.ParseMAC("02:00:00:00:00:01")
	port := PortSpec{
		PortID:    "eni-1",
		SubnetID:  sub.SubnetID,
		VPCID:     vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.2.1.10"),
		MAC:       mac,
		SGIDs:     seedSG(ctx, t, mgr, "sg-port"),
	}
	if err := mgr.EnsurePort(ctx, port); err != nil {
		t.Fatalf("EnsurePort: %v", err)
	}
	got, err := mockClient.GetLogicalSwitchPort(ctx, Port(port.PortID))
	if err != nil {
		t.Fatalf("port LSP missing: %v", err)
	}
	if got.ExternalIDs["spinifex:eni_id"] != port.PortID {
		t.Errorf("eni_id mismatch: %q", got.ExternalIDs["spinifex:eni_id"])
	}
	if len(got.Addresses) != 1 || got.Addresses[0] != "02:00:00:00:00:01 10.2.1.10" {
		t.Errorf("addresses mismatch: %v", got.Addresses)
	}

	if err := mgr.EnsurePort(ctx, port); err != nil {
		t.Fatalf("EnsurePort second call: %v", err)
	}
}

// TestLiveManager_EnsurePort_SuppressDHCP proves a statically-addressed ENI's
// LSP never gets dhcpv4_options, while an ordinary ENI on the same subnet
// still does — the guest's dhcpcd must never take a lease on the static NIC.
func TestLiveManager_EnsurePort_SuppressDHCP(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()

	vpc := VPCSpec{VPCID: "vpc-nodhcp", CIDR: netip.MustParsePrefix("10.7.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-nodhcp", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.7.1.0/24")}
	if err := mgr.EnsureVPC(ctx, vpc); err != nil {
		t.Fatalf("EnsureVPC: %v", err)
	}
	if err := mgr.EnsureSubnet(ctx, sub); err != nil {
		t.Fatalf("EnsureSubnet: %v", err)
	}

	sgIDs := seedSG(ctx, t, mgr, "sg-nodhcp")
	dhcpMAC, _ := net.ParseMAC("02:00:00:00:02:01")
	dhcpPort := PortSpec{
		PortID: "eni-dhcp", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.7.1.10"), MAC: dhcpMAC,
		SGIDs: sgIDs,
	}
	if err := mgr.EnsurePort(ctx, dhcpPort); err != nil {
		t.Fatalf("EnsurePort(dhcp): %v", err)
	}
	dhcpLSP, err := mockClient.GetLogicalSwitchPort(ctx, Port(dhcpPort.PortID))
	if err != nil {
		t.Fatalf("dhcp port LSP missing: %v", err)
	}
	if dhcpLSP.Dhcpv4Options == nil {
		t.Errorf("ordinary ENI's LSP must carry dhcpv4_options")
	}

	staticMAC, _ := net.ParseMAC("02:00:00:00:02:02")
	staticPort := PortSpec{
		PortID: "eni-static", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.7.1.11"), MAC: staticMAC,
		SGIDs: sgIDs, SuppressDHCP: true,
	}
	if err := mgr.EnsurePort(ctx, staticPort); err != nil {
		t.Fatalf("EnsurePort(static): %v", err)
	}
	staticLSP, err := mockClient.GetLogicalSwitchPort(ctx, Port(staticPort.PortID))
	if err != nil {
		t.Fatalf("static port LSP missing: %v", err)
	}
	if staticLSP.Dhcpv4Options != nil {
		t.Errorf("SuppressDHCP ENI's LSP must not carry dhcpv4_options, got %q", *staticLSP.Dhcpv4Options)
	}
}

func TestLiveManager_DeletePort(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-dp", CIDR: netip.MustParsePrefix("10.3.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-DP", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.3.1.0/24")}
	_ = mgr.EnsureVPC(ctx, vpc)
	_ = mgr.EnsureSubnet(ctx, sub)
	mac, _ := net.ParseMAC("02:00:00:00:00:02")
	port := PortSpec{
		PortID: "eni-DP", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.3.1.5"), MAC: mac,
		SGIDs: seedSG(ctx, t, mgr, "sg-dp"),
	}
	if err := mgr.EnsurePort(ctx, port); err != nil {
		t.Fatalf("EnsurePort: %v", err)
	}
	if err := mgr.DeletePort(ctx, port); err != nil {
		t.Fatalf("DeletePort: %v", err)
	}
	if _, err := mockClient.GetLogicalSwitchPort(ctx, Port(port.PortID)); err == nil {
		t.Fatal("expected LSP to be gone after DeletePort")
	}
}

// TestLiveManager_DeletePort_AlreadyAbsentIsNoop proves DeletePort is
// idempotent: a retry (or a race with the reconciler's orphan prune) against
// an already-gone LSP must not error, matching how the codebase treats
// already-gone resources elsewhere (e.g. DetachAndDeleteENI).
func TestLiveManager_DeletePort_AlreadyAbsentIsNoop(t *testing.T) {
	mgr, _ := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-dp2", CIDR: netip.MustParsePrefix("10.5.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-DP2", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.5.1.0/24")}
	_ = mgr.EnsureVPC(ctx, vpc)
	_ = mgr.EnsureSubnet(ctx, sub)
	port := PortSpec{PortID: "eni-never-created", SubnetID: sub.SubnetID, VPCID: vpc.VPCID}

	if err := mgr.DeletePort(ctx, port); err != nil {
		t.Fatalf("DeletePort on an absent LSP must be a no-op, got: %v", err)
	}

	// A second delete of a port that WAS created, once it's gone, is also a no-op.
	mac, _ := net.ParseMAC("02:00:00:00:00:03")
	port2 := PortSpec{
		PortID: "eni-DP2", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.5.1.5"), MAC: mac,
		SGIDs: seedSG(ctx, t, mgr, "sg-dp2"),
	}
	if err := mgr.EnsurePort(ctx, port2); err != nil {
		t.Fatalf("EnsurePort: %v", err)
	}
	if err := mgr.DeletePort(ctx, port2); err != nil {
		t.Fatalf("first DeletePort: %v", err)
	}
	if err := mgr.DeletePort(ctx, port2); err != nil {
		t.Fatalf("repeat DeletePort on an already-deleted LSP must be a no-op, got: %v", err)
	}
}

// TestLiveManager_DeletePort_ThenRecreateSameIP_NoDuplicateLSP covers the
// teardown+recreate-on-the-same-IP scenario: after DeletePort removes the
// old ENI's LSP, a new ENI can EnsurePort the same private IP and OVN NB
// ends up with exactly one LSP carrying that address, not two.
func TestLiveManager_DeletePort_ThenRecreateSameIP_NoDuplicateLSP(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-reuse", CIDR: netip.MustParsePrefix("172.31.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-reuse", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("172.31.0.0/24")}
	_ = mgr.EnsureVPC(ctx, vpc)
	_ = mgr.EnsureSubnet(ctx, sub)

	sgIDs := seedSG(ctx, t, mgr, "sg-reuse")
	oldMAC, _ := net.ParseMAC("02:00:00:00:01:01")
	oldPort := PortSpec{
		PortID: "eni-old", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("172.31.0.4"), MAC: oldMAC,
		SGIDs: sgIDs,
	}
	if err := mgr.EnsurePort(ctx, oldPort); err != nil {
		t.Fatalf("EnsurePort(old): %v", err)
	}
	if err := mgr.DeletePort(ctx, oldPort); err != nil {
		t.Fatalf("DeletePort(old): %v", err)
	}

	newMAC, _ := net.ParseMAC("02:00:00:00:01:02")
	newPort := PortSpec{
		PortID: "eni-new", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("172.31.0.4"), MAC: newMAC,
		SGIDs: sgIDs,
	}
	if err := mgr.EnsurePort(ctx, newPort); err != nil {
		t.Fatalf("EnsurePort(new): %v", err)
	}

	lsps, err := mockClient.ListLogicalSwitchPorts(ctx)
	if err != nil {
		t.Fatalf("ListLogicalSwitchPorts: %v", err)
	}
	matching := 0
	for _, lsp := range lsps {
		for _, addr := range lsp.Addresses {
			if addr == newMAC.String()+" 172.31.0.4" || addr == oldMAC.String()+" 172.31.0.4" {
				matching++
			}
		}
	}
	if matching != 1 {
		t.Fatalf("expected exactly one LSP carrying 172.31.0.4, found %d", matching)
	}
	if _, err := mockClient.GetLogicalSwitchPort(ctx, Port(oldPort.PortID)); err == nil {
		t.Fatal("old ENI's LSP must be gone after DeletePort")
	}
	if _, err := mockClient.GetLogicalSwitchPort(ctx, Port(newPort.PortID)); err != nil {
		t.Fatalf("new ENI's LSP must exist: %v", err)
	}
}

func TestLiveManager_DeleteSubnetAndVPC(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-del", CIDR: netip.MustParsePrefix("10.4.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-del", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.4.1.0/24")}
	_ = mgr.EnsureVPC(ctx, vpc)
	_ = mgr.EnsureSubnet(ctx, sub)

	if err := mgr.DeleteSubnet(ctx, sub); err != nil {
		t.Fatalf("DeleteSubnet: %v", err)
	}
	if _, err := mockClient.GetLogicalSwitch(ctx, SubnetSwitch(sub.SubnetID)); err == nil {
		t.Fatal("expected subnet switch to be gone")
	}

	if err := mgr.DeleteVPC(ctx, vpc.VPCID); err != nil {
		t.Fatalf("DeleteVPC: %v", err)
	}
	if _, err := mockClient.GetLogicalRouter(ctx, VPCRouter(vpc.VPCID)); err == nil {
		t.Fatal("expected VPC router to be gone")
	}
}

func TestLiveManager_EnsureSGPortGroup(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()

	if err := mgr.EnsureSGPortGroup(ctx, "sg-pg1"); err != nil {
		t.Fatalf("EnsureSGPortGroup: %v", err)
	}
	pg, err := mockClient.GetPortGroup(ctx, SecurityGroupPortGroup("sg-pg1"))
	if err != nil {
		t.Fatalf("port group not present: %v", err)
	}
	if pg.Name != SecurityGroupPortGroup("sg-pg1") {
		t.Errorf("port group name mismatch: %q", pg.Name)
	}

	// Idempotent: second call must not fail or churn state.
	if err := mgr.EnsureSGPortGroup(ctx, "sg-pg1"); err != nil {
		t.Fatalf("EnsureSGPortGroup second call: %v", err)
	}
}

func TestLiveManager_DeleteSGPortGroup(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()

	if err := mgr.EnsureSGPortGroup(ctx, "sg-del1"); err != nil {
		t.Fatalf("EnsureSGPortGroup: %v", err)
	}
	if err := mgr.DeleteSGPortGroup(ctx, "sg-del1"); err != nil {
		t.Fatalf("DeleteSGPortGroup: %v", err)
	}
	if _, err := mockClient.GetPortGroup(ctx, SecurityGroupPortGroup("sg-del1")); err == nil {
		t.Fatalf("port group still present after delete")
	}

	// Idempotent on already-absent.
	if err := mgr.DeleteSGPortGroup(ctx, "sg-del1"); err != nil {
		t.Fatalf("DeleteSGPortGroup second call: %v", err)
	}
}

func TestLiveManager_DeleteSGPortGroupByName(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()

	pgName := SecurityGroupPortGroup("sg-del-byname")
	if err := mockClient.CreatePortGroup(ctx, pgName, nil); err != nil {
		t.Fatalf("seed port group: %v", err)
	}
	if err := mgr.DeleteSGPortGroupByName(ctx, pgName); err != nil {
		t.Fatalf("DeleteSGPortGroupByName: %v", err)
	}
	if _, err := mockClient.GetPortGroup(ctx, pgName); err == nil {
		t.Fatalf("port group still present after delete-by-name")
	}

	// Idempotent on already-absent.
	if err := mgr.DeleteSGPortGroupByName(ctx, pgName); err != nil {
		t.Fatalf("DeleteSGPortGroupByName second call: %v", err)
	}

	// Empty pgName rejected.
	if err := mgr.DeleteSGPortGroupByName(ctx, ""); err == nil {
		t.Fatalf("DeleteSGPortGroupByName: empty pgName must error")
	}
}

func TestLiveManager_SetPortSecurityGroups(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-sg", CIDR: netip.MustParsePrefix("10.5.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-sg", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.5.1.0/24")}
	_ = mgr.EnsureVPC(ctx, vpc)
	_ = mgr.EnsureSubnet(ctx, sub)

	if err := mockClient.CreatePortGroup(ctx, SecurityGroupPortGroup("sg-A"), nil); err != nil {
		t.Fatalf("seed port group: %v", err)
	}

	mac, _ := net.ParseMAC("02:00:00:00:00:03")
	port := PortSpec{
		PortID: "eni-sg", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.5.1.7"), MAC: mac,
		SGIDs: []string{"sg-A"},
	}
	if err := mgr.EnsurePort(ctx, port); err != nil {
		t.Fatalf("EnsurePort: %v", err)
	}

	if err := mockClient.CreatePortGroup(ctx, SecurityGroupPortGroup("sg-B"), nil); err != nil {
		t.Fatalf("seed port group B: %v", err)
	}
	if err := mgr.SetPortSecurityGroups(ctx, port.PortID, []string{"sg-B"}); err != nil {
		t.Fatalf("SetPortSecurityGroups: %v", err)
	}
	names, err := mockClient.ListPortGroupsForPort(ctx, Port(port.PortID))
	if err != nil {
		t.Fatalf("ListPortGroupsForPort: %v", err)
	}
	if len(names) != 1 || names[0] != SecurityGroupPortGroup("sg-B") {
		t.Errorf("expected only sg-B membership, got %v", names)
	}
}

// Every SG ACL, including the priority 900/800 default-denies, is attached to a
// port group, so a port in none of them is unrestricted. EnsurePort must refuse
// to create one and SetPortSecurityGroups must refuse to strip a live one bare.
func TestLiveManager_NoSecurityGroupsIsRefused(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-nosg", CIDR: netip.MustParsePrefix("10.9.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-nosg", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.9.1.0/24")}
	_ = mgr.EnsureVPC(ctx, vpc)
	_ = mgr.EnsureSubnet(ctx, sub)

	mac, _ := net.ParseMAC("02:00:00:00:09:01")
	bare := PortSpec{
		PortID: "eni-bare", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.9.1.5"), MAC: mac,
	}
	if err := mgr.EnsurePort(ctx, bare); err == nil {
		t.Error("EnsurePort with no SGs must fail: the LSP would match no SG ACL")
	}
	if _, err := mockClient.GetLogicalSwitchPort(ctx, Port(bare.PortID)); err == nil {
		t.Error("refused EnsurePort must leave no LSP behind")
	}

	live := PortSpec{
		PortID: "eni-live", SubnetID: sub.SubnetID, VPCID: vpc.VPCID,
		PrivateIP: netip.MustParseAddr("10.9.1.6"), MAC: mac,
		SGIDs: seedSG(ctx, t, mgr, "sg-nosg"),
	}
	if err := mgr.EnsurePort(ctx, live); err != nil {
		t.Fatalf("EnsurePort: %v", err)
	}
	if err := mgr.SetPortSecurityGroups(ctx, live.PortID, nil); err == nil {
		t.Error("SetPortSecurityGroups with no SGs must fail: it would strip the port bare")
	}
	names, err := mockClient.ListPortGroupsForPort(ctx, Port(live.PortID))
	if err != nil {
		t.Fatalf("ListPortGroupsForPort: %v", err)
	}
	if len(names) != 1 || names[0] != SecurityGroupPortGroup("sg-nosg") {
		t.Errorf("live port must keep its membership, got %v", names)
	}
}

func TestLiveManager_WithDNSServer(t *testing.T) {
	mockClient := mock.New()
	_ = mockClient.Connect(context.Background())
	mgr := NewLiveManager(mockClient, WithDNSServer(func() string { return "{10.0.0.2}" }))
	ctx := context.Background()
	_ = mgr.EnsureVPC(ctx, VPCSpec{VPCID: "vpc-dns", CIDR: netip.MustParsePrefix("10.6.0.0/16")})
	_ = mgr.EnsureSubnet(ctx, SubnetSpec{SubnetID: "subnet-dns", VPCID: "vpc-dns", CIDR: netip.MustParsePrefix("10.6.1.0/24")})
	opts, err := mockClient.FindDHCPOptionsByExternalID(ctx, "spinifex:subnet_id", "subnet-dns")
	if err != nil {
		t.Fatalf("DHCPOptions missing: %v", err)
	}
	if opts.Options["dns_server"] != "{10.0.0.2}" {
		t.Errorf("dns_server = %q, want {10.0.0.2}", opts.Options["dns_server"])
	}
}

func TestSubnetGatewayCIDR(t *testing.T) {
	cases := []struct {
		cidr   string
		wantIP string
		bits   int
	}{
		{"10.0.1.0/24", "10.0.1.1", 24},
		{"192.168.0.0/16", "192.168.0.1", 16},
		{"172.16.0.0/20", "172.16.0.1", 20},
		{"172.31.0.0/28", "172.31.0.1", 28},
	}
	for _, tc := range cases {
		t.Run(tc.cidr, func(t *testing.T) {
			gw, bits, err := SubnetGatewayCIDR(netip.MustParsePrefix(tc.cidr))
			if err != nil {
				t.Fatalf("SubnetGatewayCIDR: %v", err)
			}
			if gw != tc.wantIP || bits != tc.bits {
				t.Errorf("got (%q, %d), want (%q, %d)", gw, bits, tc.wantIP, tc.bits)
			}
		})
	}
}

func TestSubnetGatewayCIDR_IPv6Rejected(t *testing.T) {
	if _, _, err := SubnetGatewayCIDR(netip.MustParsePrefix("2001:db8::/32")); err == nil {
		t.Fatal("expected error for IPv6 prefix")
	}
}

// EnsurePort cannot see the external guard, so it sets the full lock even for
// a port with the check disabled.
func TestLiveManager_EnsurePort_DisabledCheckKeepsFullLock(t *testing.T) {
	mgr, mockClient := newLiveManagerForTest(t)
	ctx := context.Background()
	vpc := VPCSpec{VPCID: "vpc-sdc", CIDR: netip.MustParsePrefix("10.2.0.0/16")}
	sub := SubnetSpec{SubnetID: "subnet-sdc", VPCID: vpc.VPCID, CIDR: netip.MustParsePrefix("10.2.1.0/24")}
	if err := mgr.EnsureVPC(ctx, vpc); err != nil {
		t.Fatalf("EnsureVPC: %v", err)
	}
	if err := mgr.EnsureSubnet(ctx, sub); err != nil {
		t.Fatalf("EnsureSubnet: %v", err)
	}
	mac, _ := net.ParseMAC("02:00:00:00:00:07")
	port := PortSpec{
		PortID: "eni-sdc", SubnetID: sub.SubnetID, VPCID: vpc.VPCID, PrivateIP: netip.MustParseAddr("10.2.1.7"),
		MAC: mac, SGIDs: seedSG(ctx, t, mgr, "sg-sdc"), SourceDestCheckDisabled: true,
	}
	if err := mgr.EnsurePort(ctx, port); err != nil {
		t.Fatalf("EnsurePort: %v", err)
	}
	got, err := mockClient.GetLogicalSwitchPort(ctx, Port(port.PortID))
	if err != nil {
		t.Fatalf("port LSP missing: %v", err)
	}
	if len(got.PortSecurity) != 1 || got.PortSecurity[0] != "02:00:00:00:00:07 10.2.1.7" {
		t.Errorf("port_security = %v, want the full lock", got.PortSecurity)
	}
}

func TestPortLock(t *testing.T) {
	t.Parallel()
	mac, _ := net.ParseMAC("02:00:00:00:00:08")
	spec := PortSpec{MAC: mac, PrivateIP: netip.MustParseAddr("10.2.1.8")}
	full, macOnly := "02:00:00:00:00:08 10.2.1.8", "02:00:00:00:00:08"
	for _, tc := range []struct {
		disabled, guarded bool
		want              string
	}{
		{false, false, full}, {false, true, full}, {true, false, full}, {true, true, macOnly},
	} {
		spec.SourceDestCheckDisabled = tc.disabled
		if got := PortLock(spec, tc.guarded); len(got) != 1 || got[0] != tc.want {
			t.Errorf("PortLock(disabled=%v, guarded=%v) = %v, want [%s]", tc.disabled, tc.guarded, got, tc.want)
		}
	}
}
