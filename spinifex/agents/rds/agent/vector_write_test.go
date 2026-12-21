package agent

import (
	"context"
	"encoding/json"
	"errors"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"os"
	"strings"
	"testing"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbWriteRequest(replace bool) rdsv1.KnowledgeBaseWriteRequest {
	return rdsv1.KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: rdsv1.KnowledgeBaseSchemaRequest{
			RoleName: "kb-exec-role", Database: "orders", Schema: "public", Table: "chunks",
			PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunk", MetadataField: "metadata", Dimension: 3,
		},
		DataSourceID: "ds-1", ObjectKey: "docs/a.txt", Replace: replace,
		Rows: []rdsv1.KnowledgeBaseRow{
			{PK: "row-1", Text: "first 'quoted' \"text\" \\ line\nbreak", Vector: []float32{0.5, -1, 2.25}, Metadata: map[string]any{"page": 1}},
			{PK: "row-2", Text: "second", Vector: []float32{0, 0, 1}, Metadata: map[string]any{rdsv1.KBMetadataDataSourceID: "ds-other", "sourceKey": "other.txt"}},
		},
	}
}

func envValue(env []string, name string) (string, bool) {
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, name+"="); ok {
			return value, true
		}
	}
	return "", false
}

// The rows reach psql through an owner-only file, never argv, env or the script,
// and the file is gone once psql has returned.
func TestPostgresEngine_WriteKnowledgeBaseChunks_RowsTravelInAnOwnerOnlyFileThatIsRemoved(t *testing.T) {
	t.Parallel()
	var call command
	var staged []map[string]any
	var mode os.FileMode
	var path string
	engine := newScriptedTestEngine(t, func(_ context.Context, c command) (string, error) {
		call = c
		var ok bool
		path, ok = envValue(c.Env, "KB_ROWS_FILE")
		require.True(t, ok)
		info, err := os.Stat(path)
		require.NoError(t, err)
		mode = info.Mode().Perm()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &staged))
		return "ok: 2\n", nil
	})

	written, err := engine.WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(true))
	require.NoError(t, err)
	assert.Equal(t, 2, written)

	assert.Equal(t, os.FileMode(0o600), mode)
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "the staged rows must be removed after the run")

	assert.Equal(t, postgresKBWriteChunksScript, call.Stdin)
	joined := strings.Join(append(append([]string{}, call.Args...), call.Env...), "\n")
	for _, secret := range []string{"first", "second", "row-1", "0.5", "2.25", "page"} {
		assert.NotContains(t, joined, secret, "row content reached argv or the environment")
	}
	assert.NotContains(t, call.Stdin, "row-1")

	require.Len(t, staged, 2)
	assert.Equal(t, "row-1", staged[0]["id"])
	assert.Equal(t, "first 'quoted' \"text\" \\ line\nbreak", staged[0]["chunk"])
	assert.Equal(t, "[0.5,-1,2.25]", staged[0]["embedding"])
	meta := staged[0]["metadata"].(map[string]any)
	assert.EqualValues(t, 1, meta["page"])
	assert.Equal(t, "ds-1", meta[rdsv1.KBMetadataDataSourceID])
	assert.Equal(t, "docs/a.txt", meta[rdsv1.KBMetadataSourceKey])

	// A row cannot claim another data source or object.
	other := staged[1]["metadata"].(map[string]any)
	assert.Equal(t, "ds-1", other[rdsv1.KBMetadataDataSourceID])
	assert.Equal(t, "docs/a.txt", other[rdsv1.KBMetadataSourceKey])
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_CarriesTheReplaceFlag(t *testing.T) {
	t.Parallel()
	for _, replace := range []bool{true, false} {
		runner := &recordingRunner{out: "ok: 2\n"}
		_, err := newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(replace))
		require.NoError(t, err)
		value, ok := envValue(runner.calls[0].Env, "KB_REPLACE")
		require.True(t, ok)
		assert.Equal(t, map[bool]string{true: "true", false: "false"}[replace], value)
	}
}

