package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
)

// The model comes from the oldest supported schema. Each supported OVN
// release must accept it, and the client cache must show every row that the
// reconcile writes, also when the server has columns that the model lacks.
func TestReconcileOnSupportedNBSchemas(t *testing.T) {
	t.Parallel()
	want, err := os.ReadFile(filepath.Join("testdata", "kitchen_sink_nb.golden"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	for _, release := range []struct{ name, file, version string }{
		{"24.03", "ovn-nb-24.03.6.ovsschema", "7.3.0"},
		{"25.03", "ovn-nb-25.03.0.ovsschema", "7.11.0"},
		{"26.03", "ovn-nb-26.03.3.ovsschema", "7.18.0"},
	} {
		t.Run(release.name, func(t *testing.T) {
			t.Parallel()
			schema := ovntest.ReadSchema(t, filepath.Join("..", "ovn", "testdata", release.file))
			if schema.Version != release.version {
				t.Fatalf("schema version = %q, want %q", schema.Version, release.version)
			}
			rec, cli := newReconcilerAt(t, ovntest.StartNBWithSchema(t, schema).Endpoint)
			ctx := context.Background()
			intent := kitchenSinkIntent(t)

			if err := rec.Reconcile(ctx, intent); err != nil {
				t.Fatalf("Reconcile #1: %v", err)
			}
			got := snapshotNB(t, ctx, cli)
			if got != string(want) {
				t.Fatalf("NB snapshot differs from the golden.\n--- want ---\n%s\n--- got ---\n%s", want, got)
			}
			if err := rec.Reconcile(ctx, intent); err != nil {
				t.Fatalf("Reconcile #2: %v", err)
			}
			if again := snapshotNB(t, ctx, cli); again != got {
				t.Fatalf("reconcile not idempotent:\n--- before ---\n%s\n--- after ---\n%s", got, again)
			}
		})
	}
}
