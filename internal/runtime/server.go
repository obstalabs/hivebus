package runtime

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-22: the JSON shape of an error reply
type errorResponse struct {
	Error string `json:"error"`
}

// WO-22: confirms which message was appended
type appendEnvelopeResponse struct {
	Status    string `json:"status"`
	ThreadID  string `json:"thread_id"`
	MessageID string `json:"message_id"`
}

// WO-22: the dependencies shared by all handlers
type server struct {
	store      *store.Store
	artifacts  *artifact.Store
	workOrders WorkOrderBridge
	syncHooks  map[string]ExecutionSyncHook
	now        func() time.Time // WO-161: test-only clock hook for exact HTTP fixtures.
	keys       *KeyStore        // WO-420@v2: what the token file grants a worker an operator acts for.
}

// WO-22: builds the API handler over the event store
func NewHandler(st *store.Store, artifacts *artifact.Store, keys *KeyStore) http.Handler {
	return NewHandlerWithOptions(st, artifacts, keys, HandlerOptions{})
}

// WO-2: wires every route, with role guards on the API
func NewHandlerWithOptions(
	st *store.Store,
	artifacts *artifact.Store,
	keys *KeyStore,
	options HandlerOptions,
) http.Handler {
	now := options.Now
	if now == nil {
		now = currentTime
	}
	srv := &server{
		store:      st,
		artifacts:  artifacts,
		workOrders: options.WorkOrders,
		syncHooks:  options.SyncHooks,
		now:        now,
		keys:       keys,
	}
	// WO-413@v2: the router owns the mux and guards what is registered on it.
	api := newRouter(keys)
	api.Health(srv.handleHealthz)
	api.Operator("POST /v0/channels", srv.handleUpsertChannel)
	api.Operator("GET /v0/channels/{channelID}", srv.handleGetChannel)
	api.Operator("POST /v0/agents/messages/send", srv.handleSendAgentMessage)
	api.Operator("GET /v0/agents/messages/{messageID}", srv.handleGetAgentMessage)
	api.Operator("POST /v0/intake/nullbot", srv.handleNullbotIntake)
	api.Operator("POST /v0/dispatch", srv.handleDispatch)
	api.Operator("GET /v0/dispatch/{threadID}/resume", srv.handleDispatchResume)
	api.Operator("POST /v0/threads", srv.handleCreateThread)
	api.Operator("GET /v0/threads/{threadID}", srv.handleGetThread)
	api.Operator("GET /v0/threads/{threadID}/recovery", srv.handleThreadRecovery)
	api.Operator("POST /v0/threads/{threadID}/promote", srv.handlePromoteThread)
	api.Operator("POST /v0/threads/{threadID}/clarifications/response", srv.handleClarificationResponse)
	// WO-206@v2: watch streams the same thread the GET above returns, so it needs the same operator role.
	api.Operator("GET /v0/threads/{threadID}/watch", srv.handleWatchThread)
	api.Operator("POST /v0/threads/{threadID}/messages", srv.handleAppendEnvelope)
	api.Operator("GET /v0/workers/{workerID}/capabilities", srv.handleListWorkerCapabilities)
	api.Operator("POST /v0/workers/{workerID}/capabilities/{capabilityID}/approve", srv.handleApproveWorkerCapability)

	// WO-413@v2: every worker route comes from the one table.
	api.Worker(srv.workerRoutes())

	return api
}

// WO-22: health reflects whether the store answers
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// WO-22: validates and stores a new thread
func (s *server) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	var thread model.Thread
	if err := decodeJSON(r.Body, &thread); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	snapshot, err := s.store.AppendThread(r.Context(), thread)
	switch {
	case errors.Is(err, store.ErrDuplicateThread):
		writeError(w, http.StatusConflict, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusCreated, snapshot)
	}
}

// WO-22: returns a thread rebuilt from its events
func (s *server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.store.LoadThread(r.Context(), r.PathValue("threadID"))
	switch {
	case errors.Is(err, store.ErrThreadNotFound):
		writeError(w, http.StatusNotFound, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, snapshot)
	}
}

// WO-22: an envelope must be valid and match the thread in the path
func (s *server) handleAppendEnvelope(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("threadID")

	var envelope model.Envelope
	if err := decodeJSON(r.Body, &envelope); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	if strings.TrimSpace(envelope.ThreadID) == "" {
		envelope.ThreadID = threadID
	}
	if envelope.ThreadID != threadID {
		writeError(w, http.StatusBadRequest, errors.New("thread_id does not match request path"))
		return
	}
	if err := store.ValidateThreadAppendEnvelope(envelope); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	err := s.store.AppendEnvelope(r.Context(), envelope)
	switch {
	case errors.Is(err, store.ErrThreadNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrDuplicateMessage), errors.Is(err, store.ErrDuplicateIdempotencyKey):
		writeError(w, http.StatusConflict, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusAccepted, appendEnvelopeResponse{
			Status:    "accepted",
			ThreadID:  envelope.ThreadID,
			MessageID: envelope.MessageID,
		})
	}
}

// WO-22: rejects unknown fields and trailing data
func decodeJSON(body io.ReadCloser, target any) error {
	defer func() {
		_ = body.Close()
	}()

	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain a single json object")
		}
		return err
	}

	return nil
}

// WO-22: separates caller mistakes from server faults
func isInputError(err error) bool {
	if err == nil {
		return false
	}

	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "required") ||
		strings.Contains(lower, "expected") ||
		strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "duplicate") ||
		strings.Contains(lower, "deadline must") ||
		strings.Contains(lower, "must be a") ||
		strings.Contains(lower, "must match") ||
		strings.Contains(lower, "must be positive") ||
		strings.Contains(lower, "transition") ||
		strings.Contains(lower, "invalid")
}

// WO-22: reports errors as JSON
func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, errorResponse{Error: err.Error()})
}

// WO-22: writes a JSON reply with its content type
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = encodeJSON(w, value)
}

// WO-423@v3: the one reply encoding, for a reply that is built before it is sent.
func encodeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// WO-423@v3: sends a reply that is already encoded.
func writeJSONBytes(w http.ResponseWriter, status int, reply []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_, _ = w.Write(reply)
}

// WO-23: server timestamps are UTC
func currentTime() time.Time {
	return time.Now().UTC()
}

// WO-161: tests can fix the server clock
func (s *server) currentTime() time.Time {
	if s == nil || s.now == nil {
		return currentTime()
	}
	return s.now().UTC()
}
