//go:build e2e

package multinode

import (
	"context"
	"fmt"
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
// that every chassis is a gateway row of each VPC with the per-VPC priority,
// and that the gateway is active on a chassis with the highest priority, so the
// active gateways spread over the hosts.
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
		t.Cleanup(func() {
			if _, err := c.EC2.DeleteVpc(&ec2.DeleteVpcInput{VpcId: aws.String(vpcID)}); err != nil {
				t.Errorf("cleanup: delete %s: %v", vpcID, err)
			}
		})

		igwOut, err := c.EC2.CreateInternetGateway(&ec2.CreateInternetGatewayInput{})
		require.NoError(t, err, "create-internet-gateway")
		igwID := aws.StringValue(igwOut.InternetGateway.InternetGatewayId)
		t.Cleanup(func() {
			if _, err := c.EC2.DetachInternetGateway(&ec2.DetachInternetGatewayInput{
				InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID),
			}); err != nil {
				t.Errorf("cleanup: detach %s from %s: %v", igwID, vpcID, err)
			}
			if _, err := c.EC2.DeleteInternetGateway(&ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String(igwID)}); err != nil {
				t.Errorf("cleanup: delete %s: %v", igwID, err)
			}
		})
		_, err = c.EC2.AttachInternetGateway(&ec2.AttachInternetGatewayInput{
			InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID),
		})
		require.NoErrorf(t, err, "attach %s to %s", igwID, vpcID)
		vpcs = append(vpcs, vpcID)
	}

	ssh := harness.NewPeerSSH()
	nb := nbEndpointList(nodes[:3])
	sb := strings.ReplaceAll(nb, ":6641", ":6642")
	run := func(cmd string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := ssh.Run(ctx, nodes[0].Addr, cmd)
		if err != nil {
			return "", fmt.Errorf("%s: %w: %s", cmd, err, out)
		}
		return string(out), nil
	}

	// The reconcile pass may still be writing the newest rows, so wait until
	// every VPC has a row for every chassis and an active binding.
	var (
		names  map[string]string
		active map[string]string
		prios  map[string]map[string]int
	)
	harness.EventuallyErr(t, func() error {
		var err error
		if names, err = chassisNames(run, sb); err != nil {
			return err
		}
		if active, err = activeGatewayChassis(run, sb, names); err != nil {
			return err
		}
		if prios, err = gatewayPriorityRows(run, nb); err != nil {
			return err
		}
		for _, vpc := range vpcs {
			if active[vpc] == "" {
				return fmt.Errorf("%s has no active gateway chassis yet", vpc)
			}
			top := 0
			for _, ch := range names {
				p, ok := prios[vpc][ch]
				if !ok {
					return fmt.Errorf("%s has no Gateway_Chassis row for %s yet", vpc, ch)
				}
				if want := topology.GatewayChassisPriority(vpc, ch); p != want {
					return fmt.Errorf("%s: chassis %s has priority %d, want %d", vpc, ch, p, want)
				}
				top = max(top, p)
			}
			// Southbound can lag the Northbound priorities, so the binding is polled too.
			if prios[vpc][active[vpc]] != top {
				return fmt.Errorf("%s is active on %s, not yet on a top-priority chassis", vpc, active[vpc])
			}
		}
		return nil
	}, 2*time.Minute, 2*time.Second)

	hosts := map[string]int{}
	for _, vpc := range vpcs {
		top := 0
		for chassis, p := range prios[vpc] {
			require.Equalf(t, topology.GatewayChassisPriority(vpc, chassis), p,
				"%s: chassis %s has priority %d, not the per-VPC value", vpc, chassis, p)
			top = max(top, p)
		}
		// OVN may pick either of two chassis that tie, so any top chassis passes.
		require.Equalf(t, top, prios[vpc][active[vpc]],
			"%s is active on %s (priority %d), not on a chassis with the top priority %d",
			vpc, active[vpc], prios[vpc][active[vpc]], top)
		hosts[active[vpc]]++
	}
	harness.Detail(t, "active_gateways_per_chassis", hosts)
}

// chassisNames maps each Southbound Chassis row UUID to its name.
func chassisNames(run func(string) (string, error), sb string) (map[string]string, error) {
	out, err := run("sudo ovn-sbctl --db=" + sb + " --timeout=20 --format=csv --data=bare --no-headings --columns=_uuid,name list Chassis")
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for l := range strings.SplitSeq(out, "\n") {
		if f := strings.Split(strings.TrimSpace(l), ","); len(f) == 2 {
			names[f[0]] = f[1]
		}
	}
	return names, nil
}

// activeGatewayChassis maps each VPC ID to the chassis its cr-gw port is
// bound to in the Southbound database.
func activeGatewayChassis(run func(string) (string, error), sb string, names map[string]string) (map[string]string, error) {
	out, err := run("sudo ovn-sbctl --db=" + sb + " --timeout=20 --format=csv --data=bare --no-headings --columns=logical_port,chassis find Port_Binding type=chassisredirect")
	if err != nil {
		return nil, err
	}
	active := map[string]string{}
	for l := range strings.SplitSeq(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) != 2 || !strings.HasPrefix(f[0], "cr-gw-") {
			continue
		}
		active[strings.TrimPrefix(f[0], "cr-gw-")] = names[f[1]]
	}
	return active, nil
}

// gatewayPriorityRows maps each VPC ID to its chassis priorities from the
// Northbound Gateway_Chassis rows, named gw-<vpc>-<chassis>.
func gatewayPriorityRows(run func(string) (string, error), nb string) (map[string]map[string]int, error) {
	out, err := run("sudo ovn-nbctl --db=" + nb + " --timeout=20 --format=csv --data=bare --no-headings --columns=name,chassis_name,priority list Gateway_Chassis")
	if err != nil {
		return nil, err
	}
	rows := map[string]map[string]int{}
	for l := range strings.SplitSeq(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) != 3 || !strings.HasPrefix(f[0], "gw-") {
			continue
		}
		vpc := strings.TrimSuffix(strings.TrimPrefix(f[0], "gw-"), "-"+f[1])
		p, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, fmt.Errorf("row %s: priority %q: %w", f[0], f[2], err)
		}
		if rows[vpc] == nil {
			rows[vpc] = map[string]int{}
		}
		rows[vpc][f[1]] = p
	}
	return rows, nil
}
