package outbound

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// WO-482@v1: Every redirect status is refused and the target gets nothing; other replies pass as they are.
func TestClientRefusesEveryRedirect(t *testing.T) {
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(target.Close)
	for _, status := range []int{300, 301, 302, 303, 307, 308} {
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/elsewhere?echo="+r.Header.Get("Authorization"), status)
		}))
		t.Cleanup(redirecting.Close)
		response, err := send(t, Client(nil), http.MethodPost, redirecting.URL, "made-up-marker")
		if err == nil {
			_ = response.Body.Close()
			t.Errorf("%d: the redirect was not refused", status)
			continue
		}
		message := err.Error()
		if !strings.Contains(message, "redirect") || !strings.Contains(message, strings.TrimPrefix(target.URL, "http://")) {
			t.Errorf("%d: %q does not name the redirect", status, message)
		}
		if strings.Contains(message, "made-up-marker") || strings.Contains(message, "elsewhere") {
			t.Errorf("%d: %q carries more of the redirect than scheme and host", status, message)
		}
	}
	if reached.Load() != 0 {
		t.Errorf("the redirect target got %d requests", reached.Load())
	}

	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	t.Cleanup(ok.Close)
	response, err := send(t, Client(nil), http.MethodGet, ok.URL, "made-up-marker")
	if err != nil || response.StatusCode != http.StatusNotFound {
		t.Fatalf("an ordinary reply: %v, %v; want the 404 as it is", response, err)
	}
	_ = response.Body.Close()
}

// WO-482@v1: send makes one request with a marker as its key.
func send(t *testing.T, client *http.Client, method, url, marker string) (*http.Response, error) {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+marker)
	return client.Do(request)
}

// WO-482@v1: No code outside this package makes its own HTTP client, or uses the default one: each would follow redirects.
func TestNoClientIsMadeElsewhere(t *testing.T) {
	files := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "outbound" || (strings.HasPrefix(name, ".") && name != "..") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		checked++
		ast.Inspect(source, func(node ast.Node) bool {
			if what := ownClient(node); what != "" {
				t.Errorf("%s: %s; use outbound.Client", files.Position(node.Pos()), what)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 20 {
		t.Fatalf("only %d files checked; the walk does not see the code", checked)
	}
}

// WO-482@v1: ownClient says how a piece of code gets an HTTP client of its own, or "" when it does not.
func ownClient(node ast.Node) string {
	switch node := node.(type) {
	case *ast.CompositeLit:
		if isHTTP(node.Type, "Client") {
			return "builds an http.Client"
		}
	case *ast.ValueSpec:
		if isHTTP(node.Type, "Client") {
			return "declares an http.Client value"
		}
	case *ast.CallExpr:
		if name, ok := node.Fun.(*ast.Ident); ok && name.Name == "new" && len(node.Args) == 1 && isHTTP(node.Args[0], "Client") {
			return "makes an http.Client"
		}
	case *ast.SelectorExpr:
		for _, shortcut := range []string{"DefaultClient", "Get", "Head", "Post", "PostForm"} {
			if isHTTP(node, shortcut) {
				return "uses http." + shortcut
			}
		}
	}
	return ""
}

// WO-482@v1: isHTTP reports whether an expression is the given name of net/http.
func isHTTP(expression ast.Expr, name string) bool {
	selector, ok := expression.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && pkg.Name == "http"
}
