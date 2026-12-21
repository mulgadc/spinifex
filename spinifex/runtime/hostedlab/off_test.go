//go:build !hostedlab

package hostedlab

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The default build ignores a lab profile even when one is named.
func TestDefaultBuild_IgnoresALabProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosted-lab.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"issuer":"https://dex.lab.test/dex","issuer_address":"192.0.2.12:443"}`), 0o600))
	t.Setenv("SPINIFEX_HOSTED_LAB_PROFILE", path)

	hosted, err := Console("", "")
	require.NoError(t, err)
	assert.Nil(t, hosted)

	cfg := oidcdiscovery.Config{}
	require.NoError(t, ExternalOIDC(&cfg))
	assert.Equal(t, oidcdiscovery.Config{}, cfg)

	role, err := BrandingRole()
	require.NoError(t, err)
	assert.Empty(t, role)

	bounded, err := BoundedNetworkHistory()
	require.NoError(t, err)
	assert.False(t, bounded)
}
