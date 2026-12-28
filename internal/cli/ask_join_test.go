package cli

import (
	"net/http"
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
