//go:build e2e

package multinode

import (
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

const (
	// reuseLaunchAttempts bounds how often the case asks the pool for the address
	// the terminated instance held.
	reuseLaunchAttempts = 3
	// teardownReplayBound covers one teardown sweep interval and its margin.
	teardownReplayBound = 3 * time.Minute

	guestInstanceIDCmd = `T=$(curl -s --max-time 5 -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token) && ` +
		`curl -s --max-time 5 -H "X-aws-ec2-metadata-token: $T" http://169.254.169.254/latest/meta-data/instance-id`
)

// runPublicIPReuseAfterTerminate proves the teardown replay of a terminated
// instance leaves its former public address with the instance that holds it now.
// It needs the pool to hand the address out again, and skips when it does not.
func runPublicIPReuseAfterTerminate(t *testing.T, fix *Fixture) {
	harness.Phase(t, "Multinode — Public IP Reuse After Terminate")
	_, pemPath := harness.EnsureKeyPair(t, fix.Harness)

	oldID := launchPublicInstance(t, fix)
	oldIP := guestTarget(t, fix, oldID, pemPath).Host
	terminateAndWait(t, fix, oldID)
	harness.Detail(t, "terminated_instance", oldID, "public_ip", oldIP)

	newID := ""
	var seen []string
	var held time.Time
	for range reuseLaunchAttempts {
		id := launchPublicInstance(t, fix)
		ip, _ := harness.GuestSSHEndpoint(t, fix.AWS, fix.Cluster, id)
		seen = append(seen, ip)
		if ip == oldIP {
			// Rounded up to the journal's one-second filter, so a replay counted
			// from here ran while the new instance held the address.
			newID, held = id, time.Now().Truncate(time.Second).Add(time.Second)
			break
		}
		terminateAndWait(t, fix, id)
	}
	if newID == "" {
		t.Skipf("the pool did not hand %s to a new instance in %d launches (got %v); cannot test reuse",
			oldIP, reuseLaunchAttempts, seen)
	}
	newTgt := guestTarget(t, fix, newID, pemPath)
	harness.Detail(t, "new_instance", newID, "public_ip", newTgt.Host)

	// Only a replay that runs after the new instance holds the address tests its
	// lease. A sweep that ran in between leaves nothing to replay, so that is a skip.
	harness.Step(t, "wait for the teardown replay of %s", oldID)
	replayed := false
	for deadline := time.Now().Add(teardownReplayBound); !replayed && time.Now().Before(deadline); {
		for _, lines := range harness.DaemonLogLines(fix.Cluster, held, "Released public IP", oldID) {
			for _, line := range lines {
				replayed = replayed || strings.Contains(line, "Released public IP")
			}
		}
		if !replayed {
			time.Sleep(10 * time.Second)
		}
	}
	if !replayed {
		t.Skipf("no teardown replay of %s after %s held %s (since %s); the sweep ran before the address was reused",
			oldID, newID, oldIP, held.UTC().Format(time.RFC3339))
	}

	harness.Step(t, "ssh to %s must reach %s", oldIP, newID)
	got, err := harness.GuestExecRetrying(newTgt, guestInstanceIDCmd, 15*time.Second, time.Minute, 5*time.Second)
	require.NoError(t, err, "guest at %s unreachable after the teardown replay of %s", oldIP, oldID)
	require.Equal(t, newID, strings.TrimSpace(got), "the address of %s reaches a different guest", newID)

	// If the replay freed the lease, the DHCP server has the address free again.
	thirdID := launchPublicInstance(t, fix)
	thirdIP, _ := harness.GuestSSHEndpoint(t, fix.AWS, fix.Cluster, thirdID)
	require.NotEqual(t, oldIP, thirdIP,
		"%s got the public IP that the running instance %s still holds", thirdID, newID)
}

// launchPublicInstance starts one instance in the default subnet, which assigns
// a public address, and registers its termination.
func launchPublicInstance(t *testing.T, fix *Fixture) string {
	t.Helper()
	instType, arch := harness.DiscoverNanoInstanceType(t, fix.Harness)
	keyName, _ := harness.EnsureKeyPair(t, fix.Harness)
	def := harness.EnsureDefaultVPC(t, fix.Harness)
	harness.AuthorizeSSHIngress(t, fix.AWS, def.SGID)
	out, err := fix.AWS.EC2.RunInstances(&ec2.RunInstancesInput{
		ImageId:          aws.String(needAMI(t, fix, arch)),
		InstanceType:     aws.String(instType),
		KeyName:          aws.String(keyName),
		SubnetId:         aws.String(def.SubnetID),
		SecurityGroupIds: []*string{aws.String(def.SGID)},
		MinCount:         aws.Int64(1),
		MaxCount:         aws.Int64(1),
	})
	require.NoError(t, err, "run-instances")
	require.Len(t, out.Instances, 1)
	id := aws.StringValue(out.Instances[0].InstanceId)
	// Waited, so the next sequential test does not see an instance still shutting down.
	t.Cleanup(func() {
		_, _ = fix.AWS.EC2.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: []*string{aws.String(id)}})
		harness.WaitForInstanceTerminated(t, fix.AWS, []string{id}, 2*time.Minute)
	})
	return id
}

func terminateAndWait(t *testing.T, fix *Fixture, id string) {
	t.Helper()
	_, err := fix.AWS.EC2.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: []*string{aws.String(id)}})
	require.NoError(t, err, "terminate-instances %s", id)
	harness.WaitForInstanceTerminated(t, fix.AWS, []string{id}, 2*time.Minute)
}
