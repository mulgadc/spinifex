//go:build ignore

// gen writes the sbdb model for the named tables of an OVN Southbound schema.
// modelgen writes every table of a schema, so gen gives it only those tables.
package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/ovn-kubernetes/libovsdb/modelgen"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

func main() {
	if len(os.Args) < 3 {
		log.Fatal("usage: go run gen.go <schema> <table>...")
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	var full ovsdb.DatabaseSchema
	if err := json.Unmarshal(raw, &full); err != nil {
		log.Fatal(err)
	}
	schema := ovsdb.DatabaseSchema{Name: full.Name, Version: full.Version, Tables: map[string]ovsdb.TableSchema{}}
	for _, name := range os.Args[2:] {
		table, ok := full.Tables[name]
		if !ok {
			log.Fatalf("schema has no table %s", name)
		}
		schema.Tables[name] = table
	}
	gen, err := modelgen.NewGenerator()
	if err != nil {
		log.Fatal(err)
	}
	for name, table := range schema.Tables {
		args := modelgen.GetTableTemplateData("sbdb", name, &table)
		if err := gen.Generate(modelgen.FileName(name), modelgen.NewTableTemplate(), args); err != nil {
			log.Fatal(err)
		}
	}
	if err := gen.Generate("model.go", modelgen.NewDBTemplate(), modelgen.GetDBTemplateData("sbdb", schema)); err != nil {
		log.Fatal(err)
	}
}
