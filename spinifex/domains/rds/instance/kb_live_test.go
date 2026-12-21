//go:build kblive

package instance

import (
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Drives the four knowledge base operations against a running RDS instance
// through its real agent. It needs the platform's NATS credentials and a way to
// reach the instance's private endpoint, so it runs by hand on a test
// environment and is not part of the e2e suite:
//
//	KBLIVE_NATS_URL, KBLIVE_NATS_TOKEN, KBLIVE_CA  NATS endpoint, token, CA file
//	KBLIVE_ACCOUNT, KBLIVE_DB                      account and DB instance identifier
//	KBLIVE_PSQL_CMD                                shell command that runs psql as the
//	                                               master in the customer network,
//	                                               reading SQL on stdin
//	KBLIVE_DBNAME                                  database name (default orders)
const (
	kbLiveDims     = 1024
	kbLiveRole     = "kb_exec"
	kbLiveNoGrant  = "kb_nogrant"
	kbLiveTable    = "chunks"
	kbLiveSourceA  = "ds-a"
	kbLiveSourceB  = "ds-b"
	kbLiveUnknown  = "kb_ghost"
	kbLiveMaster   = "appuser"
	kbLiveNoLang   = "no lang"
	kbLiveRoleBare = "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS"
)

type kbLive struct {
	t       *testing.T
	svc     *Service
	account string
	db      string
	dbName  string
}

func kbLiveConnect(t *testing.T) *nats.Conn {
	t.Helper()
	pem, err := os.ReadFile(os.Getenv("KBLIVE_CA"))
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(pem), "no certificate in KBLIVE_CA")
	nc, err := nats.Connect(os.Getenv("KBLIVE_NATS_URL"), nats.Token(os.Getenv("KBLIVE_NATS_TOKEN")),
		nats.Secure(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}

// Runs SQL as the master and returns its combined output, so a warning shows.
func (l *kbLive) sql(script string) string {
	l.t.Helper()
	cmd := exec.Command("sh", "-c", os.Getenv("KBLIVE_PSQL_CMD"))
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	require.NoError(l.t, err, "psql failed: %s", out)
	return strings.TrimSpace(string(out))
}

func (l *kbLive) count(where string) int {
	l.t.Helper()
	n, err := strconv.Atoi(l.sql(fmt.Sprintf("SELECT count(*) FROM %s WHERE %s;", kbLiveTable, where)))
	require.NoError(l.t, err)
	return n
}

func (l *kbLive) schema(role string, dim int) rdsv1.KnowledgeBaseSchemaRequest {
	return rdsv1.KnowledgeBaseSchemaRequest{
		RoleName: role, Database: l.dbName, Schema: "public", Table: kbLiveTable,
		PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata", Dimension: dim,
	}
}

// A distinct vector per n: a shared first component and one that grows with n.
func kbLiveVector(n int) []float32 {
	v := make([]float32, kbLiveDims)
	v[0] = 1
	v[n%(kbLiveDims-1)+1] = float32(n) / 4
	return v
}

func kbLiveRow(id, name string, page int, lang string) rdsv1.KnowledgeBaseRow {
	meta := map[string]any{"page": page}
	if lang != kbLiveNoLang {
		meta["lang"] = lang
	}
	return rdsv1.KnowledgeBaseRow{PK: id, Text: name, Vector: kbLiveVector(page), Metadata: meta}
}

func (l *kbLive) write(source, key string, replace bool, rows ...KnowledgeBaseRow) {
	l.t.Helper()
	n, err := l.svc.WriteKnowledgeBaseChunks(context.Background(), l.account, l.db, rdsv1.KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: l.schema(kbLiveRole, kbLiveDims),
		DataSourceID:               source, ObjectKey: key, Replace: replace, Rows: rows,
	})
	require.NoError(l.t, err)
	require.Equal(l.t, len(rows), n)
}

func (l *kbLive) query(filter *rdsv1.KnowledgeBaseFilter, k int, around int) []rdsv1.KnowledgeBaseQueryResult {
	l.t.Helper()
	results, err := l.svc.QueryKnowledgeBase(context.Background(), l.account, l.db, rdsv1.KnowledgeBaseQueryRequest{
		KnowledgeBaseSchemaRequest: l.schema(kbLiveRole, kbLiveDims), Vector: kbLiveVector(around), NumberOfResults: k, Filter: filter,
	})
	require.NoError(l.t, err)
	return results
}

func chunks(results []rdsv1.KnowledgeBaseQueryResult) []string {
	names := make([]string, len(results))
	for i, r := range results {
		names[i] = r.Chunk
	}
	return names
}

func eq(key string, value any) *rdsv1.KnowledgeBaseFilter {
	return &rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterEquals, Key: key, Value: value}
}

