package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbWriteRequest(replace bool) rdsinstance.KnowledgeBaseWriteRequest {
	return rdsinstance.KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: rdsinstance.KnowledgeBaseSchemaRequest{
			RoleName: "kb-exec-role", Database: "orders", Schema: "public", Table: "chunks",
			PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunk", MetadataField: "metadata", Dimension: 3,
		},
		DataSourceID: "ds-1", ObjectKey: "docs/a.txt", Replace: replace,
		Rows: []rdsinstance.KnowledgeBaseRow{
			{PK: "row-1", Text: "first 'quoted' \"text\" \\ line\nbreak", Vector: []float32{0.5, -1, 2.25}, Metadata: map[string]any{"page": 1}},
			{PK: "row-2", Text: "second", Vector: []float32{0, 0, 1}, Metadata: map[string]any{rdsinstance.KBMetadataDataSourceID: "ds-other", "sourceKey": "other.txt"}},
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
	assert.Equal(t, "ds-1", meta[rdsinstance.KBMetadataDataSourceID])
	assert.Equal(t, "docs/a.txt", meta[rdsinstance.KBMetadataSourceKey])

	// A row cannot claim another data source or object.
	other := staged[1]["metadata"].(map[string]any)
	assert.Equal(t, "ds-1", other[rdsinstance.KBMetadataDataSourceID])
	assert.Equal(t, "docs/a.txt", other[rdsinstance.KBMetadataSourceKey])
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

// The delete is the only statement that removes rows. It sits inside the replace
// test and matches on the data source and the object together, never on one.
func TestPostgresKBWriteScript_DeletesOnlyInsideReplaceAndOnBothKeys(t *testing.T) {
	t.Parallel()
	script := postgresKBWriteChunksScript
	assert.Equal(t, 1, strings.Count(script, "DELETE"))
	assert.NotContains(t, script, "TRUNCATE")
	assert.NotContains(t, script, "DROP")

	start := strings.Index(script, `\if :rep`)
	end := strings.Index(script, `\endif`)
	require.True(t, start >= 0 && end > start)
	guarded := script[start:end]
	assert.Contains(t, guarded, "DELETE")
	assert.Contains(t, guarded, rdsinstance.KBMetadataDataSourceID)
	assert.Contains(t, guarded, rdsinstance.KBMetadataSourceKey)
	assert.Contains(t, guarded, "AND")

	assert.Contains(t, script, "BEGIN;")
	assert.Contains(t, script, "COMMIT;")
	assert.NotContains(t, script, "default_transaction_read_only", "a write must not run read-only")
	assert.Less(t, strings.Index(script, "SET ROLE"), strings.Index(script, "BEGIN;"))
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_RefusesReservedRolesBeforeStagingAnything(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{}
	engine := newScriptedTestEngine(t, runner.run)
	req := kbWriteRequest(true)
	req.RoleName = "rdsadmin"

	_, err := engine.WriteKnowledgeBaseChunks(context.Background(), req)
	assert.Equal(t, rdsinstance.KBReasonRoleRefused, reasonOf(t, err).Code)
	assert.Empty(t, runner.calls)
}

func TestPostgresEngine_WriteKnowledgeBaseChunks_MapsTheVerdict(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "role-refused: the role has a privileged attribute\n"}
	_, err := newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(false))
	reason := reasonOf(t, err)
	assert.Equal(t, rdsinstance.KBReasonRoleRefused, reason.Code)

	runner = &recordingRunner{out: "role-missing\n"}
	_, err = newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(false))
	assert.Equal(t, rdsinstance.KBReasonRoleMissing, reasonOf(t, err).Code)

	runner = &recordingRunner{err: errors.New(`psql: ERROR:  expected 3 dimensions, not 5`)}
	_, err = newScriptedTestEngine(t, runner.run).WriteKnowledgeBaseChunks(context.Background(), kbWriteRequest(false))
	require.Error(t, err)
	var reason2 *rdsinstance.KnowledgeBaseReason
	assert.False(t, errors.As(err, &reason2), "an engine error is not a reason code")
}

func TestVectorRegistry_WriteChunksRepliesWithTheRowCount(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: 2\n"}
	c := newCommander(nil, commandRegistry{}, 0)
	c.vectorRegistry = newVectorRegistry(newScriptedTestEngine(t, runner.run))

	params, err := kbWriteRequest(true).Parameters()
	require.NoError(t, err)
	reply := c.execute(context.Background(), rdsinstance.Command{
		CommandID: "w1", Type: rdsinstance.CommandKBWriteChunks, Lane: rdsinstance.CommandLaneVector, Parameters: params,
	})
	assert.Equal(t, rdsinstance.CommandStatusSucceeded, reply.Status)
	assert.Equal(t, "2", reply.Message)

	reply = c.execute(context.Background(), rdsinstance.Command{
		CommandID: "w2", Type: rdsinstance.CommandKBWriteChunks, Lane: rdsinstance.CommandLaneVector,
		Parameters: []rdsinstance.Parameter{{Name: rdsinstance.CommandParamKBRows, Value: "not json"}},
	})
	assert.Equal(t, rdsinstance.CommandStatusFailed, reply.Status)
}
