package vpc

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRLC5_NoOrphanedRouteTableAfterSubnetThenVpcTeardown enforces Common
// Resource Lifecycle Contract rule #5 (no-orphan completeness) for the one
// teardown ordering that used to defeat it: delete the subnet, then the VPC.
// Deleting the route table before the subnet never exercises the leak, which
// is why unit tests on each operation individually all passed while it
// existed — this asserts the end state across the ordering that matters.
func TestRLC5_NoOrphanedRouteTableAfterSubnetThenVpcTeardown(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.70.0.0/16")
	subnetID := createTestSubnet(t, svc, vpcID, "10.70.1.0/24")
	rtbID, _ := putTestNonMainRouteTable(t, svc, testAccountID, vpcID, subnetID)

	_, err := svc.DeleteSubnet(context.Background(), &ec2.DeleteSubnetInput{SubnetId: aws.String(subnetID)}, testAccountID)
	require.NoError(t, err, "DeleteSubnet must succeed and clear the association naming it")

	// The non-main route table still exists, so DeleteVpc must reject rather
	// than deleting the VPC out from under it.
	_, err = svc.DeleteVpc(context.Background(), &ec2.DeleteVpcInput{VpcId: aws.String(vpcID)}, testAccountID)
	require.Errorf(t, err, "rule #5: DeleteVpc must not remove the VPC while a non-main route table survives")
	assert.ErrorContains(t, err, awserrors.ErrorDependencyViolation)

	// Deleting the now-unassociated route table, then the VPC, must leave
	// nothing referencing a nonexistent VPC — the invariant this whole
	// regression exists to protect.
	require.NoError(t, svc.rtbKV.Delete(t.Context(), testAccountID+"."+rtbID))
	_, err = svc.DeleteVpc(context.Background(), &ec2.DeleteVpcInput{VpcId: aws.String(vpcID)}, testAccountID)
	require.NoError(t, err)

	_, err = svc.rtbKV.Get(t.Context(), testAccountID+"."+rtbID)
	assert.Error(t, err, "rule #5: no route table may survive referencing a VPC that no longer exists")
}

// TestRLC1_VPCDeleteNotFoundOnAbsent enforces the Common Resource Lifecycle
// Contract rule #1 (AWS-faithful delete, per-service): the EC2/VPC delete API
// returns the service's canonical InvalidX.NotFound for an absent resource —
// not success. Idempotent convergence belongs to destroy orchestration, which
// tolerates NotFound via awserrors.IsNotFound; the public API must stay AWS
// compatible so SDK callers and account-scoping checks see the real error.
// Every VPC-family delete endpoint must have a case here.
func TestRLC1_VPCDeleteNotFoundOnAbsent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		wantErr string
		call    func(svc *VPCServiceImpl) (any, error)
	}{
		{"DeleteVpc", awserrors.ErrorInvalidVpcIDNotFound, func(svc *VPCServiceImpl) (any, error) {
			return svc.DeleteVpc(context.Background(), &ec2.DeleteVpcInput{VpcId: aws.String("vpc-absent00000000")}, testAccountID)
		}},
		{"DeleteSubnet", awserrors.ErrorInvalidSubnetIDNotFound, func(svc *VPCServiceImpl) (any, error) {
			return svc.DeleteSubnet(context.Background(), &ec2.DeleteSubnetInput{SubnetId: aws.String("subnet-absent0000")}, testAccountID)
		}},
		{"DeleteSecurityGroup", awserrors.ErrorInvalidGroupNotFound, func(svc *VPCServiceImpl) (any, error) {
			return svc.DeleteSecurityGroup(context.Background(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String("sg-absent000000000")}, testAccountID)
		}},
		{"DeleteNetworkInterface", awserrors.ErrorInvalidNetworkInterfaceIDNotFound, func(svc *VPCServiceImpl) (any, error) {
			return svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String("eni-absent00000000")}, testAccountID)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, _ := setupTestVPCServiceWithNC(t)
			_, err := tc.call(svc)
			require.Errorf(t, err, "%s on an absent resource must return %s, not success (RLC rule #1 AWS-faithful delete): destroy orchestration tolerates NotFound, the API must not", tc.name, tc.wantErr)
			assert.ErrorContainsf(t, err, tc.wantErr, "%s on an absent resource must return the canonical %s (RLC rule #1)", tc.name, tc.wantErr)
		})
	}
}

