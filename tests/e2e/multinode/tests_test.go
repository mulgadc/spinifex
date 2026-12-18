//go:build e2e

package multinode

import (
	"testing"
)

// Top-level Test* wrappers, each delegating to a runX function. Parallel tests
// share the read-only singleton trio; sequential tests mutate cluster state
// (stop/start nodes, predastore, EIP pool) and are ordered so the cluster is
// fully restabilised before later tests probe the trio.
//
// Pre-flight (/dev/kvm writability, peer SSH reachability) runs inside
// requireMultiNodeFixture itself, so the package fixture singleton fails
// fast with a clear message before any Test* body executes.

// Baseline test owns a dedicated SG and self-cleaning instances; it runs
// before needInstanceTrio so the default SG/subnet/route table are in
// pristine state.
func TestMultinodeSameSGCrossHostComms(t *testing.T) {
	runMultinodeSameSGCrossHostComms(t, requireMultiNodeFixture(t))
}

func TestMultinodeClusterHealth(t *testing.T) {
	t.Parallel()
	runClusterHealth(t, requireMultiNodeFixture(t))
}

// TestMultinodeDNS is sequential because it launches guests and briefly stops
// one Northstar unit while exercising resolver failover.
func TestMultinodeDNS(t *testing.T) {
	runMultinodeDNS(t, requireMultiNodeFixture(t))
}

// TestMultinodeJetStreamReplicas is read-only over NATS; parallel so it resumes
// after the sequential node-failure/recovery tests have restabilised the cluster.
func TestMultinodeJetStreamReplicas(t *testing.T) {
	t.Parallel()
	runJetStreamReplicas(t, requireMultiNodeFixture(t))
}

// TestMultinodeVolumeDurability is sequential and declared before CrossNodeOps
// (which destabilises trio[0]'s sshd) so its guest-SSH probes hit settled VMs.
// Touches predastore state.
func TestMultinodeVolumeDurability(t *testing.T) {
	runVolumeDurability(t, requireMultiNodeFixture(t))
}

// TestMultinodeDetachedSnapshotThenCrossNodeAttach is sequential: it attaches
// to the same trio instances as VolumeDurability, at the same device.
func TestMultinodeDetachedSnapshotThenCrossNodeAttach(t *testing.T) {
	runDetachedSnapshotThenCrossNodeAttach(t, requireMultiNodeFixture(t))
}

// TestMultinodePublicIPReuseAfterTerminate is sequential: it needs the pool to
// hand a just-released address to its next launch, with no other launch between.
func TestMultinodePublicIPReuseAfterTerminate(t *testing.T) {
	runPublicIPReuseAfterTerminate(t, requireMultiNodeFixture(t))
}

// TestMultinodeCrossNodeGateway is sequential: asserts a stable per-gateway instance count
// that concurrent launches/terminates would break.
func TestMultinodeCrossNodeGateway(t *testing.T) {
	runCrossNodeGateway(t, requireMultiNodeFixture(t))
}

// TestMultinodeInstanceStatusFanout is sequential and declared before
// CrossNodeOps (which stops trio[0]) so the trio is still spread across nodes
// when the fan-out spread is measured.
func TestMultinodeInstanceStatusFanout(t *testing.T) {
	runInstanceStatusFanout(t, requireMultiNodeFixture(t))
}

// TestMultinodeCrossNodeOps is sequential: stops/starts trio[0].
func TestMultinodeCrossNodeOps(t *testing.T) {
	runCrossNodeOps(t, requireMultiNodeFixture(t))
}

func TestMultinodeNodeFailure(t *testing.T) {
	runNodeFailure(t, requireMultiNodeFixture(t))
}

func TestMultinodeNodeRecovery(t *testing.T) {
	runNodeRecovery(t, requireMultiNodeFixture(t))
}

// TestMultinodeClusterRestartResumesGuests is sequential and declared after
// NodeRecovery so the cluster is whole before it takes the whole thing down.
// It is the software-update path — a coordinated drain and restart — which the
// node-failure tests deliberately do not cover: they leave guests running, and
// the failure this catches only appears when a guest has to relaunch from a
// sealed volume against dependencies that are still starting.
func TestMultinodeClusterRestartResumesGuests(t *testing.T) {
	runClusterRestartResumesGuests(t, requireMultiNodeFixture(t))
}

// TestMultinodeOVNRaft is sequential: restarts each node's OVN central in turn,
// then stops ovn-central on the NB leader to prove DB failover, restoring it
// in cleanup before later tests run.
func TestMultinodeOVNRaft(t *testing.T) {
	runOVNRaft(t, requireMultiNodeFixture(t))
}

// TestMultinodeFirewallChassisQuorum is sequential: it edits one node's config
// and restarts that node's daemon, restoring both before it returns.
func TestMultinodeFirewallChassisQuorum(t *testing.T) {
	runFirewallChassisQuorum(t, requireMultiNodeFixture(t))
}

// TestMultinodeSpread is sequential after NodeRecovery; owns 10.100.0.0/16 + EIP pool.
func TestMultinodeSpread(t *testing.T) {
	runSpread(t, requireMultiNodeFixture(t))
}

// TestMultinodeGatewaySpread is sequential: it attaches internet gateways to
// six VPCs in 10.150.0.0/16 to 10.155.0.0/16 and removes them by id.
func TestMultinodeGatewaySpread(t *testing.T) {
	runGatewaySpread(t, requireMultiNodeFixture(t))
}

// TestMultinodeVPCPeering is sequential: it adds a peering route to the
// default VPC's main route table, which the trio's guests also use.
func TestMultinodeVPCPeering(t *testing.T) {
	runMultinodeVPCPeering(t, requireMultiNodeFixture(t))
}

// TestMultinodeNetworkPartialIntentKeepsGuest is sequential: it damages one
// ENI record, which stops every vpcd pass in the AZ until it is restored.
func TestMultinodeNetworkPartialIntentKeepsGuest(t *testing.T) {
	runNetworkPartialIntentKeepsGuest(t, requireMultiNodeFixture(t))
}

// TestMultinodeVPCGatewayEndpoint is sequential: it reuses the spread topology
// (10.100.0.0/16 and the nat-spread placement group) that TestMultinodeSpread owns.
func TestMultinodeVPCGatewayEndpoint(t *testing.T) {
	runMultinodeVPCGatewayEndpoint(t, requireMultiNodeFixture(t))
}

// TestMultinodeVPCNetworking owns 10.200.0.0/16 (no EIP use); safe to run in parallel.
func TestMultinodeVPCNetworking(t *testing.T) {
	t.Parallel()
	runVPCNetworking(t, requireMultiNodeFixture(t))
}

// TestMultinodeIPSec is sequential: it launches a cross-node instance pair and
// captures each node's outbound underlay while the pair exchanges traffic.
func TestMultinodeIPSec(t *testing.T) {
	runIPSec(t, requireMultiNodeFixture(t))
}

// TestMultinodeListenerInvariant is read-only over SSH; launches no AWS
// resources and mutates no cluster state.
func TestMultinodeListenerInvariant(t *testing.T) {
	t.Parallel()
	runListenerInvariant(t, requireMultiNodeFixture(t))
}
