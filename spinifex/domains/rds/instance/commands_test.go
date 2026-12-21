package instance

import (
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The password is handed straight to the agent and never persisted, so the
// command is the only place it exists between the request and the engine.
func TestSetMasterPassword_CarriesTheCredentialsToTheAgent(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)

	require.NoError(t, h.svc.setMasterPassword(t.Context(), testAccountID, testDBID, "postgres", "n3w-pw"))

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, CommandSetPassword, issued[0].Type)
	assert.NotEmpty(t, issued[0].CommandID)
	assert.ElementsMatch(t, []Parameter{
		{Name: CommandParamMasterUsername, Value: "postgres"},
		{Name: CommandParamMasterUserPassword, Value: "n3w-pw"},
	}, issued[0].Parameters)
}

// A rotation that could not be applied has to fail loudly: reporting success
// would leave the customer with a password the engine does not accept.
func TestSetMasterPassword_FailsWhenTheAgentRejectsIt(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, true)

	err := h.svc.setMasterPassword(t.Context(), testAccountID, testDBID, "postgres", "n3w-pw")
	require.Error(t, err)
	assert.Contains(t, err.Error(), CommandSetPassword)
}

// The settings the engine accepted but will not honour until it restarts
// come back as the reply message, which is what a later reboot then clears.
func TestApplyParameters_ReportsWhatIsPendingARestart(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.agent.replyWith("shared_buffers, max_connections")

	pending, err := h.svc.applyParameters(t.Context(), testAccountID, testDBID,
		[]Parameter{{Name: "shared_buffers", Value: "256MB"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"shared_buffers", "max_connections"}, pending)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, CommandApplyParams, issued[0].Type)
	assert.Equal(t, []Parameter{{Name: "shared_buffers", Value: "256MB"}}, issued[0].Parameters)
}

// An agent that reports nothing pending has applied everything live.
func TestApplyParameters_ReportsNothingPendingOnAnEmptyReply(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)

	pending, err := h.svc.applyParameters(t.Context(), testAccountID, testDBID,
		[]Parameter{{Name: "work_mem", Value: "8MB"}})
	require.NoError(t, err)
	assert.Empty(t, pending)
}

// The reply is matched on the command ID, so a stale answer to an earlier
// issuer cannot be mistaken for the outcome of this command.
func TestIssueCommand_CorrelatesTheReplyByCommandID(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)

	reply, err := h.svc.issueCommand(t.Context(), testAccountID, testDBID,
		CommandStopEngine, stopEngineTimeout, nil)
	require.NoError(t, err)
	require.NotNil(t, reply)

	issued := h.agent.received()
	require.NotEmpty(t, issued)
	assert.Equal(t, issued[0].CommandID, reply.CommandID)
}

// Each copy carries what its issuer has left, so a copy that reaches the agent
// late cannot be granted a whole budget its issuer is about to give up on.
func TestIssueCommand_StampsEachCopyWithTheBudgetLeft(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.agent.silenceType(CommandQuiesce)

	// A republish can only fire late, never early, so consecutive stamps differ
	// by at least the interval however loaded the runner is. The budget leaves
	// the second copy almost half a second of slack.
	const republishEvery = 50 * time.Millisecond
	h.svc.deps.CommandRepublishEvery = republishEvery

	const budget = 500 * time.Millisecond
	_, err := h.svc.issueCommand(t.Context(), testAccountID, testDBID, CommandQuiesce, budget, nil)
	require.ErrorIs(t, err, ErrCommandUnreachable)

	issued := h.agent.received()
	require.GreaterOrEqual(t, len(issued), 2, "the issuer must have re-published at least once")
	for i, copied := range issued {
		assert.Positive(t, copied.RemainingBudgetMs, "copy %d carries no remaining budget", i)
		assert.LessOrEqual(t, copied.RemainingBudgetMs, budget.Milliseconds(), "copy %d", i)
		if i > 0 {
			assert.LessOrEqual(t, copied.RemainingBudgetMs, issued[i-1].RemainingBudgetMs-republishEvery.Milliseconds()/2,
				"copy %d was stamped with as much budget as the copy before it", i)
		}
	}
}

