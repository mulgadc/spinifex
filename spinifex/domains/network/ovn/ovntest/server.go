// Package ovntest boots an in-process OVN database for tests. It
// runs libovsdb's pure-Go OVSDB server (no ovsdb-server / ovn-northd C daemons)
// backed by an in-memory store, so higher layers can drive a real LiveClient
// against a real NB DB in milliseconds. It exercises intent and reconcile
// wiring plus OVSDB transaction semantics; datapath and NB->SB translation stay
// in the VM-level e2e suites.
package ovntest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

// Server is a running in-process OVN database server. Endpoint is the libovsdb
// dial string ("unix:/path/to/sock"). Shutdown is registered via t.Cleanup.
type Server struct {
	Endpoint string

	srv     *server.OvsdbServer
	sockdir string
}

// StartNB boots the in-memory NB server with the schema of the nbdb model,
// the oldest supported OVN release. See StartNBWithSchema.
func StartNB(t testing.TB) *NB {
	t.Helper()
	return StartNBWithSchema(t, nbdb.Schema())
}

// NB is a running in-process OVN Northbound server.
type NB = Server

// ReadSchema reads an OVN database schema file. It fails the test on error.
func ReadSchema(t testing.TB, path string) ovsdb.DatabaseSchema {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read schema %s: %v", path, err)
	}
	var schema ovsdb.DatabaseSchema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parse schema %s: %v", path, err)
	}
	return schema
}

// StartNBWithSchema boots the in-memory NB server with schema on a unix socket
// and registers cleanup. Like an ovsdb-server of that release, it stores every
// column of schema, also the columns that nbdb does not model.
func StartNBWithSchema(t testing.TB, schema ovsdb.DatabaseSchema) *NB {
	t.Helper()
	return startServer(t, schema)
}

// StartSBWithSchema boots an in-memory Southbound server with schema, as
// StartNBWithSchema does. It stores every table and column of schema.
func StartSBWithSchema(t testing.TB, schema ovsdb.DatabaseSchema) *Server {
	t.Helper()
	return startServer(t, schema)
}

func startServer(t testing.TB, schema ovsdb.DatabaseSchema) *Server {
	t.Helper()

	serverModel, err := schemaModel(schema)
	if err != nil {
		t.Fatalf("server model for schema %s: %v", schema.Version, err)
	}
	dbModel, errs := model.NewDatabaseModel(schema, serverModel)
	if len(errs) > 0 {
		t.Fatalf("model.NewDatabaseModel: %v", errs)
	}

	// nil logger: libovsdb falls back to logr.Discard internally, and dropping
	// the explicit logr.Discard() keeps go-logr out of our direct imports.
	db := inmemory.NewDatabase(map[string]model.ClientDBModel{schema.Name: serverModel}, nil)

	srv, err := server.NewOvsdbServer(db, nil, dbModel)
	if err != nil {
		t.Fatalf("server.NewOvsdbServer: %v", err)
	}

	//nolint:usetesting // t.TempDir() yields a path too long for the unix socket
	// sun_path (108-byte limit); MkdirTemp("") keeps it short under /tmp.
	sockdir, err := os.MkdirTemp("", "ovndb")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	sock := filepath.Join(sockdir, "db.sock")

	go func() {
		// Serve blocks until Close; a post-Close Accept error is expected.
		_ = srv.Serve("unix", sock)
	}()

	s := &Server{Endpoint: "unix:" + sock, srv: srv, sockdir: sockdir}
	t.Cleanup(s.shutdown)

	if err := s.waitReady(2 * time.Second); err != nil {
		t.Fatalf("%s server not ready: %v", schema.Name, err)
	}
	return s
}

// waitReady polls until Serve has bound the listener or the deadline elapses.
func (s *Server) waitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.srv.Ready() {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return context.DeadlineExceeded
}

func (s *Server) shutdown() {
	s.srv.Close()
	_ = os.RemoveAll(s.sockdir)
}

// schemaModel builds a model with one struct type for each table of schema
// and one field for each column, so the server holds every column.
func schemaModel(schema ovsdb.DatabaseSchema) (model.ClientDBModel, error) {
	uuidField := reflect.StructField{Name: "UUID", Type: reflect.TypeFor[string](), Tag: `ovsdb:"_uuid"`}
	tables := make(map[string]model.Model, len(schema.Tables))
	for name, table := range schema.Tables {
		columns := make([]string, 0, len(table.Columns))
		for column := range table.Columns {
			columns = append(columns, column)
		}
		slices.Sort(columns)
		fields := []reflect.StructField{uuidField}
		for i, column := range columns {
			fields = append(fields, reflect.StructField{
				Name: fmt.Sprintf("C%d", i),
				Type: ovsdb.NativeType(table.Columns[column]),
				Tag:  reflect.StructTag(fmt.Sprintf("ovsdb:%q", column)),
			})
		}
		tables[name] = reflect.New(reflect.StructOf(fields)).Interface()
	}
	return model.NewClientDBModel(schema.Name, tables)
}

// SeedNBGlobal inserts the one NB_Global row that a real Northbound database
// always holds. The row starts with nb_cfg 0.
func SeedNBGlobal(t testing.TB, s *Server) {
	t.Helper()
	dbModel, err := nbdb.FullDatabaseModel()
	if err != nil {
		t.Fatalf("nbdb model: %v", err)
	}
	cli, err := client.NewOVSDBClient(dbModel, client.WithEndpoint(s.Endpoint))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cli.Connect(ctx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cli.Close()
	op := ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "NB_Global", Row: ovsdb.Row{}}
	results, err := cli.Transact(ctx, op)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(results, []ovsdb.Operation{op})
	}
	if err != nil {
		t.Fatalf("seed NB_Global: %v", err)
	}
}

// NBCfg reads nb_cfg of the one NB_Global row.
func NBCfg(t testing.TB, s *Server) int {
	t.Helper()
	dbModel, err := nbdb.FullDatabaseModel()
	if err != nil {
		t.Fatalf("nbdb model: %v", err)
	}
	cli, err := client.NewOVSDBClient(dbModel, client.WithEndpoint(s.Endpoint))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cli.Connect(ctx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cli.Close()
	op := ovsdb.Operation{Op: ovsdb.OperationSelect, Table: "NB_Global", Where: []ovsdb.Condition{}, Columns: []string{"nb_cfg"}}
	results, err := cli.Transact(ctx, op)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(results, []ovsdb.Operation{op})
	}
	if err != nil || len(results[0].Rows) != 1 {
		t.Fatalf("select NB_Global: %v", err)
	}
	switch v := results[0].Rows[0]["nb_cfg"].(type) {
	case nil:
		return 0
	case int:
		return v
	case float64:
		return int(v)
	default:
		t.Fatalf("nb_cfg has type %T", v)
		return 0
	}
}
