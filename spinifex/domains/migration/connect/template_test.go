package connect_test

import (
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

const testSpinifexAccount = "000000000001"

// find walks a mapping node by keys.
func find(t *testing.T, n *yaml.Node, keys ...string) *yaml.Node {
	t.Helper()
	if n.Kind == yaml.DocumentNode {
		n = n.Content[0]
	}
	for _, k := range keys {
		require.Equal(t, yaml.MappingNode, n.Kind, "at %q", k)
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == k {
				next = n.Content[i+1]
			}
		}
		require.NotNil(t, next, "key %q missing", k)
		n = next
	}
	return n
}

func renderTestTemplate(t *testing.T) (string, *connect.CA, issuer.Subject) {
	t.Helper()
	ca := newTestCA(t)
	subject := issuer.Subject{ClusterID: ca.ClusterID, AccountID: testSpinifexAccount, ConnectionID: testConnectionID}
	body, err := connect.RenderTemplate(connect.TemplateInput{ConnectionID: testConnectionID, Subject: subject, CACertPEM: ca.CertPEM})
	require.NoError(t, err)
	return body, ca, subject
}

func TestRenderTemplate_SubjectConditions(t *testing.T) {
	body, ca, _ := renderTestTemplate(t)
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(body), &doc))

	assert.Nil(t, findOptional(&doc, "Parameters"), "the template must need no parameters")

	// Both roles trust only this connection's certificate through this anchor.
	for _, role := range []string{"DiscoveryRole", "DataRole"} {
		t.Run(role, func(t *testing.T) {
			stmt := find(t, &doc, "Resources", role, "Properties", "AssumeRolePolicyDocument", "Statement").Content[0]
			assert.Equal(t, "rolesanywhere.amazonaws.com", find(t, stmt, "Principal", "Service").Value)
			var actions []string
			for _, a := range find(t, stmt, "Action").Content {
				actions = append(actions, a.Value)
			}
			assert.ElementsMatch(t, []string{"sts:AssumeRole", "sts:TagSession", "sts:SetSourceIdentity"}, actions)

			source := find(t, stmt, "Condition", "ArnEquals", "aws:SourceArn")
			assert.Equal(t, "!GetAtt", source.Tag)
			assert.Equal(t, "TrustAnchor.TrustAnchorArn", source.Value)

			eq := find(t, stmt, "Condition", "StringEquals")
			assert.Equal(t, "spx-"+testConnectionID, find(t, eq, "aws:PrincipalTag/x509Subject/CN").Value)
			assert.Equal(t, testSpinifexAccount, find(t, eq, "aws:PrincipalTag/x509Subject/OU").Value)
			assert.Equal(t, "!!str", find(t, eq, "aws:PrincipalTag/x509Subject/OU").ShortTag(), "the account must stay a string")
			assert.Equal(t, "spinifex-migration-"+ca.ClusterID, find(t, eq, "aws:PrincipalTag/x509Subject/O").Value)
			assert.NotEmpty(t, find(t, &doc, "Resources", role, "Properties", "Description").Value, "the AWS console shows what the role is for")
		})
	}

	assert.Equal(t, connect.DiscoveryRolePrefix+testConnectionID, find(t, &doc, "Resources", "DiscoveryRole", "Properties", "RoleName").Value)
	assert.Equal(t, connect.DataRolePrefix+testConnectionID, find(t, &doc, "Resources", "DataRole", "Properties", "RoleName").Value)
	var profileRoles []string
	for _, r := range find(t, &doc, "Resources", "Profile", "Properties", "RoleArns").Content {
		profileRoles = append(profileRoles, r.Value)
	}
	assert.Equal(t, []string{"DiscoveryRole.Arn", "DataRole.Arn"}, profileRoles)
	assert.Equal(t, "CERTIFICATE_BUNDLE", find(t, &doc, "Resources", "TrustAnchor", "Properties", "Source", "SourceType").Value)
	assert.Equal(t, "900", find(t, &doc, "Resources", "Profile", "Properties", "DurationSeconds").Value)

	// The bundle is exactly the migration CA, so the trust anchor trusts nothing else.
	bundle := find(t, &doc, "Resources", "TrustAnchor", "Properties", "Source", "SourceData", "X509CertificateData").Value
	block, rest := pem.Decode([]byte(bundle))
	require.NotNil(t, block)
	assert.Empty(t, strings.TrimSpace(string(rest)))
	assert.Equal(t, ca.Cert.Raw, block.Bytes)

	outputs := find(t, &doc, "Outputs")
	assert.Len(t, outputs.Content, 2, "one output")
	assert.Contains(t, body, `"`+connect.CodePrefix+`"`)
	assert.Contains(t, body, `{"r":"${AWS::Region}","ta":"${TrustAnchor.TrustAnchorArn}","p":"${Profile.ProfileArn}","d":"${DiscoveryRole.Arn}","x":"${DataRole.Arn}"}`)
}

