package instance

import (
	"encoding/json"
	"fmt"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbSchemaRequest() rdsv1.KnowledgeBaseSchemaRequest {
	return rdsv1.KnowledgeBaseSchemaRequest{
		RoleName: "kb-exec-role", Database: "orders", Table: "chunks",
		PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata", Dimension: 1024,
	}
}

func TestCheckKnowledgeBaseSchema_SendsTheMappingAsValuesOnTheVectorLane(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)

	require.NoError(t, h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, kbSchemaRequest()))

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, rdsv1.CommandKBCheckSchema, issued[0].Type)
	assert.Equal(t, rdsv1.CommandLaneVector, issued[0].Lane)
	assert.ElementsMatch(t, []Parameter{
		{Name: rdsv1.CommandParamKBRole, Value: "kb-exec-role"},
		{Name: rdsv1.CommandParamKBDatabase, Value: "orders"},
		{Name: rdsv1.CommandParamKBSchema, Value: "public"},
		{Name: rdsv1.CommandParamKBTable, Value: "chunks"},
		{Name: rdsv1.CommandParamKBPrimaryKey, Value: "id"},
		{Name: rdsv1.CommandParamKBVectorField, Value: "embedding"},
		{Name: rdsv1.CommandParamKBTextField, Value: "chunks"},
		{Name: rdsv1.CommandParamKBMetadataField, Value: "metadata"},
		{Name: rdsv1.CommandParamKBDimension, Value: "1024"},
	}, issued[0].Parameters)
}

// The agent's stable reason codes become sentinels, with its detail kept.
func TestCheckKnowledgeBaseSchema_MapsEachReasonToASentinel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		message string
		want    error
	}{
		{rdsv1.KBReasonRoleMissing, rdsv1.ErrKBRoleMissing},
		{rdsv1.KBReasonRoleRefused + ": superuser", rdsv1.ErrKBRoleRefused},
		{rdsv1.KBReasonDatabaseMissing, rdsv1.ErrKBDatabaseMissing},
		{rdsv1.KBReasonTableMissing, rdsv1.ErrKBTableMissing},
		{rdsv1.KBReasonColumnMissing + ": embedding", rdsv1.ErrKBColumnMissing},
		{rdsv1.KBReasonDimensionMismatch + ": vector(512)", rdsv1.ErrKBDimensionMismatch},
		{rdsv1.KBReasonTypeMismatch + ": metadata", rdsv1.ErrKBTypeMismatch},
	} {
		message, want := tc.message, tc.want
		t.Run(message, func(t *testing.T) {
			t.Parallel()
			h := newLifecycleHarness(t, false)
			h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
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
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.refuseWith("psql: connection refused")

	err := h.svc.CheckKnowledgeBaseSchema(t.Context(), testAccountID, testDBID, kbSchemaRequest())
	var failed *CommandFailedError
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, "psql: connection refused", failed.Message)
}

func TestCheckKnowledgeBaseSchema_RefusesAnInvalidRequestBeforeIssuing(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)

	for name, mutate := range map[string]func(*rdsv1.KnowledgeBaseSchemaRequest){
		"empty table": func(r *rdsv1.KnowledgeBaseSchemaRequest) { r.Table = "" },
		"long role": func(r *rdsv1.KnowledgeBaseSchemaRequest) {
			r.RoleName = strings.Repeat("r", rdsv1.MaxKBIdentifierBytes+1)
		},
		"nul in the field": func(r *rdsv1.KnowledgeBaseSchemaRequest) { r.VectorField = "emb\x00edding" },
		"zero dimension":   func(r *rdsv1.KnowledgeBaseSchemaRequest) { r.Dimension = 0 },
		"huge dimension":   func(r *rdsv1.KnowledgeBaseSchemaRequest) { r.Dimension = 16001 },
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
	require.ErrorIs(t, err, rdsv1.ErrKnowledgeBaseContractUnsupported)
	assert.Empty(t, h.agent.received())
}

func kbWriteRows(n, dims, textBytes int) []rdsv1.KnowledgeBaseRow {
	rows := make([]rdsv1.KnowledgeBaseRow, n)
	for i := range rows {
		vector := make([]float32, dims)
		for d := range vector {
			vector[d] = float32(i+d) / 7
		}
		rows[i] = rdsv1.KnowledgeBaseRow{
			PK: fmt.Sprintf("row-%05d", i), Text: strings.Repeat("t\"", textBytes/2), Vector: vector,
			Metadata: map[string]any{"page": float64(i)},
		}
	}
	return rows
}

func kbWriteRequestOf(rows []rdsv1.KnowledgeBaseRow, dims int, replace bool) rdsv1.KnowledgeBaseWriteRequest {
	req := kbSchemaRequest()
	req.Dimension = dims
	req.Schema = "public"
	return rdsv1.KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: req, DataSourceID: "ds-1", ObjectKey: "docs/a.txt", Replace: replace, Rows: rows,
	}
}

