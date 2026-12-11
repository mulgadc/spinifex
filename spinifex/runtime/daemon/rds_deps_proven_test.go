package daemon

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const provenVM = "i-0123456789abcdef0"

// provenFleet is a daemon configured with node-1 and node-2, with the stopped
// and terminated records empty. Each call of node adds one daemon that answers
// the describe fan-out under that node ID, holding the named instances.
func provenFleet(t *testing.T) (d *Daemon, node func(nodeID string, instanceIDs ...string)) {
	t.Helper()
	_, nc := testutil.StartTestNATS(t)
	respond := func(subject, nodeID string, out *ec2.DescribeInstancesOutput) {
		t.Helper()
		payload, err := json.Marshal(out)
		require.NoError(t, err)
		_, err = nc.Subscribe(subject, func(msg *nats.Msg) {
			reply := nats.NewMsg(msg.Reply)
			reply.Data = payload
			if nodeID != "" {
				reply.Header.Set(natsmsg.NodeIDHeader, nodeID)
			}
			_ = msg.RespondMsg(reply)
		})
		require.NoError(t, err)
		require.NoError(t, nc.Flush())
	}
	respond("ec2.DescribeStoppedInstances", "", &ec2.DescribeInstancesOutput{})
	respond("ec2.DescribeTerminatedInstances", "", &ec2.DescribeInstancesOutput{})

	d = &Daemon{natsConn: nc, clusterConfig: &config.ClusterConfig{
		Nodes: map[string]config.Config{"node-1": {}, "node-2": {}},
	}}
	return d, func(nodeID string, instanceIDs ...string) {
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
		respond("ec2.DescribeInstances", nodeID, out)
	}
}

func describeProvenVM(d *Daemon) (*ec2.DescribeInstancesOutput, error) {
	return d.describeInstancesProven(&ec2.DescribeInstancesInput{InstanceIds: []*string{aws.String(provenVM)}}, testAccountID)
}

// A stop is called complete on this answer, so a VM is absent only when every
// configured node said so. A silent node may be the one that still runs it.
func TestDescribeInstancesProven(t *testing.T) {
	t.Parallel()

	t.Run("AbsentWhenEveryConfiguredNodeAnswers", func(t *testing.T) {
		t.Parallel()
		d, node := provenFleet(t)
		node("node-1")
		node("node-2")

		out, err := describeProvenVM(d)
		require.NoError(t, err)
		assert.Empty(t, out.Reservations)
	})

	t.Run("AnErrorWhenAConfiguredNodeIsSilent", func(t *testing.T) {
		t.Parallel()
		d, node := provenFleet(t)
		node("node-1")

		_, err := describeProvenVM(d)
		require.Error(t, err, "the silent node may hold the VM")
	})

	// Two replies arrive for two configured nodes, but one is from a daemon the
	// cluster does not list, so it cannot answer for the silent node-2.
	t.Run("AnUnconfiguredReplyDoesNotStandInForASilentNode", func(t *testing.T) {
		t.Parallel()
		d, node := provenFleet(t)
		node("node-1")
		node("node-9")

		_, err := describeProvenVM(d)
		require.Error(t, err)
	})

	for name, secondNode := range map[string]bool{"WithTheOtherNodeSilent": false, "WithTheOtherNodeAnswering": true} {
		t.Run("AFoundVMIsReturned"+name, func(t *testing.T) {
			t.Parallel()
			d, node := provenFleet(t)
			node("node-1", provenVM)
			if secondNode {
				node("node-2")
			}

			out, err := describeProvenVM(d)
			require.NoError(t, err)
			require.Len(t, out.Reservations, 1)
			assert.Equal(t, ec2.InstanceStateNameStopping, aws.StringValue(out.Reservations[0].Instances[0].State.Name))
		})
	}
}
