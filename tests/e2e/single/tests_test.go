//go:build e2e

package single

import "testing"

// Top-level Test* entry points. Each delegates to a runX function in the
// matching <name>_test.go file. Every run* self-bootstraps prerequisites so
// `go test -run TestX` works in isolation.
//
// Parallel bucket (t.Parallel): read-only or own-everything tests that never
// mutate the singleton instance, default VPC, or default SG.
// Sequential: tests that boot, mutate, or snapshot the singleton VM; IAM tests
// that share package-scoped IAM state.

// --- Bucket #1: parallel-safe ---

func TestEnvironment(t *testing.T) {
	t.Parallel()
	runEnvironment(t, requireSingleNodeFixture(t))
}

func TestDiscovery(t *testing.T) {
	t.Parallel()
	runDiscovery(t, requireSingleNodeFixture(t))
}

func TestAccountScoping(t *testing.T) {
	t.Parallel()
	runAccountScoping(t, requireSingleNodeFixture(t))
}

// Owns a throwaway account and one bucket inside it, so it mutates nothing
// another test can see.
func TestAccountVersionedBucketTeardown(t *testing.T) {
	t.Parallel()
	runAccountVersionedBucketTeardown(t, requireSingleNodeFixture(t))
}

// Owns every bucket it creates, as the system account, and removes them.
func TestS3DumpLoad(t *testing.T) {
	t.Parallel()
	runS3DumpLoad(t, requireSingleNodeFixture(t))
}

// Owns its two buckets. Skipped unless SPINIFEX_E2E_LARGE_OBJECT=1.
func TestS3LoadAboveSinglePutLimit(t *testing.T) {
	t.Parallel()
	runS3LoadAboveSinglePutLimit(t, requireSingleNodeFixture(t))
}

// Reaches the public internet rather than the cluster: it asks whether the
// upstreams our image catalog names are still publishing what it claims.
func TestImageCatalogReachable(t *testing.T) {
	t.Parallel()
	runImageCatalogReachable(t, requireSingleNodeFixture(t))
}

// --- Sequential: singleton VM lifecycle ---

// TestKVReplication compares the bucket list across a repair, so it runs where
// no parallel test can create an account's buckets between the two audits.
func TestKVReplication(t *testing.T) {
	runKVReplication(t, requireSingleNodeFixture(t))
}

// TestClusterStatsCLI exercises the spx cluster CLI; its get-vms baseline is
// concurrency-tolerant (other suites may have VMs on the node).
func TestClusterStatsCLI(t *testing.T) {
	runClusterStatsCLI(t, requireSingleNodeFixture(t))
}

// TestSGReachabilityPolicy and TestVPCEgressPaths own all mutable resources
// and run before the singleton launch.
//
// TestSGReachabilityPolicy merges the former TestDefaultSGReachabilityBaseline,
// TestGuestDNSResolution, and TestSecurityGroupEgress around one shared guest
// (see runSGReachabilityPolicy for the stage breakdown and gating rationale).
func TestSGReachabilityPolicy(t *testing.T) {
	runSGReachabilityPolicy(t, requireSingleNodeFixture(t))
}

// TestVPCEgressPaths merges the former TestVPCSubnetE2E,
// TestNewVPCEgressBaseline, TestNATGateway, and TestInstanceEIP around one
// scenario-owned VPC and its two guests (see runVPCEgressPaths for the stage
// breakdown and gating rationale).
func TestVPCEgressPaths(t *testing.T) {
	runVPCEgressPaths(t, requireSingleNodeFixture(t))
}

// TestVPCPeering covers same-account VPC peering on the datapath (see
// runVPCPeering for the stages).
func TestVPCPeering(t *testing.T) {
	runVPCPeering(t, requireSingleNodeFixture(t))
}

// TestVPCPeeringCrossAccount covers peering between two accounts, with a third
// that must see nothing (see runVPCPeeringCrossAccount for the stages).
func TestVPCPeeringCrossAccount(t *testing.T) {
	runVPCPeeringCrossAccount(t, requireSingleNodeFixture(t))
}

// TestTransitGateway covers two VPCs routed through one Transit Gateway on
// the datapath (see runTransitGateway for the stages).
func TestTransitGateway(t *testing.T) {
	runTransitGateway(t, requireSingleNodeFixture(t))
}

// TestENIRoute covers a private subnet routed through an appliance's network
// interface on the datapath (see runENIRoute for the stages).
func TestENIRoute(t *testing.T) {
	runENIRoute(t, requireSingleNodeFixture(t))
}

// TestVPCGatewayEndpoint covers an S3 gateway endpoint on a private subnet's
// datapath: create, modify, delete, security groups and the DeleteVpc fence.
func TestVPCGatewayEndpoint(t *testing.T) {
	runVPCGatewayEndpoint(t, requireSingleNodeFixture(t))
}

// TestWANEgressSMTPBlock boots one public guest and asserts the platform
// egress ACL drops outbound SMTP (25/465/587) to a public destination while
// ordinary WAN egress still works — the AWS-parity default block.
func TestWANEgressSMTPBlock(t *testing.T) {
	runWANEgressSMTPBlock(t, requireSingleNodeFixture(t))
}

func TestInstanceClusterStats(t *testing.T) {
	runInstanceClusterStats(t, requireSingleNodeFixture(t))
}

func TestInstanceMetadata(t *testing.T) {
	runInstanceMetadata(t, requireSingleNodeFixture(t))
}

func TestConsoleOutput(t *testing.T) {
	runConsoleOutput(t, requireSingleNodeFixture(t))
}

