package metacopy

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestGetIfChangedOnlyAFoldersCheck holds the premise doGetIfChanged keeps
// every body on (MC-42, T189): in the module's code, GetIfChanged is asked
// only by the filesystem's folder check (icbfs's Revalidate), of the
// folder's .metadata and of its block, and passed on only by the copy
// itself and by stores that forward it. A file's content is never kept,
// so a new caller of GetIfChanged of anything else must mark its reads as
// metadata or not come through the copy; this test is where it finds out.
func TestGetIfChangedOnlyAFoldersCheck(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the module's root: %v", err)
	}
	// The calls allowed, by file (from the root) and enclosing function,
	// with the key argument each passes.
	allowed := map[string]bool{
		"internal/icbfs/filesystem.go Revalidate metadataObjectKey(key)": true,
		"internal/icbfs/filesystem.go Revalidate key":                    true,
		// The copy's own requests below it: the folder's check passed on,
		// and a held row's check by doGet (a body held is metadata).
		"internal/metacopy/store.go doGetIfChanged key": true,
		"internal/metacopy/store.go doGet key":          true,
	}
	var found []string
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := e.Name()
		if e.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "third_party" || name == "vendor") {
				return filepath.SkipDir
			}
			if rel, _ := filepath.Rel(root, p); filepath.ToSlash(rel) == "internal/objstore/storetest" || filepath.ToSlash(rel) == "internal/testutil" {
				return filepath.SkipDir // tests' code: a store's own conformance tests, not the copy's callers
			}
			if p != root {
				if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
					return filepath.SkipDir // another module
				}
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "GetIfChanged" {
					return true
				}
				if fn.Name.Name == "GetIfChanged" {
					return true // a store forwarding the call it was asked
				}
				arg := "?"
				if len(call.Args) >= 2 {
					var b strings.Builder
					printer.Fprint(&b, fset, call.Args[1])
					arg = b.String()
				}
				found = append(found, rel+" "+fn.Name.Name+" "+arg)
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(found)
	seen := map[string]bool{}
	for _, c := range found {
		seen[c] = true
		if !allowed[c] {
			t.Errorf("GetIfChanged asked at %s: not a folder's check of its block or .metadata", c)
		}
	}
	for _, want := range []string{
		"internal/icbfs/filesystem.go Revalidate metadataObjectKey(key)",
		"internal/icbfs/filesystem.go Revalidate key",
	} {
		if !seen[want] {
			t.Errorf("the folder's check %q not found: has Revalidate moved?", want)
		}
	}
}
