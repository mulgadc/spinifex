package vpcd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/release/releasebuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noSleep(context.Context, time.Duration) error { return nil }

func TestCheckReleaseBuild_RefusesBelowTheRecord(t *testing.T) {
	read := func(context.Context) (string, error) { return "v1.28.0", nil }
	err := checkReleaseBuild(t.Context(), read, noSleep, "v1.27.0")
	require.ErrorIs(t, err, releasebuild.ErrRefused)
	assert.Contains(t, err.Error(), "v1.28.0")
}

func TestCheckReleaseBuild_StartsABuildWithNoVersionBesideARecord(t *testing.T) {
	read := func(context.Context) (string, error) { return "v1.28.0", nil }
	require.NoError(t, checkReleaseBuild(t.Context(), read, noSleep, "72f2ee9-dirty.fedfd15dd"))
}

func TestCheckReleaseBuild_StartsOnTheRecordedBuildAfterAnUnreadableRecord(t *testing.T) {
	reads := 0
	read := func(context.Context) (string, error) {
		reads++
		if reads == 1 {
			return "", errors.New("no leader")
		}
		return "v1.27.0", nil
	}
	require.NoError(t, checkReleaseBuild(t.Context(), read, noSleep, "v1.27.0"))
	assert.Equal(t, 2, reads)
}