// What the bus would carry for one request, measured the way the issuer encodes it.
func encodedWriteSize(t *testing.T, req rdsv1.KnowledgeBaseWriteRequest) int {
	t.Helper()
	params, err := req.Parameters()
	require.NoError(t, err)
	now := time.Now().UTC()
	data, err := json.Marshal(Command{
		CommandID: "00000000-0000-0000-0000-000000000000", Type: rdsv1.CommandKBWriteChunks, Parameters: params,
		IssuedAt: &now, RemainingBudgetMs: 60000, Lane: rdsv1.CommandLaneVector,
	})
	require.NoError(t, err)
	return len(data)
}

func TestSplitKnowledgeBaseWrite_KeepsEveryRequestUnderTheLimitAndEveryRowOnce(t *testing.T) {
	t.Parallel()
	rows := kbWriteRows(300, 1024, 1150)
	parts, err := splitKnowledgeBaseWrite(kbWriteRequestOf(rows, 1024, true))
	require.NoError(t, err)

	require.Greater(t, len(parts), 1, "300 rows of this size cannot fit one request")
	var joined []rdsv1.KnowledgeBaseRow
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
	parts, err := splitKnowledgeBaseWrite(kbWriteRequestOf(kbWriteRows(300, 1024, 1150), 1024, true))
	require.NoError(t, err)
	require.Greater(t, len(parts), 1)
	assert.True(t, parts[0].Replace)
	for _, part := range parts[1:] {
		assert.False(t, part.Replace)
	}

	parts, err = splitKnowledgeBaseWrite(kbWriteRequestOf(kbWriteRows(300, 1024, 1150), 1024, false))
	require.NoError(t, err)
	for _, part := range parts {
		assert.False(t, part.Replace, "a request that did not ask to replace must never delete")
	}
}

