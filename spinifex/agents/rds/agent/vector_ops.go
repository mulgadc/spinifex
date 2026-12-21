package agent

import (
	"context"
	"encoding/json"
	"fmt"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"maps"
	"os"
	"strconv"
	"strings"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
)

// The vector-lane operations an engine can serve. An engine that does not
// implement it leaves the lane's registry empty, and a vector command to it is
// answered as unsupported.
type vectorOps interface {
	CheckKnowledgeBaseSchema(ctx context.Context, req rdsv1.KnowledgeBaseSchemaRequest) error
	WriteKnowledgeBaseChunks(ctx context.Context, req rdsv1.KnowledgeBaseWriteRequest) (int, error)
	RemoveKnowledgeBaseSource(ctx context.Context, req rdsv1.KnowledgeBaseRemoveRequest) (rdsv1.KnowledgeBaseRemoveResult, error)
	QueryKnowledgeBase(ctx context.Context, req rdsv1.KnowledgeBaseQueryRequest) (string, error)
}

func newVectorRegistry(e any) commandRegistry {
	registry := commandRegistry{}
	if ops, ok := e.(vectorOps); ok {
		registry[rdsv1.CommandKBCheckSchema] = func(ctx context.Context, cmd rdsinstance.Command) (string, error) {
			req, err := rdsv1.KnowledgeBaseSchemaRequestFrom(commandParams(cmd))
			if err != nil {
				return "", err
			}
			return "", ops.CheckKnowledgeBaseSchema(ctx, req)
		}
		registry[rdsv1.CommandKBWriteChunks] = func(ctx context.Context, cmd rdsinstance.Command) (string, error) {
			req, err := rdsv1.KnowledgeBaseWriteRequestFrom(commandParams(cmd))
			if err != nil {
				return "", err
			}
			written, err := ops.WriteKnowledgeBaseChunks(ctx, req)
			if err != nil {
				return "", err
			}
			return strconv.Itoa(written), nil
		}
		registry[rdsv1.CommandKBRemoveSource] = func(ctx context.Context, cmd rdsinstance.Command) (string, error) {
			req, err := rdsv1.KnowledgeBaseRemoveRequestFrom(commandParams(cmd))
			if err != nil {
				return "", err
			}
			result, err := ops.RemoveKnowledgeBaseSource(ctx, req)
			if err != nil {
				return "", err
			}
			reply, err := json.Marshal(result)
			return string(reply), err
		}
		registry[rdsv1.CommandKBQuery] = func(ctx context.Context, cmd rdsinstance.Command) (string, error) {
			req, err := rdsv1.KnowledgeBaseQueryRequestFrom(commandParams(cmd))
			if err != nil {
				return "", err
			}
			return ops.QueryKnowledgeBase(ctx, req)
		}
	}
	return registry
}

// Why the agent refuses a role before it switches to it. The bootstrap superuser
// is the identity the agent connects as, so naming it would hand the customer's
// IAM role the whole engine.
func (e *postgresEngine) refuseReservedRole(role string) error {
	if strings.EqualFold(role, e.osUser) {
		return &rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonRoleRefused, Detail: "the role is the engine's bootstrap role"}
	}
	if err := e.meta.ValidateUsernameNotReserved(role); err != nil {
		return &rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonRoleRefused, Detail: "the role name is reserved by the engine"}
	}
	return nil
}

