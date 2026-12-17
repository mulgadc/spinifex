// Leader election, the converge pass and the instance-role document are all
// unexported, and the pass is only reachable through the scheduler's own state.
//
//test:in-package — the converge pass has no exported entry point
package ecs

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ecs"
	awsiam "github.com/aws/aws-sdk-go/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ecs/taskdefinition"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go"
)

// testScheduler is holder's scheduler on a sync bucket of its own, as a
// separate daemon's would be.
func testScheduler(t *testing.T, nc *nats.Conn, svc *Service, holder string) *Scheduler {
	t.Helper()
	return NewScheduler(nc, svc, NewSchedulerLease(kvstore.OpenSyncBucket(testutil.NewJetStream(t, nc)), holder))
}

// electOnce runs sc's election with the scheduler's own callbacks and returns
// what its first onGained returned. stop ends the election and waits for it.
func electOnce(t *testing.T, sc *Scheduler) (stop func(), gainedErr error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	gained := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		kvsync.RunElection(ctx, sc.lease, func(ctx context.Context) error {
			err := sc.onGained(ctx)
			gained <- err
			return err
		}, sc.unsubscribeBus)
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	select {
	case gainedErr = <-gained:
	case <-time.After(10 * time.Second):
		t.Fatal("the election never gained the lease")
	}
	return sync.OnceFunc(stop), gainedErr
}

// requireLeaseKeyAbsent fails unless no node holds the scheduler's key.
func requireLeaseKeyAbsent(t *testing.T, nc *nats.Conn, msg string) {
	t.Helper()
	_, _, err := kvstore.OpenSyncBucket(testutil.NewJetStream(t, nc)).Load(t.Context(), KeyScheduler)
	require.ErrorIs(t, err, kvsync.ErrNotFound, msg)
}

// TestScheduler_StandsDownWithoutIAM is the fleet outage this guards: a leader
// that cannot converge instance roles holds the lease, writes no sts:AssumeRole
// grant, and every agent's credentials lapse an hour later.
func TestScheduler_StandsDownWithoutIAM(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, testRegion, "")
	sc := testScheduler(t, nc, svc, "holder-a")

	stop, err := electOnce(t, sc)
	require.Error(t, err, "a node without IAM must refuse the lease")
	stop()
	assert.False(t, sc.lease.Held())
	assert.Zero(t, sc.subCount())

	// The key must be free, or a healthy node waits out the full TTL.
	requireLeaseKeyAbsent(t, nc, "a node that stood down left its key")
}

// TestConvergeInstanceRoles_RewritesProvisionedAccounts pins the pass that
// carries the grant to already-running clusters, which provisioning alone
// never reaches once capacity has stopped changing.
func TestConvergeInstanceRoles_RewritesProvisionedAccounts(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	iam := newStubIAM()
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: iam})
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	_, err = svc.ensureECSInstanceProfile(testAccountID)
	require.NoError(t, err)

	iam.RolePolicies[ecsInstanceRoleName] = `{"Version":"2012-10-17","Statement":[]}`
	sc := testScheduler(t, nc, svc, "holder-a")
	require.NoError(t, sc.convergeInstanceRoles(t.Context()))

	assert.Contains(t, iam.RolePolicies[ecsInstanceRoleName], "sts:AssumeRole")
}

// TestConvergeInstanceRoles_SkipsAccountsWithoutTheRole keeps the pass from
// creating customer-visible IAM entities in an account that only ever created
// a cluster: the bucket exists there, but nothing draws credentials.
func TestConvergeInstanceRoles_SkipsAccountsWithoutTheRole(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	iam := newStubIAM()
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: iam})
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)

	sc := testScheduler(t, nc, svc, "holder-a")
	require.NoError(t, sc.convergeInstanceRoles(t.Context()))

	assert.Zero(t, iam.CreateRoleCalls)
	assert.Zero(t, iam.CreateInstanceProfileCalls)
	assert.Empty(t, iam.PolicyCalls)
}

// TestConvergeInstanceRoles_LeavesCustomerRoleUnchanged: an ecsInstanceRole the
// customer created is theirs, and a policy written to it blocks their DeleteRole.
func TestConvergeInstanceRoles_LeavesCustomerRoleUnchanged(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	iam := newStubIAM()
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: iam})
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	iam.Roles[ecsInstanceRoleName] = &awsiam.Role{RoleName: aws.String(ecsInstanceRoleName)}

	sc := testScheduler(t, nc, svc, "holder-a")
	require.NoError(t, sc.convergeInstanceRoles(t.Context()))

	assert.Empty(t, iam.PolicyCalls)
	assert.NotContains(t, iam.RolePolicies, ecsInstanceRoleName)
}

