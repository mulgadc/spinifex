package instance

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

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

func kbWriteRows(n, dims, textBytes int) []KnowledgeBaseRow {
	rows := make([]KnowledgeBaseRow, n)
	for i := range rows {
		vector := make([]float32, dims)
		for d := range vector {
			vector[d] = float32(i+d) / 7
		}
		rows[i] = KnowledgeBaseRow{
			PK: fmt.Sprintf("row-%05d", i), Text: strings.Repeat("t\"", textBytes/2), Vector: vector,
			Metadata: map[string]any{"page": float64(i)},
		}
	}
	return rows
}

func kbWriteRequestOf(rows []KnowledgeBaseRow, dims int, replace bool) KnowledgeBaseWriteRequest {
	req := kbSchemaRequest()
	req.Dimension = dims
	req.Schema = "public"
	return KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: req, DataSourceID: "ds-1", ObjectKey: "docs/a.txt", Replace: replace, Rows: rows,
	}
}

// What the bus would carry for one request, measured the way the issuer encodes it.
func encodedWriteSize(t *testing.T, req KnowledgeBaseWriteRequest) int {
	t.Helper()
	params, err := req.Parameters()
	require.NoError(t, err)
	now := time.Now().UTC()
	data, err := json.Marshal(Command{
		CommandID: "00000000-0000-0000-0000-000000000000", Type: CommandKBWriteChunks, Parameters: params,
		IssuedAt: &now, RemainingBudgetMs: 60000, Lane: CommandLaneVector,
	})
	require.NoError(t, err)
	return len(data)
}

func TestSplitKnowledgeBaseWrite_KeepsEveryRequestUnderTheLimitAndEveryRowOnce(t *testing.T) {
	t.Parallel()
	rows := kbWriteRows(300, 1024, 1150)
	parts, err := SplitKnowledgeBaseWrite(kbWriteRequestOf(rows, 1024, true))
	require.NoError(t, err)

	require.Greater(t, len(parts), 1, "300 rows of this size cannot fit one request")
	var joined []KnowledgeBaseRow
	for i, part := range parts {
		assert.LessOrEqual(t, encodedWriteSize(t, part), MaxVectorRequestBytes, "request %d", i)
		assert.NotEmpty(t, part.Rows)
		joined = append(joined, part.Rows...)
	}
	assert.Equal(t, rows, joined, "rows must stay in order, none dropped or repeated")
}

// A later request adds to what the first wrote, so only the first may remove the
// object's rows.
func TestSplitKnowledgeBaseWrite_OnlyTheFirstRequestReplaces(t *testing.T) {
	t.Parallel()
	parts, err := SplitKnowledgeBaseWrite(kbWriteRequestOf(kbWriteRows(300, 1024, 1150), 1024, true))
	require.NoError(t, err)
	require.Greater(t, len(parts), 1)
	assert.True(t, parts[0].Replace)
	for _, part := range parts[1:] {
		assert.False(t, part.Replace)
	}

	parts, err = SplitKnowledgeBaseWrite(kbWriteRequestOf(kbWriteRows(300, 1024, 1150), 1024, false))
	require.NoError(t, err)
	for _, part := range parts {
		assert.False(t, part.Replace, "a request that did not ask to replace must never delete")
	}
}

func TestSplitKnowledgeBaseWrite_SmallWriteIsOneRequest(t *testing.T) {
	t.Parallel()
	parts, err := SplitKnowledgeBaseWrite(kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.True(t, parts[0].Replace)
	assert.Len(t, parts[0].Rows, 3)
}

// An object that now has no chunks still has its old rows removed.
func TestSplitKnowledgeBaseWrite_AReplaceWithNoRowsIsOneRequest(t *testing.T) {
	t.Parallel()
	parts, err := SplitKnowledgeBaseWrite(kbWriteRequestOf(nil, 4, true))
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.True(t, parts[0].Replace)
	assert.Empty(t, parts[0].Rows)
}

func TestSplitKnowledgeBaseWrite_ARowOverTheLimitFails(t *testing.T) {
	t.Parallel()
	rows := kbWriteRows(2, 4, 10)
	rows[1].Text = strings.Repeat("x", MaxVectorRequestBytes)

	_, err := SplitKnowledgeBaseWrite(kbWriteRequestOf(rows, 4, true))
	require.ErrorIs(t, err, ErrVectorRequestTooLarge)
	assert.Contains(t, err.Error(), rows[1].PK)
}

func TestKnowledgeBaseWriteRequest_RefusesWhatTheAgentCouldNotWriteFaithfully(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*KnowledgeBaseWriteRequest){
		"no data source":         func(r *KnowledgeBaseWriteRequest) { r.DataSourceID = "" },
		"no object key":          func(r *KnowledgeBaseWriteRequest) { r.ObjectKey = "" },
		"no rows, no replace":    func(r *KnowledgeBaseWriteRequest) { r.Rows, r.Replace = nil, false },
		"wrong dimension":        func(r *KnowledgeBaseWriteRequest) { r.Rows[0].Vector = r.Rows[0].Vector[:2] },
		"not a number":           func(r *KnowledgeBaseWriteRequest) { r.Rows[0].Vector[0] = float32(math.NaN()) },
		"no row key":             func(r *KnowledgeBaseWriteRequest) { r.Rows[0].PK = "" },
		"two fields one column":  func(r *KnowledgeBaseWriteRequest) { r.TextField = r.MetadataField },
		"too many rows in a one": func(r *KnowledgeBaseWriteRequest) { r.Rows = kbWriteRows(MaxKBWriteRows+1, 4, 2) },
	} {
		req := kbWriteRequestOf(kbWriteRows(2, 4, 10), 4, true)
		mutate(&req)
		assert.Error(t, req.Validate(), name)
	}
}