// Every value reaches psql through the environment and is quoted by psql as an
// identifier (:"x") or a literal (:'x'), so the script is the same text for any
// request and none of the request is SQL. The role switch happens only when the
// role passes the catalog checks, as the connection's superuser.
const postgresKBRolePrelude = `\getenv role KB_ROLE
\getenv schema KB_SCHEMA
\getenv tbl KB_TABLE
\getenv pk KB_PRIMARY_KEY
\getenv vec KB_VECTOR_FIELD
\getenv txt KB_TEXT_FIELD
\getenv meta KB_METADATA_FIELD
SELECT CASE
  WHEN r.oid IS NULL THEN 'role-missing'
  WHEN r.rolsuper OR r.rolcreaterole OR r.rolcreatedb OR r.rolbypassrls OR r.rolreplication THEN 'role-refused: the role has a privileged attribute'
  WHEN pg_has_role(r.oid, to_regrole('rds_superuser'), 'MEMBER') THEN 'role-refused: the role is a member of rds_superuser'
  WHEN NOT has_database_privilege(r.oid, current_database(), 'CONNECT') THEN 'role-refused: the role cannot connect to the database'
  ELSE 'ok' END AS verdict
FROM (SELECT 1) AS one LEFT JOIN pg_roles AS r ON r.rolname = :'role' \gset
SELECT :'verdict' = 'ok' AS pass \gset
`

const postgresKBCheckSchemaScript = postgresKBRolePrelude + `\getenv dim KB_DIMENSION
\if :pass
SET default_transaction_read_only = on;
SET ROLE :"role";
WITH rel AS (
  SELECT c.oid FROM pg_class AS c JOIN pg_namespace AS n ON n.oid = c.relnamespace
  WHERE n.nspname = :'schema' AND c.relname = :'tbl' AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
    AND has_schema_privilege(n.oid, 'USAGE')
    AND (has_table_privilege(c.oid, 'SELECT') OR has_any_column_privilege(c.oid, 'SELECT'))
), cols AS (
  SELECT a.attname::text AS name, t.typname::text AS typ, format_type(a.atttypid, a.atttypmod) AS full_type
  FROM pg_attribute AS a JOIN rel ON a.attrelid = rel.oid JOIN pg_type AS t ON t.oid = a.atttypid
  WHERE a.attnum > 0 AND NOT a.attisdropped
)
SELECT CASE
  WHEN NOT EXISTS (SELECT 1 FROM rel) THEN 'table-missing'
  WHEN NOT EXISTS (SELECT 1 FROM cols WHERE name = :'pk') THEN 'column-missing: ' || :'pk'
  WHEN NOT EXISTS (SELECT 1 FROM cols WHERE name = :'vec') THEN 'column-missing: ' || :'vec'
  WHEN NOT EXISTS (SELECT 1 FROM cols WHERE name = :'txt') THEN 'column-missing: ' || :'txt'
  WHEN NOT EXISTS (SELECT 1 FROM cols WHERE name = :'meta') THEN 'column-missing: ' || :'meta'
  WHEN (SELECT typ FROM cols WHERE name = :'vec') <> 'vector' THEN 'type-mismatch: ' || :'vec'
  WHEN (SELECT full_type FROM cols WHERE name = :'vec') <> 'vector(' || :'dim' || ')' THEN 'dimension-mismatch: ' || (SELECT full_type FROM cols WHERE name = :'vec')
  WHEN (SELECT typ FROM cols WHERE name = :'meta') NOT IN ('json', 'jsonb') THEN 'type-mismatch: ' || :'meta'
  WHEN (SELECT typ FROM cols WHERE name = :'txt') NOT IN ('text', 'varchar', 'bpchar') THEN 'type-mismatch: ' || :'txt'
  ELSE 'ok' END AS verdict \gset
\endif
\echo :verdict
`

