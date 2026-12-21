package agent

import (
	"context"
	"encoding/json"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"strings"
	"testing"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbRemoveRequest(limit int) rdsv1.KnowledgeBaseRemoveRequest {
	return rdsv1.KnowledgeBaseRemoveRequest{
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
	assert.Equal(t, rdsv1.KnowledgeBaseRemoveResult{Removed: 7, More: false}, result)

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

	for _, limit := range []int{-1, rdsv1.MaxKBRemoveBatch + 1} {
		_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(limit))
		assert.Error(t, err, "limit %d", limit)
	}
	_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(rdsv1.MaxKBRemoveBatch))
	require.NoError(t, err, "the maximum limit is allowed")

	req := kbRemoveRequest(10)
	req.RoleName = "rds_superuser"
	before := len(runner.calls)
	_, err = engine.RemoveKnowledgeBaseSource(context.Background(), req)
	assert.Equal(t, rdsv1.KBReasonRoleRefused, reasonOf(t, err).Code)
	assert.Len(t, runner.calls, before)
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_ReportsMoreWhileRowsRemain(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]rdsv1.KnowledgeBaseRemoveResult{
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
	assert.Equal(t, rdsv1.KBReasonRoleRefused, reasonOf(t, err).Code)

	for _, out := range []string{"ok: many true\n", "ok: 3 maybe\n", "ok: 3\n"} {
		engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) { return out, nil })
		_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(10))
		require.Error(t, err, out)
		var reason *rdsv1.KnowledgeBaseReasonError
		assert.NotErrorAs(t, err, &reason, out)
	}
}

// The delete must test the data source on its own row and never the object key.
func TestPostgresKBRemoveScript_DeletesOnlyTheDataSourceInOneBoundedStatement(t *testing.T) {
	t.Parallel()
	script := postgresKBRemoveSourceScript
	assert.Equal(t, 1, strings.Count(script, "DELETE FROM"))
	assert.NotContains(t, script, rdsv1.KBMetadataSourceKey)
	assert.NotContains(t, script, "objkey")
	assert.Contains(t, script, "LIMIT CAST(:'lim' AS integer)")
	deleteStatement := script[strings.Index(script, "DELETE FROM"):strings.Index(script, "RETURNING")]
	assert.Equal(t, 2, strings.Count(deleteStatement, rdsv1.KBMetadataDataSourceID),
		"both the delete and its batch subselect must test the data source")
}

func TestVectorRegistry_RemoveSourceRepliesWithTheResultAsJSON(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: 12 true\n"}
	c := newCommander(nil, commandRegistry{}, 0)
	c.vectorRegistry = newVectorRegistry(newScriptedTestEngine(t, runner.run))

	reply := c.execute(context.Background(), rdsinstance.Command{
		CommandID: "c1", Type: rdsv1.CommandKBRemoveSource, Lane: rdsv1.CommandLaneVector,
		Parameters: kbRemoveRequest(100).Parameters(),
	})
	require.Equal(t, rdsinstance.CommandStatusSucceeded, reply.Status, reply.Message)
	var got rdsv1.KnowledgeBaseRemoveResult
	require.NoError(t, json.Unmarshal([]byte(reply.Message), &got))
	assert.Equal(t, rdsv1.KnowledgeBaseRemoveResult{Removed: 12, More: true}, got)
}

// Removing a source must not reach rows outside it, so a foreign key onto the
// table that cascades, sets null or sets default stops the delete. The lookup
// and the delete share one transaction, and the delete runs only when none exists.
func TestPostgresKBRemoveScript_RefusesBeforeTheDeleteWhenAnotherTableCascadesFromTheChunkTable(t *testing.T) {
	t.Parallel()
	script := postgresKBRemoveSourceScript
	lookup := strings.Index(script, "pg_constraint")
	require.GreaterOrEqual(t, lookup, 0)
	assert.Contains(t, script, "confdeltype IN ('c', 'n', 'd')")
	assert.Contains(t, script, "c.confrelid IN (SELECT oid FROM under_chunk)")
	assert.Contains(t, script, "pg_inherits", "partitions and children are covered")
	assert.Less(t, strings.Index(script, "BEGIN;"), strings.Index(script, `LOCK TABLE :"schema".:"tbl" IN ROW EXCLUSIVE MODE;`))
	assert.Less(t, strings.Index(script, "LOCK TABLE"), lookup, "the lock comes before the lookup")
	assert.Less(t, strings.Index(script, "BEGIN;"), lookup, "the lookup runs inside the transaction")
	assert.Less(t, lookup, strings.Index(script, "DELETE FROM"), "the lookup comes before the delete")
	assert.Less(t, strings.Index(script, "DELETE FROM"), strings.Index(script, "COMMIT;"))

	guard := strings.Index(script, `\if :cascading`)
	otherwise := strings.Index(script, `\else`)
	require.True(t, guard >= 0 && otherwise > guard)
	assert.NotContains(t, script[guard:otherwise], "DELETE", "nothing is deleted on the refusal branch")
	assert.Contains(t, script[guard:otherwise], "cascade-refused")
}

func TestPostgresEngine_RemoveKnowledgeBaseSource_ACascadeRefusalIsAReasonThatKeepsTheDetail(t *testing.T) {
	t.Parallel()
	engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) {
		return "cascade-refused: another table has a foreign key onto the knowledge base table that cascades, sets null or sets default on delete\n", nil
	})

	_, err := engine.RemoveKnowledgeBaseSource(context.Background(), kbRemoveRequest(10))

	reason := reasonOf(t, err)
	assert.Equal(t, "cascade-refused", reason.Code)
	assert.Contains(t, reason.Detail, "foreign key")
}
