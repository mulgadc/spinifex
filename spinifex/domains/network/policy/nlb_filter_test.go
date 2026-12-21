package policy

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
)

// Verifies: ADR-0020:S7
// The VIP drop sits above every allow that the policy package writes, and the reserved 1100 band has no writer.
func TestADR0020S7_VIPDropOutranksEveryTenantAllow(t *testing.T) {
	assert.Greater(t, ovn.NLBVIPFilterPriority, ACLPriorityTenantAllow)
	assert.Less(t, ovn.NLBVIPFilterPriority, ACLPriorityPlatformEgressBlock)

	// A 1100 allow would outrank the drop, so no code may write that band.
	root := filepath.Join("..", "..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		if filepath.Base(path) == "acl.go" && filepath.Base(filepath.Dir(path)) == "policy" {
			return nil
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "ACLPriorityAllowIntraSG", path)
		return nil
	})
	require.NoError(t, err)
}

// Verifies: ADR-0020:S7
// The set names for a rule source are the ones the security group ACLs use.
func TestADR0020S7_NLBSetNamesMatchTheSecurityGroupACLs(t *testing.T) {
	n := NLBSetNames()
	pg, set := n.SecurityGroup("sg-0123abcd")
	assert.Equal(t, "sg_0123abcd", pg)
	match, err := BuildIngressACLMatch(pg, Rule{IPProtocol: "tcp", FromPort: 80, ToPort: 80, SourceSG: "sg-0123abcd"})
	require.NoError(t, err)
	assert.Contains(t, match, "$"+set)

	pl, err := n.PrefixList("pl-63a5400a")
	require.NoError(t, err)
	match, err = BuildIngressACLMatch(pg, Rule{IPProtocol: "tcp", FromPort: 80, ToPort: 80, PrefixListID: "pl-63a5400a"})
	require.NoError(t, err)
	assert.Contains(t, match, "$"+pl)
}