// Checks the customer's table as the execution role's database role: it must
// exist and be visible to that role, carry the mapped columns, hold a vector
// column of the embedding dimension, and keep metadata and text in suitable types.
func (e *postgresEngine) CheckKnowledgeBaseSchema(ctx context.Context, req rdsv1.KnowledgeBaseSchemaRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if err := e.refuseReservedRole(req.RoleName); err != nil {
		return err
	}
	out, err := e.run(ctx, command{
		Name: e.psql,
		Args: append(e.psqlBaseArgs(), "-f", "-"),
		Env: []string{
			"PATH=" + defaultGuestPath,
			"PGDATABASE=" + req.Database,
			"KB_ROLE=" + req.RoleName,
			"KB_SCHEMA=" + req.Schema,
			"KB_TABLE=" + req.Table,
			"KB_PRIMARY_KEY=" + req.PrimaryKeyField,
			"KB_VECTOR_FIELD=" + req.VectorField,
			"KB_TEXT_FIELD=" + req.TextField,
			"KB_METADATA_FIELD=" + req.MetadataField,
			"KB_DIMENSION=" + strconv.Itoa(req.Dimension),
		},
		Stdin: postgresKBCheckSchemaScript,
		User:  e.osUser,
	})
	if err != nil {
		if strings.Contains(err.Error(), "database") && strings.Contains(err.Error(), "does not exist") {
			return &rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonDatabaseMissing}
		}
		return fmt.Errorf("check the knowledge base table: %w", err)
	}
	verdict := strings.TrimSpace(out)
	if verdict == "ok" {
		return nil
	}
	code, detail, _ := strings.Cut(verdict, ": ")
	return &rdsv1.KnowledgeBaseReasonError{Code: code, Detail: detail}
}

// Looks for a foreign key whose delete action is CASCADE, SET NULL or SET DEFAULT
// onto the chunk table or onto any table under it (partitions and inheritance
// children). The caller locks the table first, so no key appears afterwards.
const postgresKBCascadeLookup = `WITH RECURSIVE under_chunk(oid) AS (
  SELECT to_regclass(format('%I.%I', :'schema', :'tbl'))
  UNION
  SELECT i.inhrelid FROM pg_inherits AS i JOIN under_chunk AS u ON i.inhparent = u.oid
)
SELECT EXISTS (
  SELECT 1 FROM pg_constraint AS c
  WHERE c.contype = 'f' AND c.confdeltype IN ('c', 'n', 'd')
    AND c.confrelid IN (SELECT oid FROM under_chunk)) AS cascading \gset
`

const kbCascadeRefusedVerdict = `\set verdict 'cascade-refused: another table has a foreign key onto the knowledge base table that cascades, sets null or sets default on delete'`

