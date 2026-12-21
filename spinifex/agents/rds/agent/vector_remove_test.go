package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbRemoveRequest(limit int) rdsinstance.KnowledgeBaseRemoveRequest {
	return rdsinstance.KnowledgeBaseRemoveRequest{
		KnowledgeBaseSchemaRequest: kbRequest(), DataSourceID: "ds-1", BatchLimit: limit,
	}
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_ScriptIsConstantAndValuesTravelInTheEnvironment(t *testing.T) {
	t.Parallel()
	var call command
	engine := newScriptedTestEngine(t, func(_ context.Context, c command) (string, error) {
		call = c
		return "ok: 7 false\n", nil
	})

	result, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(250))
	require.NoError(t, err)
	assert.Equal(t, rdsinstance.KnowledgeBaseRemoveResult{Removed: 7, More: false}, result)

	assert.Equal(t, postgresKBRemoveSourceScript, call.Stdin)
	assert.NotContains(t, call.Stdin, "ds-1")
	joined := strings.Join(call.Args, "\n")
	assert.NotContains(t, joined, "ds-1")
	assert.NotContains(t, joined, "250")
	limit, _ := envValue(call.Env, "KB_BATCH_LIMIT")
	assert.Equal(t, "250", limit)
	source, _ := envValue(call.Env, "KB_DATA_SOURCE_ID")
	assert.Equal(t, "ds-1", source)
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_ZeroLimitUsesTheDefault(t *testing.T) {
	t.Parallel()
	var call command
	engine := newScriptedTestEngine(t, func(_ context.Context, c command) (string, error) {
		call = c
		return "ok: 0 false\n", nil
	})
	_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(0))
	require.NoError(t, err)
	limit, _ := envValue(call.Env, "KB_BATCH_LIMIT")
	assert.Equal(t, "1000", limit)
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_RefusesBadLimitsAndReservedRolesWithoutRunningSQL(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: 0 false\n"}
	engine := newScriptedTestEngine(t, runner.run)

	for _, limit := range []int{-1, rdsinstance.MaxKBRemoveBatch + 1} {
		_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(limit))
		assert.Error(t, err, "limit %d", limit)
	}
	_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(rdsinstance.MaxKBRemoveBatch))
	require.NoError(t, err, "the maximum limit is allowed")

	req := kbRemoveRequest(10)
	req.RoleName = "rds_superuser"
	before := len(runner.calls)
	_, err = engine.RemoveKnowledgeBaseSource(context.Background(), req)
	assert.Equal(t, rdsinstance.KBReasonRoleRefused, reasonOf(t, err).Code)
	assert.Len(t, runner.calls, before)
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_ReportsMoreWhileRowsRemain(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]rdsinstance.KnowledgeBaseRemoveResult{
		"ok: 1000 true\n": {Removed: 1000, More: true},
		"ok: 40 false\n":  {Removed: 40, More: false},
	} {
		engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) { return out, nil })
		got, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(1000))
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_MapsVerdictsAndRejectsGarbage(t *testing.T) {
	t.Parallel()
	engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) {
		return "role-refused: the role has a privileged attribute\n", nil
	})
	_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(10))
	assert.Equal(t, rdsinstance.KBReasonRoleRefused, reasonOf(t, err).Code)

	for _, out := range []string{"ok: many true\n", "ok: 3 maybe\n", "ok: 3\n"} {
		engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) { return out, nil })
		_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(10))
		require.Error(t, err, out)
		var reason *rdsinstance.KnowledgeBaseReasonError
		assert.NotErrorAs(t, err, &reason, out)
	}
}

// The delete must test the data source on its own row and never the object key.
func TestPostgresKBRemoveScript_DeletesOnlyTheDataSourceInOneBoundedStatement(t *testing.T) {
	t.Parallel()
	script := postgresKBRemoveSourceScript
	assert.Equal(t, 1, strings.Count(script, "DELETE FROM"))
	assert.NotContains(t, script, rdsinstance.KBMetadataSourceKey)
	assert.NotContains(t, script, "objkey")
	assert.Contains(t, script, "LIMIT CAST(:'lim' AS integer)")
	deleteStatement := script[strings.Index(script, "DELETE FROM"):strings.Index(script, "RETURNING")]
	assert.Equal(t, 2, strings.Count(deleteStatement, rdsinstance.KBMetadataDataSourceID),
		"both the delete and its batch subselect must test the data source")
}

func TestVectorRegistry_RemoveSourceRepliesWithTheResultAsJSON(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: 12 true\n"}
	c := newCommander(nil, commandRegistry{}, 0)
	c.vectorRegistry = newVectorRegistry(newScriptedTestEngine(t, runner.run))

	reply := c.execute(context.Background(), rdsinstance.Command{
		CommandID: "c1", Type: rdsinstance.CommandKBRemoveSource, Lane: rdsinstance.CommandLaneVector,
		Parameters: kbRemoveRequest(100).Parameters(),
	})
	require.Equal(t, rdsinstance.CommandStatusSucceeded, reply.Status, reply.Message)
	var got rdsinstance.KnowledgeBaseRemoveResult
	require.NoError(t, json.Unmarshal([]byte(reply.Message), &got))
	assert.Equal(t, rdsinstance.KnowledgeBaseRemoveResult{Removed: 12, More: true}, got)
}
