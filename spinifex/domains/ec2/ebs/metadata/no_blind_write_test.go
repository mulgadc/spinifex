package ebsmetadata

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blindVolumeWrites names each function in file that writes an object with no
// condition and builds a volume document key: it calls VolumeKey, uses
// volumePrefix, or holds a literal under that prefix.
func blindVolumeWrites(fset *token.FileSet, file *ast.File) []string {
	var found []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		var write token.Pos
		volumeKey := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				switch name := calledName(n.Fun); {
				case name == "PutObject" || (file.Name.Name == "ebsmetadata" && name == "put"):
					if write == token.NoPos {
						write = n.Pos()
					}
				case name == "VolumeKey":
					volumeKey = true
				}
			case *ast.Ident:
				if n.Name == "volumePrefix" {
					volumeKey = true
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, volumePrefix) {
					volumeKey = true
				}
			}
			return true
		})
		if write != token.NoPos && volumeKey {
			found = append(found, fset.Position(write).String()+" in "+fn.Name.Name)
		}
	}
	return found
}

func calledName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "no go.mod above the test")
		dir = parent
	}
}

func TestBlindVolumeWrites_FindsAPlantedWrite(t *testing.T) {
	const src = `package ebsmetadata
func (s *Store) PutVolume(ctx context.Context, v Volume) error {
	key, _ := VolumeKey(v.TenantID, v.VolumeID)
	return s.put(ctx, key, nil)
}
func blind(store objectstore.ObjectStore) {
	store.PutObject(ctx, &s3.PutObjectInput{Key: aws.String("spinifex/ebsmetadata/v2/volumes/1/vol-1.json")})
}
func guarded(c objectstore.ConditionalPutter) {
	key, _ := VolumeKey("1", "vol-1")
	c.PutObjectIf(ctx, &s3.PutObjectInput{Key: &key}, cond)
}
func snapshot(s *Store) { s.put(ctx, "spinifex/ebsmetadata/v2/snapshots/x", nil) }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "planted.go", src, 0)
	require.NoError(t, err)
	found := blindVolumeWrites(fset, file)
	require.Len(t, found, 2)
	assert.Contains(t, found[0], "PutVolume")
	assert.Contains(t, found[1], "blind")
}

// Verifies: ADR-0003:S7. Every volume document write is conditional, so no
// writer can replace a deleting document or an attachment it did not read.
func TestS7_NoBlindVolumeDocumentWrite(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		found = append(found, blindVolumeWrites(fset, file)...)
		return nil
	})
	require.NoError(t, err)
	assert.Emptyf(t, found,
		"ADR-0003:S7: these write a volume document with no condition and can overwrite a deleting document or a newer attachment (fix: write through Store.CreateVolume or Store.UpdateVolume):\n%s",
		strings.Join(found, "\n"))
}
