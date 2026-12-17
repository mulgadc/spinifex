package daemon

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- daemonENICreator.GetENI: DeleteOnTermination mapping ---

// TestDaemonENICreator_GetENI_DeleteOnTerminationMapping locks the nil/true/false
// mapping onto ENIInfo.DeleteOnTermination: a nil ENIRecord flag (never attached)
// must read as true, matching what DescribeNetworkInterfaces already advertises.
func TestDaemonENICreator_GetENI_DeleteOnTerminationMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		dot  *bool
		want bool
	}{
		{"NilDefaultsTrue", nil, true},
		{"ExplicitTrue", aws.Bool(true), true},
		{"ExplicitFalse", aws.Bool(false), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := createVPCTestDaemon(t)
			vpcOut, err := d.vpcService.CreateVpc(t.Context(), &ec2.CreateVpcInput{
				CidrBlock: aws.String("10.0.0.0/16"),
			}, testAccountID)
			require.NoError(t, err)
			subnetOut, err := d.vpcService.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
				VpcId:     vpcOut.Vpc.VpcId,
				CidrBlock: aws.String("10.0.1.0/24"),
			}, testAccountID)
			require.NoError(t, err)
			eniOut, err := d.vpcService.CreateNetworkInterface(t.Context(), &ec2.CreateNetworkInterfaceInput{
				SubnetId: subnetOut.Subnet.SubnetId,
			}, testAccountID)
			require.NoError(t, err)
			eniID := *eniOut.NetworkInterface.NetworkInterfaceId

			if tt.dot != nil {
				require.NoError(t, d.vpcService.UpdateENI(testAccountID, eniID, func(r *ec2vpc.ENIRecord) {
					r.DeleteOnTermination = tt.dot
				}))
			}

			creator := &daemonENICreator{d: d}
			info, err := creator.GetENI(context.Background(), testAccountID, eniID)
			require.NoError(t, err)
			assert.Equal(t, tt.want, info.DeleteOnTermination)
		})
	}
}

// --- daemonENICreator.ListInstanceENIs ---

// TestDaemonENICreator_ListInstanceENIs_HappyPath confirms the adapter maps every
// field off ENIRecord, including the DeleteOnTermination default AttachENI stamps
// on first attach — this is what the terminate sweep relies on.
func TestDaemonENICreator_ListInstanceENIs_HappyPath(t *testing.T) {
	f := newENIHotPlugFixture(t)
	f.vmInst.AccountID = testAccountID

	_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, f.vmInst.ID, 2)
	require.NoError(t, err)

	creator := &daemonENICreator{d: f.daemon}
	infos, err := creator.ListInstanceENIs(context.Background(), testAccountID, f.vmInst.ID)
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, f.eniID, infos[0].NetworkInterfaceID)
	assert.Equal(t, f.subnetID, infos[0].SubnetID)
	assert.Equal(t, f.vpcID, infos[0].VpcID)
	assert.Equal(t, f.mac, infos[0].MacAddress)
	assert.True(t, infos[0].DeleteOnTermination, "attach defaults DeleteOnTermination to true")
}

// TestDaemonENICreator_ListInstanceENIs_NoAttachments confirms an instance with no
// KV-recorded ENIs returns an empty, non-error result.
func TestDaemonENICreator_ListInstanceENIs_NoAttachments(t *testing.T) {
	t.Parallel()
	d := createVPCTestDaemon(t)
	creator := &daemonENICreator{d: d}

	infos, err := creator.ListInstanceENIs(context.Background(), testAccountID, "i-none")
	require.NoError(t, err)
	assert.Empty(t, infos)
}

// TestDaemonENICreator_ListInstanceENIs_KVError exercises the error-mapping branch:
// the connection backing vpcService's KV is closed before enumerating, so Keys()
// fails with a real connection error rather than jetstream.ErrNoKeysFound.
func TestDaemonENICreator_ListInstanceENIs_KVError(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)

	_, nc, _ := testutil.StartTestJetStream(t)
	testutil.StubVpcdSGResponder(t, nc)

	vpcSvc, err := ec2vpc.NewVPCServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.vpcService = vpcSvc

	nc.Close()

	creator := &daemonENICreator{d: daemon}
	_, err = creator.ListInstanceENIs(context.Background(), testAccountID, "i-any")
	require.Error(t, err)
}

