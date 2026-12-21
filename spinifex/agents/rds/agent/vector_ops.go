package agent

import (
	"fmt"
	"strconv"
	"context"
	"strings"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
)

// The vector-lane operations an engine can serve. An engine that does not
// implement it leaves the lane's registry empty, and a vector command to it is
// answered as unsupported.
type vectorOps interface {
	CheckKnowledgeBaseSchema(ctx context.Context, req rdsinstance.KnowledgeBaseSchemaRequest) error
}

func newVectorRegistry(e any) commandRegistry {
	registry := commandRegistry{}
	if ops, ok := e.(vectorOps); ok {
		registry[rdsinstance.CommandKBCheckSchema] = func(ctx context.Context, cmd rdsinstance.Command) (string, error) {
			req, err := rdsinstance.KnowledgeBaseSchemaRequestFrom(commandParams(cmd))
			if err != nil {
				return "", err
			}
			return "", ops.CheckKnowledgeBaseSchema(ctx, req)
		}
	}
	return registry
}

// Why the agent refuses a role before it switches to it. The bootstrap superuser
// is the identity the agent connects as, so naming it would hand the customer's
// IAM role the whole engine.
func (e *postgresEngine) refuseReservedRole(role string) error {
	if strings.EqualFold(role, e.osUser) {
		return &rdsinstance.KnowledgeBaseReason{Code: rdsinstance.KBReasonRoleRefused, Detail: "the role is the engine's bootstrap role"}
	}
	if err := e.meta.ValidateUsernameNotReserved(role); err != nil {
		return &rdsinstance.KnowledgeBaseReason{Code: rdsinstance.KBReasonRoleRefused, Detail: "the role name is reserved by the engine"}
	}
	return nil
}

// Every value reaches psql through the environment and is quoted by psql as an
// identifier (:"x") or a literal (:'x'), so the script is the same text for any
// request and none of the request is SQL. The role switch happens only when the
// role passes the catalog checks, as the connection's superuser.
const postgresKBCheckSchemaScript = `\getenv role KB_ROLE
\getenv schema KB_SCHEMA
\getenv tbl KB_TABLE
\getenv pk KB_PRIMARY_KEY
\getenv vec KB_VECTOR_FIELD
\getenv txt KB_TEXT_FIELD
\getenv meta KB_METADATA_FIELD
\getenv dim KB_DIMENSION
SELECT CASE
  WHEN r.oid IS NULL THEN 'role-missing'
  WHEN r.rolsuper OR r.rolcreaterole OR r.rolcreatedb OR r.rolbypassrls OR r.rolreplication THEN 'role-refused: the role has a privileged attribute'
  WHEN pg_has_role(r.oid, to_regrole('rds_superuser'), 'MEMBER') THEN 'role-refused: the role is a member of rds_superuser'
  ELSE 'ok' END AS verdict
FROM (SELECT 1) AS one LEFT JOIN pg_roles AS r ON r.rolname = :'role' \gset
SELECT :'verdict' = 'ok' AS pass \gset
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
func (e *postgresEngine) CheckKnowledgeBaseSchema(ctx context.Context, req rdsinstance.KnowledgeBaseSchemaRequest) error {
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
			return &rdsinstance.KnowledgeBaseReason{Code: rdsinstance.KBReasonDatabaseMissing}
		}
		return fmt.Errorf("check the knowledge base table: %w", err)
	}
	verdict := strings.TrimSpace(out)
	if verdict == "ok" {
		return nil
	}
	code, detail, _ := strings.Cut(verdict, ": ")
	return &rdsinstance.KnowledgeBaseReason{Code: code, Detail: detail}
}
