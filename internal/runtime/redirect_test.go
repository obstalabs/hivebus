package runtime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/obstalabs/hivebus/internal/work"
)

// WO-482@v1: the ledger bridge follows no redirect: the server it points to gets nothing and the key is not printed
func TestLedgerBridgeFollowsNoRedirect(t *testing.T) {
	const marker = "made-up-marker"
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"wo":{"project":"p","id":1}}`)
	}))
	t.Cleanup(target.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/wo", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	bridge, err := NewWorkledgerHTTPBridge(redirecting.URL, marker)
	if err != nil {
		t.Fatal(err)
	}
	draft := work.Draft{WorkledgerProject: "p", SourceThreadID: "t", DiagnosisDigest: "d"}
	_, err = bridge.CreateWorkOrder(context.Background(), draft)
	switch {
	case err == nil || !strings.Contains(err.Error(), "redirects are not followed"):
		t.Errorf("create = %v, want the redirect refused and named", err)
	case strings.Contains(err.Error(), marker):
		t.Errorf("the error prints the key: %v", err)
	}
	if got := reached.Load(); got != 0 {
		t.Errorf("the server the redirect points to got %d requests", got)
	}
}
