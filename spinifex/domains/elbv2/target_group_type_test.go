package elbv2

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTargetGroupType(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	ipOut, err := svc.CreateTargetGroup(t.Context(), &elbv2.CreateTargetGroupInput{
		Name: aws.String("ip-tg"), Port: aws.Int64(80), TargetType: aws.String(elbv2.TargetTypeEnumIp),
	}, testAccountID)
	require.NoError(t, err)
	ipArn := aws.StringValue(ipOut.TargetGroups[0].TargetGroupArn)
	instanceArn := ownedTargetGroup(t, svc, "instance-tg")

	for name, tc := range map[string]struct {
		arn, want string
	}{
		"ip target group":       {ipArn, elbv2.TargetTypeEnumIp},
		"instance target group": {instanceArn, elbv2.TargetTypeEnumInstance},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := svc.TargetGroupType(t.Context(), &TargetGroupTypeInput{TargetGroupArn: tc.arn}, testAccountID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, out.TargetType)
		})
	}

	for name, tc := range map[string]struct {
		arn, account, code string
	}{
		"other account": {ipArn, attackerAccountID, awserrors.ErrorELBv2TargetGroupNotFound},
		"unknown ARN":   {ipArn[:len(ipArn)-4] + "beef", testAccountID, awserrors.ErrorELBv2TargetGroupNotFound},
		"malformed ARN": {"not-an-arn", testAccountID, awserrors.ErrorELBv2TargetGroupNotFound},
		"empty ARN":     {"", testAccountID, awserrors.ErrorMissingParameter},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := svc.TargetGroupType(t.Context(), &TargetGroupTypeInput{TargetGroupArn: tc.arn}, tc.account)
			assert.True(t, awserrors.IsErrorCode(err, tc.code), "err = %v", err)
		})
	}
}
