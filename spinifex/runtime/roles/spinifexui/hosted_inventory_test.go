package spinifexui

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// consoleImport matches one import of an AWS SDK client package.
var consoleImport = regexp.MustCompile(`import\s*(?:type\s*)?\{([^}]*)\}\s*from\s*"@aws-sdk/client-([a-z0-9-]+)"`)

// consoleOperations returns the SDK operations the console source sends, per
// client package, from its Command and paginator imports.
func consoleOperations(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	err := filepath.WalkDir("frontend/src", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(path, ".test.") ||
			(!strings.HasSuffix(path, ".ts") && !strings.HasSuffix(path, ".tsx")) {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range consoleImport.FindAllStringSubmatch(string(src), -1) {
			for spec := range strings.SplitSeq(m[1], ",") {
				name, _, _ := strings.Cut(strings.TrimSpace(spec), " as ")
				name = strings.TrimSpace(name)
				op := ""
				switch {
				case strings.HasPrefix(name, "type "):
				case strings.HasSuffix(name, "Command"):
					op = strings.TrimSuffix(name, "Command")
				case strings.HasPrefix(name, "paginate"):
					op = strings.TrimPrefix(name, "paginate")
				}
				if op != "" {
					if out[m[2]] == nil {
						out[m[2]] = map[string]bool{}
					}
					out[m[2]][op] = true
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

// Every operation the console sends through a gateway client is in the hosted
// table under its signing service, so no console page is refused by omission.
func TestHostedTable_CoversTheConsoleOperations(t *testing.T) {
	table, err := newHostedTable()
	require.NoError(t, err)
	served := map[string]map[string]bool{}
	maps.Copy(served, table.query)
	for _, op := range table.target {
		if served[op.Service] == nil {
			served[op.Service] = map[string]bool{}
		}
		served[op.Service][op.Action] = true
	}
	for _, op := range table.ops {
		if served[op.Service] == nil {
			served[op.Service] = map[string]bool{}
		}
		served[op.Service][op.Action] = true
	}
	services := map[string]string{
		"acm": "acm", "ec2": "ec2", "ecr": "ecr", "ecs": "ecs", "eks": "eks",
		"elastic-load-balancing-v2": "elasticloadbalancing", "iam": "iam", "rds": "rds",
		"route-53": "route53", "sts": "sts",
	}
	// Bedrock is outside the hosted console; S3 has its own operation list.
	// GetSessionToken is for IAM users only, as in AWS. The IAM reads and
	// deletes below are withheld while their handlers scan every user, role,
	// group, policy attachment or instance profile in the account.
	withheld := map[string]bool{"sts GetSessionToken": true}
	for _, op := range []string{
		"ListUsers", "ListRoles", "ListGroups", "ListPolicies", "GetGroup", "DeleteGroup", "GetPolicy",
		"DeletePolicy", "ListInstanceProfiles", "ListInstanceProfilesForRole", "DeleteRole",
	} {
		withheld["iam "+op] = true
	}
	skip := map[string]bool{
		"bedrock": true, "bedrock-agent": true, "bedrock-agent-runtime": true, "bedrock-runtime": true, "s3": true,
	}
	used := consoleOperations(t)
	require.NotEmpty(t, used["ecs"], "the console source is readable")
	for pkg, ops := range used {
		if skip[pkg] {
			continue
		}
		service, ok := services[pkg]
		if !assert.True(t, ok, "client package %s has a signing service", pkg) {
			continue
		}
		for op := range ops {
			if withheld[service+" "+op] {
				assert.False(t, served[service][op], "%s %s is withheld from the hosted table", service, op)
				continue
			}
			assert.True(t, served[service][op], "%s %s is in the hosted table", service, op)
		}
	}
}