func TestSplitKnowledgeBaseWrite_SmallWriteIsOneRequest(t *testing.T) {
	t.Parallel()
	parts, err := splitKnowledgeBaseWrite(kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.True(t, parts[0].Replace)
	assert.Len(t, parts[0].Rows, 3)
}

// An object that now has no chunks still has its old rows removed.
func TestSplitKnowledgeBaseWrite_AReplaceWithNoRowsIsOneRequest(t *testing.T) {
	t.Parallel()
	parts, err := splitKnowledgeBaseWrite(kbWriteRequestOf(nil, 4, true))
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.True(t, parts[0].Replace)
	assert.Empty(t, parts[0].Rows)
}

func TestSplitKnowledgeBaseWrite_ARowOverTheLimitFails(t *testing.T) {
	t.Parallel()
	rows := kbWriteRows(2, 4, 10)
	rows[1].Text = strings.Repeat("x", MaxVectorRequestBytes)

	_, err := splitKnowledgeBaseWrite(kbWriteRequestOf(rows, 4, true))
	require.ErrorIs(t, err, rdsv1.ErrVectorRequestTooLarge)
	assert.Contains(t, err.Error(), rows[1].PK)
}

func TestKnowledgeBaseWriteRequest_RefusesWhatTheAgentCouldNotWriteFaithfully(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*rdsv1.KnowledgeBaseWriteRequest){
		"no data source":         func(r *rdsv1.KnowledgeBaseWriteRequest) { r.DataSourceID = "" },
		"no object key":          func(r *rdsv1.KnowledgeBaseWriteRequest) { r.ObjectKey = "" },
		"no rows, no replace":    func(r *rdsv1.KnowledgeBaseWriteRequest) { r.Rows, r.Replace = nil, false },
		"wrong dimension":        func(r *rdsv1.KnowledgeBaseWriteRequest) { r.Rows[0].Vector = r.Rows[0].Vector[:2] },
		"not a number":           func(r *rdsv1.KnowledgeBaseWriteRequest) { r.Rows[0].Vector[0] = float32(math.NaN()) },
		"no row key":             func(r *rdsv1.KnowledgeBaseWriteRequest) { r.Rows[0].PK = "" },
		"two fields one column":  func(r *rdsv1.KnowledgeBaseWriteRequest) { r.TextField = r.MetadataField },
		"too many rows in a one": func(r *rdsv1.KnowledgeBaseWriteRequest) { r.Rows = kbWriteRows(rdsv1.MaxKBWriteRows+1, 4, 2) },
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

	got, err := rdsv1.KnowledgeBaseWriteRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, req, got)
}

func TestWriteKnowledgeBaseChunks_SendsOneRequestOnTheVectorLaneAndReturnsTheCount(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.replyWith("3")

	written, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.NoError(t, err)
	assert.Equal(t, 3, written)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, rdsv1.CommandKBWriteChunks, issued[0].Type)
	assert.Equal(t, rdsv1.CommandLaneVector, issued[0].Lane)
}

func TestWriteKnowledgeBaseChunks_ACountThatDoesNotMatchIsAnError(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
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
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.refuseWith(rdsv1.KBReasonRoleRefused + ": the role is a member of rds_superuser")

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(1, 4, 10), 4, false))
	require.ErrorIs(t, err, rdsv1.ErrKBRoleRefused)
}

func TestWriteKnowledgeBaseChunks_ALargeWriteGoesInBatchesAndEveryRowIsStoredOnce(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.echoRowCounts()
	rows := kbWriteRows(300, 1024, 1150)

	written, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(rows, 1024, true))
	require.NoError(t, err)

	assert.Equal(t, 300, written)
	issued := h.agent.received()
	require.Greater(t, len(issued), 2, "a write over the command limit is sent in more than one command, then a last one")
	for i, cmd := range issued {
		replace, keep := kbWriteParams(cmd)
		assert.Equal(t, "false", replace, "request %d: a multi-request write removes nothing until its last request", i)
		if i < len(issued)-1 {
			assert.Equal(t, "[]", keep, "request %d", i)
		}
	}
	_, keep := kbWriteParams(issued[len(issued)-1])
	var keys []string
	require.NoError(t, json.Unmarshal([]byte(keep), &keys))
	require.Len(t, keys, 300)
	assert.Equal(t, rows[0].PK, keys[0])
	assert.Equal(t, rows[299].PK, keys[299])
}

func kbWriteParams(cmd Command) (replace, keep string) {
	for _, p := range cmd.Parameters {
		switch p.Name {
		case rdsv1.CommandParamKBReplace:
			replace = p.Value
		case rdsv1.CommandParamKBKeepKeys:
			keep = p.Value
		}
	}
	return replace, keep
}

// A write that needs one command still deletes and inserts in that command.
func TestWriteKnowledgeBaseChunks_ASmallReplacingWriteIsOneRequestThatReplaces(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.echoRowCounts()

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(3, 4, 10), 4, true))
	require.NoError(t, err)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	replace, keep := kbWriteParams(issued[0])
	assert.Equal(t, "true", replace)
	assert.Equal(t, "[]", keep)
}