// Over the limit the request fails before anything reaches the bus.
func TestIssueVectorCommand_AnOversizeRequestFailsBeforePublish(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)

	big := strings.Repeat("x", MaxVectorRequestBytes)
	_, err := h.svc.issueVectorCommand(t.Context(), testAccountID, testDBID, "vector-probe", []Parameter{{Name: "Rows", Value: big}})
	require.ErrorIs(t, err, rdsv1.ErrVectorRequestTooLarge)
	require.NoError(t, h.nc.Flush())
	assert.Empty(t, h.agent.received(), "an oversize request was published")
}

// A request that fits goes out tagged for the vector lane.
func TestIssueVectorCommand_PublishesOnTheVectorLane(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)

	_, err := h.svc.issueVectorCommand(t.Context(), testAccountID, testDBID, "vector-probe", nil)
	require.NoError(t, err)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, rdsv1.CommandLaneVector, issued[0].Lane)
	assert.Equal(t, "vector-probe", issued[0].Type)
}

// An engine command carries no lane, so an older agent reads it unchanged.
func TestIssueCommand_CarriesNoLane(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)

	require.NoError(t, h.svc.setMasterPassword(t.Context(), testAccountID, testDBID, "postgres", "n3w-pw"))
	assert.Empty(t, h.agent.received()[0].Lane)
}

func (h *lifecycleHarness) registerAgent(t *testing.T, contractVersion int) {
	t.Helper()
	seedInstance(t, h.svc, defaultRecord())
	_, err := h.svc.RegisterDBInstance(t.Context(), &RegisterDBInstanceInput{
		DBInstanceIdentifier: testDBID, InstanceID: testInstance, KnowledgeBaseContractVersion: contractVersion,
	}, testAccountID)
	require.NoError(t, err)
}

// An agent that never reported the contract could run a vector command on its
// engine lane, so nothing is published to it.
func TestIssueVectorCommand_RefusedWithNoRecordedContractVersion(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, 0)

	_, err := h.svc.issueVectorCommand(t.Context(), testAccountID, testDBID, "vector-probe", nil)
	require.ErrorIs(t, err, rdsv1.ErrKnowledgeBaseContractUnsupported)
	require.NoError(t, h.nc.Flush())
	assert.Empty(t, h.agent.received(), "a vector command was published to an agent with no contract")
}

func TestIssueVectorCommand_RefusedForAnInstanceThatNeverRegistered(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	seedInstance(t, h.svc, defaultRecord())

	_, err := h.svc.issueVectorCommand(t.Context(), testAccountID, testDBID, "vector-probe", nil)
	require.ErrorIs(t, err, rdsv1.ErrKnowledgeBaseContractUnsupported)
	assert.Empty(t, h.agent.received())
}

// A rolled-back agent must not keep the claim of the build it replaced.
func TestIssueVectorCommand_RefusedAfterReRegisteringWithoutTheVersion(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	rec, _ := readRecord(t, h.svc)
	require.Equal(t, rdsv1.KnowledgeBaseContractVersion, rec.Agent.KnowledgeBaseContractVersion, "registration stores the version")

	_, err := h.svc.RegisterDBInstance(t.Context(), &RegisterDBInstanceInput{DBInstanceIdentifier: testDBID, InstanceID: testInstance}, testAccountID)
	require.NoError(t, err)
	rec, _ = readRecord(t, h.svc)
	assert.Zero(t, rec.Agent.KnowledgeBaseContractVersion)

	_, err = h.svc.issueVectorCommand(t.Context(), testAccountID, testDBID, "vector-probe", nil)
	require.ErrorIs(t, err, rdsv1.ErrKnowledgeBaseContractUnsupported)
	assert.Empty(t, h.agent.received())
}
