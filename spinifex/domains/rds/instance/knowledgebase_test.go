package instance

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbSchemaRequest() KnowledgeBaseSchemaRequest {
	return KnowledgeBaseSchemaRequest{
		RoleName: "kb-exec-role", Database: "orders", Table: "chunks",
		PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata", Dimension: 1024,
	}
}

func TestCheckKnowledgeBaseSchema_SendsTheMappingAsValuesOnTheVectorLane(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)

	require.NoError(t, h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, kbSchemaRequest()))

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, CommandKBCheckSchema, issued[0].Type)
	assert.Equal(t, CommandLaneVector, issued[0].Lane)
	assert.ElementsMatch(t, []Parameter{
		{Name: CommandParamKBRole, Value: "kb-exec-role"},
		{Name: CommandParamKBDatabase, Value: "orders"},
		{Name: CommandParamKBSchema, Value: "public"},
		{Name: CommandParamKBTable, Value: "chunks"},
		{Name: CommandParamKBPrimaryKey, Value: "id"},
		{Name: CommandParamKBVectorField, Value: "embedding"},
		{Name: CommandParamKBTextField, Value: "chunks"},
		{Name: CommandParamKBMetadataField, Value: "metadata"},
		{Name: CommandParamKBDimension, Value: "1024"},
	}, issued[0].Parameters)
}

// The agent's stable reason codes become sentinels, with its detail kept.
func TestCheckKnowledgeBaseSchema_MapsEachReasonToASentinel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		message string
		want    error
	}{
		{KBReasonRoleMissing, ErrKBRoleMissing},
		{KBReasonRoleRefused + ": superuser", ErrKBRoleRefused},
		{KBReasonDatabaseMissing, ErrKBDatabaseMissing},
		{KBReasonTableMissing, ErrKBTableMissing},
		{KBReasonColumnMissing + ": embedding", ErrKBColumnMissing},
		{KBReasonDimensionMismatch + ": vector(512)", ErrKBDimensionMismatch},
		{KBReasonTypeMismatch + ": metadata", ErrKBTypeMismatch},
	} {
		message, want := tc.message, tc.want
		t.Run(message, func(t *testing.T) {
			t.Parallel()
			h := newLifecycleHarness(t, false)
			h.registerAgent(t, KnowledgeBaseContractVersion)
			h.agent.refuseWith(message)

			err := h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, kbSchemaRequest())
			require.ErrorIs(t, err, want)
			if _, detail, ok := strings.Cut(message, ": "); ok {
				assert.Contains(t, err.Error(), detail)
			}
		})
	}
}

func TestCheckKnowledgeBaseSchema_AnUnknownRefusalIsNotMappedToAReason(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	h.agent.refuseWith("psql: connection refused")

	err := h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, kbSchemaRequest())
	var failed *CommandFailedError
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, "psql: connection refused", failed.Message)
}

func TestCheckKnowledgeBaseSchema_RefusesAnInvalidRequestBeforeIssuing(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)

	for name, mutate := range map[string]func(*KnowledgeBaseSchemaRequest){
		"empty table": func(r *KnowledgeBaseSchemaRequest) { r.Table = "" },
		"long role": func(r *KnowledgeBaseSchemaRequest) {
			r.RoleName = strings.Repeat("r", MaxKBIdentifierBytes+1)
		},
		"nul in the field": func(r *KnowledgeBaseSchemaRequest) { r.VectorField = "emb\x00edding" },
		"zero dimension":   func(r *KnowledgeBaseSchemaRequest) { r.Dimension = 0 },
		"huge dimension":   func(r *KnowledgeBaseSchemaRequest) { r.Dimension = 16001 },
	} {
		req := kbSchemaRequest()
		mutate(&req)
		require.Error(t, h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, req), name)
	}
	assert.Empty(t, h.agent.received())
}

func TestCheckKnowledgeBaseSchema_RefusedWithoutTheContract(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, 0)

	err := h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, kbSchemaRequest())
	require.ErrorIs(t, err, ErrKnowledgeBaseContractUnsupported)
	assert.Empty(t, h.agent.received())
}
