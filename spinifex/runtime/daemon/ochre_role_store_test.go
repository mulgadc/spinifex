package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAssumer struct {
	out *sts.AssumeRoleOutput
	err error
	got stsdomain.BedrockKnowledgeBaseSessionRequest
}

func (f *fakeAssumer) AssumeRoleForBedrockKnowledgeBase(_ context.Context, req stsdomain.BedrockKnowledgeBaseSessionRequest) (*sts.AssumeRoleOutput, error) {
	f.got = req
	return f.out, f.err
}

func TestRoleStoreFactory_BuildsAStoreFromTheSessionCredentials(t *testing.T) {
	t.Parallel()
	expiry := time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)
	assumer := &fakeAssumer{out: &sts.AssumeRoleOutput{Credentials: &sts.Credentials{
		AccessKeyId: aws.String("ASIAEXAMPLE"), SecretAccessKey: aws.String("secret-value"), SessionToken: aws.String("token-value"), Expiration: aws.Time(expiry),
	}}}
	var ak, sk, token string
	built := objectstore.NewMemoryObjectStore()
	factory := roleStoreFactory(assumer, func(a, s, tok string) objectstore.ObjectStore {
		ak, sk, token = a, s, tok
		return built
	})

	store, got, err := factory(context.Background(), "111111111111", "arn:aws:iam::111111111111:role/kb-role", "job-1")

	require.NoError(t, err)
	assert.Same(t, built, store)
	assert.Equal(t, expiry, got)
	assert.Equal(t, []string{"ASIAEXAMPLE", "secret-value", "token-value"}, []string{ak, sk, token})
	assert.Equal(t, stsdomain.BedrockKnowledgeBaseSessionRequest{AccountID: "111111111111", RoleARN: "arn:aws:iam::111111111111:role/kb-role", SessionID: "job-1"}, assumer.got)
}

func TestRoleStoreFactory_AnAssumeFailureOrIncompleteCredentialsBuildsNoStore(t *testing.T) {
	t.Parallel()
	built := func(string, string, string) objectstore.ObjectStore {
		t.Fatal("no store may be built without credentials")
		return nil
	}
	for name, assumer := range map[string]*fakeAssumer{
		"denied":     {err: errors.New("AccessDenied")},
		"no secret":  {out: &sts.AssumeRoleOutput{Credentials: &sts.Credentials{AccessKeyId: aws.String("a"), SessionToken: aws.String("t"), Expiration: aws.Time(time.Now())}}},
		"no creds":   {out: &sts.AssumeRoleOutput{}},
		"no expires": {out: &sts.AssumeRoleOutput{Credentials: &sts.Credentials{AccessKeyId: aws.String("a"), SecretAccessKey: aws.String("s"), SessionToken: aws.String("t")}}},
	} {
		t.Run(name, func(t *testing.T) {
			store, _, err := roleStoreFactory(assumer, built)(context.Background(), "111111111111", "arn:aws:iam::111111111111:role/kb-role", "job-1")
			require.Error(t, err)
			assert.Nil(t, store)
		})
	}
}

func TestFailClosedStoreFactory_RefusesEveryJob(t *testing.T) {
	t.Parallel()
	cause := errors.New("IAM unavailable")

	store, _, err := failClosedStoreFactory(cause)(context.Background(), "111111111111", "arn:aws:iam::111111111111:role/kb-role", "job-1")

	require.ErrorIs(t, err, cause)
	assert.Nil(t, store)
}
