//go:build e2e

// Package vpcegress proves that a new VPC reaches outside addresses through
// its NAT gateway whatever the upstream router does with ARP from the VPC
// gateway port. It runs on the spinifex node, because it reads OVN state.
package vpcegress

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	vpcCIDR     = "10.231.0.0/16"
	pubCIDR     = "10.231.1.0/24"
	privateCIDR = "10.231.2.0/24"

	// The gateway port's own /30 peer; ARP for it never leaves the port.
	linkLocalNexthop = "169.254.0.2"

	egressTarget = "1.1.1.1"

	verdictBudget  = 8 * time.Minute
	convergeBudget = time.Minute
)

// probeUserData reports internet egress and Spinifex API reachability on the
// serial console, the only channel back from a guest with no public address.
// Each verdict needs a TLS handshake; cloud-init guarantees python3.
func probeUserData(apiHost string, apiPort int) string {
	return fmt.Sprintf(`#!/bin/bash
probe() {
  python3 -c 'import socket, ssl, sys
s = ssl._create_unverified_context().wrap_socket(socket.create_connection((sys.argv[1], int(sys.argv[2])), 5))
s.close()' "$1" "$2" 2>/dev/null
}
check() {
  verdict=FAIL
  for i in $(seq 1 24); do
    if probe "$2" "$3"; then verdict=OK; break; fi
    sleep 5
  done
  echo "VPCEGRESS-$1-$verdict" | tee /dev/console
}
check EGRESS %s 443 &
check API %s %d &
wait
`, egressTarget, apiHost, apiPort)
}

// Verifies: Q-98, Q-275.2.
func TestVPCEgress(t *testing.T) {
	env := harness.LoadEnv(t)
	if env.Mode != harness.ModeSingle {
		t.Skipf("vpcegress reads OVN state on this node and runs on a single node (mode=%s)", env.Mode)
	}
	harness.SkipIfNoOVN(t)
	require.NotEmpty(t, env.WANHost, "the API probe needs the node's public address (SPINIFEX_WAN_IP)")

	c := harness.NewAWSClient(t, env)
	fx, err := harness.NewProcessFixture(c)
	require.NoError(t, err, "harness fixture init")
	t.Cleanup(func() {
		if err := fx.Close(); err != nil {
			t.Errorf("e2e teardown: %v", err)
		}
	})
	artifacts := harness.ArtifactDir(t, env)

	harness.Phase(t, "VPC egress: VPC, private subnet, IGW and NAT gateway")
	vpcID := harness.CreateVPC(t, c, vpcCIDR)
	gwPort := "gw-" + vpcID
	// Registered first so it runs last, after the teardown below.
	t.Cleanup(func() {
		harness.EventuallyErr(t, func() error {
			if rows := strings.TrimSpace(harness.OvnNbctl(t, "--bare", "--columns=_uuid", "find", "static_mac_binding", "logical_port="+gwPort)); rows != "" {
				return fmt.Errorf("static MAC binding rows for %s remain after teardown: %s", gwPort, rows)
			}
			return nil
		}, time.Minute, 5*time.Second)
	})
	t.Cleanup(func() { harness.DeleteVPC(t, c, vpcID) })
	privID := harness.CreateSubnet(t, c, vpcID, privateCIDR)
	t.Cleanup(func() { harness.DeleteSubnet(t, c, privID) })
	eg := harness.CreateWorkerEgress(t, c, vpcID, privID, pubCIDR)
	t.Cleanup(func() { harness.DeleteWorkerEgress(t, c, eg) })

	harness.Phase(t, "VPC egress: the gateway port has a static binding for its nexthop")
	// The attach converges in vpcd after the API returns.
	var nexthop string
	harness.EventuallyErr(t, func() error {
		nexthop = harness.OvnNbctl(t, "--bare", "--columns=nexthop", "find", "logical_router_static_route",
			`ip_prefix="0.0.0.0/0"`, "output_port="+gwPort)
		if nexthop == "" {
			return fmt.Errorf("no default route on %s", gwPort)
		}
		return nil
	}, convergeBudget, 2*time.Second)
	harness.Detail(t, "gw_port", gwPort, "nexthop", nexthop)
	if nexthop != linkLocalNexthop {
		var mac string
		for deadline := time.Now().Add(convergeBudget); mac == "" && time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			mac = harness.OvnNbctl(t, "--bare", "--columns=mac", "find", "static_mac_binding",
				"logical_port="+gwPort, "ip="+nexthop)
		}
		assert.NotEmptyf(t, mac, "%s has no static MAC binding for nexthop %s; egress depends on the upstream router answering ARP from 169.254.0.1", gwPort, nexthop)
		harness.Detail(t, "nexthop_mac", mac)
	}

	harness.Phase(t, "VPC egress: a private guest reaches the internet and the API")
	instanceID := launchProbe(t, fx, c, privID, probeUserData(env.WANHost, env.AWSGWPort))
	var console string
	harness.OnFailure(t, func() {
		harness.DumpFile(t, artifacts, "vpcegress-console-"+instanceID+".log", []byte(console))
	})
	harness.EventuallyErr(t, func() error {
		console, _ = harness.InstanceConsole(c, instanceID)
		if strings.Contains(console, "VPCEGRESS-API-") && strings.Contains(console, "VPCEGRESS-EGRESS-") {
			return nil
		}
		return fmt.Errorf("no probe verdicts on the console yet (%d bytes)", len(console))
	}, verdictBudget, 10*time.Second)
	assert.Truef(t, strings.Contains(console, "VPCEGRESS-EGRESS-OK"), "guest %s could not reach %s:443 through the NAT gateway", instanceID, egressTarget)
	assert.Truef(t, strings.Contains(console, "VPCEGRESS-API-OK"), "guest %s could not reach the API at %s:%d through the NAT gateway", instanceID, env.WANHost, env.AWSGWPort)
}

// launchProbe runs one guest in subnetID and terminates it at cleanup.
// VPCEGRESS_AMI overrides the AMI on a node with no Ubuntu image.
func launchProbe(t *testing.T, fx *harness.Fixture, c *harness.AWSClient, subnetID, userData string) string {
	t.Helper()
	instType, arch := harness.DiscoverNanoInstanceType(t, fx)
	amiID := os.Getenv("VPCEGRESS_AMI")
	if amiID == "" {
		amiID = harness.DiscoverUbuntuAMI(t, fx, arch)
	}
	harness.Detail(t, "type", instType, "ami", amiID)
	out, err := c.EC2.RunInstances(&ec2.RunInstancesInput{
		ImageId:      aws.String(amiID),
		InstanceType: aws.String(instType),
		SubnetId:     aws.String(subnetID),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
		UserData:     aws.String(base64.StdEncoding.EncodeToString([]byte(userData))),
	})
	require.NoError(t, err, "run-instances")
	require.NotEmpty(t, out.Instances, "run-instances returned no instances")
	id := aws.StringValue(out.Instances[0].InstanceId)
	t.Cleanup(func() {
		_, _ = c.EC2.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: []*string{aws.String(id)}})
		harness.WaitForInstanceTerminated(t, c, []string{id}, 5*time.Minute)
	})
	harness.WaitForInstanceState(t, c, id, "running")
	harness.Detail(t, "instance", id)
	return id
}

