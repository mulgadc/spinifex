package ovn_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/stretchr/testify/require"
)

func TestIncrementNBCfg(t *testing.T) {
	for _, version := range []string{"24.03.6", "26.03.3"} {
		t.Run(version, func(t *testing.T) {
			schema := ovntest.ReadSchema(t, filepath.Join("testdata", "ovn-nb-"+version+".ovsschema"))
			nb := ovntest.StartNBWithSchema(t, schema)
			ovntest.SeedNBGlobal(t, nb)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			cli := ovn.NewLiveClient(nb.Endpoint)
			require.NoError(t, cli.Connect(ctx))
			t.Cleanup(cli.Close)

			for want := int64(1); want <= 2; want++ {
				got, err := cli.IncrementNBCfg(ctx)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			require.Eventually(t, func() bool {
				return ovntest.NBCfg(t, nb) == 2
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestIncrementNBCfg_NoNBGlobalRowIsAnError(t *testing.T) {
	cli, ctx := liveClient(t)
	_, err := cli.IncrementNBCfg(ctx)
	require.Error(t, err)
}
