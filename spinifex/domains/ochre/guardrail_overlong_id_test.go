package ochre

import (
	"strings"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// TestEnforceGuardrail_OverlongIdentifierKeepsConnection covers the guardrail
// that Converse names in guardrailConfig and InvokeModel names in a header.
// Both reach enforceGuardrail or loadGuardrailView.
func TestEnforceGuardrail_OverlongIdentifierKeepsConnection(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	store := NewGuardrailStore(js, "us-east-1")
	const account = "111111111111"

	_, _, _, _, err := enforceGuardrail(t.Context(), store, nil, account, strings.Repeat("a", 4100), "DRAFT", "INPUT", []string{"hi"})
	require.EqualError(t, err, "ValidationException")
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())

	_, err = loadGuardrailView(t.Context(), store, account, strings.Repeat("a", 2048), "")
	require.ErrorContains(t, err, "ResourceNotFoundException")
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
}
