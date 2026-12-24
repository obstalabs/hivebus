package runtime

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// WO-424@v2: a signed worker key is refused and the answer says what to use; an operator's is unchanged
func TestAuthRefusesSignedWorkerKeys(t *testing.T) {
	keys, privateKey := mustSignedTestKeyStore(t)
	handler := NewHandler(openTestStore(t), openTestArtifactStore(t), keys)

	signed := func(role Role) string {
		return mustSignedToken(t, privateKey, SignedTokenClaims{
			Subject: "someone", Role: role, ExpiresAt: time.Now().Add(time.Hour).Unix(),
		})
	}
	ask := func(key string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/v0/agents/sessions/missing/inbox", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	code, reply := ask(signed(RoleWorker))
	if code != http.StatusUnauthorized || !strings.Contains(reply, "token file") {
		t.Errorf("signed worker key = %d %s, want 401 naming the token file", code, reply)
	}
	// an unverified key learns nothing about worker keys
	if code, reply := ask(signed(RoleWorker) + "tampered"); code != http.StatusUnauthorized ||
		strings.Contains(reply, "token file") {
		t.Errorf("tampered worker key = %d %s, want the plain refusal", code, reply)
	}
	// nor does a key outside its dates
	expired := mustSignedToken(t, privateKey, SignedTokenClaims{
		Subject: "someone", Role: RoleWorker, ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	})
	if code, reply := ask(expired); code != http.StatusUnauthorized || strings.Contains(reply, "token file") {
		t.Errorf("expired worker key = %d %s, want the plain refusal", code, reply)
	}
	if code, reply := ask(signed(RoleOperator)); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Errorf("signed operator key = %d %s", code, reply)
	}
}