// kbTable models what the agent's write script does to the customer's table.
type kbTable struct {
	mu       sync.Mutex
	rows     map[string]bool
	failOn   int
	commands int
}

func newKBTable(keys ...string) *kbTable {
	t := &kbTable{rows: map[string]bool{}}
	for _, k := range keys {
		t.rows[k] = true
	}
	return t
}

func (t *kbTable) keys() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Sorted(maps.Keys(t.rows))
}

func (t *kbTable) apply(cmd Command) (string, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.commands++
	if t.failOn > 0 && t.commands == t.failOn {
		return "", "the engine did not answer"
	}
	var rows []struct {
		PK string `json:"pk"`
	}
	var keep []string
	var replace bool
	for _, p := range cmd.Parameters {
		switch p.Name {
		case rdsv1.CommandParamKBRows:
			_ = json.Unmarshal([]byte(p.Value), &rows)
		case rdsv1.CommandParamKBKeepKeys:
			_ = json.Unmarshal([]byte(p.Value), &keep)
		case rdsv1.CommandParamKBReplace:
			replace = p.Value == "true"
		}
	}
	if len(keep) > 0 {
		for _, k := range keep {
			if !t.rows[k] {
				return "", "write-superseded: a key of this write is no longer stored for the object"
			}
		}
		for k := range t.rows {
			if !slices.Contains(keep, k) {
				delete(t.rows, k)
			}
		}
		return "0", ""
	}
	if replace {
		clear(t.rows)
	}
	for _, r := range rows {
		t.rows[r.PK] = true
	}
	return strconv.Itoa(len(rows)), ""
}

func kbRowsNamed(prefix string, n int) []rdsv1.KnowledgeBaseRow {
	rows := kbWriteRows(n, 1024, 1150)
	for i := range rows {
		rows[i].PK = fmt.Sprintf("%s-%05d", prefix, i)
	}
	return rows
}

func kbPKs(rows []rdsv1.KnowledgeBaseRow) []string {
	keys := make([]string, len(rows))
	for i, r := range rows {
		keys[i] = r.PK
	}
	slices.Sort(keys)
	return keys
}

// A successful several-request write leaves the new rows and nothing else.
func TestWriteKnowledgeBaseChunks_ASuccessfulLargeWriteLeavesExactlyTheNewRows(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	table := newKBTable("old-1", "old-2")
	h.agent.modelWrites(table.apply)
	rows := kbRowsNamed("new", 300)

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(rows, 1024, true))
	require.NoError(t, err)

	assert.Equal(t, kbPKs(rows), table.keys())
}

// A later batch that fails must not have removed the rows of the earlier sync.
func TestWriteKnowledgeBaseChunks_ALaterBatchFailureLeavesTheEarlierRowsStored(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	table := newKBTable("old-1", "old-2")
	table.failOn = 2
	h.agent.modelWrites(table.apply)

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbRowsNamed("new", 300), 1024, true))
	require.Error(t, err)

	assert.Subset(t, table.keys(), []string{"old-1", "old-2"})
}

// Two writes of one object that both stage their rows: the first to finish
// removes the other's rows, and the second then fails instead of removing the
// first's.
func TestWriteKnowledgeBaseChunks_TwoStagedWritesOfOneObjectLeaveTheFirstFinishedWritesRows(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	table := newKBTable()
	h.agent.modelWrites(table.apply)
	rowsA, rowsB := kbRowsNamed("a", 300), kbRowsNamed("b", 300)

	stage := func(rows []rdsv1.KnowledgeBaseRow) (batches []rdsv1.KnowledgeBaseWriteRequest) {
		req := kbWriteRequestOf(rows, 1024, true)
		batches, err := splitKnowledgeBaseWrite(req)
		require.NoError(t, err)
		batches[0].Replace = false
		last, err := knowledgeBaseKeepRequest(req)
		require.NoError(t, err)
		return append(batches, last)
	}
	send := func(req rdsv1.KnowledgeBaseWriteRequest) error {
		_, err := h.svc.writeKnowledgeBaseBatch(t.Context(), testAccountID, testDBID, req)
		return err
	}
	a, b := stage(rowsA), stage(rowsB)
	for _, req := range a[:len(a)-1] {
		require.NoError(t, send(req))
	}
	for _, req := range b[:len(b)-1] {
		require.NoError(t, send(req))
	}

	require.NoError(t, send(a[len(a)-1]))
	require.Error(t, send(b[len(b)-1]))

	assert.Equal(t, kbPKs(rowsA), table.keys())
}

