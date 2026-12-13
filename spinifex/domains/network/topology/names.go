package topology

import (
	"crypto/sha256"
	"encoding/binary"
	"strings"
)

// OVN object names form a stable contract; changes require a reconciliation migration.

// VPCRouter is the OVN logical router name for a VPC.
func VPCRouter(vpcID string) string { return "vpc-" + vpcID }

// SubnetSwitch is the OVN logical switch name for a subnet.
func SubnetSwitch(subnetID string) string { return "subnet-" + subnetID }

// SubnetRouterPort is the OVN LRP name on the VPC router that terminates the
// subnet's default gateway.
func SubnetRouterPort(subnetID string) string { return "rtr-" + subnetID }

// SubnetSwitchRouterPort is the OVN LSP (type=router) on the subnet switch
// peered with SubnetRouterPort.
func SubnetSwitchRouterPort(subnetID string) string { return "rtr-port-" + subnetID }

// Port is the OVN logical switch port name for an ENI.
func Port(portID string) string { return "port-" + portID }

// GatewayRouterPort is the OVN LRP name for the VPC's uplink/gateway port.
func GatewayRouterPort(vpcID string) string { return "gw-" + vpcID }

// GatewaySwitchPort is the OVN LSP (type=router) on the external switch
// peered with GatewayRouterPort.
func GatewaySwitchPort(vpcID string) string { return "gw-port-" + vpcID }

// GatewayChassisRedirectPort is the OVN chassisredirect Port_Binding (cr-<LRP>).
// Only this binding carries the gateway-chassis claim; the LRP binding stays chassis-less.
func GatewayChassisRedirectPort(vpcID string) string { return "cr-" + GatewayRouterPort(vpcID) }

// GatewayChassisPriority is the OVN Gateway_Chassis priority (1 to 32767) of a
// chassis for a VPC's gateway port. It depends on the pair only, so the active
// gateways spread over the chassis and every writer agrees whatever set it knows.
func GatewayChassisPriority(vpcID, chassis string) int {
	sum := sha256.Sum256([]byte(vpcID + "/" + chassis))
	return int(binary.BigEndian.Uint64(sum[:8])%32767) + 1
}

// GatewayChassisPriorities is every chassis priority of one VPC's gateway port:
// per-VPC when spread is on, else the legacy order an older build writes.
func GatewayChassisPriorities(vpcID string, chassis []string, spread bool) map[string]int {
	out := make(map[string]int, len(chassis))
	for i, c := range chassis {
		if spread {
			out[c] = GatewayChassisPriority(vpcID, c)
		} else {
			out[c] = max(20-(i*5), 1)
		}
	}
	return out
}

// GatewayFence runs a gateway priority write with whether the per-VPC order is
// active. The caller holds the level view until write returns, so a reported
// level revision means no write that used an older view is still running.
type GatewayFence func(write func(spread bool) error) error

// Run calls write through the fence; with no fence it writes the legacy order.
func (f GatewayFence) Run(write func(spread bool) error) error {
	if f == nil {
		return write(false)
	}
	return f(write)
}

// ExternalSwitchShared is the single shared external logical switch. Every VPC
// gateway router port attaches here so only one untagged localnet exists per
// physical network — multiple per-VPC localnets on one uplink collide on L2.
func ExternalSwitchShared() string { return "ext-shared" }

// ExternalLocalnetPortShared is the single localnet LSP on the shared external
// switch bridging it onto the host uplink.
func ExternalLocalnetPortShared() string { return "ext-port-shared" }

// SecurityGroupPortGroup is the OVN port group name for an SG.
// OVN names match [a-zA-Z_][a-zA-Z0-9_]*, so hyphens become underscores.
func SecurityGroupPortGroup(sgID string) string {
	return strings.ReplaceAll(sgID, "-", "_")
}

// PeeringRouterPort is the OVN LRP on vpcID's router for its end of a VPC
// peering link; the two ends name each other as peer.
func PeeringRouterPort(pcxID, vpcID string) string { return "pcx-" + pcxID + "-" + vpcID }

// TransitSwitch is the OVN-IC transit switch name used for federation.
func TransitSwitch(azID, vpcID string) string { return "ts-" + azID + "-" + vpcID }

// TransitRouterPort is the OVN-IC transit router port name.
func TransitRouterPort(azID, vpcID string) string { return "trp-" + azID + "-" + vpcID }

// NLBServiceRouter is the isolated OVN router that holds one internal NLB
// mapping's load balancer. The name scopes it to the account, VPC, subnet and VIP.
func NLBServiceRouter(accountID, vpcID, subnetID, vip string) string {
	return "nlb-" + accountID + "-" + vpcID + "-" + subnetID + "-" + vip
}

// NLBTransitSwitch joins a mapping's tenant router to its service router.
func NLBTransitSwitch(scope string) string { return scope + "-transit" }

// NLBTenantTransitPort is the tenant router's port on the transit switch.
func NLBTenantTransitPort(scope string) string { return scope + "-ten" }

// NLBServiceTransitPort is the service router's port on the transit switch.
func NLBServiceTransitPort(scope string) string { return scope + "-svc" }

// NLBServiceTargetPort is the service router's port on the target switch.
func NLBServiceTargetPort(scope string) string { return scope + "-tgt" }

// NLBSwitchPort is the router-type switch port that peers routerPort.
func NLBSwitchPort(routerPort string) string { return "lsp-" + routerPort }
