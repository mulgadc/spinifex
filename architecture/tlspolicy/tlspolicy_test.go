// Package tlspolicy checks that every tls.Config literal in production code
// requires TLS 1.3 and the pinned key-exchange list, so a new TLS server or
// client cannot fall back to library defaults unnoticed.
package tlspolicy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const repoRoot = "../.."

// exemption names one tls.Config literal: its file, its scope (enclosing
// function, or variable name at package level) and its ordinal in that scope.
// The list only shrinks: each entry must match a non-compliant literal.
type exemption struct {
	File, Scope string
	Index       int
	Reason      string
}

var exemptions = []exemption{
	{File: "spinifex/agents/elbv2/healthcheck.go", Scope: "probeHTTP", Index: 0, Reason: "target health checks reach customer instances; AWS health checks accept TLS 1.2 targets"},
	{File: "spinifex/runtime/roles/vpcd/nlb_prober.go", Scope: "checkTarget", Index: 0, Reason: "target health checks reach customer instances; AWS health checks accept TLS 1.2 targets"},
	{File: "spinifex/providers/object/s3compat/store.go", Scope: "finalTransport", Index: 0, Reason: "operator-configured S3 endpoint outside Mulga; TLS 1.3 is a follow-up (mulga-qvg08)"},
	{File: "spinifex/operator/imagecatalog/images.go", Scope: "fetchExpectedDigest", Index: 0, Reason: "image download hosts outside Mulga; TLS 1.3 is a follow-up (mulga-qvg08)"},
	{File: "spinifex/operator/cli/admin_remote.go", Scope: "adminHTTPClient", Index: 0, Reason: "operator-supplied --endpoint may sit behind a proxy outside Mulga; TLS 1.3 is a follow-up (mulga-qvg08)"},
}

type literal struct {
	file, scope string
	index       int
	pos         token.Position
	ok          bool
}

func TestTLSConfigsRequireTLS13(t *testing.T) {
	lits := scan(t, repoRoot)
	if len(lits) == 0 {
		t.Fatal("found no tls.Config literals; the scan root is wrong")
	}
	used := make([]bool, len(exemptions))
	for _, l := range lits {
		if l.ok {
			continue
		}
		if i := exemptionFor(l); i >= 0 {
			used[i] = true
			continue
		}
		t.Errorf("%s:%d: tls.Config #%d in %s: set MinVersion: tls.VersionTLS13 and CurvePreferences: tlsconfig.Curves", l.file, l.pos.Line, l.index, l.scope)
	}
	for i, e := range exemptions {
		if !used[i] {
			t.Errorf("exemption %s %s #%d matches no non-compliant tls.Config; delete or correct it", e.File, e.Scope, e.Index)
		}
	}
}

func exemptionFor(l literal) int {
	for i, e := range exemptions {
		if e.File == l.file && e.Scope == l.scope && e.Index == l.index {
			return i
		}
	}
	return -1
}

func skipDir(name string) bool {
	switch name {
	case "testdata", "tests", "testkit", "scripts", "vendor", "node_modules":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasSuffix(name, "test")
}

func scan(t *testing.T, root string) []literal {
	t.Helper()
	var out []literal
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, literalsIn(fset, f, filepath.ToSlash(rel))...)
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s: %v", root, err)
	}
	return out
}

func literalsIn(fset *token.FileSet, f *ast.File, rel string) []literal {
	var out []literal
	collect := func(n ast.Node, scope string) {
		index := 0
		ast.Inspect(n, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok || !isSel(cl.Type, "tls", "Config") {
				return true
			}
			out = append(out, literal{file: rel, scope: scope, index: index, pos: fset.Position(cl.Pos()), ok: compliant(cl)})
			index++
			return true
		})
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			collect(d, funcScope(d))
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				collect(spec, specScope(spec))
			}
		}
	}
	return out
}

// funcScope qualifies a method with its receiver type, so two methods of the
// same name in one file are distinct scopes.
func funcScope(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if idx, ok := t.(*ast.IndexExpr); ok {
		t = idx.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

func specScope(spec ast.Spec) string {
	switch sp := spec.(type) {
	case *ast.ValueSpec:
		names := make([]string, len(sp.Names))
		for i, n := range sp.Names {
			names[i] = n.Name
		}
		return "var " + strings.Join(names, ",")
	case *ast.TypeSpec:
		return "type " + sp.Name.Name
	}
	return "package scope"
}

func compliant(cl *ast.CompositeLit) bool {
	var minOK, curvesOK bool
	for _, e := range cl.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "MinVersion":
			minOK = isSel(kv.Value, "tls", "VersionTLS13")
		case "CurvePreferences":
			curvesOK = isSel(kv.Value, "tlsconfig", "Curves")
		}
	}
	return minOK && curvesOK
}

func isSel(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkg && sel.Sel.Name == name
}

// TestScannerKeysEachLiteral checks the scanner on a known source: a
// package-level literal, two literals in one function and a method literal.
func TestScannerKeysEachLiteral(t *testing.T) {
	const src = `package p

import "crypto/tls"

var base = &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves}

func two() {
	_ = tls.Config{MinVersion: tls.VersionTLS13}
	_ = &tls.Config{CurvePreferences: tlsconfig.Curves, MinVersion: tls.VersionTLS13}
}

type dialer struct{}

func (*dialer) conf() *tls.Config { return &tls.Config{} }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	type key struct {
		scope string
		index int
		ok    bool
	}
	var got []key
	for _, l := range literalsIn(fset, f, "p.go") {
		got = append(got, key{l.scope, l.index, l.ok})
	}
	want := []key{{"var base", 0, true}, {"two", 0, false}, {"two", 1, true}, {"dialer.conf", 0, false}}
	if len(got) != len(want) {
		t.Fatalf("literals = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("literal %d = %v, want %v", i, got[i], want[i])
		}
	}
}