// Two statements remove rows, each inside its own test and matching on the data
// source and the object together, never on one: the replace delete, and the keep
// delete that runs only once every keep key is stored for the object.
func TestPostgresKBWriteScript_DeletesOnlyInsideReplaceAndKeepOnBothKeys(t *testing.T) {
	t.Parallel()
	script := postgresKBWriteChunksScript
	assert.Equal(t, 2, strings.Count(script, "DELETE"))
	assert.NotContains(t, script, "TRUNCATE")
	assert.NotContains(t, script, "DROP")

	block := func(open string) string {
		start := strings.Index(script, open)
		require.GreaterOrEqual(t, start, 0, open)
		end := strings.Index(script[start:], `\endif`)
		require.Positive(t, end, open)
		return script[start : start+end]
	}
	for name, guarded := range map[string]string{"replace": block(`\if :rep`), "keep": block(`\if :complete`)} {
		assert.Contains(t, guarded, "DELETE", name)
		assert.Contains(t, guarded, rdsv1.KBMetadataDataSourceID, name)
		assert.Contains(t, guarded, rdsv1.KBMetadataSourceKey, name)
		assert.Contains(t, guarded, "AND", name)
	}
	assert.Contains(t, block(`\if :complete`), "NOT IN", "the keep delete removes only rows outside the keep list")

	lock := strings.Index(script, "pg_advisory_xact_lock")
	require.Positive(t, lock, "two keep checks of one object must run one after the other")
	assert.Less(t, strings.Index(script, "BEGIN;"), lock)
	assert.Less(t, lock, strings.Index(script, `\if :kp`), "the replace path takes the lock too")
	assert.Less(t, lock, strings.Index(script, `\if :rep`))
	assert.Less(t, lock, strings.Index(script, `\if :complete`))
	assert.Less(t, lock, strings.Index(script, "AS complete"))
	assert.NotContains(t, script, "FOR UPDATE", "the grants in the guide carry no UPDATE")

	assert.Contains(t, script, "BEGIN;")
	assert.Contains(t, script, "COMMIT;")
	assert.NotContains(t, script, "default_transaction_read_only", "a write must not run read-only")
	assert.Less(t, strings.Index(script, "SET ROLE"), strings.Index(script, "BEGIN;"))
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_AKeepRequestStagesTheKeysAndSetsTheKeepFlag(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: 0\n"}
	req := kbWriteRequest(false)
	req.Rows = nil
	req.KeepKeys = []string{"pk-1", "pk-2"}

	written, err := newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, written)
	keep, ok := envValue(runner.calls[0].Env, "KB_KEEP")
	require.True(t, ok)
	assert.Equal(t, "true", keep)
	replace, _ := envValue(runner.calls[0].Env, "KB_REPLACE")
	assert.Equal(t, "false", replace)
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_ASupersededWriteIsAnError(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "write-superseded: a key of this write is no longer stored for the object\n"}
	req := kbWriteRequest(false)
	req.Rows = nil
	req.KeepKeys = []string{"pk-1"}

	_, err := newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), req)
	var reason *rdsv1.KnowledgeBaseReasonError
	require.ErrorAs(t, err, &reason)
	assert.Equal(t, "write-superseded", reason.Code)
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_RefusesReservedRolesBeforeStagingAnything(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{}
	engine := newScriptedTestEngine(t, runner.run)
	req := kbWriteRequest(true)
	req.RoleName = "rdsadmin"

	_, err := engine.WriteKnowledgeBaseChunks(context.Background(), req)
	assert.Equal(t, rdsv1.KBReasonRoleRefused, reasonOf(t, err).Code)
	assert.Empty(t, runner.calls)
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_MapsTheVerdict(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "role-refused: the role has a privileged attribute\n"}
	_, err := newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(false))
	reason := reasonOf(t, err)
	assert.Equal(t, rdsv1.KBReasonRoleRefused, reason.Code)

	runner = &recordingRunner{out: "role-missing\n"}
	_, err = newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(false))
	assert.Equal(t, rdsv1.KBReasonRoleMissing, reasonOf(t, err).Code)

	runner = &recordingRunner{err: errors.New(`psql: ERROR:  expected 3 dimensions, not 5`)}
	_, err = newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(false))
	require.Error(t, err)
	var reason2 *rdsv1.KnowledgeBaseReasonError
	assert.NotErrorAs(t, err, &reason2, "an engine error is not a reason code")
}

