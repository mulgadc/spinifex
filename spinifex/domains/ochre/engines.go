package ochre

// Engine names the server process that runs a self-host model. It is its own
// type so a model family cannot be passed where an engine is expected.
type Engine string

const (
	engineVLLM   Engine = "vllm"
	engineSGLang Engine = "sglang"
	engineTEI    Engine = "tei"
)

// engineDescription is what the platform needs to know about an engine to
// launch it, tell when it is ready and measure its load.
type engineDescription struct {
	imageRole     string
	readinessPath string
	// generative marks the engine that answers prompts. Its member is the one
	// a bundle's EndpointRecord addresses.
	generative bool
	// servePort is the engine's fixed port; 0 takes the next port from
	// teiBasePort up.
	servePort int
	// loadMetrics names the engine's load series; nil means it is only
	// liveness-probed.
	loadMetrics *loadMetricNames
	// shareGPUMemory rewrites the engine's args to its share of a card it
	// co-serves on; nil leaves them unchanged.
	shareGPUMemory func(args []string, memberMinVRAMMiB, totalMinVRAMMiB int) []string
}

// loadMetricNames are the three series idleness is derived from. The first
// two are gauges of the scheduler's queues; the third is the monotonic count
// of completed requests, which is what distinguishes "nothing running right
// now" from "nothing has run since the last sweep".
type loadMetricNames struct {
	running      string
	waiting      string
	successTotal string
}

var engines = map[Engine]engineDescription{
	engineVLLM: {
		imageRole:     "vllm-serving",
		readinessPath: "/v1/models",
		generative:    true,
		servePort:     vllmServePort,
		loadMetrics: &loadMetricNames{
			running:      "vllm:num_requests_running",
			waiting:      "vllm:num_requests_waiting",
			successTotal: "vllm:request_success_total",
		},
		shareGPUMemory: scaleVLLMGPUMemoryUtilization,
	},
	engineSGLang: {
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
	engineTEI: {
		imageRole:     "vllm-serving",
		readinessPath: "/health",
	},
}

// describe returns e's description. An unrecognised engine is treated the
// same as TEI.
func (e Engine) describe() engineDescription {
	if d, ok := engines[e]; ok {
		return d
	}
	return engines[engineTEI]
}
