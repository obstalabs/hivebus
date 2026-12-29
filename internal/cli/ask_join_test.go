package cli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-519@v3: what a server says to the asker's read before its query: no session, then its own
func readBeforeTheQuery(t *testing.T, w http.ResponseWriter, registered bool) {
	t.Helper()
	if !registered {
		w.WriteHeader(http.StatusNotFound)
		writeJSONResponse(t, w, map[string]string{"error": store.ErrAgentSessionNotFound.Error()})
		return
	}
	writeJSONResponse(t, w, map[string]any{
		"session":  map[string]string{"session_id": "asker-session", "participant_id": "architect/agent"},
		"messages": []any{},
	})
}

// WO-108@v2: the fakes of ask's tests take the acknowledgement of an accepted reply
func acceptingAcknowledgements(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deliver") {
			w.WriteHeader(http.StatusOK)
			return
		}
		handler.ServeHTTP(w, r)
	})
}
