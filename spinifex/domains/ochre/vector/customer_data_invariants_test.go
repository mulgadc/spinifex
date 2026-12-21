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

// customerStorePath lists the code that serves a knowledge base from the
// customer's own table and instance. The shared-appliance files are not here.
var customerStorePath = []string{
	"agent_backend.go", "authorizer.go", "data_source_removal.go", "deletion.go",
	"ingest.go", "kbstore.go", "service.go",
	"../awsapi/bedrockagent.go",
	"../../../runtime/daemon/ochre_deps.go", "../../../runtime/daemon/ochre_role_store.go",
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
	for _, rel := range customerStorePath {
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
