package agent

import (
	"context"
	"errors"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"regexp"
	"strings"
	"testing"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kbRequest() rdsv1.KnowledgeBaseSchemaRequest {
	return rdsv1.KnowledgeBaseSchemaRequest{
		RoleName: "kb-exec-role", Database: "orders", Schema: "public", Table: "chunks",
		PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata", Dimension: 1024,
	}
}

func reasonOf(t *testing.T, err error) *rdsv1.KnowledgeBaseReasonError {
	t.Helper()
	var reason *rdsv1.KnowledgeBaseReasonError
	require.ErrorAs(t, err, &reason)
	return reason
}

// A role the engine reserves is refused before psql runs, so the connection's
// superuser is never switched into it.
func TestPostgresEngine_CheckKnowledgeBaseSchema_RefusesReservedRolesWithoutRunningSQL(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{}
	engine := newScriptedTestEngine(t, runner.run)

	for _, role := range []string{engine.osUser, strings.ToUpper(engine.osUser), "postgres", "rdsadmin", "rds_superuser", "pg_monitor", "pg_execute_server_program"} {
		req := kbRequest()
		req.RoleName = role
		err := engine.CheckKnowledgeBaseSchema(context.Background(), req)
		assert.Equal(t, rdsv1.KBReasonRoleRefused, reasonOf(t, err).Code, role)
	}
	assert.Empty(t, runner.calls, "a reserved role reached the engine")
}

// What the script prints for each outcome becomes the reason code. The script's
// own SQL is not run here, since no PostgreSQL is available to the unit tests.
func TestPostgresEngine_CheckKnowledgeBaseSchema_MapsEachVerdict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		verdict string
		want    rdsv1.KnowledgeBaseReasonError
	}{
		{"role-missing", rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonRoleMissing}},
		{"role-refused: has CREATEROLE", rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonRoleRefused, Detail: "has CREATEROLE"}},
		{"table-missing", rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonTableMissing}},
		{"column-missing: embedding", rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonColumnMissing, Detail: "embedding"}},
		{"dimension-mismatch: vector(512)", rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonDimensionMismatch, Detail: "vector(512)"}},
		{"type-mismatch: metadata", rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonTypeMismatch, Detail: "metadata"}},
	} {
		verdict, want := tc.verdict, tc.want
		runner := &recordingRunner{out: verdict + "\n"}
		err := newScriptedTestEngine(t, runner.run).CheckKnowledgeBaseSchema(context.Background(), kbRequest())
		assert.Equal(t, want, *reasonOf(t, err), verdict)
	}

	runner := &recordingRunner{out: "ok\n"}
	require.NoError(t, newScriptedTestEngine(t, runner.run).CheckKnowledgeBaseSchema(context.Background(), kbRequest()))
}

func TestPostgresEngine_CheckKnowledgeBaseSchema_AMissingDatabaseIsAReason(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{err: errors.New(`psql: FATAL:  database "orders" does not exist`)}
	err := newScriptedTestEngine(t, runner.run).CheckKnowledgeBaseSchema(context.Background(), kbRequest())
	assert.Equal(t, rdsv1.KBReasonDatabaseMissing, reasonOf(t, err).Code)
}

func TestPostgresEngine_CheckKnowledgeBaseSchema_OtherFailuresAreNotReasons(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{err: errors.New("psql: connection refused")}
	err := newScriptedTestEngine(t, runner.run).CheckKnowledgeBaseSchema(context.Background(), kbRequest())
	require.Error(t, err)
	var reason *rdsv1.KnowledgeBaseReasonError
	assert.NotErrorAs(t, err, &reason)
}

// No part of the request is SQL: every value rides the environment, the script
// is the same text whatever the request holds, and the database name never
// reaches argv, where a name with an equals sign would be read as a connection
// string.
func TestPostgresEngine_CheckKnowledgeBaseSchema_RequestValuesNeverReachTheScriptOrArgv(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "ok\n"}
	engine := newScriptedTestEngine(t, runner.run)

	hostile := `x"; DROP TABLE chunks; --`
	req := kbRequest()
	req.RoleName, req.Table, req.Schema = hostile+"role", hostile+"table", hostile+"schema"
	req.VectorField, req.Database = hostile+"vec", "host=evil dbname=orders"
	require.NoError(t, engine.CheckKnowledgeBaseSchema(context.Background(), req))

	require.Len(t, runner.calls, 1)
	call := runner.calls[0]
	assert.Equal(t, postgresKBCheckSchemaScript, call.Stdin)
	assert.NotContains(t, call.Stdin, "DROP TABLE")
	assert.NotContains(t, strings.Join(call.Args, " "), "DROP TABLE")
	assert.NotContains(t, strings.Join(call.Args, " "), "evil", "the database name must not be an argument")
	assert.NotContains(t, call.Args, "-d")
	assert.Contains(t, call.Env, "PGDATABASE=host=evil dbname=orders")
	assert.Contains(t, call.Env, "KB_TABLE="+hostile+"table")
	assert.Contains(t, call.Env, "KB_ROLE="+hostile+"role")
}