// The data role may read snapshots and objects, and may create and delete only
// the snapshots tagged with its own connection ID.
func TestRenderTemplate_DataRolePolicy(t *testing.T) {
	body, _, _ := renderTestTemplate(t)
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(body), &doc))
	stmts := find(t, &doc, "Resources", "DataRole", "Properties", "Policies").Content[0]
	stmts = find(t, stmts, "PolicyDocument", "Statement")

	values := func(n *yaml.Node) []string {
		if n.Kind == yaml.ScalarNode {
			return []string{n.Value}
		}
		var out []string
		for _, c := range n.Content {
			out = append(out, c.Value)
		}
		return out
	}
	bySid := map[string]*yaml.Node{}
	var allowed []string
	for _, st := range stmts.Content {
		assert.Equal(t, "Allow", find(t, st, "Effect").Value)
		bySid[find(t, st, "Sid").Value] = st
		allowed = append(allowed, values(find(t, st, "Action"))...)
	}
	assert.ElementsMatch(t, []string{
		"ebs:ListSnapshotBlocks", "ebs:GetSnapshotBlock",
		"ec2:CreateSnapshot", "ec2:CreateSnapshot", "ec2:CreateTags", "ec2:DescribeSnapshots",
		"s3:GetObject", "s3:GetObjectTagging", "s3:ListBucket", "s3:GetBucketLocation",
	}, allowed, "no write action beyond the tagged snapshots")

	cases := []struct {
		sid, resource, condKey, condValue string
	}{
		{"SnapshotFromVolume", "arn:aws:ec2:*:*:volume/*", "", ""},
		{"SnapshotTagged", "arn:aws:ec2:*::snapshot/*", "aws:RequestTag/" + connect.SnapshotTagKey, testConnectionID},
		{"TagOnCreateOnly", "arn:aws:ec2:*::snapshot/*", "ec2:CreateAction", "CreateSnapshot"},
	}
	assert.NotContains(t, bySid, "DeleteOwnSnapshots")
	assert.NotContains(t, allowed, "ec2:DeleteSnapshot", "the copy deletes nothing in AWS")
	for _, c := range cases {
		st, ok := bySid[c.sid]
		require.True(t, ok, c.sid)
		assert.Equal(t, []string{c.resource}, values(find(t, st, "Resource")), c.sid)
		if c.condKey == "" {
			assert.Nil(t, findOptional(st, "Condition"), c.sid)
			continue
		}
		assert.Equal(t, c.condValue, find(t, st, "Condition", "StringEquals", c.condKey).Value, c.sid)
	}
}

// A certificate from the issuer carries the subject that the trust policy
// requires, and chains to the CA in the bundle.
func TestRenderTemplate_MatchesIssuedCertificate(t *testing.T) {
	body, ca, _ := renderTestTemplate(t)
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	require.NoError(t, err)
	cc, err := iss.Issue(testSpinifexAccount, testConnectionID)
	require.NoError(t, err)

	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(body), &doc))
	eq := find(t, &doc, "Resources", "DiscoveryRole", "Properties", "AssumeRolePolicyDocument", "Statement").Content[0]
	eq = find(t, eq, "Condition", "StringEquals")
	assert.Equal(t, cc.Certificate.Subject.CommonName, find(t, eq, "aws:PrincipalTag/x509Subject/CN").Value)
	assert.Equal(t, cc.Certificate.Subject.OrganizationalUnit[0], find(t, eq, "aws:PrincipalTag/x509Subject/OU").Value)
	assert.Equal(t, cc.Certificate.Subject.Organization[0], find(t, eq, "aws:PrincipalTag/x509Subject/O").Value)

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	_, err = cc.Certificate.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: time.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)
}

func TestRenderTemplate_Refuses(t *testing.T) {
	ca := newTestCA(t)
	subject := issuer.Subject{ClusterID: ca.ClusterID, AccountID: testSpinifexAccount, ConnectionID: testConnectionID}

	_, err := connect.RenderTemplate(connect.TemplateInput{ConnectionID: "conn-other", Subject: subject, CACertPEM: ca.CertPEM})
	require.Error(t, err)

	_, err = connect.RenderTemplate(connect.TemplateInput{ConnectionID: testConnectionID, Subject: subject, CACertPEM: "not a pem"})
	require.Error(t, err)

	bad := subject
	bad.ConnectionID = "conn\"\nInjected: true"
	_, err = connect.RenderTemplate(connect.TemplateInput{ConnectionID: bad.ConnectionID, Subject: bad, CACertPEM: ca.CertPEM})
	require.Error(t, err)
}

func findOptional(n *yaml.Node, key string) *yaml.Node {
	if n.Kind == yaml.DocumentNode {
		n = n.Content[0]
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}
