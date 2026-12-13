//go:build e2e

package multinode

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

const gatewaySpreadVPCs = 6

// runGatewaySpread attaches an internet gateway to several VPCs and asserts
// that each gateway port is written with the per-VPC priorities and is active
// on its highest-priority chassis, so the active gateways spread over the hosts
// instead of all landing on the first chassis the Southbound lists.
func runGatewaySpread(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Multinode — VPC gateway spread")
	c := fix.AWS
	nodes := fix.Cluster.Nodes
	require.GreaterOrEqualf(t, len(nodes), 3, "gateway spread needs a 3-node cluster, have %d", len(nodes))

	var vpcs []string
	for i := range gatewaySpreadVPCs {
		cidr := "10." + strconv.Itoa(150+i) + ".0.0/16"
		vpcOut, err := c.EC2.CreateVpc(&ec2.CreateVpcInput{CidrBlock: aws.String(cidr)})
		require.NoErrorf(t, err, "create-vpc %s", cidr)
		vpcID := aws.StringValue(vpcOut.Vpc.VpcId)
		t.Cleanup(func() { _, _ = c.EC2.DeleteVpc(&ec2.DeleteVpcInput{VpcId: aws.String(vpcID)}) })

		igwOut, err := c.EC2.CreateInternetGateway(&ec2.CreateInternetGatewayInput{})
		require.NoError(t, err, "create-internet-gateway")
		igwID := aws.StringValue(igwOut.InternetGateway.InternetGatewayId)
		t.Cleanup(func() {
			_, _ = c.EC2.DetachInternetGateway(&ec2.DetachInternetGatewayInput{
				InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID),
			})
			_, _ = c.EC2.DeleteInternetGateway(&ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String(igwID)})
		})
		_, err = c.EC2.AttachInternetGateway(&ec2.AttachInternetGatewayInput{
			InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID),
		})
		require.NoErrorf(t, err, "attach %s to %s", igwID, vpcID)
		vpcs = append(vpcs, vpcID)
	}

	ssh := harness.NewPeerSSH()
	dbNodes := nodes[:3]
	nb := nbEndpointList(dbNodes)
	sb := strings.ReplaceAll(nb, ":6641", ":6642")
	run := func(cmd string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := ssh.Run(ctx, nodes[0].Addr, cmd)
		require.NoErrorf(t, err, "%s: %s", cmd, out)
		return string(out)
	}

	// The reconcile pass may still be binding the newest ports, so wait for
	// every VPC to have an active chassis before reading the placement.
	var active map[string]string
	require.Eventuallyf(t, func() bool {
		active = activeGatewayChassis(run, sb)
		for _, vpc := range vpcs {
			if active[vpc] == "" {
				return false
			}
		}
		return true
	}, 2*time.Minute, 2*time.Second, "not every VPC gateway port became active")

	prios := gatewayPriorityRows(run, nb)
	hosts := map[string]int{}
	for _, vpc := range vpcs {
		rows := prios[vpc]
		require.NotEmptyf(t, rows, "%s has no Gateway_Chassis rows", vpc)
		want, wantPrio := "", 0
		for chassis, p := range rows {
			require.Equalf(t, topology.GatewayChassisPriority(vpc, chassis), p,
				"%s: chassis %s has priority %d, not the per-VPC value", vpc, chassis, p)
			if p > wantPrio {
				want, wantPrio = chassis, p
			}
		}
		require.Equalf(t, want, active[vpc], "%s is active on %s, not on its highest-priority chassis %s", vpc, active[vpc], want)
		hosts[active[vpc]]++
	}
	harness.Detail(t, "active_gateways_per_chassis", hosts)
}

// activeGatewayChassis maps each VPC ID to the chassis name its cr-gw port is
// bound to in the Southbound database.
func activeGatewayChassis(run func(string) string, sb string) map[string]string {
	names := map[string]string{}
	for _, l := range strings.Split(run("sudo ovn-sbctl --db="+sb+" --timeout=20 --format=csv --data=bare --no-headings --columns=_uuid,name list Chassis"), "\n") {
		if f := strings.Split(strings.TrimSpace(l), ","); len(f) == 2 {
			names[f[0]] = f[1]
		}
	}
	out := map[string]string{}
	for _, l := range strings.Split(run("sudo ovn-sbctl --db="+sb+" --timeout=20 --format=csv --data=bare --no-headings --columns=logical_port,chassis find Port_Binding type=chassisredirect"), "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) != 2 || !strings.HasPrefix(f[0], "cr-gw-") {
			continue
		}
		out[strings.TrimPrefix(f[0], "cr-gw-")] = names[f[1]]
	}
	return out
}

// gatewayPriorityRows maps each VPC ID to its chassis priorities from the
// Northbound Gateway_Chassis rows, named gw-<vpc>-<chassis>.
func gatewayPriorityRows(run func(string) string, nb string) map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, l := range strings.Split(run("sudo ovn-nbctl --db="+nb+" --timeout=20 --format=csv --data=bare --no-headings --columns=name,chassis_name,priority list Gateway_Chassis"), "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) != 3 || !strings.HasPrefix(f[0], "gw-") {
			continue
		}
		vpc := strings.TrimSuffix(strings.TrimPrefix(f[0], "gw-"), "-"+f[1])
		p, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		if out[vpc] == nil {
			out[vpc] = map[string]int{}
		}
		out[vpc][f[1]] = p
	}
	return out
}
