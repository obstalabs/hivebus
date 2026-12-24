package runtime

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-20: an unread directed message expires after an hour unless told otherwise
const defaultAgentMessageTTL = time.Hour

// WO-20: returns the stored session to the agent that registered
type registerAgentSessionResponse struct {
	Status  string             `json:"status"`
	Session store.AgentSession `json:"session"`
}

// WO-20: the fields an agent supplies to message another
type sendAgentMessageRequest struct {
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	TargetHandle        string `json:"target_handle,omitempty"` // WO-174: preferred stable route key; resolved server-side.
	Repository          string `json:"repository,omitempty"`    // WO-174: optional scope for role handles.
	ChannelID           string `json:"channel_id,omitempty"`
	Body                string `json:"body"`
	TTLSeconds          int    `json:"ttl_seconds,omitempty"`
}

// WO-20: confirms queuing with a delivery receipt
type sendAgentMessageResponse struct {
	Status  string                       `json:"status"`
	Message store.AgentMessage           `json:"message"`
	Receipt model.DeliveryReceiptPayload `json:"receipt"`
}

// WO-21: echoes the channel as stored
type upsertChannelResponse struct {
	Status  string        `json:"status"`
	Channel model.Channel `json:"channel"`
}

// WO-20: a session's pending messages
type inboxResponse struct {
	Status   string                     `json:"status"`
	Session  store.AgentSession         `json:"session"`
	Messages []store.AgentMessageRecord `json:"messages"`
}

// WO-20: names the session acknowledging the message
type deliverAgentMessageRequest struct {
	SessionID string `json:"session_id"`
}

// WO-20: confirms delivery with a receipt
type deliverAgentMessageResponse struct {
	Status  string                       `json:"status"`
	Message store.AgentMessage           `json:"message"`
	Receipt model.DeliveryReceiptPayload `json:"receipt"`
}

// WO-20: registers an agent session
// WO-413@v2: the route table supplies the caller.
func (s *server) handleRegisterAgentSession(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var payload model.AgentSessionPayload
	if err := decodeJSON(r.Body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	session, err := s.store.RegisterAgentSession(
		r.Context(), caller,
		payload,
		model.MessageTypeAgentSessionRegistered,
		s.currentTime(),
	)
	switch {
	case err != nil && writeSessionError(w, err):
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusCreated, registerAgentSessionResponse{
			Status:  "registered",
			Session: session,
		})
	}
}

// WO-20: a heartbeat keeps the session online
// WO-413@v2: the route table supplies the caller.
func (s *server) handleHeartbeatAgentSession(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var payload model.AgentSessionPayload
	if err := decodeJSON(r.Body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	session, err := s.store.RegisterAgentSession(
		r.Context(), caller,
		payload,
		model.MessageTypeAgentSessionHeartbeat,
		s.currentTime(),
	)
	switch {
	case err != nil && writeSessionError(w, err):
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, registerAgentSessionResponse{
			Status:  "heartbeat",
			Session: session,
		})
	}
}

// WO-415@v2: the refusals register and heartbeat share; false leaves err to the caller.
func writeSessionError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, store.ErrNotCallerParticipant):
		writeError(w, http.StatusForbidden, err)
	case errors.Is(err, store.ErrSessionInUse):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrAgentSessionNotFound):
		writeError(w, http.StatusNotFound, err)
	default:
		return false
	}
	return true
}

// WO-20: queues a directed message and returns a receipt
func (s *server) handleSendAgentMessage(w http.ResponseWriter, r *http.Request) {
	var request sendAgentMessageRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	ttl := defaultAgentMessageTTL
	if request.TTLSeconds > 0 {
		ttl = time.Duration(request.TTLSeconds) * time.Second
	}

	now := s.currentTime()
	// WO-414: checked as sent, because some of these are replaced or dropped before the store sees them.
	if err := model.ValidateIDs(
		model.IDCheck{Field: "target_participant_id", Value: request.TargetParticipantID},
		model.IDCheck{Field: "target_handle", Value: request.TargetHandle, Kind: model.IDKindLabel},
		model.IDCheck{Field: "repository", Value: request.Repository, Kind: model.IDKindLabel},
	); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	targetHandle := request.TargetHandle
	targetRepository := request.Repository
	targetParticipantID := request.TargetParticipantID
	var resolution *store.ResolvedTargetHandle
	// WO-174: resolve a stable handle to the freshest-live participant only on a
	// DIRECTED send (no channel_id). A channel/broadcast send never rebinds its
	// route by handle — a stray target_handle there is metadata, not routing
	// authority (mirrors the NR directed-only boundary; OSS has no ask channel).
	// WO-421@v2: the participant now comes from the token file, not from who is live or claims the handle.
	if targetHandle != "" && strings.TrimSpace(request.ChannelID) == "" {
		holder, err := s.keys.resolveHandle(targetHandle, targetRepository)
		if err != nil {
			writeTargetHandleError(w, err)
			return
		}
		targetParticipantID = holder
		resolution = &store.ResolvedTargetHandle{ParticipantID: holder}
	}

	input := store.AgentMessageInput{
		MessageID:           request.MessageID,
		SenderSessionID:     request.SenderSessionID,
		SenderParticipantID: request.SenderParticipantID,
		TargetParticipantID: targetParticipantID,
		ChannelID:           request.ChannelID,
		Body:                request.Body,
		TTL:                 ttl,
	}
	if resolution != nil {
		// WO-175: persist resolution provenance with the queued message, not only
		// on the immediate HTTP response.
		input.TargetHandle = targetHandle
		input.Repository = targetRepository
		input.ResolvedTargetParticipantID = resolution.ParticipantID
		input.ResolutionMode = store.ResolutionModeServerSideHandle
		if ignored := strings.TrimSpace(request.TargetParticipantID); ignored != "" && ignored != resolution.ParticipantID {
			input.IgnoredTargetParticipantID = ignored
		}
	}

	record, err := s.store.QueueAgentMessage(r.Context(), input, now)
	switch {
	case errors.Is(err, store.ErrChannelNotFound):
		writeError(w, http.StatusNotFound, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		receipt := queuedReceipt(record)
		writeJSON(w, http.StatusCreated, sendAgentMessageResponse{
			Status:  "queued",
			Message: record.Message,
			Receipt: receipt,
		})
	}
}

// writeTargetHandleError maps a WO-174 resolution failure to its wire code.
// WO-174: each handle resolution failure gets its status
func writeTargetHandleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrTargetHandleNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrTargetHandleNotLive):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrTargetHandleAmbiguous):
		writeError(w, http.StatusConflict, err)
	default:
		writeError(w, http.StatusInternalServerError, err)
	}
}

