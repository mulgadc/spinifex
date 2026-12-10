package daemon

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// provenFleet is a two-node daemon view with the stopped and terminated records
// empty. Each call of node adds one node that answers the describe fan-out.
func provenFleet(t *testing.T) (d *Daemon, node func(instanceIDs ...string)) {
	t.Helper()
	_, nc := testutil.StartTestNATS(t)
	respond := func(subject string, out *ec2.DescribeInstancesOutput) {
		t.Helper()
		payload, err := json.Marshal(out)
		require.NoError(t, err)
		_, err = nc.Subscribe(subject, func(msg *nats.Msg) { _ = msg.Respond(payload) })
		require.NoError(t, err)
		require.NoError(t, nc.Flush())
	}
	respond("ec2.DescribeStoppedInstances", &ec2.DescribeInstancesOutput{})
	respond("ec2.DescribeTerminatedInstances", &ec2.DescribeInstancesOutput{})

	d = &Daemon{natsConn: nc, clusterConfig: &config.ClusterConfig{
		Nodes: map[string]config.Config{"node-1": {}, "node-2": {}},
	}}
	return d, func(instanceIDs ...string) {
		t.Helper()
		out := &ec2.DescribeInstancesOutput{Reservations: []*ec2.Reservation{}}
		for _, id := range instanceIDs {
			out.Reservations = append(out.Reservations, &ec2.Reservation{
				ReservationId: aws.String("r-" + id),
				Instances: []*ec2.Instance{{
					InstanceId: aws.String(id),
					State:      &ec2.InstanceState{Name: aws.String(ec2.InstanceStateNameStopping)},
				}},
			})
		}
		respond("ec2.DescribeInstances", out)
	}
}

func describeNamed(id string) *ec2.DescribeInstancesInput {
	return &ec2.DescribeInstancesInput{InstanceIds: []*string{aws.String(id)}}
}

// A stop is called complete on this answer, so a VM is absent only when every
// node said so. One silent node may be the one that still runs it.
func TestDescribeInstancesProven(t *testing.T) {
	t.Parallel()

	t.Run("AbsentWhenEveryNodeAnswers", func(t *testing.T) {
		t.Parallel()
		d, node := provenFleet(t)
		node()
		node()

		out, err := d.describeInstancesProven(describeNamed("i-0123456789abcdef0"), testAccountID)
		require.NoError(t, err)
		assert.Empty(t, out.Reservations)
	})

	t.Run("AnErrorWhenANodeIsSilent", func(t *testing.T) {
		t.Parallel()
		d, node := provenFleet(t)
		node()

		_, err := d.describeInstancesProven(describeNamed("i-0123456789abcdef0"), testAccountID)
		require.Error(t, err, "the silent node may hold the VM")
	})

	t.Run("AFoundVMNeedsNoCompleteView", func(t *testing.T) {
		t.Parallel()
		d, node := provenFleet(t)
		node("i-0123456789abcdef0")

		out, err := d.describeInstancesProven(describeNamed("i-0123456789abcdef0"), testAccountID)
		require.NoError(t, err)
		require.Len(t, out.Reservations, 1)
		assert.Equal(t, ec2.InstanceStateNameStopping, aws.StringValue(out.Reservations[0].Instances[0].State.Name))
	})
}
