package reconcile

import (
	"errors"
	"net"
	"net/netip"
	"strings"

	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2natgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2projection "github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	ec2vpcpeering "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcpeering"
)

// The usable* checks hold, for each record kind, every field an apply stage
// reads. A record that fails one is present but unusable, which makes intent
// incomplete; read as it is, it would drive a create, delete or replace.

func usableVPC(r *ec2vpc.VPCRecord) error {
	if r.VpcId == "" {
		return errors.New("no VPC ID")
	}
	if !validPrefix(r.CidrBlock) {
		return errors.New("CIDR does not parse")
	}
	return nil
}

// usableSubnet allows an empty zone: CreateSubnet stores the zone the caller
// names, and a subnet with none only gets no zone-filtered reroute.
func usableSubnet(r *ec2vpc.SubnetRecord) error {
	switch {
	case r.SubnetId == "" || r.VpcId == "":
		return errors.New("no subnet or VPC ID")
	case !validPrefix(r.CidrBlock):
		return errors.New("CIDR does not parse")
	}
	return nil
}

func usableSG(r *ec2vpc.SecurityGroupRecord) error {
	if r.GroupId == "" || r.VpcId == "" {
		return errors.New("no group or VPC ID")
	}
	for _, rules := range [][]ec2vpc.SGRule{r.IngressRules, r.EgressRules} {
		for _, rule := range rules {
			switch {
			case rule.IpProtocol == "":
				return errors.New("a rule names no protocol")
			case rule.CidrIp == "" && rule.CidrIpv6 == "" && rule.SourceSG == "" && rule.PrefixListId == "":
				return errors.New("a rule names no peer")
			case rule.CidrIp != "" && !validPrefix(rule.CidrIp):
				return errors.New("a rule's CIDR does not parse")
			}
		}
	}
	return nil
}

func usableENI(r *ec2vpc.ENIRecord) error {
	switch {
	case r.NetworkInterfaceId == "" || r.VpcId == "" || r.SubnetId == "":
		return errors.New("no ENI, VPC or subnet ID")
	case len(r.SecurityGroupIds) == 0:
		return errors.New("no security group")
	case !validAddr(r.PrivateIpAddress):
		return errors.New("private address does not parse")
	case !validMAC(r.MacAddress):
		return errors.New("MAC does not parse")
	case r.PublicIpAddress != "" && !validAddr(r.PublicIpAddress):
		return errors.New("public address does not parse")
	}
	return nil
}

// usableIGW allows an empty VPC ID: that is a detached gateway. Every writer
// stores the state "available", so any other value is damage.
func usableIGW(r *ec2igw.IGWRecord) error {
	switch {
	case r.InternetGatewayId == "" || r.State == "":
		return errors.New("no gateway ID or state")
	case !strings.EqualFold(r.State, "available"):
		return errors.New("unknown state")
	}
	return nil
}

// usableEIP checks an associated address that is not a NAT gateway's; a NAT
// gateway's snat comes from its own record. An empty MAC is the older
// centralised form and stays valid.
func usableEIP(r *ec2eip.EIPRecord) error {
	if r.AllocationId == "" || r.State == "" {
		return errors.New("no allocation ID or state")
	}
	if !strings.EqualFold(r.State, "allocated") && !strings.EqualFold(r.State, "associated") {
		return errors.New("unknown state")
	}
	if !strings.EqualFold(r.State, "associated") || r.NatGatewayId != "" {
		return nil
	}
	switch {
	case r.VpcId == "" || r.ENIId == "":
		return errors.New("associated with no VPC or ENI")
	case !validAddr(r.PublicIp) || !validAddr(r.PrivateIp):
		return errors.New("an address does not parse")
	case r.MacAddress != "" && !validMAC(r.MacAddress):
		return errors.New("MAC does not parse")
	}
	return nil
}

// usableRouteTable leaves the route destination prefix unchecked: it is
// tenant input, and a prefix that does not parse matches nothing.
func usableRouteTable(r *ec2routetable.RouteTableRecord) error {
	if r.RouteTableId == "" || r.VpcId == "" {
		return errors.New("no route table or VPC ID")
	}
	for _, a := range r.Associations {
		if a.SubnetId == "" && !a.Main {
			return errors.New("an association names neither a subnet nor the main table")
		}
	}
	for _, route := range r.Routes {
		if route.GatewayId == "" && route.NatGatewayId == "" && route.VpcPeeringConnectionId == "" && route.TransitGatewayId == "" {
			return errors.New("a route names no target")
		}
	}
	return nil
}

