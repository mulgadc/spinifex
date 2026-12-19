package cli

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRenderClusterStatus_ShowsEachNodesBuildAgeAndReadiness(t *testing.T) {
	t.Parallel()
	reports := []nodeReport{
		{Node: "n1", HasHeartbeat: true, Build: "v1.27.0", BeatAge: 4 * time.Second, Ready: true},
		{Node: "n2", HasHeartbeat: true, Build: "v1.27.0", BeatAge: 2 * time.Second},
		{Node: "n3", HasHeartbeat: true, BeatAge: 30 * time.Second},
		{Node: "n4", HeartbeatNote: "no heartbeat"},
	}

	var out bytes.Buffer
	renderClusterStatus(&out, "v1.27.0", reports)
	assert.Equal(t, `Release build: v1.27.0
Nodes:
  n1: build v1.27.0, heartbeat age 4s, gateway endpoints ready
  n2: build v1.27.0, heartbeat age 2s, gateway endpoints not ready
  n3: build unknown (a release from before the build check), heartbeat age 30s, gateway endpoints not ready
  n4: no heartbeat
`, out.String())

	out.Reset()
	renderClusterStatus(&out, "", nil)
	assert.Equal(t, "Release build: none\nNodes:\n", out.String())
}
