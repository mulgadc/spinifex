package natgw

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// apiSubjects records the JetStream API subjects that run sends.
func apiSubjects(t *testing.T, nc *nats.Conn, run func()) []string {
	t.Helper()
	sub, err := nc.SubscribeSync("$JS.API.>")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	require.NoError(t, nc.Flush())
	run()
	// The flush round trip delivers every earlier message to sub first.
	require.NoError(t, nc.Flush())
	n, _, err := sub.Pending()
	require.NoError(t, err)
	subjects := make([]string, 0, n)
	for range n {
		msg, err := sub.NextMsg(time.Second)
		require.NoError(t, err)
		subjects = append(subjects, msg.Subject)
	}
	return subjects
}

const (
	subnetLeaderGet = "$JS.API.STREAM.MSG.GET.KV_" + ec2vpc.KVBucketSubnets
	eipLeaderGet    = "$JS.API.STREAM.MSG.GET.KV_" + ec2eip.KVBucketEIPs
)

// checkReads returns the reads of the subnet and address buckets in subjects.
func checkReads(subjects []string) []string {
	var reads []string
	for _, subject := range subjects {
		for _, bucket := range []string{ec2vpc.KVBucketSubnets, ec2eip.KVBucketEIPs} {
			if strings.HasPrefix(subject, "$JS.API.DIRECT.GET.KV_"+bucket) || subject == "$JS.API.STREAM.MSG.GET.KV_"+bucket {
				reads = append(reads, subject)
			}
		}
	}
	return reads
}

// CreateNatGateway decides that its subnet and its address exist from one leader
// read each. It sends no direct get, which a lagging replica could answer.
func TestCreateNatGateway_ChecksReadTheLeaderOnly(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	subjects := apiSubjects(t, svc.natsConn, func() {
		_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
			SubnetId: aws.String("subnet-pub1"), AllocationId: aws.String("eipalloc-test1"),
		}, testAccountID)
		require.NoError(t, err)
	})
	assert.Equal(t, []string{subnetLeaderGet, eipLeaderGet}, checkReads(subjects))
}

// A customer value that is a subject wildcard is not found, and no read is sent
// for it, so it cannot match another record.
func TestCreateNatGateway_WildcardIDIsNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	create := func(subnetID, allocID, code string) []string {
		return checkReads(apiSubjects(t, svc.natsConn, func() {
			_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
				SubnetId: aws.String(subnetID), AllocationId: aws.String(allocID),
			}, testAccountID)
			testutil.RequireAWSCode(t, err, code)
		}))
	}

	for _, wildcard := range []string{"*", ">"} {
		assert.Empty(t, create(wildcard, "eipalloc-test1", awserrors.ErrorInvalidSubnetIDNotFound))
		assert.Equal(t, []string{subnetLeaderGet},
			create("subnet-pub1", wildcard, awserrors.ErrorInvalidElasticIpIDNotFound))
	}
}

// An expired, purged or removed key is absent, as a KV get reads it.
func TestRemovedReadsEveryAbsenceMarker(t *testing.T) {
	t.Parallel()
	for _, header := range []nats.Header{
		{kvOperationHeader: {"DEL"}},
		{kvOperationHeader: {"PURGE"}},
		{jetstream.MarkerReasonHeader: {"MaxAge"}},
		{jetstream.MarkerReasonHeader: {"Purge"}},
		{jetstream.MarkerReasonHeader: {"Remove"}},
	} {
		assert.True(t, removed(header), "%v", header)
	}
	assert.False(t, removed(nats.Header{}))
	assert.False(t, removed(nil))
}