// The rows arrive as one JSON document in a file only the engine's OS user can
// read, because a request is too large for an environment variable. psql reads
// the file into a variable, and jsonb_populate_recordset turns it into rows of
// the customer's own table, so the values are data from the file to the column
// and the script is the same text for every request. The delete and the insert
// share one transaction, as the switched role and not read-only.
//
// A keep request carries the keys of one write in that file instead of rows. It
// deletes the object's other rows only when every one of those keys is stored,
// so a write that another write of the object has overtaken deletes nothing.
// An advisory lock on the object makes every write of it run one after the other.
const postgresKBWriteChunksScript = postgresKBRolePrelude + `\getenv dsid KB_DATA_SOURCE_ID
\getenv objkey KB_OBJECT_KEY
\getenv replace KB_REPLACE
\getenv keep KB_KEEP
SELECT :'replace' = 'true' AS rep, :'keep' = 'true' AS kp, :'replace' = 'true' OR :'keep' = 'true' AS chk \gset
\if :pass
SET ROLE :"role";
\set rows ` + "`cat \"$KB_ROWS_FILE\"`" + `
BEGIN;
SELECT pg_advisory_xact_lock(hashtextextended(:'dsid' || chr(31) || :'objkey', 0)) \gset
\set refuse f
\if :chk
LOCK TABLE :"schema".:"tbl" IN ROW EXCLUSIVE MODE;
` + postgresKBCascadeLookup + `\if :cascading
\if :kp
SELECT EXISTS (
  SELECT 1 FROM :"schema".:"tbl"
  WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
    AND (:"meta"::jsonb ->> '` + rdsv1.KBMetadataSourceKey + `') = :'objkey'
    AND :"pk"::text NOT IN (SELECT jsonb_array_elements_text(:'rows'::jsonb))) AS refuse \gset
\else
SELECT EXISTS (
  SELECT 1 FROM :"schema".:"tbl"
  WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
    AND (:"meta"::jsonb ->> '` + rdsv1.KBMetadataSourceKey + `') = :'objkey') AS refuse \gset
\endif
\endif
\endif
\if :refuse
` + kbCascadeRefusedVerdict + `
\else
\if :kp
SELECT count(*) = jsonb_array_length(:'rows'::jsonb) AS complete
  FROM :"schema".:"tbl"
  WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
    AND (:"meta"::jsonb ->> '` + rdsv1.KBMetadataSourceKey + `') = :'objkey'
    AND :"pk"::text IN (SELECT jsonb_array_elements_text(:'rows'::jsonb)) \gset
\if :complete
WITH gone AS (
  DELETE FROM :"schema".:"tbl"
    WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
      AND (:"meta"::jsonb ->> '` + rdsv1.KBMetadataSourceKey + `') = :'objkey'
      AND :"pk"::text NOT IN (SELECT jsonb_array_elements_text(:'rows'::jsonb))
  RETURNING 1
)
SELECT 'ok: 0' AS verdict \gset
\else
\set verdict 'write-superseded: a key of this write is no longer stored for the object'
\endif
\else
\if :rep
DELETE FROM :"schema".:"tbl"
  WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
    AND (:"meta"::jsonb ->> '` + rdsv1.KBMetadataSourceKey + `') = :'objkey';
\endif
WITH ins AS (
  INSERT INTO :"schema".:"tbl" (:"pk", :"vec", :"txt", :"meta")
  SELECT r.:"pk", r.:"vec", r.:"txt", r.:"meta"
  FROM jsonb_populate_recordset(CAST(NULL AS :"schema".:"tbl"), :'rows'::jsonb) AS r
  RETURNING 1
)
SELECT 'ok: ' || count(*) AS verdict FROM ins \gset
\endif
\endif
COMMIT;
\endif
\echo :verdict
`

// Stores req's rows in the customer's table as the execution role's database
// role and returns how many were stored. With Replace, the rows of the same data
// source and object are removed first, in the same transaction.
func (e *postgresEngine) WriteKnowledgeBaseChunks(ctx context.Context, req rdsv1.KnowledgeBaseWriteRequest) (int, error) {
	if err := req.Validate(); err != nil {
		return 0, err
	}
	if err := e.refuseReservedRole(req.RoleName); err != nil {
		return 0, err
	}
	document, err := knowledgeBaseRowsDocument(req)
	if err != nil {
		return 0, err
	}
	path, err := e.stageFile(document)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(path) }()

	out, err := e.run(ctx, command{
		Name: e.psql,
		Args: append(e.psqlBaseArgs(), "-f", "-"),
		Env: []string{
			"PATH=" + defaultGuestPath,
			"PGDATABASE=" + req.Database,
			"KB_ROLE=" + req.RoleName,
			"KB_SCHEMA=" + req.Schema,
			"KB_TABLE=" + req.Table,
			"KB_PRIMARY_KEY=" + req.PrimaryKeyField,
			"KB_VECTOR_FIELD=" + req.VectorField,
			"KB_TEXT_FIELD=" + req.TextField,
			"KB_METADATA_FIELD=" + req.MetadataField,
			"KB_DATA_SOURCE_ID=" + req.DataSourceID,
			"KB_OBJECT_KEY=" + req.ObjectKey,
			"KB_REPLACE=" + strconv.FormatBool(req.Replace),
			"KB_KEEP=" + strconv.FormatBool(len(req.KeepKeys) > 0),
			"KB_ROWS_FILE=" + path,
		},
		Stdin: postgresKBWriteChunksScript,
		User:  e.osUser,
	})
	if err != nil {
		if strings.Contains(err.Error(), "database") && strings.Contains(err.Error(), "does not exist") {
			return 0, &rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonDatabaseMissing}
		}
		return 0, fmt.Errorf("write the knowledge base chunks: %w", err)
	}
	verdict := strings.TrimSpace(out)
	if count, ok := strings.CutPrefix(verdict, "ok: "); ok {
		written, err := strconv.Atoi(count)
		if err != nil {
			return 0, fmt.Errorf("write the knowledge base chunks: unreadable row count %q", count)
		}
		return written, nil
	}
	code, detail, _ := strings.Cut(verdict, ": ")
	return 0, &rdsv1.KnowledgeBaseReasonError{Code: code, Detail: detail}
}

