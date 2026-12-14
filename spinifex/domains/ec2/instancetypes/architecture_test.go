package instancetypes

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDefaultArchitecture(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"t4g.micro": "arm64", "m7g.large": "arm64", "c6g.xlarge": "arm64", "r8g.2xlarge": "arm64", "gb10.small": "arm64", "gb10.4xlarge": "arm64",
		"t3.micro": "x86_64", "m5.large": "x86_64", "t3a.small": "x86_64", "c7i.large": "x86_64",
	}
	for instanceType, want := range cases {
		got, ok := DefaultArchitecture(instanceType)
		assert.True(t, ok, instanceType)
		assert.Equal(t, want, got, instanceType)
	}
	for _, unknown := range []string{"", "t4g", "x9.large", "t4g.huge", "gb10.huge"} {
		_, ok := DefaultArchitecture(unknown)
		assert.False(t, ok, unknown)
	}
}
