package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-20: one inbox read returns a bounded batch
const defaultInboxLimit = 32

// WO-492@v1: that batch, for a caller that asks for one more to learn whether more is waiting
const InboxBatch = defaultInboxLimit

// WO-20: callers tell a missing session or message apart from a finished one
var (
	ErrAgentSessionNotFound   = errors.New("agent session not found")
	ErrAgentMessageNotFound   = errors.New("agent message not found")
	ErrAgentMessageFinalized  = errors.New("agent message is already finalized")
	ErrAgentMessageWrongQueue = errors.New("agent message does not belong to the requesting session")
)

// WO-20: a registered agent session and its lease
type AgentSession struct {
	AgentID           string                   `json:"agent_id"`
	InstallationID    string                   `json:"installation_id"`
	SessionID         string                   `json:"session_id"`
	ParticipantID     string                   `json:"participant_id"`
	Capabilities      []string                 `json:"capabilities,omitempty"`
	Roles             []string                 `json:"roles,omitempty"`
	AnswerPublicKey   string                   `json:"answer_public_key,omitempty"` // WO-122: session discovery key; trust stays with askers.
	DeliveryMode      model.AgentDeliveryMode  `json:"delivery_mode"`
	SessionStatus     model.AgentSessionStatus `json:"session_status"`
	LeaseExpiresAt    time.Time                `json:"lease_expires_at"`
	HostAlias         string                   `json:"host_alias,omitempty"`
	ReplacesSessionID string                   `json:"replaces_session_id,omitempty"`
	RegisteredAt      time.Time                `json:"registered_at"`
	LastSeenAt        time.Time                `json:"last_seen_at"`
}

// WO-20: what a sender supplies to queue one directed message
type AgentMessageInput struct {
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	ChannelID           string `json:"channel_id,omitempty"`
	Body                string `json:"body"`
	TTL                 time.Duration
}

// WO-20: one directed message and its current state
type AgentMessage struct {
	MessageID             string                     `json:"message_id"`
	SenderSessionID       string                     `json:"sender_session_id"`
	SenderParticipantID   string                     `json:"sender_participant_id"`
	TargetParticipantID   string                     `json:"target_participant_id"`
	TargetAgentID         string                     `json:"target_agent_id,omitempty"`
	TargetAnswerPublicKey string                     `json:"target_answer_public_key,omitempty"` // WO-122: send response exposes the target session's declared key.
	ChannelID             string                     `json:"channel_id,omitempty"`
	Body                  string                     `json:"body"`
	CreatedAt             time.Time                  `json:"created_at"`
	ExpiresAt             time.Time                  `json:"expires_at"`
	State                 model.DeliveryReceiptState `json:"state"`
	DeliveredSessionID    string                     `json:"delivered_session_id,omitempty"`
	DeliveredAt           time.Time                  `json:"delivered_at,omitempty"`
	Reason                string                     `json:"reason,omitempty"`
}

// WO-20: one step in a message's delivery history, kept for audit
type AgentMessageEvent struct {
	Sequence        int64                      `json:"sequence"`
	MessageID       string                     `json:"message_id"`
	EventAt         time.Time                  `json:"event_at"`
	State           model.DeliveryReceiptState `json:"state"`
	TargetSessionID string                     `json:"target_session_id,omitempty"`
	Reason          string                     `json:"reason,omitempty"`
	ExpiresAt       time.Time                  `json:"expires_at,omitempty"`
	QueuePosition   int                        `json:"queue_position,omitempty"`
}

// WO-20: a message together with its channel and delivery history
type AgentMessageRecord struct {
	Message AgentMessage        `json:"message"`
	Channel *model.Channel      `json:"channel,omitempty"`
	Events  []AgentMessageEvent `json:"events"`
}

// WO-21: a send naming an undefined channel fails distinctly
var ErrChannelNotFound = errors.New("channel not found")

