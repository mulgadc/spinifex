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
cat > /etc/spinny/shop.json <<'JSON'
{"platform":"AWS","s3_endpoint":"","db_password":"secret-value","db_host":"10.50.10.71"}
JSON
cat > /etc/systemd/system/spinny-shop.service <<'UNIT'
[Unit]
UNIT
systemctl disable --now postgresql || true
systemctl daemon-reload
systemctl enable spinny-shop.service
systemctl restart spinny-shop.service
systemctl start --no-block spinny-db-setup.service
`

func TestReadUserDataHintsKeepsKeysNotValues(t *testing.T) {
	h := discover.ReadUserDataHints([]byte(webUserData))
	require.True(t, h.Present)
	require.Len(t, h.ConfigFiles, 1)
	assert.Equal(t, "/etc/spinny/shop.json", h.ConfigFiles[0].Path)
	assert.Equal(t, []string{"db_host", "db_password", "platform", "s3_endpoint"}, h.ConfigFiles[0].Keys)
	assert.Equal(t, []string{"spinny-shop.service", "spinny-db-setup.service"}, h.Units)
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
	s, err = discover.ParseSelector("")
	require.NoError(t, err)
	assert.Equal(t, "all non-default VPCs", s.String())
}

func TestAssessShopIsReadyWithDifferences(t *testing.T) {
	m := discovertest.Shop()
	s := discover.Assess(m, discover.Destination{AccountID: "000000000002", AvailabilityZones: []string{"ap-southeast-2a"}})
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
	discover.Assess(m, discover.Destination{AvailabilityZones: []string{"ap-southeast-2a"}, CidrMap: map[string]string{"203.0.113.7/32": "192.168.1.33/32"}})
	r := m.ByID()["sgr-1"]
	assert.Equal(t, discover.StatusWithDifferences, r.Status)
	assert.Contains(t, r.Differences[0], "192.168.1.33/32")
}
