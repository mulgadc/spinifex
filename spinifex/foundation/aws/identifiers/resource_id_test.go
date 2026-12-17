package identifiers

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateResourceID(t *testing.T) {
	tests := []struct {
		prefix string
	}{
		{"i"},
		{"r"},
		{"vol"},
		{"snap"},
		{"key"},
		{"eigw"},
		{"ami"},
	}

	for _, tt := range tests {
		t.Run(tt.prefix, func(t *testing.T) {
			id := GenerateResourceID(tt.prefix)
			assert.True(t, strings.HasPrefix(id, tt.prefix+"-"))
			// prefix + "-" + 17 hex chars
			assert.Len(t, id, len(tt.prefix)+1+17)

			// Verify uniqueness
			id2 := GenerateResourceID(tt.prefix)
			assert.NotEqual(t, id, id2)
		})
	}
}

func TestGenerateResourceID64FitsInSixtyFourBits(t *testing.T) {
	for range 64 {
		id := GenerateResourceID64("vpce")
		require.Regexp(t, `^vpce-0[0-9a-f]{16}$`, id)
		n, ok := ResourceID64(id, "vpce")
		require.True(t, ok)
		assert.Equal(t, id, fmt.Sprintf("vpce-%017x", n))
	}
	for _, id := range []string{"vpce-1abcdef0123456789", "vpce-0abc", "vpc-00000000000000001", "vpce-0zzzzzzzzzzzzzzzz"} {
		_, ok := ResourceID64(id, "vpce")
		assert.False(t, ok, id)
	}
}
