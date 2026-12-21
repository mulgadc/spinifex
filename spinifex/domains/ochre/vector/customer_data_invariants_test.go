package vector

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const customerDataClause = `ADR-0003:S7 "Automatic failure handling never destroys an instance that has run or its data"`

// Shared-appliance files are excluded until they are removed.
var applianceFiles = map[string]bool{
	"rds_launcher.go": true, "appliance.go": true, "backup.go": true, "pgx_backend.go": true, "hostport.go": true,
}

// customerStorePath is every non-test source file of the vector and awsapi
// packages, plus the two daemon files that wire the store.
func customerStorePath(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, dir := range []string{".", "../awsapi"} {
		found, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		for _, f := range found {
			if !strings.HasSuffix(f, "_test.go") && !applianceFiles[filepath.Base(f)] {
				files = append(files, f)
			}
		}
	}
	return append(files, "../../../runtime/daemon/ochre_deps.go", "../../../runtime/daemon/ochre_role_store.go")
}

var destructiveSQL = regexp.MustCompile(`(?im)(^|;)\s*(drop|truncate)\s+(table|schema|database|index)\b`)

// TestS7_NoKnowledgeBasePathDeletesACustomerInstanceOrDropsATable scans the
// customer-store path for any call, name or SQL text that deletes an instance
// or drops customer data.
//
// Verifies: ADR-0003:S7
func TestS7_NoKnowledgeBasePathDeletesACustomerInstanceOrDropsATable(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	for _, rel := range customerStorePath(t) {
		path := filepath.Clean(rel)
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		require.NoError(t, err, path)
		ast.Inspect(file, func(n ast.Node) bool {
			var text string
			switch v := n.(type) {
			case *ast.Ident:
				text = v.Name
			case *ast.BasicLit:
				if v.Kind == token.STRING {
					text, _ = strconv.Unquote(v.Value)
				}
			default:
				return true
			}
			if strings.Contains(text, "DeleteDBInstance") || destructiveSQL.MatchString(text) {
				assert.Failf(t, "customer data destroyed", "%s: %s: %q deletes an instance or drops a table.\n%s\nFix: remove it; a knowledge base path may only remove its own rows.", customerDataClause, fset.Position(n.Pos()), text, customerDataClause)
			}
			return true
		})
	}
}

// TestS7_DroppingAnIndexNeverReachesTheCustomersAgent proves a knowledge
// base's index teardown sends nothing to the customer's instance.
//
// Verifies: ADR-0003:S7
func TestS7_DroppingAnIndexNeverReachesTheCustomersAgent(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())

	require.NoError(t, backend.DropIndex(context.Background(), agentAccount, agentIndex))
	assert.Zero(t, agent.calls(), "%s: DropIndex sent a request to the customer's agent", customerDataClause)
}