// WO-21: operators create or change channel rules
func (s *server) handleUpsertChannel(w http.ResponseWriter, r *http.Request) {
	var channel model.Channel
	if err := decodeJSON(r.Body, &channel); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	now := s.currentTime()
	if channel.CreatedAt.IsZero() {
		channel.CreatedAt = now
	}
	if channel.UpdatedAt.IsZero() || channel.UpdatedAt.Before(channel.CreatedAt) {
		channel.UpdatedAt = now
	}

	stored, err := s.store.UpsertChannel(r.Context(), channel)
	switch {
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusCreated, upsertChannelResponse{
			Status:  "stored",
			Channel: stored,
		})
	}
}

// WO-21: reads one channel's rules
func (s *server) handleGetChannel(w http.ResponseWriter, r *http.Request) {
	channel, err := s.store.LoadChannel(r.Context(), r.PathValue("channelID"))
	switch {
	case errors.Is(err, store.ErrChannelNotFound):
		writeError(w, http.StatusNotFound, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, channel)
	}
}

// WO-20: shows waiting messages without consuming them
// WO-413@v2: the route table supplies the caller.
func (s *server) handlePeekAgentInbox(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	sessionID := r.PathValue("sessionID") // WO-415@v2: compared as sent.
	limit := 0
	session, messages, err := s.store.PeekAgentInbox(r.Context(), caller, sessionID, s.currentTime(), limit)
	switch {
	case errors.Is(err, store.ErrAgentSessionNotFound):
		writeError(w, http.StatusNotFound, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, inboxResponse{
			Status:   "ok",
			Session:  session,
			Messages: messages,
		})
	}
}

// WO-20: the recipient acknowledges one message
// WO-413@v2: the route table supplies the caller.
func (s *server) handleDeliverAgentMessage(w http.ResponseWriter, r *http.Request, caller store.Caller) {
	var request deliverAgentMessageRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	record, err := s.store.DeliverAgentMessage(
		r.Context(), caller,
		r.PathValue("messageID"),
		request.SessionID,
		s.currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrAgentSessionNotFound), errors.Is(err, store.ErrAgentMessageNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrAgentMessageFinalized):
		writeError(w, http.StatusConflict, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, deliverAgentMessageResponse{
			Status:  "delivered",
			Message: record.Message,
			Receipt: deliveredReceipt(record),
		})
	}
}

// WO-20: returns one agent message and its state
func (s *server) handleGetAgentMessage(w http.ResponseWriter, r *http.Request) {
	record, err := s.store.GetAgentMessage(r.Context(), r.PathValue("messageID"), s.currentTime())
	switch {
	case errors.Is(err, store.ErrAgentMessageNotFound):
		writeError(w, http.StatusNotFound, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, record)
	}
}

// WO-20: tells the sender the message is waiting and where in line
func queuedReceipt(record store.AgentMessageRecord) model.DeliveryReceiptPayload {
	queuePosition := 0
	for _, event := range record.Events {
		if event.State == model.DeliveryReceiptQueued {
			queuePosition = event.QueuePosition
		}
	}

	return model.DeliveryReceiptPayload{
		TargetParticipantID: record.Message.TargetParticipantID,
		TargetAgentID:       record.Message.TargetAgentID,
		State:               model.DeliveryReceiptQueued,
		ExpiresAt:           record.Message.ExpiresAt.Format(time.RFC3339),
		QueuePosition:       queuePosition,
	}
}

// WO-20: builds the receipt for a delivered message
func deliveredReceipt(record store.AgentMessageRecord) model.DeliveryReceiptPayload {
	return model.DeliveryReceiptPayload{
		TargetParticipantID: record.Message.TargetParticipantID,
		TargetAgentID:       record.Message.TargetAgentID,
		TargetSessionID:     record.Message.DeliveredSessionID,
		State:               model.DeliveryReceiptDelivered,
	}
}
