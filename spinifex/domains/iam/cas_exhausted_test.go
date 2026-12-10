package iam

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// lostRaceKV loses every revision-checked write to keys, as when a writer on
// another node changes the record before each retry of this node commits.
type lostRaceKV struct {
	jetstream.KeyValue

	keys []string
	wins int // revision-checked updates of keys that succeed before every later one loses
}

func (k *lostRaceKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	if slices.Contains(k.keys, key) {
		if k.wins > 0 {
			k.wins--
			return k.KeyValue.Update(ctx, key, value, last)
		}
		return 0, jetstream.ErrKeyRevisionMismatch
	}
	return k.KeyValue.Update(ctx, key, value, last)
}

func (k *lostRaceKV) Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if slices.Contains(k.keys, key) && len(opts) > 0 {
		return jetstream.ErrKeyRevisionMismatch
	}
	return k.KeyValue.Delete(ctx, key, opts...)
}

// An IAM write that loses every revision race answers ConcurrentModification
// with 409, not a server error, and leaves the record as it was.
func TestIAMWrites_LosingEveryRevisionRaceReturnConcurrentModification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		bucket func(svc *IAMServiceImpl) *jetstream.KeyValue
		key    string
		setup  func(t *testing.T, svc *IAMServiceImpl)
		write  func(svc *IAMServiceImpl) error
		check  func(t *testing.T, svc *IAMServiceImpl)
	}{
		{
			name:   "DetachUserPolicy",
			bucket: func(svc *IAMServiceImpl) *jetstream.KeyValue { return &svc.usersBucket },
			key:    testAccountID + ".alice",
			setup: func(t *testing.T, svc *IAMServiceImpl) {
				createTestUser(t, svc, "alice")
				policy := createTestPolicy(t, svc, "Kept")
				_, err := svc.AttachUserPolicy(testAccountID, &iam.AttachUserPolicyInput{UserName: aws.String("alice"), PolicyArn: policy.Arn})
				require.NoError(t, err)
			},
			write: func(svc *IAMServiceImpl) error {
				_, err := svc.DetachUserPolicy(testAccountID, &iam.DetachUserPolicyInput{
					UserName:  aws.String("alice"),
					PolicyArn: aws.String("arn:aws:iam::" + testAccountID + ":policy/Kept"),
				})
				return err
			},
		},
		{
			name:   "DetachRolePolicy",
			bucket: func(svc *IAMServiceImpl) *jetstream.KeyValue { return &svc.rolesBucket },
			key:    testAccountID + ".app",
			setup: func(t *testing.T, svc *IAMServiceImpl) {
				createTestRole(t, svc, "app")
				policy := createTestPolicy(t, svc, "Kept")
				_, err := svc.AttachRolePolicy(testAccountID, &iam.AttachRolePolicyInput{RoleName: aws.String("app"), PolicyArn: policy.Arn})
				require.NoError(t, err)
			},
			write: func(svc *IAMServiceImpl) error {
				_, err := svc.DetachRolePolicy(testAccountID, &iam.DetachRolePolicyInput{
					RoleName:  aws.String("app"),
					PolicyArn: aws.String("arn:aws:iam::" + testAccountID + ":policy/Kept"),
				})
				return err
			},
		},
		{
			name:   "TagPolicy",
			bucket: func(svc *IAMServiceImpl) *jetstream.KeyValue { return &svc.policiesBucket },
			key:    testAccountID + ".Tagged",
			setup:  func(t *testing.T, svc *IAMServiceImpl) { createTestPolicy(t, svc, "Tagged") },
			write: func(svc *IAMServiceImpl) error {
				_, err := svc.TagPolicy(testAccountID, &iam.TagPolicyInput{
					PolicyArn: aws.String("arn:aws:iam::" + testAccountID + ":policy/Tagged"),
					Tags:      []*iam.Tag{{Key: aws.String("k"), Value: aws.String("v")}},
				})
				return err
			},
		},
		{
			name:   "DeletePolicy",
			bucket: func(svc *IAMServiceImpl) *jetstream.KeyValue { return &svc.policiesBucket },
			key:    testAccountID + ".Doomed",
			setup:  func(t *testing.T, svc *IAMServiceImpl) { createTestPolicy(t, svc, "Doomed") },
			write: func(svc *IAMServiceImpl) error {
				_, err := svc.DeletePolicy(testAccountID, &iam.DeletePolicyInput{
					PolicyArn: aws.String("arn:aws:iam::" + testAccountID + ":policy/Doomed"),
				})
				return err
			},
		},
		{
			name:   "TagInstanceProfile",
			bucket: func(svc *IAMServiceImpl) *jetstream.KeyValue { return &svc.instanceProfilesBucket },
			key:    testAccountID + ".web",
			setup:  func(t *testing.T, svc *IAMServiceImpl) { createTestInstanceProfile(t, svc, "web") },
			write: func(svc *IAMServiceImpl) error {
				_, err := svc.TagInstanceProfile(testAccountID, &iam.TagInstanceProfileInput{
					InstanceProfileName: aws.String("web"),
					Tags:                []*iam.Tag{{Key: aws.String("k"), Value: aws.String("v")}},
				})
				return err
			},
		},
		{
			name:   "UpdateUser rename",
			bucket: func(svc *IAMServiceImpl) *jetstream.KeyValue { return &svc.usersBucket },
			key:    testAccountID + ".carol",
			setup:  func(t *testing.T, svc *IAMServiceImpl) { createTestUser(t, svc, "carol") },
			write: func(svc *IAMServiceImpl) error {
				_, err := svc.UpdateUser(testAccountID, &iam.UpdateUserInput{
					UserName:    aws.String("carol"),
					NewUserName: aws.String("dora"),
				})
				return err
			},
			check: func(t *testing.T, svc *IAMServiceImpl) {
				_, err := svc.getUser(t.Context(), testAccountID, "dora")
				assert.Equal(t, awserrors.ErrorIAMNoSuchEntity, awserrors.ValidErrorCodeFromError(err), "a failed rename must not leave the new name")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := setupTestIAMService(t)
			tc.setup(t, svc)
			bucket := tc.bucket(svc)
			before, err := (*bucket).Get(t.Context(), tc.key)
			require.NoError(t, err)
			*bucket = &lostRaceKV{KeyValue: *bucket, keys: []string{tc.key}}

			err = tc.write(svc)
			require.Error(t, err)
			assert.Equal(t, "ConcurrentModification", awserrors.ValidErrorCodeFromError(err))
			assert.Equal(t, http.StatusConflict, awserrors.HTTPStatusForError(err))

			after, err := (*bucket).Get(t.Context(), tc.key)
			require.NoError(t, err)
			assert.Equal(t, before.Revision(), after.Revision(), "a write that lost every race must not change the record")
			if tc.check != nil {
				tc.check(t, svc)
			}
		})
	}
}

