//test:in-package — the cases drive the private sweep fixtures, fakeInstanceIndex
//and reapStale, the stale effect entry point.

package daemon

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const bedrockServingDescription = "Bedrock serving NIC for meta.llama3-2-1b-instruct-v1:0"

// platformENIFixture builds an aged platform-account ENI attached to instanceID
// with DeleteOnTermination set, plus a reader of the subnet's IPAM entries.
func platformENIFixture(t *testing.T, instanceID string, bedrock bool, index instanceIndex) (*eniOrphanReaper, *ec2vpc.VPCServiceImpl, *ec2vpc.IPAM, string, string) {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	vpcSvc, err := ec2vpc.NewVPCServiceImplWithNATS(t.Context(), nil, nc)
	require.NoError(t, err)
	testutil.StubVpcdSGResponder(t, nc)
	ipam, err := ec2vpc.NewIPAM(t.Context(), testutil.NewJetStream(t, nc))
	require.NoError(t, err)

	ctx := t.Context()
	account := awsidentifiers.GlobalAccountID
	vpcOut, err := vpcSvc.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")}, account)
	require.NoError(t, err)
	subnetOut, err := vpcSvc.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId:     vpcOut.Vpc.VpcId,
		CidrBlock: aws.String("10.0.1.0/24"),
	}, account)
	require.NoError(t, err)
	subnetID := aws.StringValue(subnetOut.Subnet.SubnetId)

	in := &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetID),
		Description: aws.String(ec2vpc.AutoENIDescriptionPrefix + instanceID),
	}
	if bedrock {
		in.Description = aws.String(bedrockServingDescription)
		in.TagSpecifications = []*ec2.TagSpecification{{
			ResourceType: aws.String("network-interface"),
			Tags:         []*ec2.Tag{{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByBedrock)}},
		}}
	}
	eniOut, err := vpcSvc.CreateNetworkInterface(ctx, in, account)
	require.NoError(t, err)
	eniID := aws.StringValue(eniOut.NetworkInterface.NetworkInterfaceId)

	_, err = vpcSvc.AttachENI(account, eniID, instanceID, 0)
	require.NoError(t, err)
	require.NoError(t, vpcSvc.UpdateENI(account, eniID, func(rec *ec2vpc.ENIRecord) {
		rec.CreatedAt = time.Now().Add(-time.Hour)
		rec.DeleteOnTermination = aws.Bool(true)
	}))
	return &eniOrphanReaper{vpc: vpcSvc, instances: index, minAge: 15 * time.Minute}, vpcSvc, ipam, subnetID, eniID
}

func ownerOf(t *testing.T, ipam *ec2vpc.IPAM, subnetID, ip string) string {
	t.Helper()
	entries, err := ipam.AllocatedIPs(t.Context(), subnetID)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IP == ip {
			return e.OwnerID
		}
	}
	return ""
}

// A serving ENI whose attach committed before its reply was lost names an
// instance no index holds. The legacy sweep must leave it, and its address,
// to the owner that can prove the port is withdrawn.
func TestENIOrphanReaperLeavesBedrockServingENIWithLostAttachReply(t *testing.T) {
	t.Parallel()
	index := &fakeInstanceIndex{live: []string{"i-somebody-else"}}
	r, vpcSvc, ipam, subnetID, eniID := platformENIFixture(t, "i-prepared", true, index)
	account := awsidentifiers.GlobalAccountID
	before, err := vpcSvc.GetENIRecord(account, eniID)
	require.NoError(t, err)
	require.Equal(t, tags.ManagedByBedrock, before.Tags[tags.ManagedByKey], "fixture: the ENI carries the Bedrock ownership tag")
	require.Equal(t, eniID, ownerOf(t, ipam, subnetID, before.PrivateIpAddress), "fixture: the address is reserved for the ENI")

	require.NoError(t, sweepTwice(t, r))

	after, err := vpcSvc.GetENIRecord(account, eniID)
	if assert.NoError(t, err, "the serving ENI must survive both sweeps") {
		assert.Equal(t, before.AttachmentId, after.AttachmentId, "the exact attachment survives")
		assert.Equal(t, "i-prepared", after.InstanceId)
		assert.True(t, after.DeletesOnTermination())
	}
	assert.Equal(t, eniID, ownerOf(t, ipam, subnetID, before.PrivateIpAddress), "the address reservation survives")
}

// The guard must judge the current record, not the listed snapshot: a record
// that now identifies a Bedrock serving ENI is not deleted.
func TestENIOrphanReaperStaleSnapshotCannotBypassBedrockScope(t *testing.T) {
	t.Parallel()
	index := &fakeInstanceIndex{live: []string{"i-somebody-else"}}
	r, vpcSvc, ipam, subnetID, eniID := platformENIFixture(t, "i-gone", false, index)
	account := awsidentifiers.GlobalAccountID
	listed, err := vpcSvc.GetENIRecord(account, eniID)
	require.NoError(t, err)

	require.NoError(t, vpcSvc.UpdateENI(account, eniID, func(rec *ec2vpc.ENIRecord) {
		rec.Description = bedrockServingDescription
		if rec.Tags == nil {
			rec.Tags = map[string]string{}
		}
		rec.Tags[tags.ManagedByKey] = tags.ManagedByBedrock
	}))

	acted := r.reapStale(t.Context(), ec2vpc.AccountENI{AccountID: account, Record: listed})
	assert.False(t, acted, "an ordinary snapshot must not authorize an effect on a Bedrock ENI")
	after, err := vpcSvc.GetENIRecord(account, eniID)
	if assert.NoError(t, err, "the Bedrock ENI must survive") {
		assert.Equal(t, listed.AttachmentId, after.AttachmentId)
	}
	assert.Equal(t, eniID, ownerOf(t, ipam, subnetID, listed.PrivateIpAddress), "the address reservation survives")
}
