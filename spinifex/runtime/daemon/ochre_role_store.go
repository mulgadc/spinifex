package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/policyauth"
	"github.com/nats-io/nats.go/jetstream"
)

// knowledgeBaseRoleAssumer issues a Bedrock session on a knowledge base's
// execution role.
type knowledgeBaseRoleAssumer interface {
	AssumeRoleForBedrockKnowledgeBase(ctx context.Context, req stsdomain.BedrockKnowledgeBaseSessionRequest) (*sts.AssumeRoleOutput, error)
}

var _ knowledgeBaseRoleAssumer = (*stsdomain.STSServiceImpl)(nil)

// roleStoreFactory gives each ingest job an object store that signs as the
// execution role. The credentials stay inside the store and never reach a log
// or an error.
func roleStoreFactory(assumer knowledgeBaseRoleAssumer, newStore func(accessKey, secretKey, sessionToken string) objectstore.ObjectStore) ochrevector.StoreFactory {
	return func(ctx context.Context, accountID, roleArn, sessionName string) (objectstore.ObjectStore, time.Time, error) {
		out, err := assumer.AssumeRoleForBedrockKnowledgeBase(ctx, stsdomain.BedrockKnowledgeBaseSessionRequest{
			AccountID: accountID, RoleARN: roleArn, SessionID: sessionName,
		})
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("assume the knowledge base execution role: %w", err)
		}
		creds := out.Credentials
		if creds == nil || creds.AccessKeyId == nil || creds.SecretAccessKey == nil || creds.SessionToken == nil || creds.Expiration == nil {
			return nil, time.Time{}, errors.New("assume the knowledge base execution role: incomplete credentials")
		}
		return newStore(aws.StringValue(creds.AccessKeyId), aws.StringValue(creds.SecretAccessKey), aws.StringValue(creds.SessionToken)), aws.TimeValue(creds.Expiration), nil
	}
}

// failClosedStoreFactory refuses every job, so a daemon that could not build its
// role service never reads a customer bucket with the platform key.
func failClosedStoreFactory(cause error) ochrevector.StoreFactory {
	return func(context.Context, string, string, string) (objectstore.ObjectStore, time.Time, error) {
		return nil, time.Time{}, fmt.Errorf("the knowledge base role service is unavailable: %w", cause)
	}
}

// ochreRoleGates builds the in-process IAM and STS services once, as the
// migration copy does, and returns what runs on them: the store factory for
// ingest and the policy check for each store operation. A build failure returns
// a factory that refuses every job and a nil authorizer, which denies.
func (d *Daemon) ochreRoleGates(ctx context.Context, js jetstream.JetStream, masterKey []byte) (ochrevector.StoreFactory, ochrevector.Authorizer) {
	iamSvc, err := iamdomain.NewIAMServiceWithRetry(ctx, d.natsConn, masterKey)
	if err != nil {
		slog.Warn("Ochre cannot act as the execution role: IAM service unavailable", "err", err)
		return failClosedStoreFactory(err), nil
	}
	stsSvc, err := stsdomain.NewSTSServiceImpl(ctx, d.natsConn, iamSvc, masterKey, ekscluster.NewOIDCJWKSReader(js))
	if err != nil {
		slog.Warn("Ochre cannot act as the execution role: STS service unavailable", "err", err)
		return failClosedStoreFactory(err), nil
	}
	host := netaddr.DialTarget(d.config.Predastore.Host)
	region := d.config.Predastore.Region
	factory := roleStoreFactory(stsSvc, func(accessKey, secretKey, sessionToken string) objectstore.ObjectStore {
		return objectstore.NewS3ObjectStoreWithSession(host, region, accessKey, secretKey, sessionToken)
	})
	return factory, policyauth.New(iamSvc).AssumingRoleAuthorizer(stsSvc)
}
