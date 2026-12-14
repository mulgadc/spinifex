package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A node holds an instance with no reservation and no record exists for it.
// The strict account listing must fail, while the customer listing through
// the same handler still skips the instance and answers.
func TestDescribeInstances_StrictListingFailsOnMalformedNodeOnlyInstance(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)

	mgr := vm.NewManager()
	mgr.Replace(map[string]*vm.VM{
		"i-malformed": {
			ID: "i-malformed", Status: vm.StateRunning, AccountID: testAccountID,
			Instance: &ec2.Instance{InstanceId: aws.String("i-malformed")},
		},
	})
	svc := ec2instance.NewInstanceServiceImpl(nil, nil, nc, nil, mgr, nil, nil)
	_, err := nc.Subscribe("ec2.DescribeInstances", asMsgHandler(handleNATSRequest("node-1", svc.DescribeInstances)))
	require.NoError(t, err)
	noRecords, err := json.Marshal(&ec2.DescribeInstancesOutput{})
	require.NoError(t, err)
	_, err = nc.Subscribe("ec2.DescribeAccountInstanceRecords", func(msg *nats.Msg) { _ = msg.Respond(noRecords) })
	require.NoError(t, err)
	require.NoError(t, nc.Flush())

	out, err := ec2instanceapi.DescribeAccountInstancesStrict(context.Background(), nc, []string{"node-1"}, testAccountID,
		ec2instanceapi.WithFanoutTimeout(200*time.Millisecond))
	require.Error(t, err)
	assert.Nil(t, out)
	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)

	customer, err := natsmsg.NATSRequest[ec2.DescribeInstancesOutput](context.Background(), nc, "ec2.DescribeInstances",
		&ec2.DescribeInstancesInput{}, 5*time.Second, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, customer.Reservations)
}