func TestKnowledgeBaseWriteRequest_RoundTripsThroughTheCommandParameters(t *testing.T) {
	t.Parallel()
	req := kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true)
	params, err := req.Parameters()
	require.NoError(t, err)
	values := map[string]string{}
	for _, p := range params {
		values[p.Name] = p.Value
	}

	got, err := KnowledgeBaseWriteRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, req, got)
}

func TestWriteKnowledgeBaseChunks_SendsOneRequestOnTheVectorLaneAndReturnsTheCount(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	h.agent.replyWith("3")

	written, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.NoError(t, err)
	assert.Equal(t, 3, written)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, CommandKBWriteChunks, issued[0].Type)
	assert.Equal(t, CommandLaneVector, issued[0].Lane)
}

func TestWriteKnowledgeBaseChunks_ACountThatDoesNotMatchIsAnError(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	h.agent.replyWith("2")

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.Error(t, err)

	h.agent.replyWith("many")
	_, err = h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.Error(t, err)
}

func TestWriteKnowledgeBaseChunks_MapsTheAgentsReason(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	h.agent.refuseWith(KBReasonRoleRefused + ": the role is a member of rds_superuser")

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(1, 4, 10), 4, false))
	require.ErrorIs(t, err, ErrKBRoleRefused)
}

func TestWriteKnowledgeBaseChunks_AnOversizeRequestIsNotPublished(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	rows := kbWriteRows(1, 4, 10)
	rows[0].Text = strings.Repeat("x", MaxVectorRequestBytes)

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(rows, 4, false))
	require.ErrorIs(t, err, ErrVectorRequestTooLarge)
	assert.Empty(t, h.agent.received())
}

func kbRemoveRequestOf(limit int) KnowledgeBaseRemoveRequest {
	req := kbSchemaRequest()
	req.Schema = "public"
	return KnowledgeBaseRemoveRequest{KnowledgeBaseSchemaRequest: req, DataSourceID: "ds-1", BatchLimit: limit}
}

func TestKnowledgeBaseRemoveRequest_BoundsTheBatchAndNeedsADataSource(t *testing.T) {
	t.Parallel()
	for name, req := range map[string]KnowledgeBaseRemoveRequest{
		"negative limit": kbRemoveRequestOf(-1),
		"over the max":   kbRemoveRequestOf(MaxKBRemoveBatch + 1),
		"no data source": {KnowledgeBaseSchemaRequest: kbRemoveRequestOf(1).KnowledgeBaseSchemaRequest},
	} {
		assert.Error(t, req.Validate(), name)
	}
	assert.NoError(t, kbRemoveRequestOf(0).Validate())
	assert.NoError(t, kbRemoveRequestOf(MaxKBRemoveBatch).Validate())
	assert.Equal(t, DefaultKBRemoveBatch, kbRemoveRequestOf(0).EffectiveBatchLimit())
	assert.Equal(t, 5, kbRemoveRequestOf(5).EffectiveBatchLimit())
}

func TestKnowledgeBaseRemoveRequest_RoundTripsWithTheDefaultMadeExplicit(t *testing.T) {
	t.Parallel()
	values := map[string]string{}
	for _, p := range kbRemoveRequestOf(0).Parameters() {
		values[p.Name] = p.Value
	}
	got, err := KnowledgeBaseRemoveRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, kbRemoveRequestOf(DefaultKBRemoveBatch), got)
}

func TestRemoveKnowledgeBaseSource_SendsOnTheVectorLaneAndParsesTheResult(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	h.agent.replyWith(`{"removed":1000,"more":true}`)

	removed, more, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(1000))
	require.NoError(t, err)
	assert.Equal(t, 1000, removed)
	assert.True(t, more)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, CommandKBRemoveSource, issued[0].Type)
	assert.Equal(t, CommandLaneVector, issued[0].Lane)

	h.agent.replyWith(`{"removed":3,"more":false}`)
	removed, more, err = h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(1000))
	require.NoError(t, err)
	assert.Equal(t, 3, removed)
	assert.False(t, more)
}

func TestRemoveKnowledgeBaseSource_RejectsAnUnreadableReplyAndMapsReasons(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)

	for _, reply := range []string{"", "12", `{"removed":-1,"more":false}`} {
		h.agent.replyWith(reply)
		_, _, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))
		assert.Error(t, err, reply)
	}

	h.agent.refuseWith(KBReasonTableMissing)
	_, _, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))
	require.ErrorIs(t, err, ErrKBTableMissing)
}

