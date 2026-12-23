package runtime

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-414: one token file entry, with a hash derived from a label so no credential is written down.
func tokenLine(id, label, role string) string {
	return fmt.Sprintf(`{"id":%q,"key_hash":%q,"role":%q}`, id, HashToken(label), role)
}

// WO-414: a token file that is unclear about who a key is stops the server.
func TestTokenFileIsStrict(t *testing.T) {
	refused := map[string]string{
		"padded id":              "[" + tokenLine(" worker-a", "1", "worker") + "]",
		"id with a space":        "[" + tokenLine("worker a", "1", "worker") + "]",
		"id starting with dash":  "[" + tokenLine("-worker", "1", "worker") + "]",
		"id too long":            "[" + tokenLine(strings.Repeat("a", 129), "1", "worker") + "]",
		"non-ASCII id":           "[" + tokenLine("wörker", "1", "worker") + "]",
		"unknown field":          `[{"id":"a","key_hash":"00","role":"worker","roles":["x"]}]`,
		"repeated key hash":      "[" + tokenLine("a", "1", "worker") + "," + tokenLine("b", "1", "operator") + "]",
		"one id, two roles":      "[" + tokenLine("a", "1", "worker") + "," + tokenLine("a", "2", "operator") + "]",
		"data after the list":    "[" + tokenLine("a", "1", "worker") + `] []`,
		"null instead of a list": "null",
		"one field twice":        `[{"id":"a","id":"b","key_hash":"00","role":"worker"}]`,
		"field twice, by case":   `[{"id":"a","key_hash":"00","role":"worker","Role":"operator"}]`,
		// JSON folds more than ASCII case: a long s still names key_hash
		"field twice, by fold": "[{\"id\":\"a\",\"key_hash\":\"00\",\"key_ha\u017fh\":\"11\",\"role\":\"worker\"}]",
	}
	for name, file := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseKeyStore([]byte(file)); err == nil {
				t.Errorf("accepted: %s", file)
			}
		})
	}

	accepted := "[" + tokenLine("codex/hivebus", "1", "worker") + "," +
		tokenLine("codex/hivebus", "2", "worker") + "," + // a second key, for rotation
		tokenLine("a.b_c:d@e-1", "3", "operator") + "]"
	keys, err := ParseKeyStore([]byte(accepted))
	if err != nil {
		t.Fatalf("a clear token file was refused: %v", err)
	}
	// Both keys of a rotation work and mean the same thing.
	for _, label := range []string{"1", "2"} {
		entry := keys.Lookup(label)
		if entry == nil || entry.ID != "codex/hivebus" || entry.Role != RoleWorker {
			t.Errorf("key %q resolves to %+v, want the worker codex/hivebus", label, entry)
		}
	}
}

// WO-414: an out-of-form ID in a request is the caller's mistake, not the server's.
func TestOutOfFormIDAnswersBadRequest(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	body := `{"agent_id":"a","installation_id":"i","session_id":"s1","participant_id":" padded",` +
		`"delivery_mode":"queued_delivery","session_status":"online","lease_expires_at":"2126-01-01T00:00:00Z"}`
	response := httptest.NewRecorder()
	NewHandler(st, nil, nil).ServeHTTP(response,
		httptest.NewRequest(http.MethodPost, "/v0/agents/sessions/register", strings.NewReader(body)))
	if response.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d: %s", response.Code, http.StatusBadRequest, response.Body.String())
	}
}