// Every psql variable a script interpolates is read from the environment first,
// and only as a quoted identifier or literal, never spliced bare.
func TestPostgresKBScripts_QuoteEveryVariableTheyRead(t *testing.T) {
	t.Parallel()
	// Set by the script itself, not read from a request: the verdict and the two
	// flags are tested with \if (the keep flag and whether the keep keys are all stored), and rows is the staged file.
	bare := map[string]bool{"pass": true, "rep": true, "kp": true, "complete": true, "cascading": true, "chk": true, "refuse": true}
	generated := map[string]bool{"verdict": true, "rows": true, "removed": true, "qvec": true, "filtered": true}
	for name, script := range kbScripts() {
		defined := map[string]bool{}
		for _, m := range regexp.MustCompile(`\\getenv (\w+) KB_`).FindAllStringSubmatch(script, -1) {
			defined[m[1]] = true
		}
		require.NotEmpty(t, defined, name)
		for _, m := range regexp.MustCompile(`(?:^|[^:]):(['"]?)(\w+)`).FindAllStringSubmatch(script, -1) {
			variable := m[2]
			if bare[variable] || generated[variable] {
				continue
			}
			assert.True(t, defined[variable], "%s: variable %q is used but never read from the environment", name, variable)
			assert.NotEmpty(t, m[1], "%s: variable %q is spliced without quoting", name, variable)
		}
	}
}

// The agent logs in as the bootstrap user, so the database CONNECT grant of the
// mapped role is checked in the shared prelude before SET ROLE. No live
// PostgreSQL harness exists here, so the test asserts the arm in each script.
func TestPostgresKBScripts_RefuseARoleWithoutConnectOnTheDatabase(t *testing.T) {
	t.Parallel()
	arm := `WHEN NOT has_database_privilege(r.oid, current_database(), 'CONNECT') THEN 'role-refused:`
	assert.Contains(t, postgresKBRolePrelude, arm)
	for name, script := range kbScripts() {
		assert.Contains(t, script, arm, name)
		assert.Less(t, strings.Index(script, arm), strings.Index(script, "SET ROLE"), "%s: the CONNECT check must come before the role switch", name)
	}
}

func kbScripts() map[string]string {
	return map[string]string{
		"check": postgresKBCheckSchemaScript, "write": postgresKBWriteChunksScript, "remove": postgresKBRemoveSourceScript, "query": postgresKBQueryScript,
	}
}

// No vector operation may destroy a table or empty it; the only deletes are
// the row deletes the operations name.
func TestPostgresKBScripts_HaveNoDropOrTruncatePath(t *testing.T) {
	t.Parallel()
	forbidden := regexp.MustCompile(`(?i)\b(drop|truncate|alter|grant|revoke|create)\b`)
	for name, script := range kbScripts() {
		assert.Empty(t, forbidden.FindString(script), "%s script holds a statement that changes the schema or privileges", name)
	}
}

func TestVectorRegistry_ServesTheSchemaCheckOnlyForAnEngineThatHasIt(t *testing.T) {
	t.Parallel()
	assert.Contains(t, newVectorRegistry(newScriptedTestEngine(t, (&recordingRunner{}).run)), rdsv1.CommandKBCheckSchema)
	assert.Empty(t, newVectorRegistry(&fakeEngine{}))
}

func TestVectorRegistry_RepliesWithTheReasonCode(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{out: "column-missing: embedding\n"}
	c := newCommander(nil, commandRegistry{}, 0)
	c.vectorRegistry = newVectorRegistry(newScriptedTestEngine(t, runner.run))

	reply := c.execute(context.Background(), rdsinstance.Command{
		CommandID: "c1", Type: rdsv1.CommandKBCheckSchema, Lane: rdsv1.CommandLaneVector,
		Parameters: kbRequest().Parameters(),
	})
	assert.Equal(t, rdsinstance.CommandStatusFailed, reply.Status)
	assert.Equal(t, "column-missing: embedding", reply.Message)

	reply = c.execute(context.Background(), rdsinstance.Command{
		CommandID: "c2", Type: rdsv1.CommandKBCheckSchema, Lane: rdsv1.CommandLaneVector,
		Parameters: []rdsinstance.Parameter{{Name: rdsv1.CommandParamKBDimension, Value: "many"}},
	})
	assert.Equal(t, rdsinstance.CommandStatusFailed, reply.Status)
}

// TestS7_NoKnowledgeBaseScriptDropsOrDeletesCustomerData holds every agent
// script to row-level statements: no statement removes a table, schema,
// database or index, and no script alters one.
//
// Verifies: ADR-0003:S7.
func TestS7_NoKnowledgeBaseScriptDropsOrDeletesCustomerData(t *testing.T) {
	t.Parallel()
	const clause = `ADR-0003:S7 "Automatic failure handling never destroys an instance that has run or its data"`
	destructive := regexp.MustCompile(`(?i)\b(drop|truncate|alter)\s+(table|schema|database|index|role|user)\b|\btruncate\b`)
	scripts := map[string]string{
		"postgresKBCheckSchemaScript":  postgresKBCheckSchemaScript,
		"postgresKBWriteChunksScript":  postgresKBWriteChunksScript,
		"postgresKBRemoveSourceScript": postgresKBRemoveSourceScript,
		"postgresKBQueryScript":        postgresKBQueryScript,
	}
	for name, script := range scripts {
		assert.Falsef(t, destructive.MatchString(script), "%s: %s contains a statement that drops or alters customer data. Fix: keep the script to SELECT, INSERT and a bounded DELETE of one data source's rows.", clause, name)
	}
}