// pgvector's text form of a vector.
func knowledgeBaseVectorText(vector []float32) string {
	components := make([]string, len(vector))
	for i, v := range vector {
		components[i] = strconv.FormatFloat(float64(v), 'g', -1, 32)
	}
	return "[" + strings.Join(components, ",") + "]"
}

// One JSON object per row, keyed by the customer's column names, so the engine
// maps each value onto its column by name. The vector goes as pgvector's text
// form. The two keys that identify the data source and object are set last, so a
// caller's own metadata cannot name another source.
func knowledgeBaseRowsDocument(req rdsv1.KnowledgeBaseWriteRequest) ([]byte, error) {
	if len(req.KeepKeys) > 0 {
		return json.Marshal(req.KeepKeys)
	}
	rows := make([]map[string]any, 0, len(req.Rows))
	for _, row := range req.Rows {
		metadata := make(map[string]any, len(row.Metadata)+2)
		maps.Copy(metadata, row.Metadata)
		metadata[rdsv1.KBMetadataDataSourceID] = req.DataSourceID
		metadata[rdsv1.KBMetadataSourceKey] = req.ObjectKey

		rows = append(rows, map[string]any{
			req.PrimaryKeyField: row.PK,
			req.TextField:       row.Text,
			req.VectorField:     knowledgeBaseVectorText(row.Vector),
			req.MetadataField:   metadata,
		})
	}
	return json.Marshal(rows)
}

