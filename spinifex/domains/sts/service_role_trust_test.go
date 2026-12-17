package sts_test

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
)

const trustsMigration = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole"}]}`

// failingRoles is an IAM store that cannot be read.
type failingRoles struct{}

func (failingRoles) GetRole(string, *iam.GetRoleInput) (*iam.GetRoleOutput, error) {
	return nil, errors.New("nats: timeout")
}

// The trust check returns the ID of the role it read, so a caller can tell a
// role made again under the same ARN from the role it resolved before.
func TestServiceRoleTrust_ReturnsTheIDOfTheRoleItChecked(t *testing.T) {
	t.Parallel()
	svc, _, _ := roleStore(t)
	trusted := createRole(t, svc, "migrate", "/team/", trustsMigration)
	lambdaOnly := createRole(t, svc, "lambda", "", trustsLambda)
	trust := stsdomain.ServiceRoleTrust(svc, "migration.spinifex.com")

	out, err := svc.GetRole(checkAccount, &iam.GetRoleInput{RoleName: aws.String("migrate")})
	require.NoError(t, err)
	id, err := trust(checkAccount, trusted)
	require.NoError(t, err)
	assert.Equal(t, aws.StringValue(out.Role.RoleId), id)
	require.NotEmpty(t, id)

	_, err = svc.DeleteRole(checkAccount, &iam.DeleteRoleInput{RoleName: aws.String("migrate")})
	require.NoError(t, err)
	_, err = trust(checkAccount, trusted)
	require.ErrorIs(t, err, passrole.ErrUntrusted, "a deleted role")
	again := createRole(t, svc, "migrate", "/team/", trustsMigration)
	require.Equal(t, trusted, again)
	newID, err := trust(checkAccount, again)
	require.NoError(t, err)
	assert.NotEqual(t, id, newID, "a role made again has a new ID")

	for name, arn := range map[string]string{
		"no trust of the service": lambdaOnly,
		"path not stored":         "arn:aws:iam::" + checkAccount + ":role/migrate",
		"malformed":               "migrate",
	} {
		_, err := trust(checkAccount, arn)
		require.ErrorIs(t, err, passrole.ErrUntrusted, name)
	}

	_, err = stsdomain.ServiceRoleTrust(failingRoles{}, "migration.spinifex.com")(checkAccount, trusted)
	require.Error(t, err)
	assert.NotErrorIs(t, err, passrole.ErrUntrusted, "an outage is not a refusal")
}
