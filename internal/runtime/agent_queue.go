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
	Status      string                     `json:"status"`
	Session     store.AgentSession         `json:"session"`
	Messages    []store.AgentMessageRecord `json:"messages"`
	MoreWaiting bool                       `json:"more_waiting,omitempty"` // WO-492@v1: beyond this batch
	LeftOut     int                        `json:"left_out,omitempty"`     // WO-530@v1: waiting, shown by no reply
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
func (s *server) handleRegisterAgentSession(w http.ResponseWriter, r *http.Request) {
	var payload model.AgentSessionPayload
	if err := decodeJSON(r.Body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	session, err := s.store.RegisterAgentSession(
		r.Context(),
		payload,
		model.MessageTypeAgentSessionRegistered,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrTooLarge): // WO-492@v1
		writeError(w, http.StatusRequestEntityTooLarge, err)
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
func (s *server) handleHeartbeatAgentSession(w http.ResponseWriter, r *http.Request) {
	var payload model.AgentSessionPayload
	if err := decodeJSON(r.Body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	session, err := s.store.RegisterAgentSession(
		r.Context(),
		payload,
		model.MessageTypeAgentSessionHeartbeat,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrTooLarge): // WO-492@v1
		writeError(w, http.StatusRequestEntityTooLarge, err)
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

	record, err := s.store.QueueAgentMessage(r.Context(), store.AgentMessageInput{
		MessageID:           request.MessageID,
		SenderSessionID:     request.SenderSessionID,
		SenderParticipantID: request.SenderParticipantID,
		TargetParticipantID: request.TargetParticipantID,
		ChannelID:           request.ChannelID,
		Body:                request.Body,
		TTL:                 ttl,
	}, currentTime())
	switch {
	case errors.Is(err, store.ErrTooLarge): // WO-492@v1
		writeError(w, http.StatusRequestEntityTooLarge, err)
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

// WO-21: operators create or change channel rules
func (s *server) handleUpsertChannel(w http.ResponseWriter, r *http.Request) {
	var channel model.Channel
	if err := decodeJSON(r.Body, &channel); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	now := currentTime()
	if channel.CreatedAt.IsZero() {
		channel.CreatedAt = now
	}
	if channel.UpdatedAt.IsZero() || channel.UpdatedAt.Before(channel.CreatedAt) {
		channel.UpdatedAt = now
	}

	stored, err := s.store.UpsertChannel(r.Context(), channel)
	switch {
	case errors.Is(err, store.ErrTooLarge): // WO-530@v1
		writeError(w, http.StatusRequestEntityTooLarge, err)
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
func (s *server) handlePeekAgentInbox(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.PathValue("sessionID"))
	// WO-492@v1: one more than a batch tells whether more is waiting
	session, messages, rest, err := s.store.PeekAgentInbox(r.Context(), sessionID, currentTime(), store.InboxBatch+1,
		r.URL.Query().Get("after")) // WO-108@v2
	more := len(messages) > store.InboxBatch
	if more {
		messages = messages[:store.InboxBatch]
	}
	more = more || rest.More // WO-530@v1: the store stopped at the reply's size limit
	// WO-530@v1: a session sets these to any length, and no reader of an inbox uses them
	session.Capabilities, session.Roles = nil, nil
	// WO-530@v2: an earlier version stored these at any length, and one such field made every reply too large to read
	if len(session.HostAlias) > store.MaxIDBytes {
		session.HostAlias = ""
	}
	// WO-530@v3: every other field a session row holds as free text, too
	for _, field := range []*string{&session.AgentID, &session.ReplacesSessionID, &session.AnswerPublicKey} {
		if len(*field) > store.MaxIDBytes {
			*field = ""
		}
	}
	if len(session.InstallationID) > store.MaxIDBytes {
		session.InstallationID = ""
	}
	// WO-516@v1: an earlier version took any agent ID; a client sends it back when it renews, and would be refused
	if !model.ValidName(session.AgentID) {
		session.AgentID = ""
	}
	switch {
	case errors.Is(err, store.ErrAgentSessionNotFound):
		writeError(w, http.StatusNotFound, err)
	case err != nil && isInputError(err):
		writeError(w, http.StatusBadRequest, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, inboxResponse{
			Status:      "ok",
			Session:     session,
			Messages:    messages,
			MoreWaiting: more,
			LeftOut:     rest.LeftOut, // WO-530@v1
		})
	}
}

// WO-20: the recipient acknowledges one message
func (s *server) handleDeliverAgentMessage(w http.ResponseWriter, r *http.Request) {
	var request deliverAgentMessageRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	record, err := s.store.DeliverAgentMessage(
		r.Context(),
		r.PathValue("messageID"),
		request.SessionID,
		currentTime(),
	)
	switch {
	case errors.Is(err, store.ErrAgentSessionNotFound), errors.Is(err, store.ErrAgentMessageNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrAgentMessageFinalized), errors.Is(err, store.ErrAgentMessageWrongQueue):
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
	record, err := s.store.GetAgentMessage(r.Context(), r.PathValue("messageID"), currentTime())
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