// Owner-only and owned by the engine's OS user, which is who psql runs as. The
// caller removes it as soon as psql has returned.
func (e *postgresEngine) stageFile(document []byte) (string, error) {
	file, err := os.CreateTemp("", "rds-kb-*.json")
	if err != nil {
		return "", fmt.Errorf("stage the knowledge base input: %w", err)
	}
	path := file.Name()
	cleanup := func(cause error) (string, error) {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("stage the knowledge base input: %w", cause)
	}
	if err := file.Chmod(0o600); err != nil {
		return cleanup(err)
	}
	credential, err := lookupCredential(e.osUser)
	if err != nil {
		return cleanup(err)
	}
	if err := file.Chown(int(credential.Uid), int(credential.Gid)); err != nil {
		return cleanup(err)
	}
	if _, err := file.Write(document); err != nil {
		return cleanup(err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("stage the knowledge base input: %w", err)
	}
	return path, nil
}

// One bounded DELETE as the switched role. The batch is chosen by primary key
// inside the data source, and the outer delete repeats the data source test, so
// no other source's row can match. The script has no DROP or TRUNCATE path.
//
// A foreign key onto the chunk table whose delete action is CASCADE, SET NULL or
// SET DEFAULT would change rows outside the source, so the script looks for one
// in the same transaction and deletes nothing when it finds one.
const postgresKBRemoveSourceScript = postgresKBRolePrelude + `\getenv dsid KB_DATA_SOURCE_ID
\getenv lim KB_BATCH_LIMIT
\if :pass
SET ROLE :"role";
BEGIN;
LOCK TABLE :"schema".:"tbl" IN ROW EXCLUSIVE MODE;
` + postgresKBCascadeLookup + `\if :cascading
` + kbCascadeRefusedVerdict + `
\else
WITH gone AS (
  DELETE FROM :"schema".:"tbl"
  WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
    AND :"pk" IN (
      SELECT :"pk" FROM :"schema".:"tbl"
      WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid'
      LIMIT CAST(:'lim' AS integer))
  RETURNING 1
)
SELECT count(*) AS removed FROM gone \gset
SELECT 'ok: ' || :'removed' || ' ' || CAST(EXISTS (
  SELECT 1 FROM :"schema".:"tbl"
  WHERE (:"meta"::jsonb ->> '` + rdsv1.KBMetadataDataSourceID + `') = :'dsid') AS text) AS verdict \gset
\endif
COMMIT;
\endif
\echo :verdict
`

// Deletes at most the request's batch limit of the data source's rows as the
// execution role's database role, and says whether rows of that source remain.
func (e *postgresEngine) RemoveKnowledgeBaseSource(ctx context.Context, req rdsv1.KnowledgeBaseRemoveRequest) (rdsv1.KnowledgeBaseRemoveResult, error) {
	if err := req.Validate(); err != nil {
		return rdsv1.KnowledgeBaseRemoveResult{}, err
	}
	if err := e.refuseReservedRole(req.RoleName); err != nil {
		return rdsv1.KnowledgeBaseRemoveResult{}, err
	}
	out, err := e.run(ctx, command{
		Name: e.psql,
		Args: append(e.psqlBaseArgs(), "-f", "-"),
		Env: []string{
			"PATH=" + defaultGuestPath,
			"PGDATABASE=" + req.Database,
			"KB_ROLE=" + req.RoleName,
			"KB_SCHEMA=" + req.Schema,
			"KB_TABLE=" + req.Table,
			"KB_PRIMARY_KEY=" + req.PrimaryKeyField,
			"KB_VECTOR_FIELD=" + req.VectorField,
			"KB_TEXT_FIELD=" + req.TextField,
			"KB_METADATA_FIELD=" + req.MetadataField,
			"KB_DATA_SOURCE_ID=" + req.DataSourceID,
			"KB_BATCH_LIMIT=" + strconv.Itoa(req.EffectiveBatchLimit()),
		},
		Stdin: postgresKBRemoveSourceScript,
		User:  e.osUser,
	})
	if err != nil {
		if strings.Contains(err.Error(), "database") && strings.Contains(err.Error(), "does not exist") {
			return rdsv1.KnowledgeBaseRemoveResult{}, &rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonDatabaseMissing}
		}
		return rdsv1.KnowledgeBaseRemoveResult{}, fmt.Errorf("remove the knowledge base source: %w", err)
	}
	verdict := strings.TrimSpace(out)
	if fields, ok := strings.CutPrefix(verdict, "ok: "); ok {
		count, more, _ := strings.Cut(fields, " ")
		removed, convErr := strconv.Atoi(count)
		if convErr != nil || (more != "true" && more != "false") {
			return rdsv1.KnowledgeBaseRemoveResult{}, fmt.Errorf("remove the knowledge base source: unreadable result %q", fields)
		}
		return rdsv1.KnowledgeBaseRemoveResult{Removed: removed, More: more == "true"}, nil
	}
	code, detail, _ := strings.Cut(verdict, ": ")
	return rdsv1.KnowledgeBaseRemoveResult{}, &rdsv1.KnowledgeBaseReasonError{Code: code, Detail: detail}
}

