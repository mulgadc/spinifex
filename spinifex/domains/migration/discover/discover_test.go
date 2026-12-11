package discover_test

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover/discovertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const webUserData = `#!/bin/bash
set -euo pipefail
cat > /etc/shop/shop.json <<'JSON'
{"platform":"AWS","s3_endpoint":"","db_password":"secret-value","db_host":"10.50.10.71"}
JSON
cat > /etc/systemd/system/shop-web.service <<'UNIT'
[Unit]
UNIT
systemctl disable --now postgresql || true
systemctl daemon-reload
systemctl enable shop-web.service
systemctl restart shop-web.service
systemctl start --no-block shop-db-setup.service
`

func TestReadUserDataHintsKeepsKeysNotValues(t *testing.T) {
	h := discover.ReadUserDataHints([]byte(webUserData))
	require.True(t, h.Present)
	require.Len(t, h.ConfigFiles, 1)
	assert.Equal(t, "/etc/shop/shop.json", h.ConfigFiles[0].Path)
	assert.Equal(t, []string{"db_host", "db_password", "platform", "s3_endpoint"}, h.ConfigFiles[0].Keys)
	assert.Equal(t, []string{"shop-web.service", "shop-db-setup.service"}, h.Units)
	assert.NotContains(t, h.ConfigFiles[0].Keys, "secret-value")
}

func TestReadUserDataHintsEmpty(t *testing.T) {
	assert.Equal(t, discover.UserDataHints{}, discover.ReadUserDataHints(nil))
}

func TestParseSelector(t *testing.T) {
	s, err := discover.ParseSelector(" Project = shop ")
	require.NoError(t, err)
	assert.Equal(t, discover.Selector{TagKey: "Project", TagValue: "shop"}, s)
	_, err = discover.ParseSelector("noequals")
	assert.Error(t, err)
	_, err = discover.ParseSelector("Project=shop\nresource \"x\" \"y\" {}")
	assert.ErrorContains(t, err, "control character")
	s, err = discover.ParseSelector("")
	require.NoError(t, err)
	assert.Equal(t, "all non-default VPCs", s.String())
}

func TestAssessShopIsReadyWithDifferences(t *testing.T) {
	m := discovertest.Shop()
	s := discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})
	assert.Equal(t, discover.VerdictReadyWithChanges, s.Verdict)
	assert.Zero(t, s.Counts[discover.StatusNotSupported])
	assert.Equal(t, "ap-southeast-2a", s.AZMap["ap-southeast-2a"])
	b := m.ByID()
	assert.Equal(t, discover.StatusWithDifferences, b["arn:aws:s3:::shop-assets"].Status)
	assert.Equal(t, discover.StatusWithDifferences, b["sg-default"].Status)
	assert.Equal(t, discover.StatusSupported, b["vpc-1"].Status)
}

func TestAssessBlocksWhatSpinifexCannotCreate(t *testing.T) {
	cases := map[string]func(m *discover.Map){
		"bucket policy": func(m *discover.Map) { m.ByID()["arn:aws:s3:::shop-assets"].Bucket.HasPolicy = true },
		"windows":       func(m *discover.Map) { m.ByID()["i-web1"].Instance.PlatformDetails = "Windows" },
		"tls listener": func(m *discover.Map) {
			m.OfKind(discover.KindListener)[0].Listener.Certificates = 1
		},
		"no target AZ": func(m *discover.Map) {},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := discovertest.Shop()
			mutate(m)
			dst := discover.Destination{AvailabilityZones: []string{"ap-southeast-2a"}}
			if name == "no target AZ" {
				dst.AvailabilityZones = nil
			}
			s := discover.Assess(m, dst)
			assert.Equal(t, discover.VerdictBlocked, s.Verdict)
		})
	}
}

func TestAssessMapsMissingAZToFirstTargetAZ(t *testing.T) {
	m := discovertest.Shop()
	s := discover.Assess(m, discover.Destination{AvailabilityZones: []string{"spx-1a"}})
	assert.Equal(t, "spx-1a", s.AZMap["ap-southeast-2a"])
	assert.Contains(t, m.ByID()["subnet-pub"].Differences[0], "mapped to spx-1a")
}

