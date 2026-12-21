package agent

import (
	"context"
	"encoding/json"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"os"
	"strings"
	"testing"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbQueryRequest(results int) rdsv1.KnowledgeBaseQueryRequest {
	schema := kbRequest()
	schema.Dimension = 3
	return rdsv1.KnowledgeBaseQueryRequest{
		KnowledgeBaseSchemaRequest: schema, Vector: []float32{0.5, -1, 2.25}, NumberOfResults: results,
	}
}

const queryRowsJSON = `[{"chunk":"a","metadata":{"page":1},"sourceKey":"docs/a.txt","score":0.9},{"chunk":"b","metadata":null,"sourceKey":null,"score":0.4}]`

func TestPostgresEngine_QueryKnowledgeBase_VectorTravelsInAnOwnerOnlyFileThatIsRemoved(t *testing.T) {
	t.Parallel()
	var call command
	var staged string
	var mode os.FileMode
	var path string
	engine := newScriptedTestEngine(t, func(_ context.Context, c command) (string, error) {
		call = c
		path, _ = envValue(c.Env, "KB_QUERY_FILE")
		info, err := os.Stat(path)
		require.NoError(t, err)
		mode = info.Mode().Perm()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		staged = string(raw)
		return "ok: " + queryRowsJSON + "\n", nil
	})

	body, err := engine.QueryKnowledgeBase(context.Background(), kbQueryRequest(5))
	require.NoError(t, err)
	assert.JSONEq(t, queryRowsJSON, body)

	assert.Equal(t, "[0.5,-1,2.25]", staged)
	assert.Equal(t, os.FileMode(0o600), mode)
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr))
	assert.Equal(t, postgresKBQueryScript, call.Stdin)
	joined := strings.Join(append(append([]string{}, call.Args...), call.Env...), "\n")
	assert.NotContains(t, joined, "2.25")
	results, _ := envValue(call.Env, "KB_RESULTS")
	assert.Equal(t, "5", results)
}

func TestPostgresEngine_QueryKnowledgeBase_RefusesAnOversizeResultWithoutCuttingIt(t *testing.T) {
	t.Parallel()
	big := `[{"chunk":"` + strings.Repeat("x", rdsinstance.MaxVectorRequestBytes) + `","metadata":null,"sourceKey":null,"score":1}]`
	engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) { return "ok: " + big + "\n", nil })

	body, err := engine.QueryKnowledgeBase(context.Background(), kbQueryRequest(5))
	assert.Empty(t, body)
	assert.Equal(t, rdsv1.KBReasonReplyTooLarge, reasonOf(t, err).Code)
}

// Verifies the encoded reply budget: markup characters grow sixfold when the
// reply is encoded as a JSON string, so a body under the raw limit can still not fit.
func TestPostgresEngine_QueryKnowledgeBase_RefusesAResultThatOnlyEscapingMakesTooLarge(t *testing.T) {
	t.Parallel()
	body := `[{"chunk":"` + strings.Repeat("<", 400*1024) + `","metadata":null,"sourceKey":null,"score":1}]`
	require.Less(t, len(body), rdsinstance.MaxVectorRequestBytes)
	engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) { return "ok: " + body + "\n", nil })

	got, err := engine.QueryKnowledgeBase(context.Background(), kbQueryRequest(5))

	assert.Empty(t, got)
	assert.Equal(t, rdsv1.KBReasonReplyTooLarge, reasonOf(t, err).Code)
}

func TestPostgresEngine_QueryKnowledgeBase_RefusesReservedRolesAndBadRequestsWithoutRunningSQL(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{}
	engine := newScriptedTestEngine(t, runner.run)

	req := kbQueryRequest(5)
	req.RoleName = "postgres"
	_, err := engine.QueryKnowledgeBase(context.Background(), req)
	assert.Equal(t, rdsv1.KBReasonRoleRefused, reasonOf(t, err).Code)
	for _, results := range []int{0, rdsv1.MaxKBQueryResults + 1} {
		_, err = engine.QueryKnowledgeBase(context.Background(), kbQueryRequest(results))
		assert.Error(t, err, results)
	}
	assert.Empty(t, runner.calls)
}

func TestPostgresEngine_QueryKnowledgeBase_MapsVerdicts(t *testing.T) {
	t.Parallel()
	engine := newScriptedTestEngine(t, func(context.Context, command) (string, error) { return "role-missing\n", nil })
	_, err := engine.QueryKnowledgeBase(context.Background(), kbQueryRequest(5))
	assert.Equal(t, rdsv1.KBReasonRoleMissing, reasonOf(t, err).Code)
}

// The query reads in a read-only transaction, bounds its rows, ranks by cosine
// distance as ochre does, and holds no statement that writes.
func TestPostgresKBQueryScript_IsReadOnlyBoundedAndCosineRanked(t *testing.T) {
	t.Parallel()
	script := postgresKBQueryScript
	assert.Contains(t, script, "BEGIN READ ONLY;")
	assert.Contains(t, script, "LIMIT CAST(:'lim' AS integer)")
	assert.Contains(t, script, `1 - (:"vec" <=> CAST(:'qvec' AS vector))`)
	assert.Contains(t, script, `ORDER BY :"vec" <=> CAST(:'qvec' AS vector)`)
	assert.Less(t, strings.Index(script, "SET ROLE"), strings.Index(script, "BEGIN READ ONLY;"))
	assert.NotRegexp(t, `(?i)\b(insert|update|delete)\b`, script)
}

func TestVectorRegistry_QueryRepliesWithTheRowsAsJSON(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok: " + queryRowsJSON + "\n"}
	c := newCommander(nil, commandRegistry{}, 0)
	c.vectorRegistry = newVectorRegistry(newScriptedTestEngine(t, runner.run))
	params, err := kbQueryRequest(5).Parameters()
	require.NoError(t, err)

	reply := c.execute(context.Background(), rdsinstance.Command{
		CommandID: "c1", Type: rdsv1.CommandKBQuery, Lane: rdsv1.CommandLaneVector, Parameters: params,
	})
	require.Equal(t, rdsinstance.CommandStatusSucceeded, reply.Status, reply.Message)
	var got []rdsv1.KnowledgeBaseQueryResult
	require.NoError(t, json.Unmarshal([]byte(reply.Message), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "docs/a.txt", got[0].SourceKey)
}