func TestRemoveKnowledgeBaseSource_NeedsTheContract(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, 0)

	_, _, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))
	require.ErrorIs(t, err, ErrKnowledgeBaseContractUnsupported)
	assert.Empty(t, h.agent.received())
}

func kbQueryRequestOf(results int) KnowledgeBaseQueryRequest {
	req := kbSchemaRequest()
	req.Schema = "public"
	req.Dimension = 3
	return KnowledgeBaseQueryRequest{KnowledgeBaseSchemaRequest: req, Vector: []float32{0.25, -1, 2}, NumberOfResults: results}
}

func TestKnowledgeBaseQueryRequest_RefusesWhatCannotBeSearched(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*KnowledgeBaseQueryRequest){
		"no results":        func(r *KnowledgeBaseQueryRequest) { r.NumberOfResults = 0 },
		"too many results":  func(r *KnowledgeBaseQueryRequest) { r.NumberOfResults = MaxKBQueryResults + 1 },
		"wrong dimension":   func(r *KnowledgeBaseQueryRequest) { r.Vector = r.Vector[:2] },
		"not a number":      func(r *KnowledgeBaseQueryRequest) { r.Vector[0] = float32(math.NaN()) },
		"infinite":          func(r *KnowledgeBaseQueryRequest) { r.Vector[1] = float32(math.Inf(1)) },
		"no role":           func(r *KnowledgeBaseQueryRequest) { r.RoleName = "" },
	} {
		req := kbQueryRequestOf(5)
		mutate(&req)
		assert.Error(t, req.Validate(), name)
	}
	assert.NoError(t, kbQueryRequestOf(MaxKBQueryResults).Validate())
}

func TestKnowledgeBaseQueryRequest_RoundTripsThroughTheCommandParameters(t *testing.T) {
	t.Parallel()
	params, err := kbQueryRequestOf(7).Parameters()
	require.NoError(t, err)
	values := map[string]string{}
	for _, p := range params {
		values[p.Name] = p.Value
	}
	got, err := KnowledgeBaseQueryRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, kbQueryRequestOf(7), got)
}

func TestQueryKnowledgeBase_ParsesRowsInOrderOnTheVectorLane(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)
	h.agent.replyWith(`[{"chunk":"a","metadata":{"page":1},"sourceKey":"docs/a.txt","score":0.9},{"chunk":"b","metadata":null,"sourceKey":"","score":0.4}]`)

	results, err := h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(5))
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, KnowledgeBaseQueryResult{Chunk: "a", Metadata: map[string]any{"page": float64(1)}, SourceKey: "docs/a.txt", Score: 0.9}, results[0])
	assert.InDelta(t, 0.4, results[1].Score, 1e-9)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, CommandKBQuery, issued[0].Type)
	assert.Equal(t, CommandLaneVector, issued[0].Lane)
}

func TestQueryKnowledgeBase_MapsReplyTooLargeAndRejectsBadReplies(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, KnowledgeBaseContractVersion)

	h.agent.refuseWith(KBReasonReplyTooLarge + ": 600000 bytes")
	_, err := h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(5))
	require.ErrorIs(t, err, ErrKBReplyTooLarge)

	h.agent.replyWith("not json")
	_, err = h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(5))
	require.Error(t, err)

	h.agent.replyWith(`[{"chunk":"a","score":1},{"chunk":"b","score":1}]`)
	_, err = h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(1))
	require.Error(t, err, "more rows than asked for")
}

func TestQueryKnowledgeBase_NeedsTheContract(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, 0)
	_, err := h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(5))
	require.ErrorIs(t, err, ErrKnowledgeBaseContractUnsupported)
}

func TestKnowledgeBaseQueryRequest_FilterRoundTripsAndNoFilterSendsNoParameter(t *testing.T) {
	t.Parallel()
	toValues := func(req KnowledgeBaseQueryRequest) map[string]string {
		params, err := req.Parameters()
		require.NoError(t, err)
		values := map[string]string{}
		for _, p := range params {
			values[p.Name] = p.Value
		}
		return values
	}
	assert.NotContains(t, toValues(kbQueryRequestOf(5)), CommandParamKBFilter)

	req := kbQueryRequestOf(5)
	req.Filter = &KnowledgeBaseFilter{Op: KBFilterAndAll, Children: []*KnowledgeBaseFilter{
		{Op: KBFilterEquals, Key: "lang", Value: "en"},
		{Op: KBFilterIn, Key: "k", Value: []any{"a", float64(2)}},
	}}
	got, err := KnowledgeBaseQueryRequestFrom(toValues(req))
	require.NoError(t, err)
	assert.Equal(t, req, got)
}

func TestKnowledgeBaseQueryRequest_RefusesAnInvalidFilter(t *testing.T) {
	t.Parallel()
	req := kbQueryRequestOf(5)
	req.Filter = &KnowledgeBaseFilter{Op: "matches", Key: "k", Value: "v"}
	assert.Error(t, req.Validate())
}
