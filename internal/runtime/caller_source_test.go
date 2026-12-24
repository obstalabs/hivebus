package runtime

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// WO-413@v2: the module root, seen from this package; every non-test file below it is scanned.
const moduleRoot = "../.."

// WO-413@v2: the one file that derives a caller from a token.
const callerFile = "internal/runtime/router/router.go"

// WO-413@v2: a caller is made in one place, from the token; a handler cannot invent one.
func TestOnlyTheRouteTableMakesACaller(t *testing.T) {
	constructors := []string{"LocalCaller", "OperatorCaller", "WorkerCaller"}
	made := 0
	forEachSourceFile(t, func(name string, files *token.FileSet, file *ast.File) {
		if strings.HasPrefix(name, "internal/store/") {
			return
		}
		ast.Inspect(file, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok || !slices.Contains(constructors, selector.Sel.Name) {
				return true
			}
			made++
			if name != callerFile {
				t.Errorf("%s: %s outside %s", files.Position(selector.Pos()), selector.Sel.Name, callerFile)
			}
			return true
		})
	})
	if made != len(constructors) {
		t.Errorf("caller constructions = %d, want one of each in the router", made)
	}
}

// WO-413@v2: parses every non-test Go file of the module.
func forEachSourceFile(t *testing.T, visit func(string, *token.FileSet, *ast.File)) {
	t.Helper()
	seen := 0
	err := filepath.WalkDir(moduleRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		name, err := filepath.Rel(moduleRoot, path)
		if err != nil {
			return err
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		seen++
		visit(filepath.ToSlash(name), files, file)
		return nil
	})
	if err != nil || seen == 0 {
		t.Fatalf("scan module sources: %d files, %v", seen, err)
	}
}
