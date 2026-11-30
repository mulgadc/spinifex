package gwsign

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	gwsignImport   = "github.com/mulgadc/spinifex/internal/gwsign"
	v1SignerImport = "github.com/aws/aws-sdk-go/aws/signer/v4"
)

// tlsBuildingImports are the imports a package needs to build its own gateway
// TLS client. A package that signs with gwsign gets its client from
// GatewayHTTPClient instead.
var tlsBuildingImports = []string{"crypto/x509", "github.com/mulgadc/bluebottle/pkg/tlsconfig"}

// onVMPrefixes hold the code that runs inside guest VMs. The TLS rule applies
// only there; host tools such as the operator CLI have their own TLS needs.
var onVMPrefixes = []string{"internal/", "spinifex/agents/", "cmd/"}

// ownTLSClientAllowed lists gwsign users that keep their own TLS client.
var ownTLSClientAllowed = map[string]string{
	"internal/sqsworkergw": "it trusts only CA bytes from the worker config and refuses redirects",
}

// guardViolations walks the module at root and returns one line for each
// package that breaks the signer or gateway TLS client rule.
func guardViolations(t *testing.T, root string) []string {
	t.Helper()
	pkgImports := map[string]map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == "tests" || name == "testdata" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if pkgImports[rel] == nil {
			pkgImports[rel] = map[string]bool{}
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			pkgImports[rel][p] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	var out []string
	for pkg, imps := range pkgImports {
		if imps[v1SignerImport] {
			out = append(out, pkg+": imports the aws-sdk-go v1 signer; sign with gwsign")
		}
		onVM := slices.ContainsFunc(onVMPrefixes, func(p string) bool { return strings.HasPrefix(pkg+"/", p) })
		if !onVM || !imps[gwsignImport] {
			continue
		}
		if _, ok := ownTLSClientAllowed[pkg]; ok {
			continue
		}
		for _, imp := range tlsBuildingImports {
			if imps[imp] {
				out = append(out, pkg+": imports "+imp+"; build the gateway client with gwsign.GatewayHTTPClient")
			}
		}
	}
	slices.Sort(out)
	return out
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// TestGatewayClientGuard keeps the on-VM gateway clients on gwsign: no
// aws-sdk-go v1 signer, and no gwsign user builds its own gateway TLS client.
func TestGatewayClientGuard(t *testing.T) {
	root := moduleRoot(t)
	if _, err := os.Stat(filepath.Join(root, "internal", "gwsign")); err != nil {
		t.Fatalf("module root %s has no internal/gwsign: %v", root, err)
	}
	for _, v := range guardViolations(t, root) {
		t.Error(v)
	}
}

func TestGatewayClientGuard_FindsViolations(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/ownclient/a.go", "package ownclient\nimport _ \""+gwsignImport+"\"\n")
	write("internal/ownclient/b.go", "package ownclient\nimport _ \"crypto/x509\"\n")
	write("internal/v1signer/a.go", "package v1signer\nimport _ \""+v1SignerImport+"\"\n")
	write("internal/nogateway/a.go", "package nogateway\nimport _ \"crypto/x509\"\n")
	write("internal/sqsworkergw/a.go", "package sqsworkergw\nimport (\n_ \""+gwsignImport+"\"\n_ \"crypto/x509\"\n)\n")
	write("internal/testonly/a_test.go", "package testonly\nimport _ \""+v1SignerImport+"\"\n")
	write("spinifex/operator/cli/a.go", "package cli\nimport (\n_ \""+gwsignImport+"\"\n_ \"crypto/x509\"\n)\n")
	write("tests/e2e/a.go", "package e2e\nimport _ \""+v1SignerImport+"\"\n")

	got := guardViolations(t, root)
	want := []string{
		"internal/ownclient: imports crypto/x509; build the gateway client with gwsign.GatewayHTTPClient",
		"internal/v1signer: imports the aws-sdk-go v1 signer; sign with gwsign",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("violations:\n got %q\nwant %q", got, want)
	}
}
