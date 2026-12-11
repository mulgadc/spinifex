package awsapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover/discovertest"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
)

func TestResourceWireCarriesConsoleAttributes(t *testing.T) {
	m := discovertest.Shop()
	byID := m.ByID()

	inst := resourceWire(*byID["i-db"], "ap-southeast-2")
	assert.Equal(t, "t3.micro", inst.Attributes["instance_type"])
	assert.Equal(t, "10.0.1.10", inst.Attributes["private_ip"])
	assert.NotContains(t, inst.Attributes, "user_data")
	require.NotNil(t, inst.Region)

	vol := resourceWire(*byID["vol-dbdata"], "ap-southeast-2")
	assert.Equal(t, "gp3", vol.Attributes["type"])
	assert.NotEmpty(t, vol.Attributes["size"])
	assert.Equal(t, discover.StatusSupported, vol.Status)
	assert.NotNil(t, vol.Differences)

	vpc := resourceWire(*byID["vpc-1"], "ap-southeast-2")
	assert.Equal(t, "10.0.0.0/16", vpc.Attributes["cidr_block"])
}

func TestMigrationWirePhases(t *testing.T) {
	m := &run.MigrationStatus{MigrationID: "mig-1", Status: run.StatusRunning, Phase: run.PhaseCopy, Progress: 30,
		VolumeCount: 1, AppliedCount: 2, AppliedKinds: map[string]int{"instance": 2}, ResultsRevision: 7, ResultsPages: 3}
	w := migrationWire(m)
	cp := w["Copy"].(map[string]any)
	assert.Equal(t, run.StatusRunning, cp["Status"])
	assert.Equal(t, 50, cp["Progress"])
	assert.Equal(t, 1, cp["VolumeCount"])
	assert.Empty(t, cp["Volumes"], "the lists come from GetMigrationResults")
	assert.Empty(t, w["Applied"])
	assert.Equal(t, 2, w["AppliedCount"])
	assert.Equal(t, map[string]int{"instance": 2}, w["AppliedKinds"])
	assert.Equal(t, uint64(7), w["ResultsRevision"])
	assert.Equal(t, 3, w["ResultsPages"])
	assert.NotContains(t, cp, "ResultsS3Uri")
	assert.NotContains(t, w, "Plan")

	m.Phase, m.Plan, m.Endpoint = run.PhaseApply, &run.PlanCounts{Add: 3, Import: 1}, "lb.example"
	w = migrationWire(m)
	cp = w["Copy"].(map[string]any)
	assert.Equal(t, run.StatusSucceeded, cp["Status"])
	assert.Equal(t, "spinifex-migration://mig-1/copy-results.auto.tfvars.json", cp["ResultsS3Uri"])
	assert.Equal(t, map[string]int{"Add": 3, "Import": 1, "Change": 0, "Destroy": 0}, w["Plan"])
	assert.Equal(t, "lb.example", w["Endpoint"])
}

func TestSnake(t *testing.T) {
	assert.Equal(t, "cidr_block", snake("cidrBlock"))
	assert.Equal(t, "map_public_ip_on_launch", snake("mapPublicIpOnLaunch"))
}
