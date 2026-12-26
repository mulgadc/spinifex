package ochre

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEngines_EveryCatalogEngineIsDescribed(t *testing.T) {
	t.Parallel()
	for _, entry := range catalog {
		if entry.Provider != tierSelfHost {
			continue
		}
		assert.Contains(t, engines, entry.Engine, entry.ModelID)
	}
}

func TestEngineDescribe(t *testing.T) {
	t.Parallel()
	vllm := engineVLLM.describe()
	assert.Equal(t, "/v1/models", vllm.readinessPath)
	assert.True(t, vllm.generative)
	assert.Equal(t, 8000, vllm.servePort)
	assert.Equal(t, &loadMetricNames{
		running:      "vllm:num_requests_running",
		waiting:      "vllm:num_requests_waiting",
		successTotal: "vllm:request_success_total",
	}, vllm.loadMetrics)
	assert.NotNil(t, vllm.shareGPUMemory)

	sglang := engineSGLang.describe()
	assert.Equal(t, "/health", sglang.readinessPath)
	assert.True(t, sglang.generative)
	assert.Equal(t, 30000, sglang.servePort)
	assert.Equal(t, &loadMetricNames{
		running:      "sglang:num_running_reqs",
		waiting:      "sglang:num_queue_reqs",
		successTotal: "sglang:num_requests_total",
	}, sglang.loadMetrics)
	assert.Nil(t, sglang.shareGPUMemory)

	for _, e := range []Engine{engineTEI, "some-future-engine"} {
		d := e.describe()
		assert.Equal(t, "/health", d.readinessPath, e)
		assert.False(t, d.generative, e)
		assert.Zero(t, d.servePort, e)
		assert.Nil(t, d.loadMetrics, e)
		assert.Nil(t, d.shareGPUMemory, e)
	}
}

func TestParseLoadMetrics_ReadsTheNamedSeries(t *testing.T) {
	t.Parallel()
	names := loadMetricNames{running: "other:running", waiting: "other:queued", successTotal: "other:done_total"}
	body := "other:running 2\nother:queued 1\nother:done_total 9\nvllm:num_requests_running 50\n"

	m, err := parseLoadMetrics(strings.NewReader(body), names)
	require.NoError(t, err)
	assert.Equal(t, endpointMetrics{running: 2, waiting: 1, successTotal: 9}, m)
}
