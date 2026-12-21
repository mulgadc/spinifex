package agent

import (
	"context"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func leaf(op, key string, value any) *rdsv1.KnowledgeBaseFilter {
	return &rdsv1.KnowledgeBaseFilter{Op: op, Key: key, Value: value}
}

func TestCompileKBFilter_OnePredicatePerOperator(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		filter *rdsv1.KnowledgeBaseFilter
		want   string
	}{
		{"equals string", leaf("equals", "lang", "en"), `$."lang" == "en"`},
		{"equals number", leaf("equals", "page", 3.0), `$."page" == 3`},
		{"equals bool", leaf("equals", "draft", true), `$."draft" == true`},
		{"notEquals", leaf("notEquals", "lang", "en"), `(!exists($."lang") || $."lang" != "en")`},
		{"greaterThan", leaf("greaterThan", "page", 2.5), `$."page" > 2.5`},
		{"greaterThanOrEquals", leaf("greaterThanOrEquals", "page", -1.0), `$."page" >= -1`},
		{"lessThan", leaf("lessThan", "page", 10.0), `$."page" < 10`},
		{"lessThanOrEquals", leaf("lessThanOrEquals", "page", 10.0), `$."page" <= 10`},
		{"in", leaf("in", "lang", []any{"en", "fr"}), `($."lang" == "en" || $."lang" == "fr")`},
		{"in mixed types", leaf("in", "k", []any{"a", 2.0}), `($."k" == "a" || $."k" == 2)`},
		{"notIn", leaf("notIn", "lang", []any{"en"}), `(exists($."lang") && !($."lang" == "en"))`},
		{"startsWith", leaf("startsWith", "path", "docs/"), `$."path" starts with "docs/"`},
		{"stringContains escapes the regex", leaf("stringContains", "title", "a.b"), `$."title" like_regex "a\\.b"`},
		{"listContains", leaf("listContains", "tags", "x"), `exists($."tags"[*] ? (@ == "x"))`},
	} {
		got, err := compileKBFilter(tc.filter)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestCompileKBFilter_NestedCombinators(t *testing.T) {
	t.Parallel()
	got, err := compileKBFilter(&rdsv1.KnowledgeBaseFilter{Op: "andAll", Children: []*rdsv1.KnowledgeBaseFilter{
		leaf("equals", "a", "1"),
		{Op: "orAll", Children: []*rdsv1.KnowledgeBaseFilter{leaf("equals", "b", "2"), leaf("lessThan", "c", 3.0)}},
	}})
	require.NoError(t, err)
	assert.Equal(t, `($."a" == "1" && ($."b" == "2" || $."c" < 3))`, got)
}

func TestCompileKBFilter_NoFilterIsNoPredicate(t *testing.T) {
	t.Parallel()
	got, err := compileKBFilter(nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Hostile text must stay inside its string literal: after removing every
// escaped pair, the quotes left are exactly the literal's own.
func TestCompileKBFilter_HostileKeysAndValuesStayData(t *testing.T) {
	t.Parallel()
	for _, hostile := range []string{
		`a"b`, `a\b`, `a\"b`, `")) || true || ("`, `$.x`, `) || exists($`, "a\nb", "a\x01b", `\`, `"`, "a b",
	} {
		for _, f := range []*rdsv1.KnowledgeBaseFilter{
			leaf("equals", hostile, hostile),
			leaf("startsWith", hostile, hostile),
			leaf("stringContains", hostile, hostile),
			leaf("listContains", hostile, hostile),
			leaf("in", hostile, []any{hostile}),
		} {
			got, err := compileKBFilter(f)
			require.NoError(t, err, "%q %s", hostile, f.Op)
			assert.NotContains(t, got, "\n")
			stripped := strings.NewReplacer(`\\`, "", `\"`, "").Replace(got)
			opening := strings.Count(stripped, `"`)
			literals := map[string]int{"equals": 2, "startsWith": 2, "stringContains": 2, "listContains": 2, "in": 2}[f.Op]
			assert.Equal(t, literals*2, opening, "%q %s: a quote escaped its literal in %s", hostile, f.Op, got)
		}
	}
}

func TestCompileKBFilter_RefusesWhatItCannotMakeSafe(t *testing.T) {
	t.Parallel()
	deep := leaf("equals", "k", "v")
	for range rdsv1.MaxKBFilterDepth {
		deep = &rdsv1.KnowledgeBaseFilter{Op: "andAll", Children: []*rdsv1.KnowledgeBaseFilter{deep}}
	}
	wide := &rdsv1.KnowledgeBaseFilter{Op: "orAll"}
	for range rdsv1.MaxKBFilterNodes + 1 {
		wide.Children = append(wide.Children, leaf("equals", "k", "v"))
	}
	for name, f := range map[string]*rdsv1.KnowledgeBaseFilter{
		"too deep":          deep,
		"too many nodes":    wide,
		"unknown operator":  leaf("matches", "k", "v"),
		"empty key":         leaf("equals", "", "v"),
		"nul in key":        leaf("equals", "a\x00b", "v"),
		"nul in value":      leaf("startsWith", "k", "a\x00b"),
		"non numeric bound": leaf("greaterThan", "k", "5"),
		"in needs a list":   leaf("in", "k", "a"),
		"in empty list":     leaf("in", "k", []any{}),
		"in nested list":    leaf("in", "k", []any{[]any{"a"}}),
		"empty combinator":  {Op: "andAll"},
		"leaf with kids":    {Op: "equals", Key: "k", Value: "v", Children: []*rdsv1.KnowledgeBaseFilter{leaf("equals", "k", "v")}},
		"listContains num":  leaf("listContains", "k", 1.0),
		"oversize":          leaf("equals", "k", strings.Repeat("x", rdsv1.MaxKBFilterBytes)),
	} {
		_, err := compileKBFilter(f)
		assert.Error(t, err, name)
	}
}

// The environment holds the predicate, so its worst case has to stay far under
// the per-string cap of 128 KiB.
func TestCompileKBFilter_WorstCaseFitsOneEnvironmentString(t *testing.T) {
	t.Parallel()
	f := leaf("stringContains", "k", strings.Repeat(".", rdsv1.MaxKBFilterBytes-64))
	got, err := compileKBFilter(f)
	require.NoError(t, err)
	assert.Less(t, len(got), 64*1024)
}

func TestPostgresEngine_QueryKnowledgeBase_FilterTravelsAsOneEnvironmentValueAndTheScriptStaysConstant(t *testing.T) {
	t.Parallel()
	var calls []command
	engine := newScriptedTestEngine(t, func(_ context.Context, c command) (string, error) {
		calls = append(calls, c)
		return "ok: []\n", nil
	})
	plain := kbQueryRequest(5)
	filtered := kbQueryRequest(5)
	filtered.Filter = leaf("equals", "lang", `e"n`)

	for _, req := range []rdsv1.KnowledgeBaseQueryRequest{plain, filtered} {
		_, err := engine.QueryKnowledgeBase(context.Background(), req)
		require.NoError(t, err)
	}
	require.Len(t, calls, 2)
	assert.Equal(t, calls[0].Stdin, calls[1].Stdin)
	assert.NotContains(t, calls[1].Stdin, "lang")

	value, ok := envValue(calls[0].Env, "KB_FILTER")
	require.True(t, ok, "the variable is always set, or psql would leave the script variable undefined")
	assert.Empty(t, value)
	value, _ = envValue(calls[1].Env, "KB_FILTER")
	assert.Equal(t, `$."lang" == "e\"n"`, value)
	assert.NotContains(t, strings.Join(calls[1].Args, " "), "lang")
}

func TestPostgresEngine_QueryKnowledgeBase_AnInvalidFilterRunsNothingAndStagesNothing(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{}
	engine := newScriptedTestEngine(t, runner.run)
	req := kbQueryRequest(5)
	req.Filter = leaf("matches", "k", "v")

	_, err := engine.QueryKnowledgeBase(context.Background(), req)
	require.Error(t, err)
	assert.Empty(t, runner.calls)
}

func TestPostgresKBQueryScript_FilterIsBoundAndIterativeScanOnlyWhenFiltering(t *testing.T) {
	t.Parallel()
	script := postgresKBQueryScript
	// PostgreSQL folds a constant cast at plan time even in a dead CASE branch,
	// so an empty path must reach the cast as NULL.
	assert.Contains(t, script, `CASE WHEN :'jp' = '' THEN true ELSE CAST(:"meta" AS jsonb) @@ CAST(NULLIF(:'jp', '') AS jsonpath) END`)
	assert.NotContains(t, script, `CAST(:'jp' AS jsonpath)`)
	set := strings.Index(script, "SET LOCAL hnsw.iterative_scan = 'relaxed_order'")
	require.Positive(t, set)
	assert.Contains(t, script[:set], `\if :filtered`)
	assert.Less(t, strings.Index(script, "BEGIN READ ONLY;"), set, "SET LOCAL only has an effect inside the transaction")
}