// WO-21: operators define who may read a channel
func (s *Store) UpsertChannel(
	ctx context.Context,
	channel model.Channel,
) (model.Channel, error) {
	if s == nil || s.db == nil {
		return model.Channel{}, errors.New("store is not initialized")
	}
	if err := channel.Validate(); err != nil {
		return model.Channel{}, err
	}
	// WO-530@v1
	if err := channelWithinLimits(channel); err != nil {
		return model.Channel{}, err
	}
	// WO-516@v1: names follow one rule where they are stored
	if err := namesKeepRule(channelNames(channel)...); err != nil {
		return model.Channel{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_channels (
			channel_id,
			display_name,
			description,
			restricted,
			allowed_participants,
			allowed_agents,
			allowed_roles,
			created_at,
			updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(channel_id) DO UPDATE SET
			display_name = excluded.display_name,
			description = excluded.description,
			restricted = excluded.restricted,
			allowed_participants = excluded.allowed_participants,
			allowed_agents = excluded.allowed_agents,
			allowed_roles = excluded.allowed_roles,
			updated_at = excluded.updated_at
	`,
		channel.ChannelID,
		channel.DisplayName,
		channel.Description,
		boolToInt(channel.Restricted),
		joinCapabilities(channel.AllowedParticipants),
		joinCapabilities(channel.AllowedAgents),
		joinCapabilities(channel.AllowedRoles),
		formatTime(channel.CreatedAt),
		formatTime(channel.UpdatedAt),
	); err != nil {
		return model.Channel{}, fmt.Errorf("upsert channel: %w", err)
	}

	return s.LoadChannel(ctx, channel.ChannelID)
}

// WO-21: reads a channel's access rules
func (s *Store) LoadChannel(ctx context.Context, channelID string) (model.Channel, error) {
	if s == nil || s.db == nil {
		return model.Channel{}, errors.New("store is not initialized")
	}
	if strings.TrimSpace(channelID) == "" {
		return model.Channel{}, errors.New("channel_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	return loadChannelRow(s.db.QueryRowContext(ctx, `
		SELECT
			channel_id,
			display_name,
			description,
			restricted,
			allowed_participants,
			allowed_agents,
			allowed_roles,
			created_at,
			updated_at
		FROM agent_channels
		WHERE channel_id = ?
	`, channelID))
}

// WO-122: adds the answer key column to a database that lacks it
func (s *Store) ensureAgentSessionAnswerPublicKeyColumn(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(agent_sessions)`)
	if err != nil {
		return fmt.Errorf("inspect agent_sessions schema: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	for rows.Next() {
		var cid int
		var name string
		var columnType string
		var notNull int
		var defaultValue sql.NullString
		var primaryKey int
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return fmt.Errorf("scan agent_sessions schema: %w", err)
		}
		if name == "answer_public_key" {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate agent_sessions schema: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, `
		ALTER TABLE agent_sessions ADD COLUMN answer_public_key TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return fmt.Errorf("add answer_public_key to agent_sessions: %w", err)
	}

	return nil
}

// WO-20: records a session or heartbeat and replaces the agent's previous online one
func (s *Store) RegisterAgentSession(
	ctx context.Context,
	payload model.AgentSessionPayload,
	eventType model.MessageType,
	at time.Time,
) (AgentSession, error) {
	if s == nil || s.db == nil {
		return AgentSession{}, errors.New("store is not initialized")
	}
	// WO-492@v1: these are stored and printed with messages; the key too, whose line breaks decoding skips
	if err := withinLimit(MaxIDBytes,
		sizedField{"agent_id", payload.AgentID}, sizedField{"installation_id", payload.InstallationID},
		sizedField{"session_id", payload.SessionID}, sizedField{"participant_id", payload.ParticipantID},
		sizedField{"host_alias", payload.HostAlias},
		sizedField{"replaces_session_id", payload.ReplacesSessionID},
		sizedField{"answer_public_key", payload.AnswerPublicKey},
	); err != nil {
		return AgentSession{}, err
	}
	if err := payload.Validate(eventType); err != nil {
		return AgentSession{}, err
	}
	// WO-516@v1: agents copy these into commands
	if err := namesKeepRule(
		sizedField{"agent_id", payload.AgentID}, sizedField{"session_id", payload.SessionID},
		sizedField{"participant_id", payload.ParticipantID},
		sizedField{"replaces_session_id", payload.ReplacesSessionID},
	); err != nil {
		return AgentSession{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.ensureAgentSessionAnswerPublicKeyColumn(ctx); err != nil {
		return AgentSession{}, err
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}

	leaseExpiresAt, err := time.Parse(time.RFC3339, payload.LeaseExpiresAt)
	if err != nil {
		return AgentSession{}, fmt.Errorf("parse lease_expires_at: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentSession{}, fmt.Errorf("begin agent session transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if eventType == model.MessageTypeAgentSessionRegistered {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET session_status = ?, last_seen_at = ?
			WHERE participant_id = ? AND session_id <> ? AND session_status = ?
		`,
			string(model.AgentSessionReplaced),
			formatTime(at),
			payload.ParticipantID,
			payload.SessionID,
			string(model.AgentSessionOnline),
		); err != nil {
			return AgentSession{}, fmt.Errorf("replace previous agent sessions: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_sessions (
			agent_id,
			installation_id,
			session_id,
			participant_id,
			capabilities_json,
			roles_json,
			answer_public_key,
			delivery_mode,
			session_status,
			lease_expires_at,
			host_alias,
			replaces_session_id,
			registered_at,
			last_seen_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			agent_id = excluded.agent_id,
			installation_id = excluded.installation_id,
			participant_id = excluded.participant_id,
			-- WO-519@v3: a renewal by the same participant that sends no list keeps what is stored; an empty list clears
			capabilities_json = CASE
				WHEN ? AND agent_sessions.participant_id = excluded.participant_id
				THEN agent_sessions.capabilities_json ELSE excluded.capabilities_json END,
			roles_json = CASE
				WHEN ? AND agent_sessions.participant_id = excluded.participant_id
				THEN agent_sessions.roles_json ELSE excluded.roles_json END,
			answer_public_key = excluded.answer_public_key,
			delivery_mode = excluded.delivery_mode,
			session_status = excluded.session_status,
			lease_expires_at = excluded.lease_expires_at,
			host_alias = excluded.host_alias,
			replaces_session_id = excluded.replaces_session_id,
			registered_at = CASE
				WHEN agent_sessions.registered_at = '' THEN excluded.registered_at
				ELSE agent_sessions.registered_at
			END,
			last_seen_at = excluded.last_seen_at
	`,
		payload.AgentID,
		payload.InstallationID,
		payload.SessionID,
		payload.ParticipantID,
		joinCapabilities(payload.Capabilities),
		joinCapabilities(payload.Roles),
		strings.TrimSpace(payload.AnswerPublicKey),
		string(payload.DeliveryMode),
		string(payload.SessionStatus),
		formatTime(leaseExpiresAt),
		payload.HostAlias,
		payload.ReplacesSessionID,
		formatTime(at),
		formatTime(at),
		payload.Capabilities == nil, // WO-519@v3: no list, not an empty one
		payload.Roles == nil,
	); err != nil {
		return AgentSession{}, fmt.Errorf("upsert agent session: %w", err)
	}

	session, err := loadAgentSessionRow(tx.QueryRowContext(ctx, `
		SELECT
			agent_id,
			installation_id,
			session_id,
			participant_id,
			capabilities_json,
			roles_json,
			answer_public_key,
			delivery_mode,
			session_status,
			lease_expires_at,
			host_alias,
			replaces_session_id,
			registered_at,
			last_seen_at
		FROM agent_sessions
		WHERE session_id = ?
	`, payload.SessionID))
	if err != nil {
		return AgentSession{}, err
	}

	if err := tx.Commit(); err != nil {
		return AgentSession{}, fmt.Errorf("commit agent session transaction: %w", err)
	}

	return session, nil
}

// WO-20: queues a message with an expiry and reports its place in line
func (s *Store) QueueAgentMessage(
	ctx context.Context,
	input AgentMessageInput,
	now time.Time,
) (AgentMessageRecord, error) {
	if s == nil || s.db == nil {
		return AgentMessageRecord{}, errors.New("store is not initialized")
	}
	if strings.TrimSpace(input.MessageID) == "" {
		return AgentMessageRecord{}, errors.New("message_id is required")
	}
	// WO-483@v1: what could not be acknowledged is refused where it would be stored.
	if !model.ValidMessageID(input.MessageID) {
		return AgentMessageRecord{}, fmt.Errorf(
			"invalid message_id: use 1 to %d of A-Z a-z 0-9 . _ : - (a lone . or .. is refused)", model.MaxMessageIDLength)
	}
	if strings.TrimSpace(input.SenderSessionID) == "" {
		return AgentMessageRecord{}, errors.New("sender_session_id is required")
	}
	if strings.TrimSpace(input.SenderParticipantID) == "" {
		return AgentMessageRecord{}, errors.New("sender_participant_id is required")
	}
	if strings.TrimSpace(input.TargetParticipantID) == "" {
		return AgentMessageRecord{}, errors.New("target_participant_id is required")
	}
	if strings.TrimSpace(input.Body) == "" {
		return AgentMessageRecord{}, errors.New("body is required")
	}
	// WO-492@v1: what one message may hold, checked where it is stored
	names := []sizedField{ // WO-516@v1: bounded in size, then held to the name rule
		{"sender_session_id", input.SenderSessionID},
		{"sender_participant_id", input.SenderParticipantID},
		{"target_participant_id", input.TargetParticipantID},
		{"channel_id", input.ChannelID},
	}
	if err := withinLimit(MaxIDBytes, names...); err != nil {
		return AgentMessageRecord{}, err
	}
	if err := namesKeepRule(names...); err != nil { // WO-516@v1
		return AgentMessageRecord{}, err
	}
	if err := withinLimit(MaxMessageBodyBytes, sizedField{"body", input.Body}); err != nil {
		return AgentMessageRecord{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.ensureAgentSessionAnswerPublicKeyColumn(ctx); err != nil {
		return AgentMessageRecord{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if input.TTL <= 0 {
		input.TTL = time.Hour
	}
	expiresAt := now.Add(input.TTL)

	if strings.TrimSpace(input.ChannelID) != "" {
		if _, err := s.LoadChannel(ctx, input.ChannelID); err != nil {
			return AgentMessageRecord{}, err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentMessageRecord{}, fmt.Errorf("begin queue agent message transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := expireQueuedAgentMessagesTx(ctx, tx, now); err != nil {
		return AgentMessageRecord{}, err
	}

	queuePosition, err := queuedMessagePositionTx(ctx, tx, input.TargetParticipantID)
	if err != nil {
		return AgentMessageRecord{}, err
	}
	queuePosition++

	var targetAgentID string
	var targetAnswerPublicKey string
	row := tx.QueryRowContext(ctx, `
		SELECT agent_id, answer_public_key
		FROM agent_sessions
		WHERE participant_id = ? AND session_status = ? AND lease_expires_at > ?
		ORDER BY last_seen_at DESC
		LIMIT 1
	`, input.TargetParticipantID, string(model.AgentSessionOnline), formatTime(now))
	switch err := row.Scan(&targetAgentID, &targetAnswerPublicKey); {
	case errors.Is(err, sql.ErrNoRows):
		targetAgentID = ""
	case err != nil:
		return AgentMessageRecord{}, fmt.Errorf("lookup target agent session: %w", err)
	}
	// WO-530@v3: the reply to a send carries the key, which an earlier version stored at any length
	if len(targetAnswerPublicKey) > MaxIDBytes {
		targetAnswerPublicKey = ""
	}
	// WO-530@v2: an earlier version registered agent IDs that the inbox leaves a message out for
	if len(targetAgentID) > MaxIDBytes || !model.ValidName(targetAgentID) {
		targetAgentID = ""
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_messages (
			message_id,
			sender_session_id,
			sender_participant_id,
			target_participant_id,
			target_agent_id,
			channel_id,
			body,
			created_at,
			expires_at,
			state,
			delivered_session_id,
			delivered_at,
			reason
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '')
	`,
		input.MessageID,
		input.SenderSessionID,
		input.SenderParticipantID,
		input.TargetParticipantID,
		targetAgentID,
		input.ChannelID,
		input.Body,
		formatTime(now),
		formatTime(expiresAt),
		string(model.DeliveryReceiptQueued),
	); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("insert agent message: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_message_events (
			message_id,
			event_at,
			state,
			target_session_id,
			reason,
			expires_at,
			queue_position
		) VALUES (?, ?, ?, '', '', ?, ?)
	`,
		input.MessageID,
		formatTime(now),
		string(model.DeliveryReceiptQueued),
		formatTime(expiresAt),
		queuePosition,
	); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("insert queued agent message event: %w", err)
	}

	record, err := loadAgentMessageRecordTx(ctx, tx, input.MessageID)
	if err != nil {
		return AgentMessageRecord{}, err
	}
	record.Message.TargetAnswerPublicKey = targetAnswerPublicKey
	record.Message.SenderSessionID = input.SenderSessionID // WO-519@v1: the reply to a send goes to the sender itself

	if err := tx.Commit(); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("commit queue agent message transaction: %w", err)
	}

	return record, nil
}

// WO-530@v1: what one read of an inbox did not return
type InboxRest struct {
	// LeftOut counts the waiting messages which no reply shows: a name outside the rule or over the limit, an ID no
	// client can acknowledge, or a message larger than a whole reply.
	LeftOut int
	// More says that the reply stopped at its size limit and messages wait behind it.
	More bool
}

// WO-20: lists queued messages a session may see without acknowledging them
// WO-530@v1: the messages take at most InboxReplyBytes, oldest first, without their channel and history
// WO-108@v2: after names a message; only those stored after it are listed, so a reader can go past a full batch
func (s *Store) PeekAgentInbox(
	ctx context.Context,
	sessionID string,
	now time.Time,
	limit int,
	after ...string,
) (AgentSession, []AgentMessageRecord, InboxRest, error) {
	if s == nil || s.db == nil {
		return AgentSession{}, nil, InboxRest{}, errors.New("store is not initialized")
	}
	if strings.TrimSpace(sessionID) == "" {
		return AgentSession{}, nil, InboxRest{}, errors.New("session_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.ensureAgentSessionAnswerPublicKeyColumn(ctx); err != nil {
		return AgentSession{}, nil, InboxRest{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = defaultInboxLimit
	}

	// WO-433@v2: a read takes no write lock, so senders cannot keep a reader waiting
	if err := s.expireDueMessages(ctx, now); err != nil {
		return AgentSession{}, nil, InboxRest{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AgentSession{}, nil, InboxRest{}, fmt.Errorf("begin inbox transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	session, err := loadAgentSessionRow(tx.QueryRowContext(ctx, `
		SELECT
			agent_id,
			installation_id,
			session_id,
			participant_id,
			capabilities_json,
			roles_json,
			answer_public_key,
			delivery_mode,
			session_status,
			lease_expires_at,
			host_alias,
			replaces_session_id,
			registered_at,
			last_seen_at
		FROM agent_sessions
		WHERE session_id = ?
	`, sessionID))
	if err != nil {
		return AgentSession{}, nil, InboxRest{}, err
	}
	if session.SessionStatus != model.AgentSessionOnline || !session.LeaseExpiresAt.After(now) {
		return AgentSession{}, nil, InboxRest{}, ErrAgentSessionNotFound
	}

	// WO-516@v1: the names are read with the ID, so a message that will be left out takes none of the inbox's room
	// WO-529@v1: in the order stored. created_at is text that drops trailing zeros, so it does not sort by time; no
	// message is ever deleted, so a later one has the higher rowid.
	rows, err := tx.QueryContext(ctx, `
		SELECT rowid, message_id, sender_session_id, sender_participant_id, target_participant_id, target_agent_id,
			channel_id, expires_at
		FROM agent_messages
		WHERE target_participant_id = ? AND state = ?
			AND rowid > COALESCE((SELECT rowid FROM agent_messages WHERE message_id = ?), 0)
		ORDER BY rowid ASC
	`, session.ParticipantID, string(model.DeliveryReceiptQueued), strings.Join(after, ""))
	if err != nil {
		return AgentSession{}, nil, InboxRest{}, fmt.Errorf("query queued inbox messages: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	records := make([]AgentMessageRecord, 0, limit)
	var rest InboxRest    // WO-530@v1
	size := 0             // WO-530@v1: of the records kept, as written
	var skipped []int64   // WO-483@v1: said after the transaction
	var misnamed []int64  // WO-516@v1: the same, for names outside the rule
	var oversized []int64 // WO-530@v1: the same, for messages no reply can hold
	for rows.Next() {
		var row int64
		var messageID string
		var names [5]string // WO-516@v1
		var expires string
		if err := rows.Scan(&row, &messageID, &names[0], &names[1], &names[2], &names[3], &names[4], &expires); err != nil {
			return AgentSession{}, nil, InboxRest{}, fmt.Errorf("scan queued inbox message: %w", err)
		}
		// WO-433@v2: what is overdue is not listed, whether or not it has been moved to expired yet
		if due, err := time.Parse(time.RFC3339Nano, expires); err == nil && !due.After(now) {
			continue
		}
		// WO-530@v2: the channel first, so that what a session may not read is not counted to it either
		// WO-516@v1: an earlier version stored names an agent could not type safely into a command
		// WO-530@v1: or over the limit, which the clients leave out too
		badID := !model.ValidMessageID(messageID)
		refused := func(name string) bool { return name != "" && (len(name) > MaxIDBytes || !model.ValidName(name)) }
		// WO-516@v3: who sent it and which agent it reached only describe the message; refused, they are left empty
		// where every record is read. The target and the channel decide who may read, so those still leave it out.
		names[0], names[1], names[3] = "", "", ""
		unusable := badID || slices.ContainsFunc(names[:], refused)
		var record AgentMessageRecord
		if names[4] != "" {
			record, err = loadAgentMessageRecordTx(ctx, tx, messageID)
			switch {
			case err == nil && !channelAllowsSession(record.Channel, session):
				continue
			case err != nil && !unusable: // an unusable one is left out below, readable channel or not
				return AgentSession{}, nil, InboxRest{}, err
			}
		}
		if badID {
			skipped = append(skipped, row)
			continue
		}
		if unusable {
			misnamed = append(misnamed, row)
			continue
		}
		if names[4] == "" {
			if record, err = loadAgentMessageRecordTx(ctx, tx, messageID); err != nil {
				return AgentSession{}, nil, InboxRest{}, err
			}
		}
		// WO-530@v1: channel_id stays in the message; the channel's texts and lists and the history stay out
		record.Channel, record.Events = nil, []AgentMessageEvent{}
		added, err := replySize(record)
		if err != nil {
			return AgentSession{}, nil, InboxRest{}, err
		}
		if added > InboxReplyBytes {
			oversized = append(oversized, row) // stored before bodies were bounded; it expires like any other
			continue
		}
		if size+added > InboxReplyBytes {
			rest.More = true
			break
		}
		size += added
		records = append(records, record)
		if len(records) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return AgentSession{}, nil, InboxRest{}, fmt.Errorf("iterate queued inbox messages: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return AgentSession{}, nil, InboxRest{}, fmt.Errorf("commit inbox transaction: %w", err)
	}
	for _, row := range skipped { // WO-483@v1: one line for each, the first time it is met
		s.sayNameless(row)
	}
	for _, row := range misnamed { // WO-516@v1
		s.sayMisnamed(row)
	}
	for _, row := range oversized { // WO-530@v1
		s.sayLeftOut(row, "is larger than one reply may be")
	}
	rest.LeftOut = len(skipped) + len(misnamed) + len(oversized) // WO-530@v1

	return session, records, rest, nil
}

// WO-20: delivery is acknowledged explicitly, once, by an eligible session
func (s *Store) DeliverAgentMessage(
	ctx context.Context,
	messageID string,
	sessionID string,
	now time.Time,
) (AgentMessageRecord, error) {
	if s == nil || s.db == nil {
		return AgentMessageRecord{}, errors.New("store is not initialized")
	}
	if strings.TrimSpace(messageID) == "" {
		return AgentMessageRecord{}, errors.New("message_id is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return AgentMessageRecord{}, errors.New("session_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.ensureAgentSessionAnswerPublicKeyColumn(ctx); err != nil {
		return AgentMessageRecord{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentMessageRecord{}, fmt.Errorf("begin deliver agent message transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := expireQueuedAgentMessagesTx(ctx, tx, now); err != nil {
		return AgentMessageRecord{}, err
	}

	session, err := loadAgentSessionRow(tx.QueryRowContext(ctx, `
		SELECT
			agent_id,
			installation_id,
			session_id,
			participant_id,
			capabilities_json,
			roles_json,
			answer_public_key,
			delivery_mode,
			session_status,
			lease_expires_at,
			host_alias,
			replaces_session_id,
			registered_at,
			last_seen_at
		FROM agent_sessions
		WHERE session_id = ?
	`, sessionID))
	if err != nil {
		return AgentMessageRecord{}, err
	}
	if session.SessionStatus != model.AgentSessionOnline || !session.LeaseExpiresAt.After(now) {
		return AgentMessageRecord{}, ErrAgentSessionNotFound
	}

	record, err := loadAgentMessageRecordTx(ctx, tx, messageID)
	if err != nil {
		return AgentMessageRecord{}, err
	}
	switch record.Message.State {
	case model.DeliveryReceiptDelivered, model.DeliveryReceiptExpired, model.DeliveryReceiptRefused:
		return AgentMessageRecord{}, ErrAgentMessageFinalized
	}
	if record.Message.TargetParticipantID != session.ParticipantID {
		return AgentMessageRecord{}, ErrAgentMessageWrongQueue
	}
	if !channelAllowsSession(record.Channel, session) {
		return AgentMessageRecord{}, ErrAgentMessageNotFound
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE agent_messages
		SET state = ?, delivered_session_id = ?, delivered_at = ?, reason = ''
		WHERE message_id = ?
	`,
		string(model.DeliveryReceiptDelivered),
		session.SessionID,
		formatTime(now),
		messageID,
	); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("update delivered agent message: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO agent_message_events (
			message_id,
			event_at,
			state,
			target_session_id,
			reason,
			expires_at,
			queue_position
		) VALUES (?, ?, ?, ?, '', '', 0)
	`,
		messageID,
		formatTime(now),
		string(model.DeliveryReceiptDelivered),
		session.SessionID,
	); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("insert delivered agent message event: %w", err)
	}

	record, err = loadAgentMessageRecordTx(ctx, tx, messageID)
	if err != nil {
		return AgentMessageRecord{}, err
	}
	giveDeliverer(&record, session.SessionID) // WO-519@v1

	if err := tx.Commit(); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("commit deliver agent message transaction: %w", err)
	}

	return record, nil
}

// WO-519@v1: the answer to an acknowledgement goes to the session that acknowledged, which is told its own ID
func giveDeliverer(record *AgentMessageRecord, sessionID string) {
	record.Message.DeliveredSessionID = sessionID
	for index := range record.Events {
		if record.Events[index].State == model.DeliveryReceiptDelivered {
			record.Events[index].TargetSessionID = sessionID
		}
	}
}

// WO-20: reads one message with its history after expiring overdue ones
func (s *Store) GetAgentMessage(
	ctx context.Context,
	messageID string,
	now time.Time,
) (AgentMessageRecord, error) {
	if s == nil || s.db == nil {
		return AgentMessageRecord{}, errors.New("store is not initialized")
	}
	if strings.TrimSpace(messageID) == "" {
		return AgentMessageRecord{}, errors.New("message_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentMessageRecord{}, fmt.Errorf("begin get agent message transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := expireQueuedAgentMessagesTx(ctx, tx, now); err != nil {
		return AgentMessageRecord{}, err
	}

	record, err := loadAgentMessageRecordTx(ctx, tx, messageID)
	if err != nil {
		return AgentMessageRecord{}, err
	}

	if err := tx.Commit(); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("commit get agent message transaction: %w", err)
	}

	return record, nil
}

// WO-433@v2: expires what is due in a write of its own, and writes nothing when nothing is
func (s *Store) expireDueMessages(ctx context.Context, now time.Time) error {
	var due bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM agent_messages WHERE state = ? AND expires_at <= ?)`,
		string(model.DeliveryReceiptQueued), formatTime(now)).Scan(&due); err != nil || !due {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin expiry transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if err := expireQueuedAgentMessagesTx(ctx, tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

// WO-20: marks overdue queued messages as expired
func expireQueuedAgentMessagesTx(ctx context.Context, tx *sql.Tx, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT message_id
		FROM agent_messages
		WHERE state = ? AND expires_at <= ?
	`, string(model.DeliveryReceiptQueued), formatTime(now))
	if err != nil {
		return fmt.Errorf("query expired agent messages: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var expiredIDs []string
	for rows.Next() {
		var messageID string
		if err := rows.Scan(&messageID); err != nil {
			return fmt.Errorf("scan expired agent message: %w", err)
		}
		expiredIDs = append(expiredIDs, messageID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate expired agent messages: %w", err)
	}

	for _, messageID := range expiredIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_messages
			SET state = ?, reason = ?
			WHERE message_id = ?
		`, string(model.DeliveryReceiptExpired), "expired before delivery", messageID); err != nil {
			return fmt.Errorf("expire agent message: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO agent_message_events (
				message_id,
				event_at,
				state,
				target_session_id,
				reason,
				expires_at,
				queue_position
			) VALUES (?, ?, ?, '', ?, '', 0)
		`,
			messageID,
			formatTime(now),
			string(model.DeliveryReceiptExpired),
			"expired before delivery",
		); err != nil {
			return fmt.Errorf("insert expired agent message event: %w", err)
		}
	}

	return nil
}

// WO-20: tells a sender how many messages wait ahead for the same target
func queuedMessagePositionTx(ctx context.Context, tx *sql.Tx, targetParticipantID string) (int, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM agent_messages
		WHERE target_participant_id = ? AND state = ?
	`, targetParticipantID, string(model.DeliveryReceiptQueued))

	var count int
	if err := row.Scan(&count); err != nil {
		return 0, fmt.Errorf("count queued agent messages: %w", err)
	}
	return count, nil
}

// WO-20: rebuilds a stored session, including its lists and lease time
func loadAgentSessionRow(row *sql.Row) (AgentSession, error) {
	var session AgentSession
	var capabilities string
	var roles string
	var deliveryMode string
	var sessionStatus string
	var leaseExpiresAt string
	var registeredAt string
	var lastSeenAt string
	if err := row.Scan(
		&session.AgentID,
		&session.InstallationID,
		&session.SessionID,
		&session.ParticipantID,
		&capabilities,
		&roles,
		&session.AnswerPublicKey,
		&deliveryMode,
		&sessionStatus,
		&leaseExpiresAt,
		&session.HostAlias,
		&session.ReplacesSessionID,
		&registeredAt,
		&lastSeenAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentSession{}, ErrAgentSessionNotFound
		}
		return AgentSession{}, fmt.Errorf("scan agent session: %w", err)
	}
	session.Capabilities = splitCapabilities(capabilities)
	session.Roles = splitCapabilities(roles)
	session.DeliveryMode = model.AgentDeliveryMode(deliveryMode)
	session.SessionStatus = model.AgentSessionStatus(sessionStatus)
	session.LeaseExpiresAt = parseTime(leaseExpiresAt)
	session.RegisteredAt = parseTime(registeredAt)
	session.LastSeenAt = parseTime(lastSeenAt)
	return session, nil
}

// WO-519@v2: an agent ID that is a session's ID, registered before or after, is told to nobody
func withholdSessionAsAgentTx(ctx context.Context, tx *sql.Tx, message *AgentMessage) error {
	if message.TargetAgentID == "" {
		return nil
	}
	var isSession bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE session_id = ?)`,
		message.TargetAgentID).Scan(&isSession); err != nil {
		return fmt.Errorf("check target agent id: %w", err)
	}
	if isSession {
		message.TargetAgentID = ""
	}
	return nil
}

// WO-20: assembles a message and its events inside the caller's transaction
func loadAgentMessageRecordTx(ctx context.Context, tx *sql.Tx, messageID string) (AgentMessageRecord, error) {
	var record AgentMessageRecord
	var createdAt string
	var expiresAt string
	var state string
	var deliveredAt string
	row := tx.QueryRowContext(ctx, `
		SELECT
			message_id,
			sender_session_id,
			sender_participant_id,
			target_participant_id,
			target_agent_id,
			channel_id,
			body,
			created_at,
			expires_at,
			state,
			delivered_session_id,
			delivered_at,
			reason
		FROM agent_messages
		WHERE message_id = ?
	`, messageID)
	if err := row.Scan(
		&record.Message.MessageID,
		&record.Message.SenderSessionID,
		&record.Message.SenderParticipantID,
		&record.Message.TargetParticipantID,
		&record.Message.TargetAgentID,
		&record.Message.ChannelID,
		&record.Message.Body,
		&createdAt,
		&expiresAt,
		&state,
		&record.Message.DeliveredSessionID,
		&deliveredAt,
		&record.Message.Reason,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentMessageRecord{}, ErrAgentMessageNotFound
		}
		return AgentMessageRecord{}, fmt.Errorf("scan agent message: %w", err)
	}
	// WO-519@v1: every record read from here may reach a reader, so session IDs are held back here: the sender's unless
	// the message states it, and always the recipient's, which only the one who took the message is told
	// WO-519@v2: the sender's is now held back always, whatever the message states
	record.Message.SenderSessionID = ""
	// WO-519@v2: `ask` before 0.4.0 registers its session ID as its agent ID, so such an agent ID is held back too
	if err := withholdSessionAsAgentTx(ctx, tx, &record.Message); err != nil {
		return AgentMessageRecord{}, err
	}
	record.Message.DeliveredSessionID = ""
	// WO-516@v3: a name an earlier version stored and the rule now refuses is shown to nobody
	for _, name := range []*string{&record.Message.SenderParticipantID, &record.Message.TargetAgentID} {
		if len(*name) > MaxIDBytes || (*name != "" && !model.ValidName(*name)) {
			*name = ""
		}
	}
	record.Message.CreatedAt = parseTime(createdAt)
	record.Message.ExpiresAt = parseTime(expiresAt)
	record.Message.State = model.DeliveryReceiptState(state)
	record.Message.DeliveredAt = parseTime(deliveredAt)
	if strings.TrimSpace(record.Message.ChannelID) != "" {
		channel, err := loadChannelRow(tx.QueryRowContext(ctx, `
			SELECT
				channel_id,
				display_name,
				description,
				restricted,
				allowed_participants,
				allowed_agents,
				allowed_roles,
				created_at,
				updated_at
			FROM agent_channels
			WHERE channel_id = ?
		`, record.Message.ChannelID))
		if err != nil {
			return AgentMessageRecord{}, err
		}
		record.Channel = &channel
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT sequence, event_at, state, target_session_id, reason, expires_at, queue_position
		FROM agent_message_events
		WHERE message_id = ?
		ORDER BY sequence ASC
	`, messageID)
	if err != nil {
		return AgentMessageRecord{}, fmt.Errorf("query agent message events: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	for rows.Next() {
		var event AgentMessageEvent
		var eventAt string
		var expires string
		var state string
		if err := rows.Scan(
			&event.Sequence,
			&eventAt,
			&state,
			&event.TargetSessionID,
			&event.Reason,
			&expires,
			&event.QueuePosition,
		); err != nil {
			return AgentMessageRecord{}, fmt.Errorf("scan agent message event: %w", err)
		}
		event.MessageID = messageID
		event.EventAt = parseTime(eventAt)
		event.State = model.DeliveryReceiptState(state)
		event.ExpiresAt = parseTime(expires)
		event.TargetSessionID = "" // WO-519@v1: the recipient's session ID, like DeliveredSessionID above
		record.Events = append(record.Events, event)
	}
	if err := rows.Err(); err != nil {
		return AgentMessageRecord{}, fmt.Errorf("iterate agent message events: %w", err)
	}

	return record, nil
}

// WO-20: stores a list of names in one column, without blanks
func joinCapabilities(values []string) string {
	if len(values) == 0 {
		return ""
	}
	trimmed := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			trimmed = append(trimmed, value)
		}
	}
	return strings.Join(trimmed, "\n")
}

