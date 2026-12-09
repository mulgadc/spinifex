package vpc

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sgDirection drives one side of a security group through its exported
// Authorize and Revoke actions, and reads back that side's stored rules.
type sgDirection struct {
	name      string
	egress    bool
	authorize func(svc *VPCServiceImpl, sgID string, perms []*ec2.IpPermission) ([]*ec2.SecurityGroupRule, error)
	revoke    func(svc *VPCServiceImpl, sgID string, perms []*ec2.IpPermission, ruleIDs []*string) error
}

var sgDirections = []sgDirection{
	{
		name:   "ingress",
		egress: false,
		authorize: func(svc *VPCServiceImpl, sgID string, perms []*ec2.IpPermission) ([]*ec2.SecurityGroupRule, error) {
			out, err := svc.AuthorizeSecurityGroupIngress(context.Background(), &ec2.AuthorizeSecurityGroupIngressInput{GroupId: aws.String(sgID), IpPermissions: perms}, testAccountID)
			if err != nil {
				return nil, err
			}
			return out.SecurityGroupRules, nil
		},
		revoke: func(svc *VPCServiceImpl, sgID string, perms []*ec2.IpPermission, ruleIDs []*string) error {
			_, err := svc.RevokeSecurityGroupIngress(context.Background(), &ec2.RevokeSecurityGroupIngressInput{GroupId: aws.String(sgID), IpPermissions: perms, SecurityGroupRuleIds: ruleIDs}, testAccountID)
			return err
		},
	},
	{
		name:   "egress",
		egress: true,
		authorize: func(svc *VPCServiceImpl, sgID string, perms []*ec2.IpPermission) ([]*ec2.SecurityGroupRule, error) {
			out, err := svc.AuthorizeSecurityGroupEgress(context.Background(), &ec2.AuthorizeSecurityGroupEgressInput{GroupId: aws.String(sgID), IpPermissions: perms}, testAccountID)
			if err != nil {
				return nil, err
			}
			return out.SecurityGroupRules, nil
		},
		revoke: func(svc *VPCServiceImpl, sgID string, perms []*ec2.IpPermission, ruleIDs []*string) error {
			_, err := svc.RevokeSecurityGroupEgress(context.Background(), &ec2.RevokeSecurityGroupEgressInput{GroupId: aws.String(sgID), IpPermissions: perms, SecurityGroupRuleIds: ruleIDs}, testAccountID)
			return err
		},
	},
}

func tcpPerm(port int64) *ec2.IpPermission {
	return &ec2.IpPermission{
		IpProtocol: aws.String("tcp"),
		FromPort:   aws.Int64(port),
		ToPort:     aws.Int64(port),
		IpRanges:   []*ec2.IpRange{{CidrIp: aws.String("10.0.0.0/8")}},
	}
}

// sgSides returns the stored rule count of the requested side and of the other side.
func sgSides(t *testing.T, svc *VPCServiceImpl, sgID string, egress bool) (this, other int) {
	t.Helper()
	_, _, record, err := svc.loadSGRecord(context.Background(), testAccountID, sgID)
	require.NoError(t, err)
	if egress {
		return len(record.EgressRules), len(record.IngressRules)
	}
	return len(record.IngressRules), len(record.EgressRules)
}

func TestSecurityGroupRules_BothDirections(t *testing.T) {
	t.Parallel()
	for _, dir := range sgDirections {
		t.Run(dir.name+"/authorize lands on its own side", func(t *testing.T) {
			t.Parallel()
			svc := setupTestVPCService(t)
			sgID := createTestSG(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "dir-auth")
			this0, other0 := sgSides(t, svc, sgID, dir.egress)

			rules, err := dir.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(443)})
			require.NoError(t, err)
			require.Len(t, rules, 1)
			assert.Equal(t, dir.egress, aws.BoolValue(rules[0].IsEgress))
			assert.Equal(t, sgID, aws.StringValue(rules[0].GroupId))

			this1, other1 := sgSides(t, svc, sgID, dir.egress)
			assert.Equal(t, this0+1, this1)
			assert.Equal(t, other0, other1)
		})

		t.Run(dir.name+"/duplicate is refused", func(t *testing.T) {
			t.Parallel()
			svc := setupTestVPCService(t)
			sgID := createTestSG(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "dir-dup")
			_, err := dir.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(443)})
			require.NoError(t, err)

			_, err = dir.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(443)})
			requireAWSCode(t, err, awserrors.ErrorInvalidPermissionDuplicate)
		})

		t.Run(dir.name+"/limit counts only its own side", func(t *testing.T) {
			t.Parallel()
			svc := setupTestVPCService(t)
			sgID := createTestSG(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "dir-limit")
			this0, _ := sgSides(t, svc, sgID, dir.egress)

			perms := make([]*ec2.IpPermission, 0, maxRulesPerSGSide-this0)
			for p := 1; p <= maxRulesPerSGSide-this0; p++ {
				perms = append(perms, tcpPerm(int64(p)))
			}
			_, err := dir.authorize(svc, sgID, perms)
			require.NoError(t, err, "rules up to the cap fit")

			_, err = dir.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(9000)})
			requireAWSCode(t, err, awserrors.ErrorRulesPerSecurityGroupLimitExceeded)

			// The full side does not block the other direction.
			other := sgDirections[0]
			if !dir.egress {
				other = sgDirections[1]
			}
			_, err = other.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(9000)})
			require.NoError(t, err)
		})

		t.Run(dir.name+"/revoke by permission and by rule ID", func(t *testing.T) {
			t.Parallel()
			svc := setupTestVPCService(t)
			sgID := createTestSG(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "dir-revoke")
			this0, other0 := sgSides(t, svc, sgID, dir.egress)
			rules, err := dir.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(80), tcpPerm(81)})
			require.NoError(t, err)
			require.Len(t, rules, 2)

			require.NoError(t, dir.revoke(svc, sgID, []*ec2.IpPermission{tcpPerm(80)}, nil))
			require.NoError(t, dir.revoke(svc, sgID, nil, []*string{rules[1].SecurityGroupRuleId}))

			this1, other1 := sgSides(t, svc, sgID, dir.egress)
			assert.Equal(t, this0, this1)
			assert.Equal(t, other0, other1)

			err = dir.revoke(svc, sgID, []*ec2.IpPermission{tcpPerm(80)}, nil)
			requireAWSCode(t, err, awserrors.ErrorInvalidPermissionNotFound)
		})

		t.Run(dir.name+"/revoke ignores the other side", func(t *testing.T) {
			t.Parallel()
			svc := setupTestVPCService(t)
			sgID := createTestSG(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "dir-cross")
			other := sgDirections[0]
			if !dir.egress {
				other = sgDirections[1]
			}
			rules, err := other.authorize(svc, sgID, []*ec2.IpPermission{tcpPerm(80)})
			require.NoError(t, err)

			err = dir.revoke(svc, sgID, []*ec2.IpPermission{tcpPerm(80)}, nil)
			requireAWSCode(t, err, awserrors.ErrorInvalidPermissionNotFound)
			err = dir.revoke(svc, sgID, nil, []*string{rules[0].SecurityGroupRuleId})
			require.Error(t, err)
		})
	}
}
