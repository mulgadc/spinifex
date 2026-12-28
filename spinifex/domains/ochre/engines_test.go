package ochre

import (
	"strconv"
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
	tests := []struct {
		engine          Engine
		imageRole       string
		readinessPath   string
		generative      bool
		servePort       int
		loadMetrics     *loadMetricNames
		sharesGPUMemory bool
	}{
		{
			engine:        engineVLLM,
			imageRole:     "vllm-serving",
			readinessPath: "/v1/models",
			generative:    true,
			servePort:     8000,
			loadMetrics: &loadMetricNames{
				running:      "vllm:num_requests_running",
				waiting:      "vllm:num_requests_waiting",
				successTotal: "vllm:request_success_total",
			},
			sharesGPUMemory: true,
		},
		{
			engine:        engineSGLang,
			imageRole:     "sglang-serving",
			readinessPath: "/health",
			generative:    true,
			servePort:     30000,
			loadMetrics: &loadMetricNames{
				running:      "sglang:num_running_reqs",
				waiting:      "sglang:num_queue_reqs",
				successTotal: "sglang:num_requests_total",
			},
		},
		{engine: engineTEI, imageRole: "vllm-serving", readinessPath: "/health"},
		{engine: "some-future-engine", imageRole: "vllm-serving", readinessPath: "/health"},
	}
	for _, tt := range tests {
		t.Run(string(tt.engine), func(t *testing.T) {
			t.Parallel()
			d := tt.engine.describe()
			assert.Equal(t, tt.imageRole, d.imageRole)
			assert.Equal(t, tt.readinessPath, d.readinessPath)
			assert.Equal(t, tt.generative, d.generative)
			assert.Equal(t, tt.servePort, d.servePort)
			assert.Equal(t, tt.loadMetrics, d.loadMetrics)
			assert.Equal(t, tt.sharesGPUMemory, d.shareGPUMemory != nil)
		})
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

func TestCatalog_SGLangArgsMatchAdmission(t *testing.T) {
	t.Parallel()
	for _, entry := range catalog {
		args, ok := entry.EngineArgs[engineSGLang]
		if !ok {
			continue
		}
		assert.Contains(t, args, "--max-running-requests="+strconv.Itoa(entry.MaxConcurrency), entry.ModelID)
	}
}