func TestAssessRewritesMappedCidr(t *testing.T) {
	m := discovertest.Shop()
	discover.Assess(m, discover.Destination{AvailabilityZones: []string{"ap-southeast-2a"}, CidrMap: map[string]string{"203.0.113.7/32": "198.51.100.33/32"}})
	r := m.ByID()["sgr-1"]
	assert.Equal(t, discover.StatusWithDifferences, r.Status)
	assert.Contains(t, r.Differences[0], "198.51.100.33/32")
}

func TestAssessBlocksAReferenceToTheDefaultGroup(t *testing.T) {
	m := discovertest.Shop()
	var def string
	for _, r := range m.OfKind(discover.KindSecurityGroup) {
		if r.SecurityGroup.GroupName == "default" {
			def = r.AwsID
		}
	}
	require.NotEmpty(t, def, "the fixture has a VPC default group")
	web := m.ByID()["i-web1"]
	web.Instance.SecurityGroups = append(web.Instance.SecurityGroups, def)

	s := discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})

	assert.Equal(t, discover.VerdictBlocked, s.Verdict)
	assert.Equal(t, discover.StatusNotSupported, web.Status)
	assert.Contains(t, web.Differences[0], def)
}

func TestAssessBlocksARoleWithAPermissionsBoundary(t *testing.T) {
	m := discovertest.Shop()
	const boundary = "arn:aws:iam::111122223333:policy/shop-boundary"
	m.ByID()["arn:aws:iam::111122223333:role/shop-web"].Role.PermissionsBoundary = boundary

	s := discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})

	assert.Equal(t, discover.VerdictBlocked, s.Verdict)
	r := m.ByID()["arn:aws:iam::111122223333:role/shop-web"]
	assert.Equal(t, discover.StatusNotSupported, r.Status)
	require.Len(t, r.Differences, 1)
	assert.Contains(t, r.Differences[0], boundary)
}

// Verifies: ADR-0021:S8. A trust policy that names an IAM identity or another account blocks the role.
func TestS8_AssessBlocksARoleThatTrustsANamedPrincipal(t *testing.T) {
	const roleID = "arn:aws:iam::111122223333:role/shop-web"
	for name, c := range map[string]struct {
		principal string
		blocked   bool
	}{
		"user ARN":         {`{"AWS":"arn:aws:iam::111122223333:user/alice"}`, true},
		"role ARN in list": {`{"Service":"ec2.amazonaws.com","AWS":["111122223333","arn:aws:iam::999988887777:role/ops"]}`, true},
		"assumed role":     {`{"AWS":"arn:aws:sts::111122223333:assumed-role/ops/s"}`, true},
		"unique ID":        {`{"AWS":"AIDAEXAMPLEUSERID1234"}`, true},
		"service":          {`{"Service":"ec2.amazonaws.com"}`, false},
		"account root":     {`{"AWS":"arn:aws:iam::111122223333:root"}`, false},
		"account ID":       {`{"AWS":"111122223333"}`, false},
		"other account ID": {`{"AWS":"999988887777"}`, true},
		"other root":       {`{"AWS":"arn:aws:iam::999988887777:root"}`, true},
		"EC2 and other":    {`{"Service":"ec2.amazonaws.com","AWS":"999988887777"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := discovertest.Shop()
			r := m.ByID()[roleID]
			r.Role.AssumeRolePolicy = `{"Statement":[{"Effect":"Allow","Principal":` + c.principal + `,"Action":"sts:AssumeRole"}]}`

			s := discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})

			if !c.blocked {
				assert.NotEqual(t, discover.StatusNotSupported, r.Status, r.Differences)
				return
			}
			assert.Equal(t, discover.VerdictBlocked, s.Verdict)
			assert.Equal(t, discover.StatusNotSupported, r.Status)
			require.NotEmpty(t, r.Differences)
			assert.Contains(t, r.Differences[0], "shop-web")
			assert.Contains(t, r.Differences[0], "IAM principal")
		})
	}
}