func TestVolumeLifecycle(t *testing.T) {
	runVolumeLifecycle(t, requireSingleNodeFixture(t))
}

func TestVolumeStatus(t *testing.T) {
	runVolumeStatus(t, requireSingleNodeFixture(t))
}

func TestRootVolumeTagsInDescribeTags(t *testing.T) {
	runRootVolumeTagsInDescribeTags(t, requireSingleNodeFixture(t))
}

// TestEarlyRebootLiveness owns a fresh guest so the reset lands as soon as
// cloud-init.target is observable rather than against the old singleton.
func TestEarlyRebootLiveness(t *testing.T) {
	runEarlyRebootLiveness(t, requireSingleNodeFixture(t))
}

// TestRebootLoop is opt-in: it reboots one guest repeatedly, through the API
// and from inside, and is skipped unless named or given a round count.
func TestRebootLoop(t *testing.T) {
	runRebootLoop(t, requireSingleNodeFixture(t))
}

// TestGuestChurnDurability merges guest churn around one shared instance and
// data-integrity sentinel. Sequential: it leaves the singleton running.
func TestGuestChurnDurability(t *testing.T) {
	runGuestChurnDurability(t, requireSingleNodeFixture(t))
}

func TestIMDSDatapathSurvivesVswitchdRestart(t *testing.T) {
	runIMDSDatapathSurvivesVswitchdRestart(t, requireSingleNodeFixture(t))
}

func TestSnapshotLifecycle(t *testing.T) {
	runSnapshotLifecycle(t, requireSingleNodeFixture(t))
}

func TestSnapshotBackedLaunch(t *testing.T) {
	runSnapshotBackedLaunch(t, requireSingleNodeFixture(t))
}

func TestCreateImage(t *testing.T) {
	runCreateImage(t, requireSingleNodeFixture(t))
}

func TestStopStart(t *testing.T) {
	runStopStart(t, requireSingleNodeFixture(t))
}

func TestAttachToStopped(t *testing.T) {
	runAttachToStopped(t, requireSingleNodeFixture(t))
}

// TestRestoredVolumeAttach attaches a volume with map heads above every lease
// revision issued, as after a restore into a rebuilt cluster, and requires the
// instance to start. Verifies: Q-41.
func TestRestoredVolumeAttach(t *testing.T) {
	runRestoredVolumeAttach(t, requireSingleNodeFixture(t))
}

// TestEBSLoadRestoresClobberedVolume dumps a volume, overwrites its data from
// the guest, loads the dump back on the same node, and requires the guest to
// read the dumped data. Verifies: Q-41.
func TestEBSLoadRestoresClobberedVolume(t *testing.T) {
	runEBSLoadRestoresClobberedVolume(t, requireSingleNodeFixture(t))
}

// TestEBSDumpOfAnAttachedVolume dumps a volume while the guest writes to it,
// loads the dump back, and requires the guest to read the data it synced
// before the dump. Verifies: Q-41.
func TestEBSDumpOfAnAttachedVolume(t *testing.T) {
	runEBSDumpOfAnAttachedVolume(t, requireSingleNodeFixture(t))
}

// TestAttachedENISurvivesTerminate terminates a test-owned guest with an
// attached interface and requires the interface to survive. Sequential: it
// consumes node capacity for its own guest.
func TestAttachedENISurvivesTerminate(t *testing.T) {
	runAttachedENISurvivesTerminate(t, requireSingleNodeFixture(t))
}

// TestSpotInstanceLifecycle drives the two spot terminal transitions that need
// a real backing VM: cancel-keeps-running and terminate-drives-the-real-close
// chain. Sequential: it consumes node capacity for its own short-lived VMs
// like the other singleton-lifecycle tests.
func TestSpotInstanceLifecycle(t *testing.T) {
	runSpotInstanceLifecycle(t, requireSingleNodeFixture(t))
}

// TestLaunchTemplateBoot launches one instance from a launch template alone
// and asserts the template's fields reached the real VM. Sequential: it
// consumes node capacity for its own two short-lived VMs.
func TestLaunchTemplateBoot(t *testing.T) {
	runLaunchTemplateBoot(t, requireSingleNodeFixture(t))
}

// TestInstanceStatus drives DescribeInstanceStatus and the real SDK
// instance-status-ok waiter. Sequential: it launches, stops and terminates its
// own short-lived guest, which the initializing → ok transition requires.
func TestInstanceStatus(t *testing.T) {
	runInstanceStatus(t, requireSingleNodeFixture(t))
}

// --- Sequential: shared-state / sub-test-parallel Tests ---

func TestNegativeErrorPaths(t *testing.T) {
	runNegativeErrorPaths(t, requireSingleNodeFixture(t))
}

// TestSGPolicyDatapath merges the former TestSameSGComms and
// TestSGToSGDatapath around one shared client/target pair (see
// runSGPolicyDatapath for the stage breakdown and gating rationale).
func TestSGPolicyDatapath(t *testing.T) {
	runSGPolicyDatapath(t, requireSingleNodeFixture(t))
}

// TestFencedInstanceAPIParity fences a dedicated guest through its volume
// lease, then stops it again and detaches its volume as AWS allows.
func TestFencedInstanceAPIParity(t *testing.T) {
	runFencedInstanceAPIParity(t, requireSingleNodeFixture(t))
}

// TestSELinuxGuestIsolation probes one guest's sVirt label against the files
// of another guest. It runs only in its own audit window on an enforcing node.
func TestSELinuxGuestIsolation(t *testing.T) {
	runSELinuxGuestIsolation(t, requireSingleNodeFixture(t))
}
