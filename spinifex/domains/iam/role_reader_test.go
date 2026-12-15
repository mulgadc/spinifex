package iam_test

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const readerTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`

// The reader returns the record GetRole serves and the same missing-role error.
func TestRoleReader_ReadsWhatGetRoleServes(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)
	account, err := svc.CreateAccount("tenant@example.com")
	require.NoError(t, err)
	_, err = svc.CreateRole(account.AccountID, &iam.CreateRoleInput{
		RoleName: aws.String("exec"), Path: aws.String("/team/"), AssumeRolePolicyDocument: aws.String(readerTrust)})
	require.NoError(t, err)
	reader := iamdomain.NewRoleReader(js)

	role, err := reader.Role(t.Context(), account.AccountID, "exec")
	require.NoError(t, err)
	served, err := svc.GetRole(account.AccountID, &iam.GetRoleInput{RoleName: aws.String("exec")})
	require.NoError(t, err)
	assert.Equal(t, aws.StringValue(served.Role.Arn), role.ARN)
	assert.Equal(t, "/team/", role.Path)
	assert.Equal(t, account.AccountID, role.AccountID)
	assert.JSONEq(t, readerTrust, role.AssumeRolePolicyDocument)

	_, err = reader.Role(t.Context(), account.AccountID, "absent")
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity), "a missing role is NoSuchEntity: %v", err)
	_, err = reader.Role(t.Context(), "000000000999", "exec")
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity), "another account's name is not visible: %v", err)
}

// Without IAM's bucket the reader fails to read and does not create it.
func TestRoleReader_MissingBucketIsAReadError(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	_, err := iamdomain.NewRoleReader(js).Role(t.Context(), "000000000001", "exec")
	require.Error(t, err)
	assert.False(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity), "an unreadable store is not a missing role")
	_, err = js.KeyValue(t.Context(), iamdomain.KVBucketRoles)
	assert.ErrorIs(t, err, jetstream.ErrBucketNotFound)
}

func TestRoleReader_UndecodableRecordIsAReadError(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	_, err = iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)
	roles, err := js.KeyValue(t.Context(), iamdomain.KVBucketRoles)
	require.NoError(t, err)
	_, err = roles.Put(t.Context(), "000000000001.exec", []byte("{not json"))
	require.NoError(t, err)

	_, err = iamdomain.NewRoleReader(js).Role(t.Context(), "000000000001", "exec")
	require.Error(t, err)
	assert.False(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity))
}
