package sbdb

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/modelgen"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

const shippedSchema = "../testdata/ovn-sb-24.03.6.ovsschema"

// modelTables are the Southbound tables that the model holds.
var modelTables = []string{ServiceMonitorTable}

// generatedFiles lists the files of dir that modelgen writes.
func generatedFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && name != "doc.go" && name != "gen.go" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// The committed model must be the modelgen output for the model tables of the
// oldest shipped schema, so a hand edit or a stale regeneration fails here.
func TestSBModelMatchesShippedSchema(t *testing.T) {
	raw, err := os.ReadFile(shippedSchema)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var full ovsdb.DatabaseSchema
	if err := json.Unmarshal(raw, &full); err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	if full.Name != "OVN_Southbound" || full.Version != "20.33.0" {
		t.Fatalf("schema = %s %s, want OVN_Southbound 20.33.0", full.Name, full.Version)
	}
	schema := ovsdb.DatabaseSchema{Name: full.Name, Version: full.Version, Tables: map[string]ovsdb.TableSchema{}}
	for _, name := range modelTables {
		table, ok := full.Tables[name]
		if !ok {
			t.Fatalf("shipped schema has no table %s", name)
		}
		schema.Tables[name] = table
	}

	out := t.TempDir()
	gen, err := modelgen.NewGenerator()
	if err != nil {
		t.Fatalf("new generator: %v", err)
	}
	for name, table := range schema.Tables {
		args := modelgen.GetTableTemplateData("sbdb", name, &table)
		if err := gen.Generate(filepath.Join(out, modelgen.FileName(name)), modelgen.NewTableTemplate(), args); err != nil {
			t.Fatalf("generate %s: %v", name, err)
		}
	}
	if err := gen.Generate(filepath.Join(out, "model.go"), modelgen.NewDBTemplate(), modelgen.GetDBTemplateData("sbdb", schema)); err != nil {
		t.Fatalf("generate model.go: %v", err)
	}

	want := generatedFiles(t, out)
	got := generatedFiles(t, ".")
	if !slices.Equal(got, want) {
		t.Fatalf("committed files = %v, want %v; run go generate", got, want)
	}
	for _, name := range want {
		wantBytes, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatalf("read generated %s: %v", name, err)
		}
		gotBytes, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read committed %s: %v", name, err)
		}
		if string(gotBytes) != string(wantBytes) {
			t.Errorf("%s differs from the modelgen output; run go generate", name)
		}
	}
}