// A read-only search as the switched role, nearest first. The query vector is
// staged in a file for the same reason as the written rows. The result is one
// JSON array built by the engine, so no value is spliced into text here.
const postgresKBQueryScript = postgresKBRolePrelude + `\getenv lim KB_RESULTS
\getenv jp KB_FILTER
SELECT :'jp' <> '' AS filtered \gset
\if :pass
SET ROLE :"role";
\set qvec ` + "`cat \"$KB_QUERY_FILE\"`" + `
BEGIN READ ONLY;
\if :filtered
SET LOCAL hnsw.iterative_scan = 'relaxed_order';
\endif
WITH hits AS (
  SELECT :"txt" AS chunk, CAST(:"meta" AS jsonb) AS metadata,
         1 - (:"vec" <=> CAST(:'qvec' AS vector)) AS score
  FROM :"schema".:"tbl"
  WHERE CASE WHEN :'jp' = '' THEN true ELSE CAST(:"meta" AS jsonb) @@ CAST(NULLIF(:'jp', '') AS jsonpath) END
  ORDER BY :"vec" <=> CAST(:'qvec' AS vector)
  LIMIT CAST(:'lim' AS integer)
)
SELECT 'ok: ' || CAST(coalesce(jsonb_agg(jsonb_build_object(
    'chunk', chunk, 'metadata', metadata,
    'sourceKey', metadata ->> '` + rdsv1.KBMetadataSourceKey + `', 'score', score) ORDER BY score DESC), '[]'::jsonb) AS text) AS verdict FROM hits \gset
COMMIT;
\endif
\echo :verdict
`

// The reply travels as a JSON string inside the command reply, so quotes and
// markup grow it. A NATS payload is capped at 1 MiB; 64 KiB is left for the envelope.
const maxEncodedQueryReplyBytes = 1<<20 - 64<<10

// Returns the matching rows as a JSON array, or fails with reply-too-large when
// the array would not fit one reply.
func (e *postgresEngine) QueryKnowledgeBase(ctx context.Context, req rdsv1.KnowledgeBaseQueryRequest) (string, error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	if err := e.refuseReservedRole(req.RoleName); err != nil {
		return "", err
	}
	predicate, err := compileKBFilter(req.Filter)
	if err != nil {
		return "", err
	}
	path, err := e.stageFile([]byte(knowledgeBaseVectorText(req.Vector)))
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(path) }()

	out, err := e.run(ctx, command{
		Name: e.psql,
		Args: append(e.psqlBaseArgs(), "-f", "-"),
		Env: []string{
			"PATH=" + defaultGuestPath,
			"PGDATABASE=" + req.Database,
			"KB_ROLE=" + req.RoleName,
			"KB_SCHEMA=" + req.Schema,
			"KB_TABLE=" + req.Table,
			"KB_PRIMARY_KEY=" + req.PrimaryKeyField,
			"KB_VECTOR_FIELD=" + req.VectorField,
			"KB_TEXT_FIELD=" + req.TextField,
			"KB_METADATA_FIELD=" + req.MetadataField,
			"KB_RESULTS=" + strconv.Itoa(req.NumberOfResults),
			"KB_FILTER=" + predicate,
			"KB_QUERY_FILE=" + path,
		},
		Stdin: postgresKBQueryScript,
		User:  e.osUser,
	})
	if err != nil {
		if strings.Contains(err.Error(), "database") && strings.Contains(err.Error(), "does not exist") {
			return "", &rdsv1.KnowledgeBaseReasonError{Code: rdsv1.KBReasonDatabaseMissing}
		}
		return "", fmt.Errorf("query the knowledge base: %w", err)
	}
	verdict := strings.TrimSpace(out)
	if body, ok := strings.CutPrefix(verdict, "ok: "); ok {
		if len(body) > rdsinstance.MaxVectorRequestBytes {
			return "", &rdsv1.KnowledgeBaseReasonError{
				Code:   rdsv1.KBReasonReplyTooLarge,
				Detail: fmt.Sprintf("%d bytes, limit %d", len(body), rdsinstance.MaxVectorRequestBytes),
			}
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return "", fmt.Errorf("encode the knowledge base reply: %w", err)
		}
		if len(encoded) > maxEncodedQueryReplyBytes {
			return "", &rdsv1.KnowledgeBaseReasonError{
				Code:   rdsv1.KBReasonReplyTooLarge,
				Detail: fmt.Sprintf("%d bytes encoded, limit %d", len(encoded), maxEncodedQueryReplyBytes),
			}
		}
		return body, nil
	}
	code, detail, _ := strings.Cut(verdict, ": ")
	return "", &rdsv1.KnowledgeBaseReasonError{Code: code, Detail: detail}
}