// WO-20: reads the stored list of names back
func splitCapabilities(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return strings.Split(value, "\n")
}

// WO-21: rebuilds a stored channel with its allowed lists
func loadChannelRow(row *sql.Row) (model.Channel, error) {
	var channel model.Channel
	var restricted int
	var allowedParticipants string
	var allowedAgents string
	var allowedRoles string
	var createdAt string
	var updatedAt string
	if err := row.Scan(
		&channel.ChannelID,
		&channel.DisplayName,
		&channel.Description,
		&restricted,
		&allowedParticipants,
		&allowedAgents,
		&allowedRoles,
		&createdAt,
		&updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Channel{}, ErrChannelNotFound
		}
		return model.Channel{}, fmt.Errorf("scan channel: %w", err)
	}
	channel.Restricted = restricted != 0
	channel.AllowedParticipants = splitCapabilities(allowedParticipants)
	channel.AllowedAgents = splitCapabilities(allowedAgents)
	channel.AllowedRoles = splitCapabilities(allowedRoles)
	channel.CreatedAt = parseTime(createdAt)
	channel.UpdatedAt = parseTime(updatedAt)
	return channel, nil
}

// WO-21: a restricted channel admits listed participants, agents or roles
func channelAllowsSession(channel *model.Channel, session AgentSession) bool {
	if channel == nil || !channel.Restricted {
		return true
	}
	for _, participantID := range channel.AllowedParticipants {
		if participantID == session.ParticipantID {
			return true
		}
	}
	for _, agentID := range channel.AllowedAgents {
		if agentID == session.AgentID {
			return true
		}
	}
	for _, allowedRole := range channel.AllowedRoles {
		for _, sessionRole := range session.Roles {
			if allowedRole == sessionRole {
				return true
			}
		}
	}
	return false
}

// WO-21: the database keeps flags as integers
func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
