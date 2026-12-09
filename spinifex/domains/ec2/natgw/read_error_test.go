package natgw

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
)

// An absent subnet or allocation is NotFound; a failed leader read of a present
// one is a server error.
func TestCreateNatGatewayReadError(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	create := func(subnetID, allocID string) error {
		_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
			SubnetId: aws.String(subnetID), AllocationId: aws.String(allocID),
		}, testAccountID)
		return err
	}

	testutil.RequireAWSCode(t, create("subnet-absent", "eipalloc-test1"), awserrors.ErrorInvalidSubnetIDNotFound)
	testutil.RequireAWSCode(t, create("subnet-pub1", "eipalloc-absent"), awserrors.ErrorInvalidElasticIpIDNotFound)

	failed := func(context.Context, string) ([]byte, uint64, error) {
		return nil, 0, errors.New("injected leader read failure")
	}
	eipLeader := svc.eipLeader
	svc.eipLeader = failed
	testutil.RequireAWSCode(t, create("subnet-pub1", "eipalloc-test1"), awserrors.ErrorServerInternal)

	svc.eipLeader = eipLeader
	svc.subnetLeader = failed
	testutil.RequireAWSCode(t, create("subnet-pub1", "eipalloc-test1"), awserrors.ErrorServerInternal)
}

// A customer value that is a subject wildcard is not found, and it never
// becomes a leader read that could match another record.
func TestCreateNatGateway_WildcardIDIsNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	var reads []string
	counted := func(next leaderRead) leaderRead {
		return func(ctx context.Context, key string) ([]byte, uint64, error) {
			value, rev, err := next(ctx, key)
			if !errors.Is(err, jetstream.ErrInvalidKey) {
				reads = append(reads, key)
			}
			return value, rev, err
		}
	}
	svc.subnetLeader, svc.eipLeader = counted(svc.subnetLeader), counted(svc.eipLeader)
	create := func(subnetID, allocID string) error {
		_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
			SubnetId: aws.String(subnetID), AllocationId: aws.String(allocID),
		}, testAccountID)
		return err
	}

	for _, wildcard := range []string{"*", ">"} {
		testutil.RequireAWSCode(t, create(wildcard, "eipalloc-test1"), awserrors.ErrorInvalidSubnetIDNotFound)
		testutil.RequireAWSCode(t, create("subnet-pub1", wildcard), awserrors.ErrorInvalidElasticIpIDNotFound)
	}
	// Only the valid subnet of the second call of each pair reaches the leader.
	assert.Equal(t, []string{
		kvstore.AccountKey(testAccountID, "subnet-pub1"),
		kvstore.AccountKey(testAccountID, "subnet-pub1"),
	}, reads)
}
