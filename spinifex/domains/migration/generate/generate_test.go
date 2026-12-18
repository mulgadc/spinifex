package generate_test

import (
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover/discovertest"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func opts() generate.Options {
	ep := "https://192.0.2.15:9999"
	return generate.Options{MigrationID: "mig-1", AccountID: "444455556666", Region: "ap-southeast-2",
		Endpoints:       generate.Endpoints{EC2: ep, ELBv2: ep, IAM: ep, STS: ep, S3: "https://192.0.2.15:8443"},
		GuestS3Endpoint: "https://192.0.2.15:8443", CAPEM: []byte("-----BEGIN CERTIFICATE-----\nX\n-----END CERTIFICATE-----\n"),
		CidrMap: map[string]string{"203.0.113.7/32": "198.51.100.33/32"},
		AZMap:   map[string]string{"ap-southeast-2a": "ap-southeast-2a"}}
}

func shop(t *testing.T) (*discover.Map, *generate.Project) {
	t.Helper()
	m := discovertest.Shop()
	discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})
	p, err := generate.Generate(m, opts())
	require.NoError(t, err)
	return m, p
}

func TestGenerateShop(t *testing.T) {
	_, p := shop(t)
	main := string(p.Files["main.tf"])

	assert.Contains(t, main, `ec2   = var.spinifex_endpoints.ec2`)
	assert.Contains(t, main, `ami                    = var.copy_results.root_ami["aws_instance.shop_web_1"]`)
	assert.Contains(t, main, "import {\n  to = aws_ebs_volume.shop_db_data\n  id = var.copy_results.volumes[\"aws_ebs_volume.shop_db_data\"]\n}")
	assert.Contains(t, main, "import {\n  to = aws_s3_bucket.shop_assets\n  id = \"shop-assets\"\n}")
	assert.Contains(t, main, `cidr_ipv4         = "198.51.100.33/32"`, "mapped admin CIDR")
	assert.Contains(t, main, `"arn:aws:s3:::shop-assets/*"`)
	assert.Contains(t, main, `description = "web $${tier}"`, "interpolation in a value is escaped")
	assert.Contains(t, main, "enable_cross_zone_load_balancing = true")
	assert.Contains(t, main, "deregistration_delay = 30")
	assert.Contains(t, main, `resource "aws_lb_target_group_attachment" "shop_web_tg_shop_web_1"`)

	for _, gone := range []string{`"default"`, "aws_s3_bucket_public_access_block", "aws_s3_bucket_server_side_encryption_configuration",
		"aws_s3_bucket_ownership_controls", "rtb-main", ":111122223333:"} {
		assert.NotContains(t, main, gone)
	}
	assert.Equal(t, 2, strings.Count(main, `resource "aws_route_table" `), "main table with only the local route is skipped")
}

// A request value never reaches the OpenTofu configuration, even inside a comment.
func TestGenerateKeepsTheSelectorOutOfMainTF(t *testing.T) {
	m := discovertest.Shop()
	m.Source.Selector = "Project=shop\nresource \"null_resource\" \"x\" {}"
	discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})
	p, err := generate.Generate(m, opts())
	require.NoError(t, err)
	main := string(p.Files["main.tf"])
	assert.NotContains(t, main, "null_resource")
	assert.NotContains(t, main, "Project=shop")
}

// The node URLs are only in the endpoints file, so a project made on two
// nodes differs in that file alone. The file holds the endpoints only.
func TestGenerateKeepsTheNodeEndpointsOutOfTheProject(t *testing.T) {
	m := discovertest.Shop()
	discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})
	on := func(bind, advertise string) *generate.Project {
		gw, s3 := generate.NodeEndpoint(bind+":9999", advertise), generate.NodeEndpoint(bind+":8443", advertise)
		o := opts()
		o.Endpoints, o.GuestS3Endpoint = generate.Endpoints{EC2: gw, ELBv2: gw, IAM: gw, STS: gw, S3: s3}, s3
		p, err := generate.Generate(m, o)
		require.NoError(t, err)
		return p
	}
	a, b := on("0.0.0.0", "10.0.0.5"), on("127.0.0.1", "10.0.0.6")
	for name, body := range a.Files {
		if name == generate.EndpointsFile {
			continue
		}
		assert.Equal(t, string(body), string(b.Files[name]), name)
		assert.NotContains(t, string(body), "10.0.0.5", name)
	}
	assert.Len(t, b.Files, len(a.Files))
	assert.JSONEq(t, `{"spinifex_endpoints":{"ec2":"https://10.0.0.6:9999","elbv2":"https://10.0.0.6:9999",
		"iam":"https://10.0.0.6:9999","sts":"https://10.0.0.6:9999","s3":"https://10.0.0.6:8443"}}`, string(b.Files[generate.EndpointsFile]))
}

