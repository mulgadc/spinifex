package vector

import (
	"strings"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVectorService_MalformedJobIDKeepsConnection covers a job ID that reaches
// the daemon without the gateway check. It is refused as not found before the
// job store builds a key from it.
func TestVectorService_MalformedJobIDKeepsConnection(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	jobs := NewJobStore(js)
	svc := NewVectorService(nil, NewIngestService(jobs, nil, nil, nil, nil), jobs, nil, nil, nil, nil)
	const account = "111111111111"

	for _, jobID := range []string{strings.Repeat("a", 4100), strings.Repeat("a", 64), "has space", "a/b"} {
		_, err := svc.DescribeJob(t.Context(), &DescribeJobRequest{JobID: jobID}, account)
		assert.ErrorIs(t, err, ErrJobNotFound, "describe, %.20s (%d bytes)", jobID, len(jobID))
		_, err = svc.StopJob(t.Context(), &StopJobRequest{JobID: jobID}, account)
		assert.ErrorIs(t, err, ErrJobNotFound, "stop, %.20s (%d bytes)", jobID, len(jobID))
	}
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())

	// A 63-byte job ID reaches the job store and is not found there.
	_, err := svc.DescribeJob(t.Context(), &DescribeJobRequest{JobID: strings.Repeat("a", 63)}, account)
	require.ErrorIs(t, err, ErrJobNotFound)
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
}
