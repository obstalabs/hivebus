package runtime

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-433@v2: a write that waited out the busy limit is answered plainly, not with the database's words
func TestAWriteThatCannotGetTheLockSaysBusy(t *testing.T) {
	handler, _, path := newUploadHandler(t)
	other, err := sql.Open("sqlite", path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	held, err := other.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	send := marshalJSON(t, sendAgentMessageRequest{MessageID: "m", SenderSessionID: "s",
		SenderParticipantID: "a", TargetParticipantID: "b", Body: "text"})

	rec := serveAs(handler, http.MethodPost, "/v0/agents/messages/send", "operator-secret", send)
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "nothing was stored") ||
		strings.Contains(body, "SQLITE") || strings.Contains(body, "locked") {
		t.Errorf("send while the database is held = %d %s, want a plain 503", rec.Code, body)
	}
	// reading an inbox takes no write lock, so a writer does not keep a reader waiting
	register := marshalJSON(t, model.AgentSessionPayload{AgentID: "r", InstallationID: "local", SessionID: "rs",
		ParticipantID: "r", DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
		LeaseExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339)})
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	serveAs(handler, http.MethodPost, "/v0/agents/sessions/register", "worker-secret", register)
	if held, err = other.BeginTx(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	read := serveAs(handler, http.MethodGet, "/v0/agents/sessions/rs/inbox", "worker-secret", nil)
	if read.Code != http.StatusOK || time.Since(began) > time.Second {
		t.Errorf("inbox while another writes = %d after %s %s", read.Code, time.Since(began), read.Body)
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	rec = serveAs(handler, http.MethodPost, "/v0/agents/messages/send", "operator-secret", send)
	if rec.Code != http.StatusCreated {
		t.Errorf("control: the same send afterwards = %d %s", rec.Code, rec.Body)
	}
}