func TestNodeEndpointTakesTheAdvertisedAddressForAWildcardBind(t *testing.T) {
	assert.Equal(t, "https://10.0.0.5:9999", generate.NodeEndpoint("0.0.0.0:9999", "10.0.0.5"))
	assert.Equal(t, "https://10.0.0.5:9999", generate.NodeEndpoint("127.0.0.1:9999", "10.0.0.5"))
	assert.Equal(t, "https://10.0.0.5:9999", generate.NodeEndpoint("localhost:9999", "10.0.0.5"))
	assert.Equal(t, "https://10.0.0.7:8443", generate.NodeEndpoint("10.0.0.7:8443", "10.0.0.5"))
	assert.Empty(t, generate.NodeEndpoint("0.0.0.0:9999", ""))
	assert.Empty(t, generate.NodeEndpoint("nonsense", "10.0.0.5"))
}

func TestGenerateKeepsARetainedRoot(t *testing.T) {
	m := discovertest.Shop()
	web := m.ByID()["i-web1"]
	require.NotNil(t, web)
	web.Instance.BlockDevices[0].DeleteOnTermination = false
	discover.Assess(m, discover.Destination{AccountID: "444455556666", AvailabilityZones: []string{"ap-southeast-2a"}})
	p, err := generate.Generate(m, opts())
	require.NoError(t, err)

	main := string(p.Files["main.tf"])
	assert.Contains(t, main, "delete_on_termination = false")
	assert.Contains(t, main, "delete_on_termination = true", "the other roots keep the source default")
	for _, c := range p.CopyPlan {
		if c.Root {
			assert.Equal(t, c.InstanceID == "i-web1", c.KeepOnTermination, c.Address)
		}
	}
}

func TestGenerateCopyPlan(t *testing.T) {
	_, p := shop(t)
	byAddr := map[string]generate.CopyItem{}
	for _, c := range p.CopyPlan {
		byAddr[c.Address] = c
	}
	require.Len(t, p.CopyPlan, 5)
	assert.True(t, byAddr["aws_instance.shop_db"].Root)
	assert.Equal(t, "vol-dbroot", byAddr["aws_instance.shop_db"].SourceVolumeID)
	assert.Equal(t, "vol-dbdata", byAddr["aws_ebs_volume.shop_db_data"].SourceVolumeID)
	assert.Equal(t, "/dev/sdf", byAddr["aws_ebs_volume.shop_db_data"].Device)
	assert.Equal(t, "shop-assets", byAddr["aws_s3_bucket.shop_assets"].SourceBucket)
}

func TestGenerateUserDataLeavesTheAppAlone(t *testing.T) {
	_, p := shop(t)
	web := string(p.Files["user-data/shop_web_1.sh"])
	assert.Contains(t, web, "/etc/spinifex-migration/ca.pem")
	for _, gone := range []string{"/etc/shop/shop.json", "python3", "https://192.0.2.15:8443", "systemctl restart shop.service"} {
		assert.NotContains(t, web, gone, "the script does not change the application")
	}

	db := string(p.Files["user-data/shop_db.sh"])
	assert.NotContains(t, db, "systemctl restart db-setup.service")
	assert.Contains(t, db, "systemctl start --no-block spinifex-migration-settle.service", "waits for the data volume")

	diffs := string(p.Files["DIFFERENCES.md"])
	assert.Contains(t, diffs, "/etc/shop/shop.json sets ca_bundle, region, s3_endpoint")
	assert.NotContains(t, diffs, "db_host")
}

func TestGenerateRefusesBlocked(t *testing.T) {
	m := discovertest.Shop()
	m.ByID()["arn:aws:s3:::shop-assets"].Bucket.HasPolicy = true
	discover.Assess(m, discover.Destination{AvailabilityZones: []string{"ap-southeast-2a"}})
	_, err := generate.Generate(m, opts())
	require.ErrorIs(t, err, generate.ErrBlocked)
	assert.Contains(t, err.Error(), "bucket policy")
}

func TestGenerateUnresolvedReference(t *testing.T) {
	m := discovertest.Shop()
	m.ByID()["i-web1"].Instance.SubnetID = "subnet-gone"
	discover.Assess(m, discover.Destination{AvailabilityZones: []string{"ap-southeast-2a"}})
	_, err := generate.Generate(m, opts())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "subnet-gone")
}

func TestCopyResultsFile(t *testing.T) {
	out := string(generate.CopyResultsFile(generate.CopyResults{RootAMI: map[string]string{"aws_instance.a": "ami-1"}}))
	assert.Contains(t, out, `"aws_instance.a": "ami-1"`)
	assert.Contains(t, out, `"volumes": {}`)
}

func TestCopyZonesMatchTheZonesOfTheCopyPlan(t *testing.T) {
	m, p := shop(t)
	want := map[string]struct{}{}
	for _, c := range p.CopyPlan {
		if c.SourceVolumeID != "" {
			want[c.AZ] = struct{}{}
		}
	}
	require.NotEmpty(t, want)

	got := generate.CopyZones(m, opts().AZMap)

	assert.Len(t, got, len(want))
	for _, z := range got {
		assert.Contains(t, want, z)
	}
}