// A keep list that cannot ride in one command fails before any batch goes out.
func TestWriteKnowledgeBaseChunks_AKeepListOverTheBudgetSendsNothing(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	rows := kbWriteRows(300, 4, 600)
	for i := range rows {
		rows[i].PK = fmt.Sprintf("%05d-%s", i, strings.Repeat("k", 2000))
	}

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(rows, 4, true))

	require.ErrorIs(t, err, rdsv1.ErrVectorRequestTooLarge)
	assert.Empty(t, h.agent.received())
}

func TestKnowledgeBaseWriteRequest_AKeepListCarriesNoRowsAndNoReplace(t *testing.T) {
	t.Parallel()
	keep := kbWriteRequestOf(nil, 4, false)
	keep.KeepKeys = []string{"row-00001"}
	require.NoError(t, keep.Validate())

	params, err := keep.Parameters()
	require.NoError(t, err)
	values := map[string]string{}
	for _, p := range params {
		values[p.Name] = p.Value
	}
	got, err := rdsv1.KnowledgeBaseWriteRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, keep, got)

	withRows := kbWriteRequestOf(kbWriteRows(1, 4, 10), 4, false)
	withRows.KeepKeys = []string{"row-00001"}
	require.Error(t, withRows.Validate())
	replacing := keep
	replacing.Replace = true
	require.Error(t, replacing.Validate())
	empty := keep
	empty.KeepKeys = []string{""}
	require.Error(t, empty.Validate())
}

func TestWriteKnowledgeBaseChunks_TheFirstFailedBatchEndsTheWrite(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.refuseWith(rdsv1.KBReasonTableMissing)

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(kbWriteRows(300, 1024, 1150), 1024, true))

	require.ErrorIs(t, err, rdsv1.ErrKBTableMissing)
	assert.Len(t, h.agent.received(), 1, "no batch after the failed one is sent")
}

func TestWriteKnowledgeBaseChunks_AnOversizeRequestIsNotPublished(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	rows := kbWriteRows(1, 4, 10)
	rows[0].Text = strings.Repeat("x", MaxVectorRequestBytes)

	_, err := h.svc.WriteKnowledgeBaseChunks(t.Context(), testAccountID, testDBID, kbWriteRequestOf(rows, 4, false))
	require.ErrorIs(t, err, rdsv1.ErrVectorRequestTooLarge)
	assert.Empty(t, h.agent.received())
}

func kbRemoveRequestOf(limit int) rdsv1.KnowledgeBaseRemoveRequest {
	req := kbSchemaRequest()
	req.Schema = "public"
	return rdsv1.KnowledgeBaseRemoveRequest{KnowledgeBaseSchemaRequest: req, DataSourceID: "ds-1", BatchLimit: limit}
}

