package launchtemplate

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getErrKV answers err for every read of key and passes the rest through.
type getErrKV struct {
	jetstream.KeyValue

	key string
	err error
}

func (k *getErrKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if key == k.key {
		return nil, k.err
	}
	return k.KeyValue.Get(ctx, key)
}

// A record the store reports absent is NotFound; any other read failure is an
// internal error, so a caller never acts on a record that may still exist.
func TestLaunchTemplateReadsAnswerNotFoundOnlyForAnAbsentKey(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		versionCode string
		deleteCode  string
		headerCode  string
	}{
		{"absent key", jetstream.ErrKeyNotFound, awserrors.ErrorInvalidLaunchTemplateIdVersionNotFound,
			launchTemplateVersionDoesNotExist, awserrors.ErrorInvalidLaunchTemplateIdNotFound},
		{"failed read", errInjected, awserrors.ErrorServerInternal,
			awserrors.ErrorServerInternal, awserrors.ErrorServerInternal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := setupTestService(t)
			id := aws.StringValue(createTemplate(t, svc, "web", "t3.micro").LaunchTemplateId)
			addVersion(t, svc, id, "t3.large", "")
			inner := svc.kv

			svc.kv = &getErrKV{KeyValue: inner, key: versionKey(testAccountID, id, 2), err: tc.err}
			err := ExpandRunInstances(context.Background(), svc, &ec2.RunInstancesInput{
				LaunchTemplate: &ec2.LaunchTemplateSpecification{LaunchTemplateId: aws.String(id), Version: aws.String("2")},
			}, testAccountID)
			assertCode(t, err, tc.versionCode)

			out, err := svc.DeleteLaunchTemplateVersions(context.Background(), &ec2.DeleteLaunchTemplateVersionsInput{
				LaunchTemplateId: aws.String(id), Versions: []*string{aws.String("2")},
			}, testAccountID)
			require.NoError(t, err)
			assert.Empty(t, out.SuccessfullyDeletedLaunchTemplateVersions)
			require.Len(t, out.UnsuccessfullyDeletedLaunchTemplateVersions, 1)
			assert.Equal(t, tc.deleteCode, aws.StringValue(out.UnsuccessfullyDeletedLaunchTemplateVersions[0].ResponseError.Code))

			svc.kv = &getErrKV{KeyValue: inner, key: kvstore.AccountKey(testAccountID, id), err: tc.err}
			_, err = svc.DescribeLaunchTemplates(context.Background(), &ec2.DescribeLaunchTemplatesInput{
				LaunchTemplateIds: []*string{aws.String(id)},
			}, testAccountID)
			assertCode(t, err, tc.headerCode)
		})
	}
}
