package daemon

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awsapitgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/tgw"
	ec2tgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/tgw"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/stretchr/testify/require"
)

type activeAccounts struct{}

func (activeAccounts) AccountActive(context.Context, string) (bool, error) { return true, nil }
func (activeAccounts) AccountExists(context.Context, string) (bool, error) { return true, nil }

var _ ec2tgw.AccountStatus = activeAccounts{}

// Verifies: Q-75
// A formation on one build serves CreateTransitGateway even while its gateway
// endpoint checks fail, which is what the cluster records as level 1.
func TestCreateTransitGateway_ServedWhileGatewayEndpointsAreNotReady(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	m, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, m.InitClusterConfigBucket())
	store, err := m.FeatureLevelStore(t.Context())
	require.NoError(t, err)
	gate := featurelevel.NewGate(store)

	svc, err := ec2tgw.NewServiceImplWithNATS(t.Context(), nc, "ap-southeast-2")
	require.NoError(t, err)
	svc.SetActivation(tgwAdmission(gate), tgwOffered(gate))
	svc.SetAccountStatus(activeAccounts{})
	sub, err := nc.Subscribe("ec2.CreateTransitGateway", asMsgHandler(handleNATSRequest("n1", svc.CreateTransitGateway)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	out, err := awsapitgw.CreateTransitGateway(t.Context(), &ec2.CreateTransitGatewayInput{}, nc, "123456789012")
	require.NoError(t, err)
	require.NotNil(t, out.TransitGateway)
}