func usableNATGW(r *ec2natgw.NatGatewayRecord) error {
	if r.NatGatewayId == "" || r.State == "" {
		return errors.New("no NAT gateway ID or state")
	}
	if !strings.EqualFold(r.State, "available") {
		return nil
	}
	if r.VpcId == "" || !validAddr(r.PublicIp) {
		return errors.New("available with no VPC or a public address that does not parse")
	}
	return nil
}

// peeringStates are the states the peering store writes.
var peeringStates = map[string]bool{
	ec2vpcpeering.StateInitiatingRequest: true, ec2vpcpeering.StatePendingAcceptance: true,
	ec2vpcpeering.StateProvisioning: true, ec2vpcpeering.StateActive: true,
	ec2vpcpeering.StateFailed: true, ec2vpcpeering.StateRejected: true,
	ec2vpcpeering.StateExpired: true, ec2vpcpeering.StateDeleted: true,
	ec2vpcpeering.StateDeleting: true,
}

// peeringIdentity holds what every AZ reads from a connection, its own or not.
func peeringIdentity(c *ec2projection.PeeringConnection) error {
	switch {
	case c.ID == "" || c.RequesterVPC == "" || c.AccepterVPC == "" || c.Status == "":
		return errors.New("no ID, endpoint VPC or status")
	case !peeringStates[c.Status]:
		return errors.New("unknown status")
	}
	return nil
}

// usablePeering requires a linked connection's ranges and link addresses,
// which are what its routes and link are built from.
func usablePeering(c *ec2projection.PeeringConnection) error {
	switch err := peeringIdentity(c); {
	case err != nil:
		return err
	case c.LinkPrefix != "" && (!c.RequesterAddr.Is4() || !c.AccepterAddr.Is4()):
		return errors.New("link prefix does not parse")
	case c.Linked && (!c.RequesterCIDR.IsValid() || !c.AccepterCIDR.IsValid()):
		return errors.New("linked with a range that does not parse")
	case c.Linked && !c.RequesterAddr.Is4():
		return errors.New("linked with no link prefix")
	}
	return nil
}

func usableTransitGateway(gw *ec2projection.TransitGateway) error {
	if gw.ID == "" || gw.AccountID == "" || gw.State == "" {
		return errors.New("no ID, account or state")
	}
	return nil
}

// attachmentIdentity holds what every AZ reads from an attachment, its own or not.
func attachmentIdentity(a *ec2projection.TransitGatewayAttachment) error {
	if a.ID == "" || a.AccountID == "" || a.TransitGatewayID == "" || a.VpcID == "" || a.State == "" {
		return errors.New("no ID, account, gateway, VPC or state")
	}
	return nil
}

// usableAttachment allows a pending attachment with no link prefix: the
// reconciler has not taken its link yet.
func usableAttachment(a *ec2projection.TransitGatewayAttachment) error {
	linked := a.VPCAddr.Is4() && a.TGWAddr.Is4()
	switch err := attachmentIdentity(a); {
	case err != nil:
		return err
	case a.LinkPrefix != "" && !linked:
		return errors.New("link prefix does not parse")
	case a.Available && !linked:
		return errors.New("available with no link")
	case (a.Pending || a.Available) && len(a.SubnetIDs) == 0:
		return errors.New("no subnet")
	}
	return nil
}

// keyNames reports whether a record's ID is the resource its account-scoped key
// stands for. A record that names another resource has lost its identity.
func keyNames(key, id string) bool {
	return id != "" && (key == id || strings.HasSuffix(key, "."+id))
}

// foreign reports a record whose VPC is set and not local. Loaders test it before
// the usable* checks, so a bad field in another AZ's record does not stop this
// AZ; a record with no VPC is still checked and makes intent incomplete.
func foreign(localVPCs map[string]struct{}, vpcID string) bool {
	if vpcID == "" {
		return false
	}
	_, ok := localVPCs[vpcID]
	return !ok
}

func validAddr(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

func validPrefix(s string) bool {
	_, err := netip.ParsePrefix(s)
	return err == nil
}

func validMAC(s string) bool {
	_, err := net.ParseMAC(s)
	return err == nil
}