// --- daemonENICreator.SetENISecurityGroups ---

// The adapter replaces the ENI's groups through the VPC service, so a group in
// another VPC or one that does not exist is refused and leaves the set as it was.
func TestDaemonENICreator_SetENISecurityGroups(t *testing.T) {
	t.Parallel()
	d := createVPCTestDaemon(t)
	ctx := t.Context()
	newVPC := func(cidr string) string {
		out, err := d.vpcService.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String(cidr)}, testAccountID)
		require.NoError(t, err)
		return *out.Vpc.VpcId
	}
	newSG := func(vpcID, name string) string {
		out, err := d.vpcService.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
			GroupName: aws.String(name), Description: aws.String(name), VpcId: aws.String(vpcID),
		}, testAccountID)
		require.NoError(t, err)
		return *out.GroupId
	}
	vpcA, vpcB := newVPC("10.0.0.0/16"), newVPC("10.1.0.0/16")
	subnetOut, err := d.vpcService.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId: aws.String(vpcA), CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	sgA1, sgA2, sgB := newSG(vpcA, "web"), newSG(vpcA, "lb-backend"), newSG(vpcB, "other")
	eniOut, err := d.vpcService.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{
		SubnetId: subnetOut.Subnet.SubnetId, Groups: []*string{aws.String(sgA1)},
	}, testAccountID)
	require.NoError(t, err)
	eniID := *eniOut.NetworkInterface.NetworkInterfaceId
	creator := &daemonENICreator{d: d}

	groups, err := creator.SetENISecurityGroups(ctx, testAccountID, eniID, []string{sgA2})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	assert.Equal(t, sgA2, aws.StringValue(groups[0].GroupId))
	assert.Equal(t, "lb-backend", aws.StringValue(groups[0].GroupName))

	_, err = creator.SetENISecurityGroups(ctx, testAccountID, eniID, []string{sgA1, sgB})
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, err.Error())

	_, err = creator.SetENISecurityGroups(ctx, testAccountID, eniID, []string{"sg-0000000000000dead"})
	require.Error(t, err)
	code, _, _ := awserrors.ResolveErrorDetail(err)
	assert.Equal(t, awserrors.ErrorInvalidGroupNotFound, code)

	info, err := creator.GetENI(ctx, testAccountID, eniID)
	require.NoError(t, err)
	assert.Equal(t, []string{sgA2}, info.SecurityGroupIDs)
}

// --- daemonENICreator.SetENISourceDestCheck ---

// The adapter sets the check through the VPC service's own write, so its
// feature-level admission decides false, and GetENI reads the stored value.
func TestDaemonENICreator_SetENISourceDestCheck(t *testing.T) {
	t.Parallel()
	d := createVPCTestDaemon(t)
	ctx := t.Context()
	vpcOut, err := d.vpcService.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")}, testAccountID)
	require.NoError(t, err)
	subnetOut, err := d.vpcService.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId: vpcOut.Vpc.VpcId, CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	eniOut, err := d.vpcService.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: subnetOut.Subnet.SubnetId}, testAccountID)
	require.NoError(t, err)
	eniID := *eniOut.NetworkInterface.NetworkInterfaceId
	creator := &daemonENICreator{d: d}

	d.vpcService.SetInterfaceRouteAdmission(func(context.Context) (func(), bool, error) { return func() {}, false, nil })
	err = creator.SetENISourceDestCheck(ctx, testAccountID, eniID, false)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorUnsupported, err.Error())

	d.vpcService.SetInterfaceRouteAdmission(func(context.Context) (func(), bool, error) { return func() {}, true, nil })
	require.NoError(t, creator.SetENISourceDestCheck(ctx, testAccountID, eniID, false))
	info, err := creator.GetENI(ctx, testAccountID, eniID)
	require.NoError(t, err)
	assert.False(t, info.SourceDestCheck)

	require.NoError(t, creator.SetENISourceDestCheck(ctx, testAccountID, eniID, true))
	info, err = creator.GetENI(ctx, testAccountID, eniID)
	require.NoError(t, err)
	assert.True(t, info.SourceDestCheck)
}