func TestVectorRegistry_WriteChunksRepliesWithTheRowCount(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: 2\n"}
	c := newCommander(nil, commandRegistry{}, 0)
	c.vectorRegistry = newVectorRegistry(newScriptedTestEngine(t, runner.run))

	params, err := kbWriteRequest(true).Parameters()
	require.NoError(t, err)
	reply := c.execute(context.Background(), rdsinstance.Command{
		CommandID: "w1", Type: rdsv1.CommandKBWriteChunks, Lane: rdsv1.CommandLaneVector, Parameters: params,
	})
	assert.Equal(t, rdsinstance.CommandStatusSucceeded, reply.Status)
	assert.Equal(t, "2", reply.Message)

	reply = c.execute(context.Background(), rdsinstance.Command{
		CommandID: "w2", Type: rdsv1.CommandKBWriteChunks, Lane: rdsv1.CommandLaneVector,
		Parameters: []rdsinstance.Parameter{{Name: rdsv1.CommandParamKBRows, Value: "not json"}},
	})
	assert.Equal(t, rdsinstance.CommandStatusFailed, reply.Status)
}

func TestKnowledgeBaseRowsDocument_AKeepRequestStagesTheKeyListAndRowsStageRows(t *testing.T) {
	t.Parallel()
	keep := kbWriteRequest(false)
	keep.Rows = nil
	keep.KeepKeys = []string{"pk-1", "pk-2"}
	document, err := knowledgeBaseRowsDocument(keep)
	require.NoError(t, err)
	assert.JSONEq(t, `["pk-1","pk-2"]`, string(document))

	document, err = knowledgeBaseRowsDocument(kbWriteRequest(true))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(document), "[{"), "rows stay one object per row")
}

// A write that replaces or keeps removes rows, and a foreign key that cascades,
// sets null or sets default onto the chunk table, a partition or a child would
// change rows of another table. The script locks the table and looks for such a
// key, through the inheritance tree, before any insert or delete.
func TestPostgresKBWriteScript_RefusesBeforeAnyInsertOrDeleteWhenAnotherTableCascadesFromTheChunkTable(t *testing.T) {
	t.Parallel()
	script := postgresKBWriteChunksScript
	begin := strings.Index(script, "BEGIN;")
	lock := strings.Index(script, `LOCK TABLE :"schema".:"tbl" IN ROW EXCLUSIVE MODE;`)
	lookup := strings.Index(script, "pg_inherits")
	refuse := strings.Index(script, `\if :refuse`)
	require.True(t, begin >= 0 && lock > begin && lookup > lock && refuse > lookup)
	assert.Contains(t, script, "confdeltype IN ('c', 'n', 'd')")
	assert.Contains(t, script, "c.confrelid IN (SELECT oid FROM under_chunk)")
	assert.Less(t, refuse, strings.Index(script, "DELETE FROM"), "no delete comes before the refusal check")
	assert.Less(t, refuse, strings.Index(script, "INSERT INTO"), "no insert comes before the refusal check")
	assert.Less(t, strings.Index(script, `\if :chk`), lock, "a plain write takes no table lock")

	otherwise := strings.Index(script[refuse:], `\else`) + refuse
	assert.Contains(t, script[refuse:otherwise], "cascade-refused")
	assert.NotContains(t, script[refuse:otherwise], "DELETE")
	assert.NotContains(t, script[refuse:otherwise], "INSERT")
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_ACascadeRefusalIsAReasonThatKeepsTheDetail(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "cascade-refused: another table has a foreign key onto the knowledge base table that cascades, sets null or sets default on delete\n"}

	written, err := newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(true))

	assert.Zero(t, written)
	reason := reasonOf(t, err)
	assert.Equal(t, "cascade-refused", reason.Code)
	assert.Contains(t, reason.Detail, "foreign key")
}
