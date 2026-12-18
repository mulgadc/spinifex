package awsgw_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go/service/ecs"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ecsdomain "github.com/mulgadc/spinifex/spinifex/domains/ecs"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

const staleSystemPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ecs:ListClusters","Resource":"*"}]}`

// TestECSConverge_CustomerInstanceRoleStillDeletes: a customer creates
// ecsInstanceRole and deletes it through the IAM API, with one ECS scheduler
// pass between. The pass must not leave a policy that blocks the DeleteRole.
func TestECSConverge_CustomerInstanceRoleStillDeletes(t *testing.T) {
	t.Parallel()
	e := newCBEnv(t, cbEnvOpts{})
	e.putUserPolicy(t, "alice", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:*","Resource":"*"}]}`)
	iamForm := func(action string, kv ...string) map[string][]string {
		f := cbForm(action, kv...)
		f.Set("Version", "2010-05-08")
		return f
	}

	rec := e.request(t, e.h, e.alice, "iam", iamForm("CreateRole",
		"RoleName", "ecsInstanceRole", "AssumeRolePolicyDocument", iamdomain.EC2InstanceTrustPolicy))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// A second account holds a role Spinifex created with a stale document. Its
	// rewrite shows a converge pass ran; stopping the scheduler then waits it out.
	sentinel, err := e.iam.CreateAccount("sentinel")
	require.NoError(t, err)
	_, err = e.iam.CreateRole(sentinel.AccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("ecsInstanceRole"),
		AssumeRolePolicyDocument: aws.String(iamdomain.EC2InstanceTrustPolicy),
		Description:              aws.String(iamdomain.SystemRoleDescription),
	})
	require.NoError(t, err)
	_, err = e.iam.PutRolePolicy(sentinel.AccountID, &iam.PutRolePolicyInput{
		RoleName: aws.String("ecsInstanceRole"), PolicyName: aws.String("ecsInstanceRolePolicy"),
		PolicyDocument: aws.String(staleSystemPolicy),
	})
	require.NoError(t, err)

	svc := ecsdomain.NewService(e.nc, "us-east-1", "").WithDeps(ecsdomain.Deps{IAM: e.iam})
	for _, acct := range []string{e.accountID, sentinel.AccountID} {
		_, err := svc.CreateCluster(t.Context(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, acct)
		require.NoError(t, err)
	}
	lease := ecsdomain.NewSchedulerLease(kvstore.OpenSyncBucket(testutil.NewJetStream(t, e.nc)), "holder-a")
	ctx, cancel := context.WithCancel(t.Context())
	// Held before Run, so the first timer pass leads instead of waiting a
	// lease refresh for the election goroutine.
	tok, err := lease.TryLock(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { lease.Unlock(context.Background(), tok) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		ecsdomain.NewScheduler(e.nc, svc, lease).Run(ctx)
	}()
	require.Eventually(t, func() bool {
		out, err := e.iam.GetRolePolicy(sentinel.AccountID, &iam.GetRolePolicyInput{
			RoleName: aws.String("ecsInstanceRole"), PolicyName: aws.String("ecsInstanceRolePolicy"),
		})
		return err == nil && aws.ToString(out.PolicyDocument) != staleSystemPolicy
	}, 30*time.Second, 20*time.Millisecond, "the scheduler converges the sentinel's system role")
	cancel()
	<-done

	rec = e.request(t, e.h, e.alice, "iam", iamForm("DeleteRole", "RoleName", "ecsInstanceRole"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