// A rename whose rollback also loses leaves the new record, so it must not
// answer ConcurrentModification, which tells the client nothing changed.
func TestUpdateUser_RenameWhoseRollbackLosesIsNotConcurrentModification(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestUser(t, svc, "erin")
	oldKey := testAccountID + ".erin"
	before, err := svc.usersBucket.Get(t.Context(), oldKey)
	require.NoError(t, err)
	svc.usersBucket = &lostRaceKV{KeyValue: svc.usersBucket, keys: []string{oldKey, testAccountID + ".fay"}}

	_, err = svc.UpdateUser(testAccountID, &iam.UpdateUserInput{UserName: aws.String("erin"), NewUserName: aws.String("fay")})
	require.Error(t, err)
	assert.NotEqual(t, awserrors.ErrorIAMConcurrentModification, awserrors.ValidErrorCodeFromError(err))
	assert.Equal(t, http.StatusInternalServerError, awserrors.HTTPStatusForError(err))

	after, err := svc.usersBucket.Get(t.Context(), oldKey)
	require.NoError(t, err)
	assert.Equal(t, before.Revision(), after.Revision(), "the old record must be unchanged")
}

// A rename whose access-key rollback loses every race leaves the key on the new
// name, so it must not answer ConcurrentModification either.
func TestUpdateUser_RenameWhoseKeyRollbackLosesIsNotConcurrentModification(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestUser(t, svc, "gail")
	key, err := svc.CreateAccessKey(testAccountID, &iam.CreateAccessKeyInput{UserName: aws.String("gail")})
	require.NoError(t, err)
	keyID := *key.AccessKey.AccessKeyId
	svc.usersBucket = &lostRaceKV{KeyValue: svc.usersBucket, keys: []string{testAccountID + ".gail"}}
	svc.accessKeysBucket = &lostRaceKV{KeyValue: svc.accessKeysBucket, keys: []string{keyID}, wins: 1}

	_, err = svc.UpdateUser(testAccountID, &iam.UpdateUserInput{UserName: aws.String("gail"), NewUserName: aws.String("hana")})
	require.Error(t, err)
	assert.NotEqual(t, awserrors.ErrorIAMConcurrentModification, awserrors.ValidErrorCodeFromError(err))
	assert.Equal(t, http.StatusInternalServerError, awserrors.HTTPStatusForError(err))
}
