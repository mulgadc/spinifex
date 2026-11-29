//go:build e2e

package multinode

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// incompleteIntentLog is the line vpcd writes when a pass stops on partial intent.
const incompleteIntentLog = "reconcile: intent is incomplete"

// partialIntentPassBudget bounds the wait for vpcd passes on the damaged record.
// The drift loop runs a pass on the intent write and retries an incomplete one
// on a short backoff, so passes arrive well inside it.
const partialIntentPassBudget = 4 * time.Minute

// runNetworkPartialIntentKeepsGuest damages one attached ENI record and shows
// the guest keeps private and public reachability while vpcd passes run on a
// node that does not host it, then restores the exact bytes and shows that the
// orphan sweep resumes. No record is deleted; the instance ends through the API.
func runNetworkPartialIntentKeepsGuest(t *testing.T, fix *Fixture) {
	pair := launchCrossNodePair(t, fix, "partial-intent")
	target, host := pair.dst.id, pair.dst.node
	ssh := harness.NewPeerSSH()

	inst := describeOne(t, fix, target)
	require.NotEmpty(t, inst.NetworkInterfaces, "instance %s has no ENI", target)
	eniID := aws.StringValue(inst.NetworkInterfaces[0].NetworkInterfaceId)
	subnetID := aws.StringValue(inst.SubnetId)
	publicIP := aws.StringValue(inst.PublicIpAddress)
	require.NotEmpty(t, publicIP, "instance %s has no public address", target)
	harness.Detail(t, "target", target, "host_node", host.Name, "eni", eniID, "subnet", subnetID,
		"private_ip", pair.dstPrivateIP, "public_ip", publicIP)

	before := describeENI(t, fix, eniID)
	harness.GuestSSHReady(t, publicIP, 22, "ubuntu", pair.keyPath,
		harness.WithTimeout(3*time.Minute), harness.WithPoll(3*time.Second))
	requireReachable(t, pair, publicIP, "before the record is damaged")

	harness.Step(t, "save the ENI record and damage it")
	kv := eniBucket(t, fix)
	key := eniKey(t, kv, eniID)
	entry, err := kv.Get(t.Context(), key)
	require.NoError(t, err, "read ENI record %s", key)
	saved := append([]byte(nil), entry.Value()...)
	savedSum := sha256Hex(saved)
	t.Logf("evidence: ENI record %s revision %d sha256 %s bytes %s", key, entry.Revision(), savedSum, saved)

	restored := false
	restore := func() {
		if restored {
			return
		}
		_, err := kv.Put(context.Background(), key, saved)
		require.NoError(t, err, "restore ENI record %s", key)
		restored = true
	}
	t.Cleanup(func() {
		if !restored {
			restore()
			t.Logf("cleanup restored ENI record %s", key)
		}
	})

	damagedAt := time.Now().Add(-2 * time.Second)
	_, err = kv.Put(t.Context(), key, []byte("{not json"))
	require.NoError(t, err, "damage ENI record %s", key)

	harness.Step(t, "wait for two incomplete passes, one on a node that does not host %s", target)
	harness.EventuallyErr(t, func() error {
		counts := incompletePasses(t, fix, ssh, damagedAt)
		t.Logf("evidence: incomplete passes since damage: %v", counts)
		total, elsewhere := 0, 0
		for name, n := range counts {
			total += n
			if name != host.Name {
				elsewhere += n
			}
		}
		if total < 2 || elsewhere < 1 {
			return fmt.Errorf("incomplete passes total=%d on other nodes=%d, want >=2 and >=1", total, elsewhere)
		}
		return nil
	}, partialIntentPassBudget, 5*time.Second)
	requireReachable(t, pair, publicIP, "while the record is damaged")
	dumpVPCDLines(t, fix, ssh, damagedAt)

	harness.Step(t, "restore the saved bytes")
	restore()
	got, err := kv.Get(t.Context(), key)
	require.NoError(t, err, "re-read ENI record %s", key)
	gotSum := sha256Hex(got.Value())
	t.Logf("evidence: restored ENI record revision %d sha256 %s", got.Revision(), gotSum)
	require.Equal(t, savedSum, gotSum, "restored record must match the saved bytes")
	requireSameENI(t, before, describeENI(t, fix, eniID))
	requireReachable(t, pair, publicIP, "after the record is restored")

	harness.Step(t, "add a stamped orphan port and wait for the sweep to remove it")
	orphanENI := "eni-e2eorphan" + randomHex(t, 4)
	orphanPort := topology.Port(orphanENI)
	db := nbEndpointList(fix.Cluster.Nodes)
	runner := fix.Cluster.Nodes[0]
	nbctl := func(ctx context.Context, args string) (string, error) {
		out, err := ssh.Run(ctx, runner.Addr, fmt.Sprintf("sudo ovn-nbctl --db=%s --timeout=20 %s", db, args))
		return strings.TrimSpace(string(out)), err
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = nbctl(ctx, "--if-exists lsp-del "+orphanPort)
	})
	// Single quotes keep the remote shell from stripping the key's quotes.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	_, err = nbctl(ctx, fmt.Sprintf(`lsp-add %s %s -- set logical_switch_port %s 'external_ids:"spinifex:eni_id"=%s' 'external_ids:"spinifex:subnet_id"=%s'`,
		topology.SubnetSwitch(subnetID), orphanPort, orphanPort, orphanENI, subnetID))
	cancel()
	require.NoError(t, err, "add orphan port %s", orphanPort)
	t.Logf("evidence: added orphan port %s on %s", orphanPort, topology.SubnetSwitch(subnetID))

	harness.EventuallyErr(t, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		out, err := nbctl(ctx, "--bare --columns=name find logical_switch_port name="+orphanPort)
		if err != nil {
			return err
		}
		if out != "" {
			return fmt.Errorf("orphan port %s still present", orphanPort)
		}
		return nil
	}, partialIntentPassBudget, 5*time.Second)
	t.Logf("evidence: orphan port %s removed by the sweep", orphanPort)
	requireReachable(t, pair, publicIP, "after the orphan sweep")

	// baselineLaunch registered the API termination of both instances as cleanup.
}