// TestRLC_ENINonDeadlock enforces historic PROP-LIFECYCLE-003 §2 (break the un-terminable-ENI
// deadlock). The public DeleteNetworkInterface guard must keep rejecting an
// in-use ENI — that protects an ENI a *different* live instance holds — while
// owner teardown of the attachment it holds must delete the in-use ENI anyway.
// Without the force path a failed DetachENI CAS leaves the ENI stuck "in-use"
// and the in-use guard then blocks delete forever, so the instance can never
// finish terminating.
func TestRLC_ENINonDeadlock(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	// Simulate the deadlock precondition: the ENI is "in-use" because a prior
	// DetachENI never flipped it back to "available".
	attachID, err := svc.AttachENI(testAccountID, eniId, "i-deadlock", 0)
	require.NoError(t, err)

	// The guard stays intact: a plain delete of an in-use ENI is still rejected.
	_, err = svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(eniId),
	}, testAccountID)
	assert.ErrorContainsf(t, err, "is currently in use.: InvalidParameterValue",
		"historic PROP-LIFECYCLE-003 §2: the in-use guard must still protect an ENI held by a different live instance")

	// The owning instance's teardown must break the deadlock.
	deleted, err := svc.DeleteENIIf(context.Background(), testAccountID, eniId, HoldsAttachment(attachID))
	require.NoError(t, err)
	require.Truef(t, deleted, "owner teardown must delete the in-use ENI it holds, or the instance can never finish terminating")

	_, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidNetworkInterfaceID.NotFound")

	// Idempotent: tearing down an already-gone ENI is success with nothing deleted.
	deleted, err = svc.DeleteENIIf(context.Background(), testAccountID, eniId, HoldsAttachment(attachID))
	require.NoErrorf(t, err, "owner teardown of an absent ENI must be idempotent success")
	assert.False(t, deleted)
}

// TestRLC3_VPCFamilyDeleteGuardsLiveDependents enforces the Common Resource
// Lifecycle Contract rule #3 (live-only dependency guards): a VPC-family delete
// must return DependencyViolation while a *live* dependent remains, but a
// detached/available (orphan) child must never pin its parent undeletable —
// otherwise tofu destroy deadlocks on a child the GC backstop already reaps.
func TestRLC3_VPCFamilyDeleteGuardsLiveDependents(t *testing.T) {
	t.Parallel()
	t.Run("DeleteSubnet blocked by an attached ENI", func(t *testing.T) {
		t.Parallel()
		svc := setupTestVPCService(t)
		vpcId := createTestVPC(t, svc, "10.0.0.0/16")
		subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
		eniId := createTestENI(t, svc, subnetId)
		_, err := svc.AttachENI(testAccountID, eniId, "i-resident000000", 0)
		require.NoError(t, err)

		_, err = svc.DeleteSubnet(context.Background(), &ec2.DeleteSubnetInput{SubnetId: aws.String(subnetId)}, testAccountID)
		assert.ErrorContainsf(t, err, awserrors.ErrorDependencyViolation,
			"Q-61 / Q-78: DeleteSubnet must return DependencyViolation while a live ENI attachment (a resident instance) remains (rule #3)")
	})

	t.Run("DeleteSubnet allowed with only an available ENI", func(t *testing.T) {
		t.Parallel()
		svc := setupTestVPCService(t)
		vpcId := createTestVPC(t, svc, "10.0.0.0/16")
		subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
		_ = createTestENI(t, svc, subnetId) // available, never attached

		_, err := svc.DeleteSubnet(context.Background(), &ec2.DeleteSubnetInput{SubnetId: aws.String(subnetId)}, testAccountID)
		require.NoErrorf(t, err,
			"Q-61 / Q-78/rule #3: an available (orphan) ENI must not pin its subnet — it is itself deletable and GC-reaped")
	})

	t.Run("DeleteNetworkInterface blocked while attached", func(t *testing.T) {
		t.Parallel()
		svc := setupTestVPCService(t)
		vpcId := createTestVPC(t, svc, "10.0.0.0/16")
		subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
		eniId := createTestENI(t, svc, subnetId)
		_, err := svc.AttachENI(testAccountID, eniId, "i-live0000000000", 0)
		require.NoError(t, err)

		_, err = svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String(eniId)}, testAccountID)
		assert.ErrorContainsf(t, err, "is currently in use.: "+awserrors.ErrorInvalidParameterValue,
			"Q-61 / Q-78: a plain DeleteNetworkInterface must reject an ENI attached to a live instance")
	})

	t.Run("DeleteNetworkInterface allowed once detached", func(t *testing.T) {
		t.Parallel()
		svc := setupTestVPCService(t)
		vpcId := createTestVPC(t, svc, "10.0.0.0/16")
		subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
		eniId := createTestENI(t, svc, subnetId)
		_, err := svc.AttachENI(testAccountID, eniId, "i-gone0000000000", 0)
		require.NoError(t, err)
		require.NoError(t, svc.DetachENI(context.Background(), testAccountID, eniId))

		_, err = svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String(eniId)}, testAccountID)
		require.NoErrorf(t, err,
			"Q-61 / Q-78/rule #3: an ENI whose instance is gone (detached) must be deletable")
	})
}
