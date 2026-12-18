package connect_test

import (
	"encoding/base64"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAWSAccount   = "111122223333"
	otherAWSAccount  = "444455556666"
	testRegion       = "ap-southeast-2"
	testConnectionID = "conn-0a1b2c3d4e5f"
)

func testCode() connect.Code {
	return connect.Code{
		Region:           testRegion,
		TrustAnchorARN:   "arn:aws:rolesanywhere:" + testRegion + ":" + testAWSAccount + ":trust-anchor/2b9a6c1e-4d1f-4a0b-9c3e-1f2e3d4c5b6a",
		ProfileARN:       "arn:aws:rolesanywhere:" + testRegion + ":" + testAWSAccount + ":profile/7c1d2e3f-5a6b-4c7d-8e9f-0a1b2c3d4e5f",
		DiscoveryRoleARN: "arn:aws:iam::" + testAWSAccount + ":role/" + connect.DiscoveryRolePrefix + testConnectionID,
	}
}

func TestDecodeCode(t *testing.T) {
	t.Parallel()
	valid := testCode()

	mixed := testCode()
	mixed.ProfileARN = "arn:aws:rolesanywhere:" + testRegion + ":" + otherAWSAccount + ":profile/7c1d2e3f"

	mixedData := testCode()
	mixedData.DataRoleARN = "arn:aws:iam::" + otherAWSAccount + ":role/SpinifexMigrationData-" + testConnectionID

	withData := testCode()
	withData.DataRoleARN = "arn:aws:iam::" + testAWSAccount + ":role/SpinifexMigrationData-" + testConnectionID

	otherRegion := testCode()
	otherRegion.Region = "us-east-1"

	swapped := testCode()
	swapped.ProfileARN, swapped.TrustAnchorARN = swapped.TrustAnchorARN, swapped.ProfileARN

	tests := []struct {
		name    string
		code    string
		want    connect.Code
		wantErr string
	}{
		{name: "valid", code: connect.EncodeCode(valid), want: valid},
		{name: "surrounding space", code: "  " + connect.EncodeCode(valid) + "\n", want: valid},
		{name: "valid with data role", code: connect.EncodeCode(withData), want: withData},
		{name: "bad prefix", code: "spxmig2." + connect.EncodeCode(valid)[len(connect.CodePrefix):], wantErr: "must start with"},
		{name: "no prefix", code: connect.EncodeCode(valid)[len(connect.CodePrefix):], wantErr: "must start with"},
		{name: "not base64", code: connect.CodePrefix + "!!!", wantErr: "not valid base64"},
		{name: "not json", code: connect.CodePrefix + base64.StdEncoding.EncodeToString([]byte("hello")), wantErr: "does not hold"},
		{name: "two accounts", code: connect.EncodeCode(mixed), wantErr: "more than one AWS account"},
		{name: "data role in another account", code: connect.EncodeCode(mixedData), wantErr: "more than one AWS account"},
		{name: "region differs from ARNs", code: connect.EncodeCode(otherRegion), wantErr: "is in Region"},
		{name: "ARN of the wrong kind", code: connect.EncodeCode(swapped), wantErr: "is not a trust-anchor ARN"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := connect.DecodeCode(tc.code)
			if tc.wantErr != "" {
				require.ErrorIs(t, err, connect.ErrInvalidCode)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			tc.want.AccountID = testAWSAccount
			assert.Equal(t, tc.want, got)
		})
	}
}

// The stack output is a CloudFormation Fn::Base64 of this exact JSON shape,
// with both role ARNs.
func TestDecodeCode_StackOutputShape(t *testing.T) {
	t.Parallel()
	c := testCode()
	c.DataRoleARN = "arn:aws:iam::" + testAWSAccount + ":role/" + connect.DataRolePrefix + testConnectionID
	body := `{"r":"` + c.Region + `","ta":"` + c.TrustAnchorARN + `","p":"` + c.ProfileARN + `","d":"` + c.DiscoveryRoleARN + `","x":"` + c.DataRoleARN + `"}`
	got, err := connect.DecodeCode(connect.CodePrefix + base64.StdEncoding.EncodeToString([]byte(body)))
	require.NoError(t, err)
	assert.Equal(t, testAWSAccount, got.AccountID)
	assert.Equal(t, c.DiscoveryRoleARN, got.DiscoveryRoleARN)
	assert.Equal(t, c.DataRoleARN, got.DataRoleARN)
}