func describeOne(t *testing.T, fix *Fixture, id string) *ec2.Instance {
	t.Helper()
	out, err := fix.AWS.EC2.DescribeInstances(&ec2.DescribeInstancesInput{InstanceIds: []*string{aws.String(id)}})
	require.NoError(t, err, "describe-instances %s", id)
	require.NotEmpty(t, out.Reservations, "no reservation for %s", id)
	require.NotEmpty(t, out.Reservations[0].Instances, "no instance for %s", id)
	return out.Reservations[0].Instances[0]
}

func describeENI(t *testing.T, fix *Fixture, eniID string) *ec2.NetworkInterface {
	t.Helper()
	out, err := fix.AWS.EC2.DescribeNetworkInterfaces(&ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniID)},
	})
	require.NoError(t, err, "describe-network-interfaces %s", eniID)
	require.Len(t, out.NetworkInterfaces, 1, "describe-network-interfaces %s", eniID)
	t.Logf("evidence: %s", out.NetworkInterfaces[0])
	return out.NetworkInterfaces[0]
}

func requireSameENI(t *testing.T, want, got *ec2.NetworkInterface) {
	t.Helper()
	field := func(n *ec2.NetworkInterface) string {
		var inst string
		if n.Attachment != nil {
			inst = aws.StringValue(n.Attachment.InstanceId)
		}
		return strings.Join([]string{
			aws.StringValue(n.NetworkInterfaceId), aws.StringValue(n.Status), aws.StringValue(n.PrivateIpAddress),
			aws.StringValue(n.MacAddress), aws.StringValue(n.SubnetId), aws.StringValue(n.VpcId), inst,
		}, "|")
	}
	require.Equal(t, field(want), field(got), "the ENI must describe the same after the restore")
}

// requireReachable checks the guest answers ping from its peer in the VPC and
// SSH on its public address.
func requireReachable(t *testing.T, pair crossNodePair, publicIP, when string) {
	t.Helper()
	out, err := sshCapture(pair.keyPath, "ubuntu", pair.sshHost, pair.sshPort,
		"ping -c 3 -W 2 "+pair.dstPrivateIP)
	t.Logf("evidence: ping %s from %s %s:\n%s", pair.dstPrivateIP, pair.src.id, when, out)
	require.NoError(t, err, "peer ping to %s %s", pair.dstPrivateIP, when)
	require.True(t, harness.TryGuestSSHReady(publicIP, 22, "ubuntu", pair.keyPath, time.Minute),
		"SSH to public address %s %s", publicIP, when)
	t.Logf("evidence: SSH to public address %s answered %s", publicIP, when)
}

func eniBucket(t *testing.T, fix *Fixture) jetstream.KeyValue {
	t.Helper()
	js, err := jetstream.New(harness.DialClusterNATS(t, fix.Env))
	require.NoError(t, err, "jetstream context")
	kv, err := js.KeyValue(t.Context(), ec2vpc.KVBucketENIs)
	require.NoError(t, err, "open bucket %s", ec2vpc.KVBucketENIs)
	return kv
}

// eniKey finds the account-scoped key of eniID; the test does not know the account.
func eniKey(t *testing.T, kv jetstream.KeyValue, eniID string) string {
	t.Helper()
	keys, err := kv.Keys(t.Context())
	require.NoError(t, err, "list ENI keys")
	var found []string
	for _, k := range keys {
		if strings.HasSuffix(k, "."+eniID) {
			found = append(found, k)
		}
	}
	require.Len(t, found, 1, "ENI %s keys: %v", eniID, found)
	return found[0]
}

// incompletePasses counts, per node, the vpcd passes since since that stopped on partial intent.
func incompletePasses(t *testing.T, fix *Fixture, ssh *harness.PeerSSH, since time.Time) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, n := range fix.Cluster.Nodes {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		out, err := ssh.Run(ctx, n.Addr, fmt.Sprintf(
			"sudo journalctl -u spinifex-vpcd --no-pager -o cat --since @%d | grep -c %q || true",
			since.Unix(), incompleteIntentLog))
		cancel()
		if err != nil {
			t.Logf("journal on %s: %v", n.Name, err)
			continue
		}
		c, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err == nil {
			counts[n.Name] = c
		}
	}
	return counts
}

func dumpVPCDLines(t *testing.T, fix *Fixture, ssh *harness.PeerSSH, since time.Time) {
	t.Helper()
	for _, n := range fix.Cluster.Nodes {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		out, _ := ssh.Run(ctx, n.Addr, fmt.Sprintf(
			"sudo journalctl -u spinifex-vpcd --no-pager --since @%d | grep -E 'incomplete|orphan|pass' | tail -20 || true",
			since.Unix()))
		cancel()
		t.Logf("evidence: vpcd on %s:\n%s", n.Name, out)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}