// TestConvergeInstanceRoles_CustomerRoleStillDeletes drives real IAM: a scheduler
// pass between a customer's CreateRole and DeleteRole must not make the delete
// fail with DeleteConflict, as it did for a Terraform destroy.
func TestConvergeInstanceRoles_CustomerRoleStillDeletes(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	key, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	iamSvc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, key)
	require.NoError(t, err)
	accounts, err := js.KeyValue(t.Context(), iamdomain.KVBucketAccounts)
	require.NoError(t, err)
	acct, err := json.Marshal(iamdomain.Account{AccountID: testAccountID, AccountName: "tenant", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = accounts.Put(t.Context(), testAccountID, acct)
	require.NoError(t, err)

	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: iamSvc})
	_, err = svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	_, err = iamSvc.CreateRole(testAccountID, &awsiam.CreateRoleInput{
		RoleName:                 aws.String(ecsInstanceRoleName),
		AssumeRolePolicyDocument: aws.String(iamdomain.EC2InstanceTrustPolicy),
	})
	require.NoError(t, err)

	sc := testScheduler(t, nc, svc, "holder-a")
	require.NoError(t, sc.convergeInstanceRoles(t.Context()))

	_, err = iamSvc.DeleteRole(testAccountID, &awsiam.DeleteRoleInput{RoleName: aws.String(ecsInstanceRoleName)})
	require.NoError(t, err)
}

// TestConvergeInstanceRoles_NilIAMIsAnError keeps the guard fail-closed for a
// caller that reaches the pass without going through leader election.
func TestConvergeInstanceRoles_NilIAMIsAnError(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	sc := testScheduler(t, nc, NewService(nc, testRegion, ""), "holder-a")

	err := sc.convergeInstanceRoles(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "IAM", "the log must name the missing dependency")
}

// TestECSInstanceRolePolicyDoc_GrantsAssumeRole is the identity-side half of the
// two-gate model for the agent: without it every task-role and execution-role
// credential mint is denied about an hour after an upgrade.
func TestECSInstanceRolePolicyDoc_GrantsAssumeRole(t *testing.T) {
	t.Parallel()
	doc := ecsInstanceRolePolicyDoc(testAccountID)

	assert.Contains(t, doc, `{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"arn:aws:iam::`+testAccountID+`:role/*"}`)
	assert.Contains(t, doc, `"ecs:*"`)
	assert.Contains(t, doc, `"ecr:GetAuthorizationToken"`)
}

// containerInstanceStatus is i-1's status in the web cluster.
func containerInstanceStatus(t *testing.T, svc *Service) string {
	t.Helper()
	di, err := svc.DescribeContainerInstances(context.Background(), &ecs.DescribeContainerInstancesInput{
		Cluster: aws.String("web"), ContainerInstances: []*string{aws.String("i-1")},
	}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(di.ContainerInstances[0].Status)
}

// A leader that loses the lease must drop the bus and stop reaping, or two
// nodes would mark instances DRAINING and stop their tasks at once. Re-elected,
// it takes both back up.
func TestScheduler_LosingTheLeaseDropsTheBusAndTheReaperUntilReElection(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, testRegion, "").WithDeps(Deps{IAM: newStubIAM()})
	_, err := svc.CreateCluster(context.Background(), &ecs.CreateClusterInput{ClusterName: aws.String("web")}, testAccountID)
	require.NoError(t, err)
	registerInstance(t, svc, "web", "i-1", 1024, 2048)
	kv, err := svc.bucket(t.Context(), testAccountID)
	require.NoError(t, err)
	var rec InstanceRecord
	_, err = taskdefinition.GetJSON(t.Context(), kv, InstanceKey("web", "i-1"), &rec)
	require.NoError(t, err)
	rec.LastSeen = time.Now().UTC().Add(-2 * heartbeatTimeout)
	require.NoError(t, taskdefinition.PutJSON(t.Context(), kv, InstanceKey("web", "i-1"), &rec))

	store := kvstore.OpenSyncBucket(testutil.NewJetStream(t, nc))
	sc := NewScheduler(nc, svc, kvsync.NewLease(store, KeyScheduler, "holder-a", 300*time.Millisecond))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); kvsync.RunElection(ctx, sc.lease, sc.onGained, sc.unsubscribeBus) }()
	t.Cleanup(func() { cancel(); <-done })

	held := func() bool { return sc.lease.Held() && sc.subCount() == 4 }
	require.Eventually(t, held, 5*time.Second, 10*time.Millisecond, "the leader subscribes to the four bus subjects")

	syncKV, err := store.KV(t.Context())
	require.NoError(t, err)
	_, err = syncKV.Put(t.Context(), KeyScheduler, []byte(`{"holder":"holder-b","generation":0}`))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !sc.lease.Held() && sc.subCount() == 0 }, 5*time.Second, 10*time.Millisecond,
		"a lost lease must drop every bus subscription")

	revisit, err := sc.timerPass(t.Context())
	require.NoError(t, err)
	assert.Equal(t, leaseRefresh, revisit)
	assert.Equal(t, "ACTIVE", containerInstanceStatus(t, svc), "a node that lost the lease must not reap")

	require.NoError(t, syncKV.Delete(t.Context(), KeyScheduler))
	require.Eventually(t, held, 5*time.Second, 10*time.Millisecond, "re-elected, the bus comes back")
	_, err = sc.timerPass(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "DRAINING", containerInstanceStatus(t, svc), "the re-elected leader reaps again")
}
