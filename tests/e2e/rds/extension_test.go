//go:build e2e

package rds

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	extensionRole         = "e2e_ext_role"
	extensionRolePassword = "e2eR0leSecret1"

	// insufficient_privilege, the SQLSTATE PostgreSQL gives a refused CREATE EXTENSION.
	sqlStateInsufficientPrivilege = "42501"
)

// TestPgvectorExtension proves who may install pgvector on a customer instance:
// the master, which is a member of rds_superuser, and nobody else. A role with
// CREATE on the database but outside rds_superuser is refused with
// insufficient_privilege and can still install an extension the image does not
// restrict.
func TestPgvectorExtension(t *testing.T) {
	f := requireRDSFixture(t)
	t.Parallel()
	reserveDBVMs(t, dbClass)

	suffix := time.Now().Unix()
	id := fmt.Sprintf("%s-ext-%d", dbInstancePfx, suffix)

	harness.Phase(t, "Creating DB instance %q", id)
	createDBInstance(t, f, id)

	client := rdsClient(t, f)
	instance := waitForAvailable(t, f, id)
	eni := harness.DBEndpointENI(t, f.AWS, id)
	privateIP := aws.StringValue(eni.PrivateIpAddress)
	require.NotEmpty(t, privateIP, "the endpoint ENI must carry a private address")

	master := harness.PSQLConn{
		Host: privateIP, Port: aws.Int64Value(instance.Endpoint.Port),
		User: dbMasterUser, Password: dbMasterPassword, DBName: dbName,
	}
	role := master
	role.User = extensionRole
	role.Password = extensionRolePassword

	t.Run("TheMasterInstallsVector", func(t *testing.T) {
		harness.PSQL(t, client, master, "CREATE EXTENSION vector;")
		out := harness.PSQL(t, client, master, "SELECT extname FROM pg_extension WHERE extname = 'vector';")
		assert.Equal(t, "vector", strings.TrimSpace(out),
			"the master must be able to install pgvector in its own database")
	})

	t.Run("ARoleOutsideRDSSuperuserIsRefusedVector", func(t *testing.T) {
		harness.PSQL(t, client, master, fmt.Sprintf(
			"CREATE ROLE %s LOGIN PASSWORD '%s'; GRANT CREATE ON DATABASE %s TO %s;",
			extensionRole, extensionRolePassword, dbName, extensionRole))
		out := harness.PSQL(t, client, master, fmt.Sprintf(
			"SELECT pg_has_role('%s', 'rds_superuser', 'MEMBER');", extensionRole))
		require.Equal(t, "f", strings.TrimSpace(out), "the test role must be outside rds_superuser")

		// The master already installed vector, so drop it to prove the refusal is
		// the guard and not an "already exists" error.
		harness.PSQL(t, client, master, "DROP EXTENSION vector;")
		assertCreateExtensionRefused(t, client, role, "CREATE EXTENSION vector;")
	})

	// Runs only when the image ships an extension that requires vector, since
	// CASCADE then creates vector as a dependency of the one named.
	t.Run("ARoleOutsideRDSSuperuserIsRefusedVectorThroughCascade", func(t *testing.T) {
		out := harness.PSQL(t, client, master,
			"SELECT name FROM pg_available_extension_versions WHERE 'vector' = ANY (requires) ORDER BY name LIMIT 1;")
		dependent := strings.TrimSpace(out)
		if dependent == "" {
			t.Skip("no extension in the image requires vector; CASCADE has no dependent path to test")
		}
		assertCreateExtensionRefused(t, client, role, fmt.Sprintf("CREATE EXTENSION %s CASCADE;", dependent))
	})

	t.Run("ARoleOutsideRDSSuperuserStillInstallsPgcrypto", func(t *testing.T) {
		harness.PSQL(t, client, role, "CREATE EXTENSION pgcrypto;")
		out := harness.PSQL(t, client, master, "SELECT extname FROM pg_extension WHERE extname = 'pgcrypto';")
		assert.Equal(t, "pgcrypto", strings.TrimSpace(out),
			"the guard must refuse only the extensions the image restricts")
	})
}

// assertCreateExtensionRefused runs the statement in a block that turns the
// engine's error into one whose message carries its SQLSTATE, because psql's
// default output does not print it.
func assertCreateExtensionRefused(t *testing.T, tgt harness.SSHTarget, conn harness.PSQLConn, statement string) {
	t.Helper()
	sql := fmt.Sprintf(`DO $$ BEGIN %s EXCEPTION WHEN OTHERS THEN RAISE EXCEPTION 'sqlstate=%%', SQLSTATE; END $$;`,
		strings.TrimSuffix(statement, ";")+";")
	out, err := harness.TryPSQL(tgt, conn, sql)
	require.Error(t, err, "%q must be refused for %s: %s", statement, conn.User, out)
	assert.Contains(t, out, "sqlstate="+sqlStateInsufficientPrivilege,
		"%q must fail with insufficient_privilege, not for some other reason", statement)
}