func TestKnowledgeBaseRemoveRequest_BoundsTheBatchAndNeedsADataSource(t *testing.T) {
	t.Parallel()
	for name, req := range map[string]rdsv1.KnowledgeBaseRemoveRequest{
		"negative limit": kbRemoveRequestOf(-1),
		"over the max":   kbRemoveRequestOf(rdsv1.MaxKBRemoveBatch + 1),
		"no data source": {KnowledgeBaseSchemaRequest: kbRemoveRequestOf(1).KnowledgeBaseSchemaRequest},
	} {
		assert.Error(t, req.Validate(), name)
	}
	assert.NoError(t, kbRemoveRequestOf(0).Validate())
	assert.NoError(t, kbRemoveRequestOf(rdsv1.MaxKBRemoveBatch).Validate())
	assert.Equal(t, rdsv1.DefaultKBRemoveBatch, kbRemoveRequestOf(0).EffectiveBatchLimit())
	assert.Equal(t, 5, kbRemoveRequestOf(5).EffectiveBatchLimit())
}

func TestKnowledgeBaseRemoveRequest_RoundTripsWithTheDefaultMadeExplicit(t *testing.T) {
	t.Parallel()
	values := map[string]string{}
	for _, p := range kbRemoveRequestOf(0).Parameters() {
		values[p.Name] = p.Value
	}
	got, err := rdsv1.KnowledgeBaseRemoveRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, kbRemoveRequestOf(rdsv1.DefaultKBRemoveBatch), got)
}

func TestRemoveKnowledgeBaseSource_SendsOnTheVectorLaneAndParsesTheResult(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.replyWith(`{"removed":1000,"more":true}`)

	removed, more, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(1000))
	require.NoError(t, err)
	assert.Equal(t, 1000, removed)
	assert.True(t, more)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, rdsv1.CommandKBRemoveSource, issued[0].Type)
	assert.Equal(t, rdsv1.CommandLaneVector, issued[0].Lane)

	h.agent.replyWith(`{"removed":3,"more":false}`)
	removed, more, err = h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(1000))
	require.NoError(t, err)
	assert.Equal(t, 3, removed)
	assert.False(t, more)
}

func TestRemoveKnowledgeBaseSource_ACascadeRefusalReachesTheCaller(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.refuseWith("cascade-refused: another table has a foreign key onto the knowledge base table")

	removed, more, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))

	require.ErrorContains(t, err, "cascade-refused")
	assert.Zero(t, removed)
	assert.False(t, more)
}

func TestRemoveKnowledgeBaseSource_RejectsAnUnreadableReplyAndMapsReasons(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)

	for _, reply := range []string{"", "12", `{"removed":-1,"more":false}`} {
		h.agent.replyWith(reply)
		_, _, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))
		assert.Error(t, err, reply)
	}

	h.agent.refuseWith(rdsv1.KBReasonTableMissing)
	_, _, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))
	require.ErrorIs(t, err, rdsv1.ErrKBTableMissing)
}

func TestRemoveKnowledgeBaseSource_NeedsTheContract(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, 0)

	_, _, err := h.svc.RemoveKnowledgeBaseSource(t.Context(), testAccountID, testDBID, kbRemoveRequestOf(10))
	require.ErrorIs(t, err, rdsv1.ErrKnowledgeBaseContractUnsupported)
	assert.Empty(t, h.agent.received())
}

func kbQueryRequestOf(results int) rdsv1.KnowledgeBaseQueryRequest {
	req := kbSchemaRequest()
	req.Schema = "public"
	req.Dimension = 3
	return rdsv1.KnowledgeBaseQueryRequest{KnowledgeBaseSchemaRequest: req, Vector: []float32{0.25, -1, 2}, NumberOfResults: results}
}

func TestKnowledgeBaseQueryRequest_RefusesWhatCannotBeSearched(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*rdsv1.KnowledgeBaseQueryRequest){
		"no results":       func(r *rdsv1.KnowledgeBaseQueryRequest) { r.NumberOfResults = 0 },
		"too many results": func(r *rdsv1.KnowledgeBaseQueryRequest) { r.NumberOfResults = rdsv1.MaxKBQueryResults + 1 },
		"wrong dimension":  func(r *rdsv1.KnowledgeBaseQueryRequest) { r.Vector = r.Vector[:2] },
		"not a number":     func(r *rdsv1.KnowledgeBaseQueryRequest) { r.Vector[0] = float32(math.NaN()) },
		"infinite":         func(r *rdsv1.KnowledgeBaseQueryRequest) { r.Vector[1] = float32(math.Inf(1)) },
		"no role":          func(r *rdsv1.KnowledgeBaseQueryRequest) { r.RoleName = "" },
	} {
		req := kbQueryRequestOf(5)
		mutate(&req)
		assert.Error(t, req.Validate(), name)
	}
	assert.NoError(t, kbQueryRequestOf(rdsv1.MaxKBQueryResults).Validate())
}