func TestKBLive(t *testing.T) {
	l := &kbLive{
		t: t, svc: NewService(kbLiveConnect(t), "ap-southeast-2"),
		account: os.Getenv("KBLIVE_ACCOUNT"), db: os.Getenv("KBLIVE_DB"), dbName: os.Getenv("KBLIVE_DBNAME"),
	}
	if l.dbName == "" {
		l.dbName = "orders"
	}
	ctx := context.Background()

	l.sql(fmt.Sprintf(`
CREATE EXTENSION IF NOT EXISTS vector;
DROP TABLE IF EXISTS %[1]s;
CREATE TABLE %[1]s (id uuid PRIMARY KEY, embedding vector(%[2]d), chunks text, metadata jsonb);
DROP ROLE IF EXISTS %[3]s;
DROP ROLE IF EXISTS %[4]s;
CREATE ROLE %[3]s %[5]s;
CREATE ROLE %[4]s %[5]s;
GRANT USAGE ON SCHEMA public TO %[3]s;
GRANT SELECT, INSERT, DELETE ON %[1]s TO %[3]s;
`, kbLiveTable, kbLiveDims, kbLiveRole, kbLiveNoGrant, kbLiveRoleBare))

	t.Run("SchemaCheck", func(t *testing.T) {
		require.NoError(t, l.svc.CheckKnowledgeBaseSchema(ctx, l.account, l.db, l.schema(kbLiveRole, kbLiveDims)))
		assert.ErrorIs(t, l.svc.CheckKnowledgeBaseSchema(ctx, l.account, l.db, l.schema(kbLiveRole, 512)), rdsv1.ErrKBDimensionMismatch)
		assert.ErrorIs(t, l.svc.CheckKnowledgeBaseSchema(ctx, l.account, l.db, l.schema(kbLiveMaster, kbLiveDims)), rdsv1.ErrKBRoleRefused)
		assert.ErrorIs(t, l.svc.CheckKnowledgeBaseSchema(ctx, l.account, l.db, l.schema(kbLiveUnknown, kbLiveDims)), rdsv1.ErrKBRoleMissing)
		assert.ErrorIs(t, l.svc.CheckKnowledgeBaseSchema(ctx, l.account, l.db, l.schema(kbLiveNoGrant, kbLiveDims)), rdsv1.ErrKBTableMissing)
	})

	// Two sources under one key: replacing one must leave the other alone.
	id := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }
	t.Run("WriteAndReplace", func(t *testing.T) {
		l.write(kbLiveSourceA, "k1", true, kbLiveRow(id(1), "a1", 1, "en"), kbLiveRow(id(2), "a2", 2, "fr"), kbLiveRow(id(3), "a3", 3, kbLiveNoLang))
		l.write(kbLiveSourceB, "k1", true, kbLiveRow(id(11), "b1", 10, "en"), kbLiveRow(id(12), "b2", 20, "fr"))
		require.Equal(t, 3, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-a'"))
		require.Equal(t, 2, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-b'"))

		l.write(kbLiveSourceA, "k1", true, kbLiveRow(id(4), "a4", 4, "en"))
		assert.Equal(t, 1, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-a'"), "replace removes the object's old rows")
		assert.Equal(t, 2, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-b'"), "the other source is untouched")
		assert.Equal(t, 2, l.count("chunks IN ('b1','b2')"))

		l.write(kbLiveSourceA, "k2", false, kbLiveRow(id(5), "a5", 5, "fr"), kbLiveRow(id(6), "a6", 6, kbLiveNoLang))
		assert.Equal(t, 3, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-a'"), "replace=false adds without deleting")
	})

	t.Run("Query", func(t *testing.T) {
		all := l.query(nil, 10, 4)
		require.Len(t, all, 5)
		assert.Equal(t, "a4", all[0].Chunk, "the row the query was built from is nearest")
		assert.InDelta(t, 1.0, all[0].Score, 1e-4)
		assert.Equal(t, "k1", all[0].SourceKey)
		for i := 1; i < len(all); i++ {
			assert.LessOrEqual(t, all[i].Score, all[i-1].Score, "nearest first")
		}
		assert.Len(t, l.query(nil, 2, 4), 2)

		assert.ElementsMatch(t, []string{"a4", "b1", "b2"}, chunks(l.query(eq("sourceKey", "k1"), 10, 4)))
		assert.ElementsMatch(t, []string{"b1", "b2"}, chunks(l.query(&rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterAndAll, Children: []*rdsv1.KnowledgeBaseFilter{
			eq("sourceKey", "k1"), eq("x-amz-bedrock-kb-data-source-id", kbLiveSourceB),
		}}, 10, 4)))
		assert.ElementsMatch(t, []string{"a6", "b1", "b2"}, chunks(l.query(&rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterGreaterThan, Key: "page", Value: float64(5)}, 10, 4)),
			"a number in metadata compares as a number")
		assert.ElementsMatch(t, []string{"a5", "b2"}, chunks(l.query(&rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterNotEquals, Key: "lang", Value: "en"}, 10, 4)),
			"a row without the key never matches notEquals")
		assert.ElementsMatch(t, []string{"a5", "b2"}, chunks(l.query(&rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterStringContains, Key: "lang", Value: "r"}, 10, 4)))
		assert.ElementsMatch(t, []string{"a4", "b1"}, chunks(l.query(&rdsv1.KnowledgeBaseFilter{Op: rdsv1.KBFilterIn, Key: "lang", Value: []any{"en", "de"}}, 10, 4)))
	})

	t.Run("IterativeScanSetting", func(t *testing.T) {
		t.Log("fresh session: " + l.sql("BEGIN;\nSET LOCAL hnsw.iterative_scan = 'relaxed_order';\nSHOW hnsw.iterative_scan;\nROLLBACK;\nSELECT extversion FROM pg_extension WHERE extname = 'vector';"))
		t.Log("after vector is loaded: " + l.sql("SELECT '[1,2]'::vector;\nBEGIN;\nSET LOCAL hnsw.iterative_scan = 'relaxed_order';\nSHOW hnsw.iterative_scan;\nROLLBACK;"))
	})

	t.Run("RemoveSourceInBatches", func(t *testing.T) {
		req := rdsv1.KnowledgeBaseRemoveRequest{KnowledgeBaseSchemaRequest: l.schema(kbLiveRole, kbLiveDims), DataSourceID: kbLiveSourceA, BatchLimit: 1}
		total, calls := 0, 0
		for more := true; more; {
			removed, m, err := l.svc.RemoveKnowledgeBaseSource(ctx, l.account, l.db, req)
			require.NoError(t, err)
			require.LessOrEqual(t, removed, 1, "a batch of 1 removes at most one row")
			total += removed
			calls++
			more = m
			require.LessOrEqual(t, calls, 10, "the loop must end")
		}
		assert.Equal(t, 3, total)
		assert.Equal(t, 0, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-a'"))
		assert.Equal(t, 2, l.count("metadata->>'x-amz-bedrock-kb-data-source-id' = 'ds-b'"), "the other source's rows remain")
		removed, more, err := l.svc.RemoveKnowledgeBaseSource(ctx, l.account, l.db, req)
		require.NoError(t, err)
		assert.Zero(t, removed)
		assert.False(t, more)
	})
}
