package connect_test

import (
	"crypto/x509"
	"encoding/base64"
	"net/url"
	"strconv"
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

func testParameters(t *testing.T) ([]connect.Parameter, *connect.CA, issuer.Subject) {
	t.Helper()
	ca := newTestCA(t)
	subject := issuer.Subject{ClusterID: ca.ClusterID, AccountID: testSpinifexAccount, ConnectionID: testConnectionID}
	params, err := connect.Parameters(connect.ParameterInput{ConnectionID: testConnectionID, Subject: subject, CACertPEM: ca.CertPEM})
	require.NoError(t, err)
	return params, ca, subject
}

func paramValue(params []connect.Parameter, name string) string {
	for _, p := range params {
		if p.Name == name {
			return p.Value
		}
	}
	return ""
}

func parsedTemplate(t *testing.T) yaml.Node {
	t.Helper()
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(connect.TemplateBody()), &doc))
	return doc
}

func TestTemplate_DeclaresParameters(t *testing.T) {
	t.Parallel()
	doc := parsedTemplate(t)
	declared := find(t, &doc, "Parameters")
	var names []string
	for i := 0; i+1 < len(declared.Content); i += 2 {
		names = append(names, declared.Content[i].Value)
	}
	assert.ElementsMatch(t, []string{connect.ParamConnectionID, connect.ParamCABody, connect.ParamCommonName, connect.ParamUnit, connect.ParamOrganization}, names)

	// The values of a real connection pass every constraint of the template.
	params, _, _ := testParameters(t)
	require.Len(t, params, len(names))
	for _, p := range params {
		decl := find(t, declared, p.Name)
		assert.Equal(t, "String", find(t, decl, "Type").Value)
		assert.Nil(t, findOptional(decl, "Default"), "a parameter must never default to a value")
		pattern := find(t, decl, "AllowedPattern").Value
		assert.Regexp(t, pattern, p.Value, p.Name)
		if limit := findOptional(decl, "MaxLength"); limit != nil {
			n, err := strconv.Atoi(limit.Value)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(p.Value), n, p.Name)
		}
	}
}

// Nothing per connection is written into the template body.
func TestTemplate_IsGeneric(t *testing.T) {
	t.Parallel()
	params, ca, _ := testParameters(t)
	body := connect.TemplateBody()
	assert.NotContains(t, body, testConnectionID)
	assert.NotContains(t, body, ca.ClusterID)
	assert.NotContains(t, body, paramValue(params, connect.ParamCABody))
}

func TestTemplate_SubjectConditions(t *testing.T) {
	t.Parallel()
	doc := parsedTemplate(t)

	// Both roles trust only this connection's certificate through this anchor.
	for _, role := range []string{"DiscoveryRole", "DataRole"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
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
			for tag, param := range map[string]string{"CN": connect.ParamCommonName, "OU": connect.ParamUnit, "O": connect.ParamOrganization} {
				n := find(t, eq, "aws:PrincipalTag/x509Subject/"+tag)
				assert.Equal(t, "!Ref", n.Tag, tag)
				assert.Equal(t, param, n.Value, tag)
			}
			assert.NotEmpty(t, find(t, &doc, "Resources", role, "Properties", "Description").Value, "the AWS console shows what the role is for")
		})
	}

	roleName := func(role string) string {
		return find(t, &doc, "Resources", role, "Properties", "RoleName").Value
	}
	assert.Equal(t, connect.DiscoveryRolePrefix+"${ConnectionId}", roleName("DiscoveryRole"))
	assert.Equal(t, connect.DataRolePrefix+"${ConnectionId}", roleName("DataRole"))
	var profileRoles []string
	for _, r := range find(t, &doc, "Resources", "Profile", "Properties", "RoleArns").Content {
		profileRoles = append(profileRoles, r.Value)
	}
	assert.Equal(t, []string{"DiscoveryRole.Arn", "DataRole.Arn"}, profileRoles)
	assert.Equal(t, "CERTIFICATE_BUNDLE", find(t, &doc, "Resources", "TrustAnchor", "Properties", "Source", "SourceType").Value)
	assert.Equal(t, strconv.Itoa(issuer.SessionDurationSeconds), find(t, &doc, "Resources", "Profile", "Properties", "DurationSeconds").Value)

	// The bundle is the migration CA parameter, so the trust anchor trusts nothing else.
	bundle := find(t, &doc, "Resources", "TrustAnchor", "Properties", "Source", "SourceData", "X509CertificateData")
	assert.Equal(t, "!Sub", bundle.Tag)
	assert.Contains(t, bundle.Value, "${"+connect.ParamCABody+"}")
	assert.Len(t, strings.Split(strings.TrimSpace(bundle.Value), "\n"), 3, "a header, the body and a footer")

	outputs := find(t, &doc, "Outputs")
	assert.Len(t, outputs.Content, 2, "one output")
	body := connect.TemplateBody()
	assert.Contains(t, body, `"`+connect.CodePrefix+`"`)
	assert.Contains(t, body, `{"r":"${AWS::Region}","ta":"${TrustAnchor.TrustAnchorArn}","p":"${Profile.ProfileArn}","d":"${DiscoveryRole.Arn}","x":"${DataRole.Arn}"}`)
}

