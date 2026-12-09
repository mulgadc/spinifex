package cli

import (
	"testing"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// TestGpuNodeStatusSkipsErrorFrame asserts that an error envelope from a node
// is dropped, not decoded as a status with an empty node name that then
// matches a config that names no node.
func TestGpuNodeStatusSkipsErrorFrame(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	stubConnect(t, &config.ClusterConfig{}, nc, nil)

	sub, err := nc.Subscribe(clusterv1.NodeStatusSubject, func(msg *nats.Msg) {
		_ = msg.Respond(awserrors.GenerateErrorPayload(awserrors.ErrorServerInternal))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	resp, err := gpuNodeStatus("")
	require.Error(t, err)
	require.Nil(t, resp)
	require.Contains(t, err.Error(), "not found or not responding")
}
