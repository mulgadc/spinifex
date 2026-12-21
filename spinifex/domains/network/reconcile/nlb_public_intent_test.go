package reconcile

import (
	"context"
	"testing"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func publicNLB(id, vip, owner string, deleting bool) networkv1.NLBIntent {
	return networkv1.NLBIntent{
		FormatVersion: networkv1.NLBIntentFormatVersion, VpcID: "vpc-a", LoadBalancerID: id, Generation: 1, Deleting: deleting,
		Mappings: []networkv1.NLBMapping{{SubnetID: "subnet-1", PrivateVIP: "10.0.1.10", PublicVIP: vip, PublicOwner: owner}},
	}
}

func appliedNLB(id string, absent bool) networkv1.NLBApplied {
	return networkv1.NLBApplied{FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: id, VpcID: "vpc-a", Generation: 1, Absent: absent}
}

// Verifies: ADR-0020:S3
// Only an applied public address with an owner, of a load balancer that is
// not deleting, is bound to its gateway VPC and held by the gateway host.
func TestADR0020S3_AppliedPublicVIPIsBoundToItsGatewayVPC(t *testing.T) {
	t.Parallel()
	js := startKV(t)
	testutil.SeedKV(t, js, ec2vpc.KVBucketVPCs, map[string][]byte{
		"acct.vpc-a": mustJSON(t, ec2vpc.VPCRecord{VpcId: "vpc-a", CidrBlock: "10.0.0.0/16", State: "available", VNI: 100, CreatedAt: time.Now()}),
	})
	testutil.SeedKV(t, js, networkv1.NLBIntentBucket, map[string][]byte{
		"nlb-applied":   mustJSON(t, publicNLB("nlb-applied", "198.51.100.1", "nlb-nlb-applied-subnet-1", false)),
		"nlb-unapplied": mustJSON(t, publicNLB("nlb-unapplied", "198.51.100.2", "eipalloc-2", false)),
		"nlb-deleting":  mustJSON(t, publicNLB("nlb-deleting", "198.51.100.3", "eipalloc-3", true)),
		"nlb-absent":    mustJSON(t, publicNLB("nlb-absent", "198.51.100.4", "eipalloc-4", false)),
		"nlb-internal":  mustJSON(t, publicNLB("nlb-internal", "", "", false)),
		"nlb-no-owner":  mustJSON(t, publicNLB("nlb-no-owner", "198.51.100.5", "", false)),
	})
	testutil.SeedKV(t, js, networkv1.NLBAppliedBucket, map[string][]byte{
		"nlb-applied":  mustJSON(t, appliedNLB("nlb-applied", false)),
		"nlb-deleting": mustJSON(t, appliedNLB("nlb-deleting", false)),
		"nlb-absent":   mustJSON(t, appliedNLB("nlb-absent", true)),
		"nlb-internal": mustJSON(t, appliedNLB("nlb-internal", false)),
		"nlb-no-owner": mustJSON(t, appliedNLB("nlb-no-owner", false)),
	})

	intent, err := LoadIntentFromKV(t.Context(), js, "")
	require.NoError(t, err)
	require.NoError(t, intent.TopologyIncomplete)
	assert.Equal(t, map[string]NLBPublicSpec{
		"198.51.100.1": {VPCID: "vpc-a", LoadBalancerID: "nlb-applied", Owner: "nlb-nlb-applied-subnet-1"},
	}, intent.NLBPublic)

	type bind struct{ ip, vpc, owner string }
	var binds []bind
	r := &reconciler{bindGateway: func(_ context.Context, ip, vpc, owner string) error {
		binds = append(binds, bind{ip, vpc, owner})
		return nil
	}}
	r.applyNLBPublic(t.Context(), intent)
	assert.Equal(t, []bind{{"198.51.100.1", "vpc-a", "nlb-nlb-applied-subnet-1"}}, binds)
	assert.Equal(t, []policy.EIPSpec{{VPCID: "vpc-a", ExternalIP: "198.51.100.1", GatewayHeld: true}}, r.hostBindSpecs(intent))
}