// The data role may read snapshots and objects, and may create and delete only
// the snapshots tagged with its own connection ID.
func TestRenderTemplate_DataRolePolicy(t *testing.T) {
	t.Parallel()
	doc := parsedTemplate(t)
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
		{"SnapshotTagged", "arn:aws:ec2:*::snapshot/*", "aws:RequestTag/" + connect.SnapshotTagKey, "ConnectionId"},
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
		got := find(t, st, "Condition", "StringEquals", c.condKey)
		assert.Equal(t, c.condValue, got.Value, c.sid)
		if c.sid == "SnapshotTagged" {
			assert.Equal(t, "!Ref", got.Tag, "the tag value is the connection ID parameter")
		}
	}
}

// A certificate from the issuer carries the subject in the parameters, and
// chains to the CA that the parameters hold.
func TestParameters_MatchIssuedCertificate(t *testing.T) {
	t.Parallel()
	params, ca, _ := testParameters(t)
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	require.NoError(t, err)
	cc, err := iss.Issue(testSpinifexAccount, testConnectionID)
	require.NoError(t, err)

	assert.Equal(t, testConnectionID, paramValue(params, connect.ParamConnectionID))
	assert.Equal(t, cc.Certificate.Subject.CommonName, paramValue(params, connect.ParamCommonName))
	assert.Equal(t, cc.Certificate.Subject.OrganizationalUnit[0], paramValue(params, connect.ParamUnit))
	assert.Equal(t, cc.Certificate.Subject.Organization[0], paramValue(params, connect.ParamOrganization))

	raw, err := base64.StdEncoding.DecodeString(paramValue(params, connect.ParamCABody))
	require.NoError(t, err)
	assert.Equal(t, ca.Cert.Raw, raw)
	assert.NotContains(t, paramValue(params, connect.ParamCABody), "\n")

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	_, err = cc.Certificate.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: time.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)
}

func TestParameters_Refuses(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	subject := issuer.Subject{ClusterID: ca.ClusterID, AccountID: testSpinifexAccount, ConnectionID: testConnectionID}

	_, err := connect.Parameters(connect.ParameterInput{ConnectionID: "conn-other", Subject: subject, CACertPEM: ca.CertPEM})
	require.Error(t, err)

	_, err = connect.Parameters(connect.ParameterInput{ConnectionID: testConnectionID, Subject: subject, CACertPEM: "not a pem"})
	require.Error(t, err)

	bad := subject
	bad.ConnectionID = "conn\"\nInjected: true"
	_, err = connect.Parameters(connect.ParameterInput{ConnectionID: bad.ConnectionID, Subject: bad, CACertPEM: ca.CertPEM})
	require.Error(t, err)
}

const testTemplateURL = "https://spinifex-templates.s3.ap-southeast-2.amazonaws.com/connect/spinifex-migration-connection.yaml"

func TestQuickCreateURL(t *testing.T) {
	t.Parallel()
	params, _, _ := testParameters(t)
	got, err := connect.QuickCreateURL(testTemplateURL, "eu-west-1", testConnectionID, params)
	require.NoError(t, err)
	t.Logf("quick-create URL length: %d", len(got))
	assert.Less(t, len(got), 4096, "keep the link well under common URL limits")

	u, err := url.Parse(got)
	require.NoError(t, err)
	assert.Equal(t, "eu-west-1.console.aws.amazon.com", u.Host)
	assert.Equal(t, "eu-west-1", u.Query().Get("region"))
	path, query, ok := strings.Cut(u.EscapedFragment(), "?")
	require.True(t, ok)
	assert.Equal(t, "/stacks/quickcreate", path)
	q, err := url.ParseQuery(query)
	require.NoError(t, err)
	assert.Equal(t, testTemplateURL, q.Get("templateURL"))
	assert.Equal(t, "spinifex-migration-"+testConnectionID, q.Get("stackName"))
	for _, p := range params {
		assert.Equal(t, p.Value, q.Get("param_"+p.Name), p.Name)
	}
	assert.Len(t, q, len(params)+2)
}

func TestQuickCreateURL_EncodesHostileValues(t *testing.T) {
	t.Parallel()
	got, err := connect.QuickCreateURL(testTemplateURL, "us-east-2", "conn-1", []connect.Parameter{{Name: "X", Value: "a&b=c#d e+/="}})
	require.NoError(t, err)
	_, query, _ := strings.Cut(got, "#/stacks/quickcreate?")
	q, err := url.ParseQuery(query)
	require.NoError(t, err)
	assert.Equal(t, "a&b=c#d e+/=", q.Get("param_X"))
}

func TestQuickCreateURL_Refuses(t *testing.T) {
	t.Parallel()
	empty, err := connect.QuickCreateURL("", "eu-west-1", testConnectionID, nil)
	require.NoError(t, err)
	assert.Empty(t, empty, "no hosted template means no link")

	for _, region := range []string{"", "eu-west", "EU-WEST-1", "x; id", "eu-west-1.evil.com/", "../a-b-1"} {
		_, err = connect.QuickCreateURL(testTemplateURL, region, testConnectionID, nil)
		assert.Error(t, err, region)
	}
	_, err = connect.QuickCreateURL(testTemplateURL, "eu-west-1", "bad id", nil)
	assert.Error(t, err)
	for _, bad := range []string{"http://x/t.yaml", "ftp://x", "/t.yaml", "https://"} {
		_, err = connect.QuickCreateURL(bad, "eu-west-1", testConnectionID, nil)
		assert.Error(t, err, bad)
	}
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