func TestKnowledgeBaseQueryRequest_RoundTripsThroughTheCommandParameters(t *testing.T) {
	t.Parallel()
	params, err := kbQueryRequestOf(7).Parameters()
	require.NoError(t, err)
	values := map[string]string{}
	for _, p := range params {
		values[p.Name] = p.Value
	}
	got, err := rdsv1.KnowledgeBaseQueryRequestFrom(values)
	require.NoError(t, err)
	assert.Equal(t, kbQueryRequestOf(7), got)
}

func TestQueryKnowledgeBase_ParsesRowsInOrderOnTheVectorLane(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)
	h.agent.replyWith(`[{"chunk":"a","metadata":{"page":1},"sourceKey":"docs/a.txt","score":0.9},{"chunk":"b","metadata":null,"sourceKey":"","score":0.4}]`)

	results, err := h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(5))
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, rdsv1.KnowledgeBaseQueryResult{Chunk: "a", Metadata: map[string]any{"page": float64(1)}, SourceKey: "docs/a.txt", Score: 0.9}, results[0])
	assert.InDelta(t, 0.4, results[1].Score, 1e-9)

	issued := h.agent.received()
	require.Len(t, issued, 1)
	assert.Equal(t, rdsv1.CommandKBQuery, issued[0].Type)
	assert.Equal(t, rdsv1.CommandLaneVector, issued[0].Lane)
}

func TestQueryKnowledgeBase_MapsReplyTooLargeAndRejectsBadReplies(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	h.registerAgent(t, rdsv1.KnowledgeBaseContractVersion)

	h.agent.refuseWith(rdsv1.KBReasonReplyTooLarge + ": 600000 bytes")
	_, err := h.svc.QueryKnowledgeBase(t.Context(), testAccountID, testDBID, kbQueryRequestOf(5))
	require.ErrorIs(t, err, rdsv1.ErrKBReplyTooLarge)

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
	require.ErrorIs(t, err, rdsv1.ErrKnowledgeBaseContractUnsupported)
}

func TestKnowledgeBaseQueryRequest_FilterRoundTripsAndNoFilterSendsNoParameter(t *testing.T) {
	t.Parallel()
	toValues := func(req rdsv1.KnowledgeBaseQueryRequest) map[string]string {
		params, err := req.Parameters()
		require.NoError(t, err)
		values := map[string]string{}
		for _, p := range params {
			values[p.Name] = p.Value
		}
		return values
	}
	assert.NotContains(t, toValues(kbQueryRequestOf(5)), rdsv1.CommandParamKBFilter)

	req := kbQueryRequestOf(5)
	req.Filter = &rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterAndAll, Children: []*rdsv1.KnowledgeBaseFilter{
		{Op: rdsv1.KBFilterEquals, Key: "lang", Value: "en"},
		{Op: rdsv1.KBFilterIn, Key: "k", Value: []any{"a", float64(2)}},
	}}
	got, err := rdsv1.KnowledgeBaseQueryRequestFrom(toValues(req))
	require.NoError(t, err)
	assert.Equal(t, req, got)
}

func TestKnowledgeBaseQueryRequest_RefusesAnInvalidFilter(t *testing.T) {
	t.Parallel()
	req := kbQueryRequestOf(5)
	req.Filter = &rdsv1.KnowledgeBaseFilter{Op: "matches", Key: "k", Value: "v"}
	assert.Error(t, req.Validate())
}
