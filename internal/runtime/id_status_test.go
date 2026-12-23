package runtime

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-414: every route that stores a new ID answers 400 when it is out of form.
func TestEveryIDWritingRouteAnswersBadRequest(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	handler := NewHandler(st, nil, nil)

	session := `{"agent_id":"a","installation_id":"i","session_id":"s/1","participant_id":"p",` +
		`"delivery_mode":"queued_delivery","session_status":"online","lease_expires_at":"2126-01-01T00:00:00Z"}`
	send := `{"message_id":"m","sender_session_id":"s","sender_participant_id":"p","body":"x",`
	for name, request := range map[string]struct{ path, body string }{
		// values the handler would trim or replace before the store sees them
		"send: padded handle":     {"/v0/agents/messages/send", send + `"target_handle":"rev "}`},
		"send: handle on channel": {"/v0/agents/messages/send", send + `"channel_id":"c","target_participant_id":"p","target_handle":" rev"}`},
		"send: repository unused": {"/v0/agents/messages/send", send + `"target_participant_id":"p","repository":"org/repo "}`},
		"send: overridden target": {"/v0/agents/messages/send", send + `"target_handle":"rev","target_participant_id":"a b"}`},
		"poll: padded capability": {"/v0/workers/poll", `{"worker_id":"w","capabilities":["go "]}`},
		"dispatch: padded capability": {"/v0/dispatch", `{"title":"t","task":"do","capability":"go ",` +
			`"sender":{"id":"p","session_id":"s"}}`},
		"dispatch: slash in sender session": {"/v0/dispatch", `{"title":"t","task":"do","capability":"go",` +
			`"sender":{"id":"p","session_id":"a/b"}}`},
		"dispatch: padded sender session": {"/v0/dispatch", `{"title":"t","task":"do","capability":"go",` +
			`"sender":{"id":"p","session_id":" s"}}`},
		"dispatch: blank target": {"/v0/dispatch", `{"title":"t","task":"do","capability":"go","target":"  ",` +
			`"sender":{"id":"p","session_id":"s"}}`},
		"signal: blank target": {"/v0/dispatch", `{"signal":"[hivebus] worker-a run tests","target":"  ",` +
			`"sender":{"id":"p","session_id":"s"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, request.path, strings.NewReader(request.body)))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "must be a valid") {
				t.Errorf("status = %d: %s", response.Code, response.Body.String())
			}
		})
	}
	for path, body := range map[string]string{
		"/v0/agents/sessions/heartbeat": session,
		"/v0/channels": `{"channel_id":"ops","display_name":"Ops","restricted":true,"allowed_participants":["a b"],` +
			`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		"/v0/agents/messages/send": `{"message_id":"m","sender_session_id":"s","sender_participant_id":"p",` +
			`"target_participant_id":"a b","body":"x"}`,
		"/v0/threads": `{"thread_id":"t","title":"x","status":"reported","customer_tier":"pro","source":"s",` +
			`"participants":[{"id":"a b","participant_type":"service","service":{"service_name":"n"}}],` +
			`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		"/v0/workers/poll":  `{"worker_id":"a b"}`,
		"/v0/workers/claim": `{"worker_id":"a b","task_message_id":"m"}`,
	} {
		t.Run(path, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "must be a valid") {
				t.Errorf("status = %d: %s", response.Code, response.Body.String())
			}
		})
	}
}
