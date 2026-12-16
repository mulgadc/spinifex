package systeminstance

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotLaunched_KeepsTextAndCause(t *testing.T) {
	cause := errors.New("InsufficientInstanceCapacity")
	err := NotLaunched(fmt.Errorf("wrapped: %w", cause))

	require.ErrorIs(t, err, ErrSystemInstanceNotLaunched)
	assert.ErrorIs(t, err, cause, "the original cause stays reachable")
	assert.Equal(t, "wrapped: InsufficientInstanceCapacity", err.Error(), "the text is unchanged")
}

func TestNotLaunched_NilStaysNil(t *testing.T) {
	assert.NoError(t, NotLaunched(nil))
}
